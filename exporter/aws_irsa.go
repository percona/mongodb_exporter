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
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/mongo/options"
	"golang.org/x/sync/singleflight"
)

const (
	awsAuthMechanism             = "MONGODB-AWS"
	awsSessionTokenProperty      = "AWS_SESSION_TOKEN"
	awsSTSAction                 = "AssumeRoleWithWebIdentity"
	awsSTSVersion                = "2011-06-15"
	awsDefaultRoleSessionName    = "mongodb_exporter"
	awsSTSEndpointLegacy         = "legacy"
	awsSTSCredentialRefreshWin   = 5 * time.Minute
	awsSTSHTTPTimeout            = 10 * time.Second
	awsSTSMaxResponseBytes       = 1 << 20
	awsSTSMaxErrorMessageLen     = 256
	awsChinaPartitionPrefix      = "cn-"
	awsISOUSPartitionPrefix      = "us-iso-"
	awsISOBUSPartitionPrefix     = "us-isob-"
	awsDefaultEndpointDomain     = "amazonaws.com"
	awsChinaEndpointDomain       = "amazonaws.com.cn"
	awsISOUSEndpointDomain       = "c2s.ic.gov"
	awsISOBUSEndpointDomain      = "sc2s.sgov.gov"
	awsSTSEndpointHTTPSPrefix    = "https"
	awsSTSEndpointContentTypeKey = "Content-Type"
	awsSTSFormContentType        = "application/x-www-form-urlencoded"
)

var (
	errInvalidAWSRegion      = errors.New("invalid AWS region for STS endpoint")
	errInvalidSTSEndpoint    = errors.New("invalid AWS STS endpoint URL")
	errEmptyWebIdentityToken = errors.New("AWS web identity token file is empty")
	errSTSRequestFailed      = errors.New("AWS STS AssumeRoleWithWebIdentity request failed")
	errSTSIncompleteCreds    = errors.New("AWS STS response missing temporary credentials")
	errAWSCredentialsExpired = errors.New("pooled AWS STS credentials expired")
)

type awsSTSCredentials struct {
	accessKeyID     string
	secretAccessKey string
	sessionToken    string
	expiration      time.Time
}

type stsAssumeRoleWithWebIdentityResponse struct {
	Credentials struct {
		AccessKeyID     string `xml:"AccessKeyId"`
		SecretAccessKey string `xml:"SecretAccessKey"`
		SessionToken    string `xml:"SessionToken"`
		Expiration      string `xml:"Expiration"`
	} `xml:"AssumeRoleWithWebIdentityResult>Credentials"`
}

type stsErrorResponse struct {
	Error struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	} `xml:"Error"`
}

// awsIRSAProvider resolves temporary MONGODB-AWS credentials via regional AWS STS
// AssumeRoleWithWebIdentity so opt-in regions do not fail against global sts.amazonaws.com.
type awsIRSAProvider struct {
	mu           sync.Mutex
	cached       *awsSTSCredentials
	refreshGroup singleflight.Group
	httpClient   *http.Client
	now          func() time.Time
	getenv       func(string) string
	readFile     func(string) ([]byte, error)
}

func newAWSIRSAProvider() *awsIRSAProvider {
	return &awsIRSAProvider{
		httpClient: &http.Client{Timeout: awsSTSHTTPTimeout},
		now:        time.Now,
		getenv:     os.Getenv,
		readFile:   os.ReadFile,
	}
}

func (p *awsIRSAProvider) currentTime() time.Time {
	if p != nil && p.now != nil {
		return p.now()
	}

	return time.Now()
}

func (p *awsIRSAProvider) env(key string) string {
	if p != nil && p.getenv != nil {
		return p.getenv(key)
	}

	return os.Getenv(key)
}

func (p *awsIRSAProvider) isExpiring(expiresAt time.Time) bool {
	if expiresAt.IsZero() {
		return false
	}

	return !expiresAt.After(p.currentTime().Add(awsSTSCredentialRefreshWin))
}

func (p *awsIRSAProvider) isExpired(expiresAt time.Time) bool {
	if expiresAt.IsZero() {
		return false
	}

	return !p.currentTime().Before(expiresAt)
}

func (p *awsIRSAProvider) shouldUseRegionalIRSA(clientOpts *options.ClientOptions) (string, string, string, string, bool) {
	if clientOpts == nil || clientOpts.Auth == nil || clientOpts.Auth.AuthMechanism != awsAuthMechanism {
		return "", "", "", "", false
	}

	if clientOpts.Auth.Username != "" || clientOpts.Auth.Password != "" {
		return "", "", "", "", false
	}

	if p.env("AWS_ACCESS_KEY_ID") != "" || p.env("AWS_SECRET_ACCESS_KEY") != "" {
		return "", "", "", "", false
	}

	tokenFile := strings.TrimSpace(p.env("AWS_WEB_IDENTITY_TOKEN_FILE"))
	roleARN := strings.TrimSpace(p.env("AWS_ROLE_ARN"))
	if tokenFile == "" || roleARN == "" {
		return "", "", "", "", false
	}

	if strings.EqualFold(strings.TrimSpace(p.env("AWS_STS_REGIONAL_ENDPOINTS")), awsSTSEndpointLegacy) {
		return "", "", "", "", false
	}

	region := firstNonEmpty(strings.TrimSpace(p.env("AWS_REGION")), strings.TrimSpace(p.env("AWS_DEFAULT_REGION")))
	if region == "" {
		return "", "", "", "", false
	}

	endpointOverride := strings.TrimSpace(p.env("AWS_ENDPOINT_URL_STS"))

	return tokenFile, roleARN, region, endpointOverride, true
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}

	return ""
}

func isValidAWSRegion(region string) bool {
	if region == "" || strings.HasPrefix(region, "-") || strings.HasSuffix(region, "-") {
		return false
	}

	for i := range len(region) {
		c := region[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' {
			return false
		}
	}

	return true
}

func awsSTSEndpoint(region, endpointOverride string) (string, error) {
	if endpointOverride != "" {
		parsed, err := url.Parse(endpointOverride)
		if err != nil {
			return "", fmt.Errorf("%w: %w", errInvalidSTSEndpoint, err)
		}

		if parsed.Scheme != awsSTSEndpointHTTPSPrefix || parsed.Host == "" || parsed.User != nil {
			return "", fmt.Errorf("%w: must use non-empty host and https scheme", errInvalidSTSEndpoint)
		}

		return parsed.String(), nil
	}

	if !isValidAWSRegion(region) {
		return "", fmt.Errorf("%w: %q", errInvalidAWSRegion, region)
	}

	domain := awsDefaultEndpointDomain
	switch {
	case strings.HasPrefix(region, awsChinaPartitionPrefix):
		domain = awsChinaEndpointDomain
	case strings.HasPrefix(region, awsISOBUSPartitionPrefix):
		domain = awsISOBUSEndpointDomain
	case strings.HasPrefix(region, awsISOUSPartitionPrefix):
		domain = awsISOUSEndpointDomain
	}

	return "https://sts." + region + "." + domain, nil
}

func injectAWSCredentials(clientOpts *options.ClientOptions, creds *awsSTSCredentials) {
	authCopy := *clientOpts.Auth
	props := maps.Clone(clientOpts.Auth.AuthMechanismProperties)
	if props == nil {
		props = make(map[string]string, 1)
	}

	props[awsSessionTokenProperty] = creds.sessionToken
	authCopy.Username = creds.accessKeyID
	authCopy.Password = creds.secretAccessKey
	authCopy.AuthMechanismProperties = props
	clientOpts.Auth = &authCopy
}

func (p *awsIRSAProvider) applyCredentials(ctx context.Context, clientOpts *options.ClientOptions) (time.Time, error) {
	if p == nil {
		return time.Time{}, nil
	}

	tokenFile, roleARN, region, endpointOverride, ok := p.shouldUseRegionalIRSA(clientOpts)
	if !ok {
		return time.Time{}, nil
	}

	endpoint, err := awsSTSEndpoint(region, endpointOverride)
	if err != nil {
		return time.Time{}, err
	}

	creds, err := p.resolveCredentials(ctx, endpoint, tokenFile, roleARN)
	if err != nil {
		return time.Time{}, err
	}

	injectAWSCredentials(clientOpts, creds)

	return creds.expiration, nil
}

func (p *awsIRSAProvider) resolveCredentials(ctx context.Context, endpoint, tokenFile, roleARN string) (*awsSTSCredentials, error) {
	p.mu.Lock()
	cached := p.cached
	p.mu.Unlock()

	if cached != nil && !p.isExpiring(cached.expiration) {
		return cached, nil
	}

	if ctx.Err() != nil {
		return nil, fmt.Errorf("waiting for AWS STS credential refresh: %w", ctx.Err())
	}

	cacheKey := endpoint + "\x00" + roleARN + "\x00" + tokenFile
	ch := p.refreshGroup.DoChan(cacheKey, func() (any, error) {
		return p.refreshCredentials(endpoint, tokenFile, roleARN)
	})

	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}

		if ctx.Err() != nil {
			return nil, fmt.Errorf("waiting for AWS STS credential refresh: %w", ctx.Err())
		}

		return res.Val.(*awsSTSCredentials), nil //nolint:forcetypeassert
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for AWS STS credential refresh: %w", ctx.Err())
	}
}

func (p *awsIRSAProvider) refreshCredentials(endpoint, tokenFile, roleARN string) (*awsSTSCredentials, error) {
	p.mu.Lock()
	cached := p.cached
	p.mu.Unlock()

	if cached != nil && !p.isExpiring(cached.expiration) {
		return cached, nil
	}

	refreshCtx, cancel := context.WithTimeout(context.Background(), awsSTSHTTPTimeout)
	defer cancel()

	creds, err := p.assumeRoleWithWebIdentity(refreshCtx, endpoint, tokenFile, roleARN)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	p.cached = creds
	p.mu.Unlock()

	return creds, nil
}

func (p *awsIRSAProvider) assumeRoleWithWebIdentity(
	ctx context.Context,
	endpoint, tokenFile, roleARN string,
) (*awsSTSCredentials, error) {
	readFn := os.ReadFile
	if p.readFile != nil {
		readFn = p.readFile
	}

	rawToken, err := readFn(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("cannot read AWS web identity token file: %w", err)
	}

	webToken := strings.TrimSpace(string(rawToken))
	if webToken == "" {
		return nil, errEmptyWebIdentityToken
	}

	sessionName := firstNonEmpty(strings.TrimSpace(p.env("AWS_ROLE_SESSION_NAME")), awsDefaultRoleSessionName)
	form := url.Values{
		"Action":           {awsSTSAction},
		"Version":          {awsSTSVersion},
		"RoleArn":          {roleARN},
		"RoleSessionName":  {sessionName},
		"WebIdentityToken": {webToken},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("cannot build AWS STS request: %w", err)
	}

	req.Header.Set(awsSTSEndpointContentTypeKey, awsSTSFormContentType)

	client := p.httpClient
	if client == nil {
		client = &http.Client{Timeout: awsSTSHTTPTimeout}
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSTSRequestFailed, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, awsSTSMaxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("cannot read AWS STS response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, parseSTSError(resp.StatusCode, body)
	}

	return parseSTSResponse(body)
}

func parseSTSError(statusCode int, body []byte) error {
	var errResp stsErrorResponse
	if xml.Unmarshal(body, &errResp) == nil && errResp.Error.Code != "" {
		msg := strings.TrimSpace(errResp.Error.Message)
		if len(msg) > awsSTSMaxErrorMessageLen {
			msg = msg[:awsSTSMaxErrorMessageLen] + "..."
		}

		return fmt.Errorf("%w: status=%d code=%s message=%s", errSTSRequestFailed, statusCode, errResp.Error.Code, msg)
	}

	return fmt.Errorf("%w: status=%d", errSTSRequestFailed, statusCode)
}

func parseSTSResponse(body []byte) (*awsSTSCredentials, error) {
	var parsed stsAssumeRoleWithWebIdentityResponse
	if err := xml.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("cannot decode AWS STS XML response: %w", err)
	}

	c := parsed.Credentials
	if c.AccessKeyID == "" || c.SecretAccessKey == "" || c.SessionToken == "" || c.Expiration == "" {
		return nil, errSTSIncompleteCreds
	}

	expiresAt, err := time.Parse(time.RFC3339, c.Expiration)
	if err != nil {
		return nil, fmt.Errorf("cannot parse AWS STS expiration %q: %w", c.Expiration, err)
	}

	return &awsSTSCredentials{
		accessKeyID:     c.AccessKeyID,
		secretAccessKey: c.SecretAccessKey,
		sessionToken:    c.SessionToken,
		expiration:      expiresAt,
	}, nil
}
