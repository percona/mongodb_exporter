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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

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

	clk := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("jwt-v1"), 0o600))

	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		require.NoError(t, r.ParseForm())
		if n == 1 {
			assert.Equal(t, "jwt-v1", r.FormValue("WebIdentityToken"))
			_, _ = w.Write([]byte(stsSuccessXML("AK1", "SK1", "TOK1", clk.Add(time.Hour))))

			return
		}

		assert.Equal(t, "jwt-v2", r.FormValue("WebIdentityToken"))
		_, _ = w.Write([]byte(stsSuccessXML("AK2", "SK2", "TOK2", clk.Add(time.Hour))))
	}))
	defer srv.Close()

	p := &awsIRSAProvider{
		httpClient: srv.Client(),
		now:        func() time.Time { return clk },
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
	opts2 := options.Client().SetAuth(options.Credential{AuthMechanism: "MONGODB-AWS"})
	_, err = p.applyCredentials(t.Context(), opts2)
	require.NoError(t, err)
	assert.Equal(t, int32(1), calls.Load())
	assert.Equal(t, "TOK1", opts2.Auth.AuthMechanismProperties[awsSessionTokenProperty])

	// Advance into 5-minute refresh window after EKS rotates JWT on disk -> fetches fresh STS creds.
	require.NoError(t, os.WriteFile(tokenPath, []byte("jwt-v2"), 0o600))
	clk = exp1.Add(-4 * time.Minute)
	assert.True(t, p.isExpiring(exp1))
	opts3 := options.Client().SetAuth(options.Credential{AuthMechanism: "MONGODB-AWS"})
	_, err = p.applyCredentials(t.Context(), opts3)
	require.NoError(t, err)
	assert.Equal(t, int32(2), calls.Load())
	assert.Equal(t, "AK2", opts3.Auth.Username)
	assert.Equal(t, "TOK2", opts3.Auth.AuthMechanismProperties[awsSessionTokenProperty])

	// Verify pooledClient nearing credential expiry is evicted by Exporter.getClient before Ping reuse.
	staleClient, err := mongo.Connect(t.Context(), options.Client().ApplyURI("mongodb://127.0.0.1:1/?serverSelectionTimeoutMS=50"))
	require.NoError(t, err)

	expObj := &Exporter{
		logger:  promslog.New(&promslog.Config{}),
		opts:    &Opts{URI: "mongodb://127.0.0.1:1/?serverSelectionTimeoutMS=50", GlobalConnPool: true, DirectConnect: true},
		awsIRSA: p,
	}
	stalePooled := &pooledClient{Client: staleClient, credsExpiresAt: clk.Add(2 * time.Minute)}
	expObj.client.Store(stalePooled)

	_, err = expObj.getClient(t.Context())
	require.Error(t, err)
	assert.NotSame(t, stalePooled, expObj.client.Load())
}
