// mongodb_exporter
// Copyright (C) 2017 Percona LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package exporter

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func testEnvLookup(vals map[string]string) func(string) string {
	return func(k string) string {
		return vals[k]
	}
}

func stsSuccessXML(ak, sk, tok string, exp time.Time) string {
	return fmt.Sprintf(`<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleWithWebIdentityResult>
    <Credentials>
      <AccessKeyId>%s</AccessKeyId>
      <SecretAccessKey>%s</SecretAccessKey>
      <SessionToken>%s</SessionToken>
      <Expiration>%s</Expiration>
    </Credentials>
  </AssumeRoleWithWebIdentityResult>
</AssumeRoleWithWebIdentityResponse>`, ak, sk, tok, exp.UTC().Format(time.RFC3339))
}

func TestAWSSTSEndpoint(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		region   string
		override string
		want     string
		wantErr  error
	}{
		{name: "opt-in ap-east-1", region: "ap-east-1", want: "https://sts.ap-east-1.amazonaws.com"},
		{name: "standard us-east-1", region: "us-east-1", want: "https://sts.us-east-1.amazonaws.com"},
		{name: "govcloud us-gov-west-1", region: "us-gov-west-1", want: "https://sts.us-gov-west-1.amazonaws.com"},
		{name: "china cn-north-1", region: "cn-north-1", want: "https://sts.cn-north-1.amazonaws.com.cn"},
		{name: "iso us-iso-east-1", region: "us-iso-east-1", want: "https://sts.us-iso-east-1.c2s.ic.gov"},
		{name: "isob us-isob-east-1", region: "us-isob-east-1", want: "https://sts.us-isob-east-1.sc2s.sgov.gov"},
		{name: "https override", region: "ap-east-1", override: "https://sts-vpc.internal.example/sts", want: "https://sts-vpc.internal.example/sts"},
		{name: "insecure override rejected", region: "ap-east-1", override: "http://sts.ap-east-1.amazonaws.com", wantErr: errInvalidSTSEndpoint},
		{name: "invalid region path injection", region: "ap-east-1.evil.com/x", wantErr: errInvalidAWSRegion},
		{name: "invalid region userinfo", region: "us-east-1@evil", wantErr: errInvalidAWSRegion},
		{name: "invalid empty region", region: "", wantErr: errInvalidAWSRegion},
		{name: "invalid leading hyphen", region: "-us-east-1", wantErr: errInvalidAWSRegion},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := awsSTSEndpoint(tc.region, tc.override)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAWSIRSAProviderActivationGuards(t *testing.T) {
	t.Parallel()

	baseEnv := map[string]string{
		"AWS_WEB_IDENTITY_TOKEN_FILE": "/var/run/secrets/eks.amazonaws.com/serviceaccount/token",
		"AWS_ROLE_ARN":                "arn:aws:iam::123456789012:role/mongo-exporter",
		"AWS_REGION":                  "ap-east-1",
	}

	t.Run("skips non MONGODB-AWS", func(t *testing.T) {
		t.Parallel()

		p := &awsIRSAProvider{getenv: testEnvLookup(baseEnv)}
		_, _, _, _, ok := p.shouldUseRegionalIRSA(options.Client().SetAuth(options.Credential{AuthMechanism: "SCRAM-SHA-256"}))
		assert.False(t, ok)

		_, _, _, _, ok = p.shouldUseRegionalIRSA(options.Client())
		assert.False(t, ok)
	})

	t.Run("skips explicit URI username or password", func(t *testing.T) {
		t.Parallel()

		p := &awsIRSAProvider{getenv: testEnvLookup(baseEnv)}
		_, _, _, _, ok := p.shouldUseRegionalIRSA(options.Client().SetAuth(options.Credential{
			AuthMechanism: "MONGODB-AWS",
			Username:      "AKIATEST",
		}))
		assert.False(t, ok)
	})

	t.Run("skips static env credentials", func(t *testing.T) {
		t.Parallel()

		env := map[string]string{
			"AWS_WEB_IDENTITY_TOKEN_FILE": baseEnv["AWS_WEB_IDENTITY_TOKEN_FILE"],
			"AWS_ROLE_ARN":                baseEnv["AWS_ROLE_ARN"],
			"AWS_REGION":                  "ap-east-1",
			"AWS_ACCESS_KEY_ID":           "AKIASTATIC",
		}
		p := &awsIRSAProvider{getenv: testEnvLookup(env)}
		_, _, _, _, ok := p.shouldUseRegionalIRSA(options.Client().SetAuth(options.Credential{AuthMechanism: "MONGODB-AWS"}))
		assert.False(t, ok)
	})

	t.Run("skips legacy regional endpoints setting", func(t *testing.T) {
		t.Parallel()

		env := map[string]string{
			"AWS_WEB_IDENTITY_TOKEN_FILE": baseEnv["AWS_WEB_IDENTITY_TOKEN_FILE"],
			"AWS_ROLE_ARN":                baseEnv["AWS_ROLE_ARN"],
			"AWS_REGION":                  "ap-east-1",
			"AWS_STS_REGIONAL_ENDPOINTS":  "Legacy",
		}
		p := &awsIRSAProvider{getenv: testEnvLookup(env)}
		_, _, _, _, ok := p.shouldUseRegionalIRSA(options.Client().SetAuth(options.Credential{AuthMechanism: "MONGODB-AWS"}))
		assert.False(t, ok)
	})

	t.Run("activates on AWS_DEFAULT_REGION fallback", func(t *testing.T) {
		t.Parallel()

		env := map[string]string{
			"AWS_WEB_IDENTITY_TOKEN_FILE": baseEnv["AWS_WEB_IDENTITY_TOKEN_FILE"],
			"AWS_ROLE_ARN":                baseEnv["AWS_ROLE_ARN"],
			"AWS_DEFAULT_REGION":          "ap-east-1",
		}
		p := &awsIRSAProvider{getenv: testEnvLookup(env)}
		tokFile, role, region, _, ok := p.shouldUseRegionalIRSA(options.Client().SetAuth(options.Credential{AuthMechanism: "MONGODB-AWS"}))
		assert.True(t, ok)
		assert.Equal(t, baseEnv["AWS_WEB_IDENTITY_TOKEN_FILE"], tokFile)
		assert.Equal(t, baseEnv["AWS_ROLE_ARN"], role)
		assert.Equal(t, "ap-east-1", region)
	})
}

func TestAWSIRSAProviderAssumeRoleAndErrorHandling(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tokenPath := filepath.Join(t.TempDir(), "token")
	secretJWT := "eyJhbGciOiJSUzI1NiJ9.super-secret-jwt-payload.sig"
	require.NoError(t, os.WriteFile(tokenPath, []byte("  "+secretJWT+"\n"), 0o600))

	var returnErr atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, awsSTSFormContentType, r.Header.Get("Content-Type"))
		require.NoError(t, r.ParseForm())
		assert.Equal(t, awsSTSAction, r.FormValue("Action"))
		assert.Equal(t, awsSTSVersion, r.FormValue("Version"))
		assert.Equal(t, "arn:aws:iam::123456789012:role/atlas-reader", r.FormValue("RoleArn"))
		assert.Equal(t, "custom-session", r.FormValue("RoleSessionName"))
		assert.Equal(t, secretJWT, r.FormValue("WebIdentityToken"))

		if returnErr.Load() {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<ErrorResponse><Error><Code>InvalidIdentityToken</Code><Message>Token rejected by STS</Message></Error></ErrorResponse>`))

			return
		}

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(stsSuccessXML("ASIAKEY123", "SECRETKEY456", "SESS789", now.Add(time.Hour))))
	}))
	defer srv.Close()

	origProps := map[string]string{"CUSTOM_PROP": "keep"}
	clientOpts := options.Client().SetAuth(options.Credential{
		AuthMechanism:           "MONGODB-AWS",
		AuthMechanismProperties: origProps,
	})

	p := &awsIRSAProvider{
		httpClient: srv.Client(),
		now:        func() time.Time { return now },
		readFile:   os.ReadFile,
		getenv: testEnvLookup(map[string]string{
			"AWS_WEB_IDENTITY_TOKEN_FILE": tokenPath,
			"AWS_ROLE_ARN":                "arn:aws:iam::123456789012:role/atlas-reader",
			"AWS_ROLE_SESSION_NAME":       "custom-session",
			"AWS_REGION":                  "ap-east-1",
			"AWS_ENDPOINT_URL_STS":        srv.URL,
		}),
	}

	exp, err := p.applyCredentials(t.Context(), clientOpts)
	require.NoError(t, err)
	assert.Equal(t, now.Add(time.Hour), exp)
	assert.Equal(t, "ASIAKEY123", clientOpts.Auth.Username)
	assert.Equal(t, "SECRETKEY456", clientOpts.Auth.Password)
	assert.Equal(t, "SESS789", clientOpts.Auth.AuthMechanismProperties[awsSessionTokenProperty])
	assert.Equal(t, "keep", clientOpts.Auth.AuthMechanismProperties["CUSTOM_PROP"])
	assert.NotContains(t, origProps, awsSessionTokenProperty)

	returnErr.Store(true)
	p.cached = nil
	_, err = p.applyCredentials(t.Context(), options.Client().SetAuth(options.Credential{AuthMechanism: "MONGODB-AWS"}))
	require.ErrorIs(t, err, errSTSRequestFailed)
	assert.Contains(t, err.Error(), "InvalidIdentityToken")
	assert.NotContains(t, err.Error(), secretJWT)
}

func TestAWSIRSAProviderCachingRotationAndPoolExpiry(t *testing.T) {
	t.Parallel()

	var clkNano atomic.Int64
	clk := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clkNano.Store(clk.UnixNano())
	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("jwt-v1"), 0o600))

	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		nowTime := time.Unix(0, clkNano.Load()).UTC()
		require.NoError(t, r.ParseForm())
		if n == 1 {
			assert.Equal(t, "jwt-v1", r.FormValue("WebIdentityToken"))
			_, _ = w.Write([]byte(stsSuccessXML("AK1", "SK1", "TOK1", nowTime.Add(time.Hour))))

			return
		}

		assert.Equal(t, "jwt-v2", r.FormValue("WebIdentityToken"))
		_, _ = w.Write([]byte(stsSuccessXML("AK2", "SK2", "TOK2", nowTime.Add(time.Hour))))
	}))
	defer srv.Close()

	p := &awsIRSAProvider{
		httpClient: srv.Client(),
		now:        func() time.Time { return time.Unix(0, clkNano.Load()).UTC() },
		readFile:   os.ReadFile,
		getenv: testEnvLookup(map[string]string{
			"AWS_WEB_IDENTITY_TOKEN_FILE": tokenPath,
			"AWS_ROLE_ARN":                "arn:aws:iam::123456789012:role/atlas-reader",
			"AWS_REGION":                  "ap-east-1",
			"AWS_ENDPOINT_URL_STS":        srv.URL,
		}),
	}

	opts1 := options.Client().SetAuth(options.Credential{AuthMechanism: "MONGODB-AWS"})
	exp1, err := p.applyCredentials(t.Context(), opts1)
	require.NoError(t, err)
	assert.Equal(t, int32(1), calls.Load())
	assert.False(t, p.isExpiring(time.Time{}))
	assert.False(t, p.isExpiring(exp1))

	// Second call within valid lifetime reuses cache without calling STS again.
	clk = clk.Add(30 * time.Minute)
	clkNano.Store(clk.UnixNano())
	opts2 := options.Client().SetAuth(options.Credential{AuthMechanism: "MONGODB-AWS"})
	_, err = p.applyCredentials(t.Context(), opts2)
	require.NoError(t, err)
	assert.Equal(t, int32(1), calls.Load())
	assert.Equal(t, "TOK1", opts2.Auth.AuthMechanismProperties[awsSessionTokenProperty])

	// Advance into 5-minute refresh window after EKS rotates JWT on disk -> fetches fresh STS creds.
	require.NoError(t, os.WriteFile(tokenPath, []byte("jwt-v2"), 0o600))
	clk = exp1.Add(-4 * time.Minute)
	clkNano.Store(clk.UnixNano())
	assert.True(t, p.isExpiring(exp1))
	assert.False(t, p.isExpired(exp1))
	opts3 := options.Client().SetAuth(options.Credential{AuthMechanism: "MONGODB-AWS"})
	_, err = p.applyCredentials(t.Context(), opts3)
	require.NoError(t, err)
	assert.Equal(t, int32(2), calls.Load())
	assert.Equal(t, "AK2", opts3.Auth.Username)
	assert.Equal(t, "TOK2", opts3.Auth.AuthMechanismProperties[awsSessionTokenProperty])

	// Verify expired pooledClient is evicted by Exporter.getClient before Ping reuse.
	staleClient, err := mongo.Connect(t.Context(), options.Client().ApplyURI("mongodb://127.0.0.1:1/?serverSelectionTimeoutMS=50"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = staleClient.Disconnect(context.Background()) })

	expObj := &Exporter{
		logger:  promslog.New(&promslog.Config{}),
		opts:    &Opts{URI: "mongodb://127.0.0.1:1/?serverSelectionTimeoutMS=50", GlobalConnPool: true, DirectConnect: true},
		awsIRSA: p,
	}
	stalePooled := &pooledClient{Client: staleClient, credsExpiresAt: clk.Add(-time.Second)}
	expObj.client.Store(stalePooled)

	_, err = expObj.getClient(t.Context())
	require.Error(t, err)
	assert.NotSame(t, stalePooled, expObj.client.Load())
}

func TestAWSIRSAProviderConcurrentRefreshContextCancel(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("jwt-slow"), 0o600))

	stsStarted := make(chan struct{})
	unblockSTS := make(chan struct{})
	var startOnce sync.Once
	var calls atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		startOnce.Do(func() { close(stsStarted) })
		<-unblockSTS
		_, _ = w.Write([]byte(stsSuccessXML("AK1", "SK1", "TOK1", now.Add(time.Hour))))
	}))
	defer srv.Close()

	p := &awsIRSAProvider{
		httpClient: srv.Client(),
		now:        func() time.Time { return now },
		readFile:   os.ReadFile,
		getenv: testEnvLookup(map[string]string{
			"AWS_WEB_IDENTITY_TOKEN_FILE": tokenPath,
			"AWS_ROLE_ARN":                "arn:aws:iam::123456789012:role/atlas-reader",
			"AWS_REGION":                  "ap-east-1",
			"AWS_ENDPOINT_URL_STS":        srv.URL,
		}),
	}

	type applyResult struct {
		exp time.Time
		err error
	}

	opts1 := options.Client().SetAuth(options.Credential{AuthMechanism: "MONGODB-AWS"})
	resCh := make(chan applyResult, 1)
	go func() {
		exp, err := p.applyCredentials(t.Context(), opts1)
		resCh <- applyResult{exp: exp, err: err}
	}()

	<-stsStarted

	// Short-deadline waiter gives up promptly while shared STS call remains in flight.
	shortCtx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()

	opts2 := options.Client().SetAuth(options.Credential{AuthMechanism: "MONGODB-AWS"})
	_, err := p.applyCredentials(shortCtx, opts2)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Empty(t, opts2.Auth.Username)
	assert.Equal(t, int32(1), calls.Load())

	// Unblock STS call and verify first caller succeeds and populates cache for later callers.
	close(unblockSTS)
	r1 := <-resCh
	require.NoError(t, r1.err)
	assert.Equal(t, now.Add(time.Hour), r1.exp)
	assert.Equal(t, "AK1", opts1.Auth.Username)
	assert.Equal(t, "TOK1", opts1.Auth.AuthMechanismProperties[awsSessionTokenProperty])

	opts3 := options.Client().SetAuth(options.Credential{AuthMechanism: "MONGODB-AWS"})
	exp3, err := p.applyCredentials(t.Context(), opts3)
	require.NoError(t, err)
	assert.Equal(t, now.Add(time.Hour), exp3)
	assert.Equal(t, "AK1", opts3.Auth.Username)
	assert.Equal(t, "TOK1", opts3.Auth.AuthMechanismProperties[awsSessionTokenProperty])
	assert.Equal(t, int32(1), calls.Load())
}

func TestAWSIRSAPooledClientExpiringVsExpiredRefresh(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("jwt-pool"), 0o600))

	var returnSTSErr atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if returnSTSErr.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`<ErrorResponse><Error><Code>InternalFailure</Code><Message>boom</Message></Error></ErrorResponse>`))

			return
		}

		_, _ = w.Write([]byte(stsSuccessXML("AK_NEW", "SK_NEW", "TOK_NEW", now.Add(time.Hour))))
	}))
	defer srv.Close()

	p := &awsIRSAProvider{
		httpClient: srv.Client(),
		now:        func() time.Time { return now },
		readFile:   os.ReadFile,
		getenv: testEnvLookup(map[string]string{
			"AWS_WEB_IDENTITY_TOKEN_FILE": tokenPath,
			"AWS_ROLE_ARN":                "arn:aws:iam::123456789012:role/atlas-reader",
			"AWS_REGION":                  "ap-east-1",
			"AWS_ENDPOINT_URL_STS":        srv.URL,
		}),
	}

	assert.False(t, p.isExpiring(now.Add(10*time.Minute)))
	assert.False(t, p.isExpired(now.Add(10*time.Minute)))
	assert.True(t, p.isExpiring(now.Add(5*time.Minute)))
	assert.False(t, p.isExpired(now.Add(5*time.Minute)))
	assert.True(t, p.isExpiring(now.Add(2*time.Minute)))
	assert.False(t, p.isExpired(now.Add(2*time.Minute)))
	assert.True(t, p.isExpired(now))
	assert.True(t, p.isExpired(now.Add(-time.Second)))

	dummyOpts := options.Client().ApplyURI("mongodb://127.0.0.1:1/?serverSelectionTimeoutMS=50")
	expiringClient, err := mongo.Connect(t.Context(), dummyOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = expiringClient.Disconnect(context.Background()) })

	freshClient, err := mongo.Connect(t.Context(), dummyOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = freshClient.Disconnect(context.Background()) })

	rebuiltClient, err := mongo.Connect(t.Context(), dummyOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rebuiltClient.Disconnect(context.Background()) })

	expiringPooled := &pooledClient{Client: expiringClient, credsExpiresAt: now.Add(2 * time.Minute)}

	var nextConnectFn atomic.Pointer[func(context.Context, *options.ClientOptions) (*mongo.Client, error)]
	expObj := &Exporter{
		logger:  promslog.New(&promslog.Config{}),
		opts:    &Opts{URI: "mongodb://127.0.0.1:1/?serverSelectionTimeoutMS=50&authMechanism=MONGODB-AWS", GlobalConnPool: true, DirectConnect: true},
		awsIRSA: p,
		connectFn: func(ctx context.Context, co *options.ClientOptions) (*mongo.Client, error) {
			fn := nextConnectFn.Load()
			if fn != nil {
				return (*fn)(ctx, co)
			}

			return nil, assert.AnError
		},
	}
	expObj.client.Store(expiringPooled)

	// 1) Failed STS refresh preserves unexpired expiringPooled.
	returnSTSErr.Store(true)
	expObj.refreshPooledClient(expiringPooled)
	assert.Same(t, expiringPooled, expObj.client.Load())

	// 2) Failed connect during getClient's async refresh also keeps expiringPooled cached.
	returnSTSErr.Store(false)
	refreshDone := make(chan struct{}, 1)
	failDial := func(_ context.Context, _ *options.ClientOptions) (*mongo.Client, error) {
		select {
		case refreshDone <- struct{}{}:
		default:
		}

		return nil, assert.AnError
	}
	nextConnectFn.Store(&failDial)

	_, pingErr := expObj.getClient(t.Context())
	require.Error(t, pingErr) // unreachable local port 1 fails ping
	<-refreshDone
	assert.Same(t, expiringPooled, expObj.client.Load())

	// 3) Successful refresh builds & swaps replacement atomically with fresh expiration.
	p.mu.Lock()
	p.cached = nil
	p.mu.Unlock()
	expiringPooled.health.Store(0)

	succeedDial := func(_ context.Context, co *options.ClientOptions) (*mongo.Client, error) {
		assert.Equal(t, "AK_NEW", co.Auth.Username)
		assert.Equal(t, "TOK_NEW", co.Auth.AuthMechanismProperties[awsSessionTokenProperty])

		return freshClient, nil
	}
	nextConnectFn.Store(&succeedDial)

	expObj.refreshPooledClient(expiringPooled)
	swapped := expObj.client.Load()
	require.NotNil(t, swapped)
	assert.NotSame(t, expiringPooled, swapped)
	assert.Same(t, freshClient, swapped.Client)
	assert.Equal(t, now.Add(time.Hour), swapped.credsExpiresAt)

	// 4) Expired client is dropped and synchronously rebuilt in getClient.
	expiredPooled := &pooledClient{Client: expiringClient, credsExpiresAt: now.Add(-time.Second)}
	expObj.client.Store(expiredPooled)
	rebuildDial := func(_ context.Context, _ *options.ClientOptions) (*mongo.Client, error) {
		return rebuiltClient, nil
	}
	nextConnectFn.Store(&rebuildDial)

	got, err := expObj.getClient(t.Context())
	require.NoError(t, err)
	assert.Same(t, rebuiltClient, got)
	assert.Same(t, rebuiltClient, expObj.client.Load().Client)
}

func TestAWSIRSAPooledClientDrainsActiveScrapesBeforeDisconnect(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("jwt-drain"), 0o600))

	var stsCalls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := stsCalls.Add(1)
		if n == 1 {
			_, _ = w.Write([]byte(stsSuccessXML("AK_OLD", "SK_OLD", "TOK_OLD", now.Add(2*time.Minute))))

			return
		}

		_, _ = w.Write([]byte(stsSuccessXML("AK_FRESH", "SK_FRESH", "TOK_FRESH", now.Add(time.Hour))))
	}))
	defer srv.Close()

	p := &awsIRSAProvider{
		httpClient: srv.Client(),
		now:        func() time.Time { return now },
		readFile:   os.ReadFile,
		getenv: testEnvLookup(map[string]string{
			"AWS_WEB_IDENTITY_TOKEN_FILE": tokenPath,
			"AWS_ROLE_ARN":                "arn:aws:iam::123456789012:role/atlas-reader",
			"AWS_REGION":                  "ap-east-1",
			"AWS_ENDPOINT_URL_STS":        srv.URL,
		}),
	}

	dummyOpts := options.Client().ApplyURI("mongodb://127.0.0.1:1/?serverSelectionTimeoutMS=50")
	prevClient, err := mongo.Connect(t.Context(), dummyOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = prevClient.Disconnect(context.Background()) })

	nextClient, err := mongo.Connect(t.Context(), dummyOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = nextClient.Disconnect(context.Background()) })

	var connectCalls atomic.Int32
	var prevDiscCalls atomic.Int32
	var nextDiscCalls atomic.Int32
	prevDisconnected := make(chan struct{})
	nextDisconnected := make(chan struct{})
	var prevOnce sync.Once
	var nextOnce sync.Once

	expObj := &Exporter{
		logger:  promslog.New(&promslog.Config{}),
		opts:    &Opts{URI: "mongodb://127.0.0.1:1/?serverSelectionTimeoutMS=50&authMechanism=MONGODB-AWS", GlobalConnPool: true, DirectConnect: true},
		awsIRSA: p,
		connectFn: func(_ context.Context, _ *options.ClientOptions) (*mongo.Client, error) {
			if connectCalls.Add(1) == 1 {
				return prevClient, nil
			}

			return nextClient, nil
		},
		disconnectFn: func(ctx context.Context, c *mongo.Client) error {
			err := disconnectClient(ctx, c)
			switch c {
			case prevClient:
				prevDiscCalls.Add(1)
				prevOnce.Do(func() { close(prevDisconnected) })
			case nextClient:
				nextDiscCalls.Add(1)
				nextOnce.Do(func() { close(nextDisconnected) })
			}

			return err
		},
	}

	// Scrape 1 builds and acquires prevClient (held open across replacement).
	got1, release1, err := expObj.acquireClient(t.Context())
	require.NoError(t, err)
	assert.Same(t, prevClient, got1)

	pooledRefState := func(pc *pooledClient) (int, bool) {
		pc.mu.Lock()
		defer pc.mu.Unlock()

		return pc.refs, pc.retired
	}

	prevPooled := expObj.client.Load()
	require.NotNil(t, prevPooled)
	refs, retired := pooledRefState(prevPooled)
	assert.Equal(t, 1, refs)
	assert.False(t, retired)

	// Refresh swaps in nextClient while Scrape 1 is still active; prevClient must NOT disconnect yet.
	expObj.refreshPooledClient(prevPooled)
	swapped := expObj.client.Load()
	require.NotNil(t, swapped)
	assert.Same(t, nextClient, swapped.Client)
	refs, retired = pooledRefState(prevPooled)
	assert.True(t, retired)
	assert.Equal(t, 1, refs)
	assert.False(t, prevPooled.tryAcquire())
	refs, _ = pooledRefState(prevPooled)
	assert.Equal(t, 1, refs)

	select {
	case <-prevDisconnected:
		t.Fatal("prevClient disconnected before active scrape released its borrow")
	case <-time.After(30 * time.Millisecond):
	}
	assert.Equal(t, int32(0), prevDiscCalls.Load())

	// New scrapes can immediately borrow the replacement nextClient while old one drains.
	require.True(t, swapped.tryAcquire())
	refs, _ = pooledRefState(swapped)
	assert.Equal(t, 1, refs)

	// Releasing Scrape 1 drains prevPooled to 0 refs and triggers exactly one async disconnect.
	release1()
	<-prevDisconnected
	assert.Equal(t, int32(1), prevDiscCalls.Load())
	prevPooled.retire(expObj.logger)
	assert.Equal(t, int32(1), prevDiscCalls.Load())

	// Verify dropClient also waits for active borrows on swapped before disconnecting nextClient.
	expObj.dropClient(swapped, errAWSCredentialsExpired)
	assert.Nil(t, expObj.client.Load())
	_, swappedRetired := pooledRefState(swapped)
	assert.True(t, swappedRetired)

	select {
	case <-nextDisconnected:
		t.Fatal("nextClient disconnected before active borrow released after dropClient")
	case <-time.After(30 * time.Millisecond):
	}
	assert.Equal(t, int32(0), nextDiscCalls.Load())

	swapped.release(expObj.logger)
	<-nextDisconnected
	assert.Equal(t, int32(1), nextDiscCalls.Load())
}

type preWriteAssertRecorder struct {
	*httptest.ResponseRecorder
	onWrite func()
}

func (r *preWriteAssertRecorder) Write(p []byte) (int, error) {
	if r.onWrite != nil {
		r.onWrite()
	}

	return r.ResponseRecorder.Write(p)
}

func TestAWSIRSAPooledClientConcurrentRefcountAndGatherRelease(t *testing.T) {
	t.Parallel()

	dummyClient, err := mongo.Connect(t.Context(), options.Client().ApplyURI("mongodb://127.0.0.1:1/?serverSelectionTimeoutMS=50"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = dummyClient.Disconnect(context.Background()) })

	var activeBorrowers atomic.Int64
	var disconnectCalls atomic.Int32
	var prematureDisconnect atomic.Bool
	disconnected := make(chan struct{})
	var discOnce sync.Once

	pc := &pooledClient{
		Client: dummyClient,
		disconnectFn: func(_ context.Context, _ *mongo.Client) error {
			if activeBorrowers.Load() != 0 {
				prematureDisconnect.Store(true)
			}
			disconnectCalls.Add(1)
			discOnce.Do(func() { close(disconnected) })

			return nil
		},
	}

	logger := promslog.NewNopLogger()
	const workers = 16
	const iters = 60

	var wg sync.WaitGroup
	wg.Add(workers + 1)
	for range workers {
		go func() {
			defer wg.Done()
			for range iters {
				if !pc.tryAcquire() {
					return
				}
				activeBorrowers.Add(1)
				runtime.Gosched()
				activeBorrowers.Add(-1)
				pc.release(logger)
			}
		}()
	}

	go func() {
		defer wg.Done()
		runtime.Gosched()
		pc.retire(logger)
	}()

	wg.Wait()
	<-disconnected
	assert.False(t, prematureDisconnect.Load())
	assert.Equal(t, int32(1), disconnectCalls.Load())

	// Verify wrapGathererWithRelease invokes releaseAll before HTTP response bytes are written.
	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_drain_up", Help: "test metric"}))
	var released atomic.Bool
	var releasedBeforeWrite atomic.Bool
	var releaseOnce sync.Once
	releaseAll := func() {
		releaseOnce.Do(func() { released.Store(true) })
	}

	rec := &preWriteAssertRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		onWrite: func() {
			if released.Load() {
				releasedBeforeWrite.Store(true)
			}
		},
	}

	h := promhttp.HandlerFor(wrapGathererWithRelease(prometheus.Gatherers{reg}, releaseAll), promhttp.HandlerOpts{})
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, released.Load())
	assert.True(t, releasedBeforeWrite.Load())
}
