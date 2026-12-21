// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package resolverauth

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
)

const (
	DefaultMaxCacheAge          = 15 * time.Minute
	DefaultNegativeTTL          = 5 * time.Minute
	DefaultCacheCap             = 4096
	DefaultFetchTimeout         = 5 * time.Second
	DefaultMaxConcurrentFetches = 16
	maxJWKSResponseBytes        = 1 << 20
)

// Transport fetches one JWKS URL and returns (statusCode, bodyBytes, err).
type Transport func(ctx context.Context, url string) (int, []byte, error)

// JWKSFetchError represents a transient JWKS fetch failure (never negative-cached).
type JWKSFetchError struct {
	Detail     string
	StatusCode int
	Err        error
}

func (e *JWKSFetchError) Error() string {
	if e.Detail != "" {
		return e.Detail
	}
	return fmt.Sprintf("JWKS fetch failed (HTTP %d)", e.StatusCode)
}

func (e *JWKSFetchError) Unwrap() error { return e.Err }

// ClientOptions configures JWKSClient and CredentialVaultCallerAuth.
type ClientOptions struct {
	JWKSBase             string
	ExpectedAudience     string
	ExpectedIssuer       string
	AllowedPools         []string
	AllowedAlgs          []string
	CACertPEM            []byte
	CACertFile           string
	RootCAs              *x509.CertPool
	Transport            Transport
	Now                  func() time.Time
	MaxCacheAge          time.Duration
	NegativeTTL          time.Duration
	FetchTimeout         time.Duration
	CacheCap             int
	MaxConcurrentFetches int
}

type cachedJWK struct {
	raw       []byte
	fetchedAt time.Time
}

// JWKSClient is a bounded-caching RFC 7517 JWKS client with one-call verification.
type JWKSClient struct {
	cfg          normalizedConfig
	rawCfg       VerifierConfig
	transport    Transport
	ownedClient  *http.Client
	now          func() time.Time
	maxCacheAge  time.Duration
	negativeTTL  time.Duration
	fetchTimeout time.Duration

	mu           sync.Mutex
	keys         *lru.Cache[string, cachedJWK]
	misses       *lru.Cache[string, time.Time]
	sf           singleflight.Group
	fetchSem     *semaphore.Weighted
	totalFetches atomic.Int64
}

// NewJWKSClient constructs a verified HTTPS JWKSClient.
func NewJWKSClient(opts ClientOptions) (*JWKSClient, error) {
	if !strings.HasPrefix(opts.JWKSBase, "https://") {
		return nil, errors.New("jwks_base must be an https:// URL; TLS verification is never disabled")
	}
	if opts.ExpectedAudience == "" {
		return nil, errors.New("expected_audience is required")
	}
	rawCfg := VerifierConfig{
		JWKSBase:         opts.JWKSBase,
		ExpectedIssuer:   opts.ExpectedIssuer,
		ExpectedAudience: opts.ExpectedAudience,
		AllowedPools:     opts.AllowedPools,
		AllowedAlgs:      opts.AllowedAlgs,
	}
	if rawCfg.ExpectedIssuer == "" {
		rawCfg.ExpectedIssuer = DefaultIssuer
	}
	if len(rawCfg.AllowedAlgs) == 0 {
		rawCfg.AllowedAlgs = []string{AlgES512}
	}
	norm, err := normalizeVerifierConfig(rawCfg)
	if err != nil {
		return nil, err
	}

	maxCacheAge := defaultDuration(opts.MaxCacheAge, DefaultMaxCacheAge)
	negativeTTL := defaultDuration(opts.NegativeTTL, DefaultNegativeTTL)
	fetchTimeout := defaultDuration(opts.FetchTimeout, DefaultFetchTimeout)
	cacheCap := defaultInt(opts.CacheCap, DefaultCacheCap)
	maxConcurrent := defaultInt(opts.MaxConcurrentFetches, DefaultMaxConcurrentFetches)
	if maxCacheAge < 0 || negativeTTL < 0 || fetchTimeout <= 0 || cacheCap < 1 || maxConcurrent < 1 {
		return nil, errors.New("invalid cache/timeout/concurrency configuration")
	}

	keysCache, err := lru.New[string, cachedJWK](cacheCap)
	if err != nil {
		return nil, err
	}
	missesCache, err := lru.New[string, time.Time](cacheCap)
	if err != nil {
		return nil, err
	}

	transport := opts.Transport
	var ownedClient *http.Client
	if transport == nil {
		ownedClient, err = buildVerifiedHTTPClient(opts.RootCAs, opts.CACertPEM, opts.CACertFile)
		if err != nil {
			return nil, err
		}
		transport = func(ctx context.Context, targetURL string) (int, []byte, error) {
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
			if reqErr != nil {
				return 0, nil, reqErr
			}
			resp, doErr := ownedClient.Do(req)
			if doErr != nil {
				return 0, nil, doErr
			}
			defer resp.Body.Close()
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxJWKSResponseBytes+1))
			if readErr != nil {
				return 0, nil, readErr
			}
			if len(body) > maxJWKSResponseBytes {
				return 0, nil, errors.New("JWKS response exceeded maximum allowed size")
			}
			return resp.StatusCode, body, nil
		}
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &JWKSClient{
		cfg:          norm,
		rawCfg:       rawCfg,
		transport:    transport,
		ownedClient:  ownedClient,
		now:          nowFn,
		maxCacheAge:  maxCacheAge,
		negativeTTL:  negativeTTL,
		fetchTimeout: fetchTimeout,
		keys:         keysCache,
		misses:       missesCache,
		fetchSem:     semaphore.NewWeighted(int64(maxConcurrent)),
	}, nil
}

func defaultDuration(v, fallback time.Duration) time.Duration {
	if v == 0 {
		return fallback
	}
	return v
}

func defaultInt(v, fallback int) int {
	if v == 0 {
		return fallback
	}
	return v
}

func buildVerifiedHTTPClient(rootCAs *x509.CertPool, caCertPEM []byte, caCertFile string) (*http.Client, error) {
	pool := rootCAs
	if caCertFile != "" {
		pemBytes, err := os.ReadFile(caCertFile)
		if err != nil {
			return nil, fmt.Errorf("read CA cert file %q: %w", caCertFile, err)
		}
		caCertPEM = append(append([]byte(nil), caCertPEM...), pemBytes...)
	}
	if len(caCertPEM) > 0 {
		if pool == nil {
			pool = x509.NewCertPool()
		} else {
			pool = pool.Clone()
		}
		if !pool.AppendCertsFromPEM(caCertPEM) {
			return nil, errors.New("failed to parse custom CA PEM certificate")
		}
	}
	var tr *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		tr = dt.Clone()
	} else {
		tr = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	tr.TLSClientConfig = &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: false,
		RootCAs:            pool,
	}
	return &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

func (c *JWKSClient) Close() error {
	if c.ownedClient != nil {
		c.ownedClient.CloseIdleConnections()
	}
	return nil
}

func (c *JWKSClient) Config() VerifierConfig { return c.rawCfg }
func (c *JWKSClient) FetchCount() int        { return int(c.totalFetches.Load()) }

func (c *JWKSClient) Verify(ctx context.Context, credential, documentSubject string) (string, error) {
	return c.VerifyAt(ctx, credential, documentSubject, c.now())
}

func (c *JWKSClient) VerifyAt(ctx context.Context, credential, documentSubject string, now time.Time) (string, error) {
	_, parsedKid, err := precheckHeader(credential, documentSubject, c.cfg)
	if err != nil {
		return "", err
	}
	jwkRaw, err := c.keyForKid(ctx, parsedKid.Raw)
	if err != nil {
		var ve *VerifyError
		if errors.As(err, &ve) {
			return "", ve
		}
		return "", verifyErr(ErrCodeUnknownKid, err.Error(), err)
	}
	return verifyCredential(credential, jwkRaw, documentSubject, c.cfg, now)
}

func (c *JWKSClient) keyForKid(ctx context.Context, kid string) ([]byte, error) {
	if !IsValidKid(kid) {
		return nil, verifyErr(ErrCodeKidGrammar, "kid does not match the platform identifier grammar", nil)
	}
	if raw, hit := c.lookupCache(kid, c.now()); hit {
		return raw, nil
	}

	ch := c.sf.DoChan(kid, func() (interface{}, error) {
		now := c.now()
		if raw, hit := c.lookupCache(kid, now); hit {
			return raw, nil
		}
		fetchCtx, cancel := context.WithTimeout(context.Background(), c.fetchTimeout)
		defer cancel()

		if err := c.fetchSem.Acquire(fetchCtx, 1); err != nil {
			return nil, &JWKSFetchError{Detail: "JWKS fetch concurrency budget exhausted", Err: err}
		}
		defer c.fetchSem.Release(1)

		targetURL := strings.TrimRight(c.cfg.jwksBase, "/") + "/jwks/" + kid
		status, body, err := c.transport(fetchCtx, targetURL)
		c.totalFetches.Add(1)
		if err != nil {
			return nil, &JWKSFetchError{Detail: fmt.Sprintf("JWKS fetch failed: %v", err), Err: err}
		}
		if status == http.StatusOK {
			jwkRaw, parseErr := parseJWKSResponse(body, kid)
			if parseErr != nil {
				return nil, parseErr
			}
			c.mu.Lock()
			c.keys.Add(kid, cachedJWK{raw: jwkRaw, fetchedAt: now})
			c.misses.Remove(kid)
			c.mu.Unlock()
			return jwkRaw, nil
		}
		if status == http.StatusNotFound {
			c.mu.Lock()
			c.misses.Add(kid, now)
			c.keys.Remove(kid)
			c.mu.Unlock()
			return []byte(nil), nil
		}
		return nil, &JWKSFetchError{Detail: fmt.Sprintf("JWKS fetch returned HTTP %d", status), StatusCode: status}
	})

	select {
	case <-ctx.Done():
		return nil, &JWKSFetchError{Detail: "JWKS fetch canceled", Err: ctx.Err()}
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		raw, _ := res.Val.([]byte)
		return raw, nil
	}
}

func (c *JWKSClient) lookupCache(kid string, now time.Time) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.keys.Get(kid); ok {
		if now.Sub(entry.fetchedAt) <= c.maxCacheAge {
			return entry.raw, true
		}
		c.keys.Remove(kid)
	}
	if missedAt, ok := c.misses.Get(kid); ok {
		if now.Sub(missedAt) <= c.negativeTTL {
			return nil, true
		}
		c.misses.Remove(kid)
	}
	return nil, false
}

func parseJWKSResponse(body []byte, kid string) ([]byte, error) {
	var envelope struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Keys == nil {
		return nil, &JWKSFetchError{Detail: "JWKS response must be an RFC 7517 object with a 'keys' list", Err: err}
	}
	var rawMatch []byte
	matchCount := 0
	for _, entry := range envelope.Keys {
		trimmed := bytes.TrimSpace(entry)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return nil, &JWKSFetchError{Detail: "JWKS response is not a valid RFC 7517 JWKSet"}
		}
		var meta struct {
			Kid string `json:"kid"`
		}
		if err := json.Unmarshal(trimmed, &meta); err != nil {
			return nil, &JWKSFetchError{Detail: "JWKS response is not a valid RFC 7517 JWKSet", Err: err}
		}
		if meta.Kid != kid {
			continue
		}
		matchCount++
		if matchCount > 1 {
			return nil, &JWKSFetchError{Detail: fmt.Sprintf("JWKS response must contain exactly one valid public key for kid %q", kid)}
		}
		if _, _, err := parsePublicECP521JWK(trimmed); err != nil {
			return nil, &JWKSFetchError{Detail: "JWKS entry must be a public EC P-521 JWK without private coordinate d", Err: err}
		}
		rawMatch = append([]byte(nil), trimmed...)
	}
	if matchCount != 1 {
		return nil, &JWKSFetchError{Detail: fmt.Sprintf("JWKS response must contain exactly one valid public key for kid %q", kid)}
	}
	return rawMatch, nil
}

// CredentialVaultCallerAuth is the primary resolver entry point (OSEP-0025).
type CredentialVaultCallerAuth struct {
	*JWKSClient
}

func NewCredentialVaultCallerAuth(opts ClientOptions) (*CredentialVaultCallerAuth, error) {
	client, err := NewJWKSClient(opts)
	if err != nil {
		return nil, err
	}
	return &CredentialVaultCallerAuth{JWKSClient: client}, nil
}

func (a *CredentialVaultCallerAuth) JWKSFetchCount() int { return a.FetchCount() }

func (a *CredentialVaultCallerAuth) VerifyCaller(ctx context.Context, credential, documentSubject string) (string, error) {
	return a.Verify(ctx, credential, documentSubject)
}

func (a *CredentialVaultCallerAuth) VerifyCallerAt(ctx context.Context, credential, documentSubject string, now time.Time) (string, error) {
	return a.VerifyAt(ctx, credential, documentSubject, now)
}
