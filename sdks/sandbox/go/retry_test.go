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

package opensandbox

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsTransient(t *testing.T) {
	tests := []struct {
		status    int
		transient bool
	}{
		{http.StatusTooManyRequests, true},      // 429
		{http.StatusBadGateway, true},           // 502
		{http.StatusServiceUnavailable, true},   // 503
		{http.StatusGatewayTimeout, true},       // 504
		{http.StatusBadRequest, false},          // 400
		{http.StatusUnauthorized, false},        // 401
		{http.StatusForbidden, false},           // 403
		{http.StatusNotFound, false},            // 404
		{http.StatusConflict, false},            // 409
		{http.StatusUnprocessableEntity, false}, // 422
		{http.StatusInternalServerError, false}, // 500
	}

	for _, tt := range tests {
		apiErr := &APIError{StatusCode: tt.status}
		if got := apiErr.IsTransient(); got != tt.transient {
			assert.Fail(t, fmt.Sprintf("status %d: IsTransient() = %v, want %v", tt.status, got, tt.transient))
		}
	}
}

func TestIsIdempotentMethod(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete, http.MethodOptions} {
		require.True(t, isIdempotentMethod(method), method)
		require.True(t, isIdempotentMethod(strings.ToLower(method)), "case-insensitive "+method)
	}
	for _, method := range []string{http.MethodPost, http.MethodPatch, http.MethodTrace} {
		require.Equal(t, false, isIdempotentMethod(method), method)
	}
}

func TestRetry_TransientThenSuccess(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"code":"UNAVAILABLE","message":"try again"}`))
			return
		}
		jsonResponse(w, http.StatusOK, SandboxInfo{ID: "sbx-ok", CreatedAt: time.Now()})
	}))
	defer srv.Close()

	client := NewLifecycleClient(srv.URL, "key", WithRetry(RetryConfig{
		MaxRetries:     3,
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     100 * time.Millisecond,
		Multiplier:     2.0,
	}))

	got, err := client.GetSandbox(context.Background(), "sbx-ok")
	require.NoErrorf(t, err, "expected success after retries, got")
	if got.ID != "sbx-ok" {
		assert.Fail(t, fmt.Sprintf("ID = %q, want %q", got.ID, "sbx-ok"))
	}
	if attempts.Load() != 3 {
		assert.Fail(t, fmt.Sprintf("attempts = %d, want 3", attempts.Load()))
	}
}

func TestRetry_PermanentError(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		jsonResponse(w, http.StatusNotFound, ErrorResponse{
			Code:    "NOT_FOUND",
			Message: "sandbox not found",
		})
	}))
	defer srv.Close()

	client := NewLifecycleClient(srv.URL, "key", WithRetry(DefaultRetryConfig()))

	_, err := client.GetSandbox(context.Background(), "sbx-missing")
	if err == nil {
		require.FailNow(t, "expected error, got nil")
	}
	if attempts.Load() != 1 {
		assert.Fail(t, fmt.Sprintf("attempts = %d, want 1 (no retry on 404)", attempts.Load()))
	}
}

func TestRetry_Exhausted(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"code":"UNAVAILABLE","message":"overloaded"}`))
	}))
	defer srv.Close()

	client := NewLifecycleClient(srv.URL, "key", WithRetry(RetryConfig{
		MaxRetries:     2,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
		Multiplier:     2.0,
	}))

	_, err := client.GetSandbox(context.Background(), "sbx-fail")
	require.Error(t, err)
	apiErr, ok := err.(*APIError)
	require.True(t, ok, "expected *APIError, got %T", err)
	if apiErr.StatusCode != http.StatusServiceUnavailable {
		assert.Fail(t, fmt.Sprintf("StatusCode = %d, want 503", apiErr.StatusCode))
	}
	// 1 initial + 2 retries = 3
	if attempts.Load() != 3 {
		assert.Fail(t, fmt.Sprintf("attempts = %d, want 3", attempts.Load()))
	}
}

func TestRetry_ContextCancelled(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"code":"UNAVAILABLE","message":"down"}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	client := NewLifecycleClient(srv.URL, "key", WithRetry(RetryConfig{
		MaxRetries:     10,
		InitialBackoff: 30 * time.Millisecond,
		MaxBackoff:     1 * time.Second,
		Multiplier:     2.0,
	}))

	_, err := client.GetSandbox(ctx, "sbx-slow")
	if err == nil {
		require.FailNow(t, "expected error from context cancellation")
	}
	// Should have attempted at least once but not all 10 retries.
	if attempts.Load() < 1 {
		assert.Fail(t, "expected at least 1 attempt")
	}
	if attempts.Load() > 5 {
		assert.Fail(t, fmt.Sprintf("too many attempts (%d) — context should have cancelled", attempts.Load()))
	}
}

func TestRetry_Disabled(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"code":"UNAVAILABLE","message":"down"}`))
	}))
	defer srv.Close()

	client := NewLifecycleClient(srv.URL, "key") // no WithRetry

	_, err := client.GetSandbox(context.Background(), "sbx-noretry")
	if err == nil {
		require.FailNow(t, "expected error")
	}
	if attempts.Load() != 1 {
		assert.Fail(t, fmt.Sprintf("attempts = %d, want 1 (retry disabled)", attempts.Load()))
	}
}

func TestRetry_RetryAfterHeader(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"code":"RATE_LIMITED","message":"slow down"}`))
			return
		}
		jsonResponse(w, http.StatusOK, SandboxInfo{ID: "sbx-rate", CreatedAt: time.Now()})
	}))
	defer srv.Close()

	client := NewLifecycleClient(srv.URL, "key", WithRetry(RetryConfig{
		MaxRetries:     2,
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     5 * time.Second,
		Multiplier:     2.0,
	}))

	start := time.Now()
	got, err := client.GetSandbox(context.Background(), "sbx-rate")
	elapsed := time.Since(start)

	require.NoErrorf(t, err, "expected success, got")
	if got.ID != "sbx-rate" {
		assert.Fail(t, fmt.Sprintf("ID = %q, want %q", got.ID, "sbx-rate"))
	}
	// Retry-After: 1 means 1 second. The delay should be at least ~1s.
	if elapsed < 900*time.Millisecond {
		assert.Fail(t, fmt.Sprintf("elapsed = %v, expected >= ~1s from Retry-After header", elapsed))
	}
}

func TestRetry_RateLimit429(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n <= 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"code":"RATE_LIMITED","message":"too fast"}`))
			return
		}
		jsonResponse(w, http.StatusOK, SandboxInfo{ID: "sbx-429", CreatedAt: time.Now()})
	}))
	defer srv.Close()

	client := NewLifecycleClient(srv.URL, "key", WithRetry(RetryConfig{
		MaxRetries:     2,
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     100 * time.Millisecond,
		Multiplier:     2.0,
	}))

	got, err := client.GetSandbox(context.Background(), "sbx-429")
	require.NoErrorf(t, err, "expected success after 429 retry, got")
	if got.ID != "sbx-429" {
		assert.Fail(t, fmt.Sprintf("ID = %q, want %q", got.ID, "sbx-429"))
	}
	if attempts.Load() != 2 {
		assert.Fail(t, fmt.Sprintf("attempts = %d, want 2", attempts.Load()))
	}
}

func TestRetry_StreamingWriteStatusOptInNotRetried(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n <= 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"code":"UNAVAILABLE","message":"try again"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("event: stdout\ndata: hello\n\n"))
	}))
	defer srv.Close()

	client := NewExecdClient(srv.URL, "tok", WithRetry(RetryConfig{
		MaxRetries:                        2,
		InitialBackoff:                    10 * time.Millisecond,
		MaxBackoff:                        100 * time.Millisecond,
		Multiplier:                        2.0,
		RetryableStatusCodesNonIdempotent: []int{http.StatusServiceUnavailable},
	}))

	var events []StreamEvent
	err := client.RunCommand(context.Background(), RunCommandRequest{Command: "echo hello"}, func(event StreamEvent) error {
		events = append(events, event)
		return nil
	})
	require.Error(t, err, "a POST stream must not be replayed after a 503")
	require.Len(t, events, 0)
	require.Equal(t, int32(1), attempts.Load())
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
}

func TestBackoff(t *testing.T) {
	cfg := RetryConfig{
		InitialBackoff: 100 * time.Millisecond,
		MaxBackoff:     10 * time.Second,
		Multiplier:     2.0,
		Jitter:         0, // no jitter for deterministic test
	}

	tests := []struct {
		attempt  int
		expected time.Duration
	}{
		{0, 100 * time.Millisecond},
		{1, 200 * time.Millisecond},
		{2, 400 * time.Millisecond},
		{3, 800 * time.Millisecond},
		{10, 10 * time.Second}, // capped at MaxBackoff
	}

	for _, tt := range tests {
		got := cfg.backoff(tt.attempt)
		if got != tt.expected {
			assert.Fail(t, fmt.Sprintf("backoff(%d) = %v, want %v", tt.attempt, got, tt.expected))
		}
	}
}

func TestBackoff_WithJitter(t *testing.T) {
	cfg := RetryConfig{
		InitialBackoff: 100 * time.Millisecond,
		MaxBackoff:     10 * time.Second,
		Multiplier:     2.0,
		Jitter:         0.5,
	}

	// With 50% jitter, attempt 0 should be in [50ms, 150ms].
	for i := 0; i < 20; i++ {
		got := cfg.backoff(0)
		if got < 50*time.Millisecond || got > 150*time.Millisecond {
			assert.Fail(t, fmt.Sprintf("backoff(0) with 50%% jitter = %v, expected [50ms, 150ms]", got))
		}
	}
}

func TestDefaultTransport(t *testing.T) {
	tr := DefaultTransport()
	if tr.MaxIdleConns != 100 {
		assert.Fail(t, fmt.Sprintf("MaxIdleConns = %d, want 100", tr.MaxIdleConns))
	}
	if tr.MaxIdleConnsPerHost != 10 {
		assert.Fail(t, fmt.Sprintf("MaxIdleConnsPerHost = %d, want 10", tr.MaxIdleConnsPerHost))
	}
	if tr.IdleConnTimeout != 30*time.Second {
		assert.Fail(t, fmt.Sprintf("IdleConnTimeout = %v, want 30s", tr.IdleConnTimeout))
	}
	if tr.TLSHandshakeTimeout != 10*time.Second {
		assert.Fail(t, fmt.Sprintf("TLSHandshakeTimeout = %v, want 10s", tr.TLSHandshakeTimeout))
	}
	if tr.TLSClientConfig == nil {
		assert.Fail(t, "TLSClientConfig is nil, want non-nil")
		return
	}
	if tr.TLSClientConfig.VerifyConnection == nil {
		assert.Fail(t, "VerifyConnection is nil, want NIST keylength verifier by default")
	}
}

func TestTransportConfig_NewTransport(t *testing.T) {
	cfg := TransportConfig{
		MaxIdleConns:        50,
		MaxIdleConnsPerHost: 5,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
		DialTimeout:         15 * time.Second,
		KeepAlive:           15 * time.Second,
	}
	tr := cfg.NewTransport()
	if tr.MaxIdleConns != 50 {
		assert.Fail(t, fmt.Sprintf("MaxIdleConns = %d, want 50", tr.MaxIdleConns))
	}
	if tr.MaxIdleConnsPerHost != 5 {
		assert.Fail(t, fmt.Sprintf("MaxIdleConnsPerHost = %d, want 5", tr.MaxIdleConnsPerHost))
	}
	if tr.TLSClientConfig == nil {
		assert.Fail(t, "TLSClientConfig is nil, want non-nil")
		return
	}
	if tr.TLSClientConfig.VerifyConnection == nil {
		assert.Fail(t, "VerifyConnection is nil, want NIST verifier when weak certs are disabled")
	}
}

func TestTransportConfig_NewTransport_AllowsWeakServerCertsWhenConfigured(t *testing.T) {
	cfg := TransportConfig{
		MaxIdleConns:                  50,
		MaxIdleConnsPerHost:           5,
		IdleConnTimeout:               60 * time.Second,
		TLSHandshakeTimeout:           5 * time.Second,
		DialTimeout:                   15 * time.Second,
		KeepAlive:                     15 * time.Second,
		AllowWeakServerCertKeyLengths: true,
	}
	tr := cfg.NewTransport()
	if tr.TLSClientConfig == nil {
		assert.Fail(t, "TLSClientConfig is nil, want non-nil")
		return
	}
	if tr.TLSClientConfig.VerifyConnection != nil {
		assert.Fail(t, "VerifyConnection is set, want nil when weak certs are explicitly allowed")
	}
}

func TestEnsureCertMeetsNISTMinimums_RSA1024Rejected(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	require.NoError(t, err)

	cert := &x509.Certificate{
		PublicKey:             &key.PublicKey,
		SignatureAlgorithm:    x509.SHA256WithRSA,
		SerialNumber:          big.NewInt(1),
		BasicConstraintsValid: true,
	}
	require.Error(t, ensureCertMeetsNISTMinimums(cert))
}

func TestEnsureCertMeetsNISTMinimums_EC224Accepted(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	require.NoError(t, err)

	cert := &x509.Certificate{
		PublicKey:             &key.PublicKey,
		SignatureAlgorithm:    x509.ECDSAWithSHA256,
		SerialNumber:          big.NewInt(2),
		BasicConstraintsValid: true,
	}
	require.NoError(t, ensureCertMeetsNISTMinimums(cert))
}

func TestEnsureCertMeetsNISTMinimums_SHA1Rejected(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	cert := &x509.Certificate{
		PublicKey:             &key.PublicKey,
		SignatureAlgorithm:    x509.SHA1WithRSA,
		SerialNumber:          big.NewInt(3),
		BasicConstraintsValid: true,
	}
	require.Error(t, ensureCertMeetsNISTMinimums(cert))
}

func TestEnsureCertMeetsNISTMinimums_UnknownSignatureAlgorithmRejected(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	cert := &x509.Certificate{
		PublicKey:             &key.PublicKey,
		SignatureAlgorithm:    x509.UnknownSignatureAlgorithm,
		SerialNumber:          big.NewInt(4),
		BasicConstraintsValid: true,
	}
	require.Error(t, ensureCertMeetsNISTMinimums(cert))
}

func TestEnforceNISTPeerCertificateMinimums_RejectsWeakTrustAnchorKey(t *testing.T) {
	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	rootKey, err := rsa.GenerateKey(rand.Reader, 1024)
	require.NoError(t, err)

	leaf := &x509.Certificate{
		PublicKey:             &leafKey.PublicKey,
		SignatureAlgorithm:    x509.SHA256WithRSA,
		SerialNumber:          big.NewInt(5),
		BasicConstraintsValid: true,
	}
	root := &x509.Certificate{
		PublicKey:             &rootKey.PublicKey,
		SignatureAlgorithm:    x509.SHA1WithRSA,
		SerialNumber:          big.NewInt(6),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}

	err = enforceNISTPeerCertificateMinimums(tls.ConnectionState{
		VerifiedChains: [][]*x509.Certificate{{leaf, root}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "certificate[1]")
}

func TestConnectionConfig_RetryAndTransport(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusBadGateway)
			w.Write([]byte(`{"code":"BAD_GATEWAY","message":"retry"}`))
			return
		}
		jsonResponse(w, http.StatusOK, SandboxInfo{ID: "sbx-cfg", CreatedAt: time.Now()})
	}))
	defer srv.Close()

	retry := DefaultRetryConfig()
	retry.InitialBackoff = 10 * time.Millisecond
	transport := DefaultTransportConfig()

	config := ConnectionConfig{
		Domain:    srv.Listener.Addr().String(),
		Protocol:  "http",
		APIKey:    "test-key",
		Retry:     &retry,
		Transport: &transport,
	}

	lc := config.lifecycleClient()
	got, err := lc.GetSandbox(context.Background(), "sbx-cfg")
	require.NoErrorf(t, err, "expected success with ConnectionConfig retry, got")
	if got.ID != "sbx-cfg" {
		assert.Fail(t, fmt.Sprintf("ID = %q, want %q", got.ID, "sbx-cfg"))
	}
	if attempts.Load() != 2 {
		assert.Fail(t, fmt.Sprintf("attempts = %d, want 2", attempts.Load()))
	}
}

func TestAPIError_ErrorWithRequestID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", "req-abc-123")
		jsonResponse(w, http.StatusNotFound, ErrorResponse{
			Code:    "NOT_FOUND",
			Message: "sandbox not found",
		})
	}))
	defer srv.Close()

	client := NewLifecycleClient(srv.URL, "key")
	_, err := client.GetSandbox(context.Background(), "sbx-missing")
	require.Error(t, err)

	apiErr, ok := err.(*APIError)
	require.True(t, ok, "expected *APIError, got %T", err)
	if apiErr.RequestID != "req-abc-123" {
		assert.Fail(t, fmt.Sprintf("RequestID = %q, want %q", apiErr.RequestID, "req-abc-123"))
	}

	errMsg := apiErr.Error()
	if got, want := errMsg, "NOT_FOUND: sandbox not found (request_id: req-abc-123)"; got != want {
		assert.Fail(t, fmt.Sprintf("Error() = %q, want %q", got, want))
	}
}

func TestParseRetryAfter(t *testing.T) {
	tests := []struct {
		name     string
		header   string
		expected time.Duration
	}{
		{"seconds", "5", 5 * time.Second},
		{"largest whole seconds", "9223372036", 9223372036 * time.Second},
		{"duration overflow", "9223372037", time.Duration(math.MaxInt64)},
		{"int64 maximum", "9223372036854775807", time.Duration(math.MaxInt64)},
		{"integer overflow", "9223372036854775808", time.Duration(math.MaxInt64)},
		{"negative integer overflow", "-9223372036854775809", 0},
		{"malformed large number", "9223372036854775808x", 0},
		{"zero", "0", 0},
		{"empty", "", 0},
		{"negative", "-1", 0},
		{"garbage", "not-a-number", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{Header: http.Header{}}
			if tt.header != "" {
				resp.Header.Set("Retry-After", tt.header)
			}
			got := parseRetryAfter(resp)
			if got != tt.expected {
				assert.Fail(t, fmt.Sprintf("parseRetryAfter(%q) = %v, want %v", tt.header, got, tt.expected))
			}
		})
	}
}

func TestParseRetryAfter_NilResponse(t *testing.T) {
	got := parseRetryAfter(nil)
	if got != 0 {
		assert.Fail(t, fmt.Sprintf("parseRetryAfter(nil) = %v, want 0", got))
	}
}

func TestIsTransientError(t *testing.T) {
	idempotentOnlyOptIn := &RetryConfig{
		RetryableStatusCodes: []int{http.StatusTooManyRequests},
	}
	nonIdempotentOptIn := &RetryConfig{
		RetryableStatusCodesNonIdempotent: []int{http.StatusServiceUnavailable},
	}
	tests := []struct {
		name      string
		method    string
		err       error
		cfg       *RetryConfig
		transient bool
	}{
		{"nil", http.MethodGet, nil, nil, false},
		{"api 503 GET", http.MethodGet, &APIError{StatusCode: 503}, nil, true},
		{"api 429 GET", http.MethodGet, &APIError{StatusCode: 429}, nil, true},
		{"api 404 GET", http.MethodGet, &APIError{StatusCode: 404}, nil, false},
		{"api 400 GET", http.MethodGet, &APIError{StatusCode: 400}, nil, false},
		{"api 502 GET", http.MethodGet, &APIError{StatusCode: 502}, nil, true},
		{"api 504 GET", http.MethodGet, &APIError{StatusCode: 504}, nil, true},
		{"api 500 GET", http.MethodGet, &APIError{StatusCode: 500}, nil, false},
		{"api 503 POST default", http.MethodPost, &APIError{StatusCode: 503}, nil, false},
		{"api 503 PATCH default", http.MethodPatch, &APIError{StatusCode: 503}, nil, false},
		{"api 503 POST opt-in", http.MethodPost, &APIError{StatusCode: 503}, nonIdempotentOptIn, true},
		{"api 429 POST not opted in", http.MethodPost, &APIError{StatusCode: 429}, nonIdempotentOptIn, false},
		{"api 429 POST ignores idempotent opt-in", http.MethodPost, &APIError{StatusCode: 429}, idempotentOnlyOptIn, false},
		{
			"dial failure POST",
			http.MethodPost,
			&net.OpError{Op: "dial", Net: "tcp", Err: fmt.Errorf("connection refused")},
			nil,
			true,
		},
		{
			"read failure POST",
			http.MethodPost,
			&net.OpError{Op: "read", Net: "tcp", Err: fmt.Errorf("connection reset")},
			nil,
			false,
		},
		{
			"redirect dial after send POST",
			http.MethodPost,
			&requestSentError{err: &net.OpError{Op: "dial", Net: "tcp", Err: fmt.Errorf("connection refused")}},
			nil,
			false,
		},
		{
			"TLS handshake POST",
			http.MethodPost,
			&preSendError{err: fmt.Errorf("tls handshake failed")},
			nil,
			true,
		},
		{
			"proxy connect POST",
			http.MethodPost,
			&net.OpError{Op: "proxyconnect", Net: "tcp", Err: fmt.Errorf("connection refused")},
			nil,
			true,
		},
		{
			"read failure GET",
			http.MethodGet,
			&net.OpError{Op: "read", Net: "tcp", Err: fmt.Errorf("connection reset")},
			nil,
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isTransientErrorForMethod(tt.err, tt.cfg, tt.method); got != tt.transient {
				assert.Fail(t, fmt.Sprintf("isTransientErrorForMethod(%v, %s) = %v, want %v", tt.err, tt.method, got, tt.transient))
			}
		})
	}
}

func TestRetry_CustomRetryableStatusCodes(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"code":"INTERNAL","message":"temporary 500"}`))
			return
		}
		jsonResponse(w, http.StatusOK, SandboxInfo{ID: "sbx-500-retried", CreatedAt: time.Now()})
	}))
	defer srv.Close()

	client := NewLifecycleClient(srv.URL, "key", WithRetry(RetryConfig{
		MaxRetries:           2,
		InitialBackoff:       5 * time.Millisecond,
		MaxBackoff:           20 * time.Millisecond,
		Multiplier:           2.0,
		RetryableStatusCodes: []int{http.StatusInternalServerError},
	}))

	got, err := client.GetSandbox(context.Background(), "sbx-500-retried")
	require.NoErrorf(t, err, "expected success with custom retryable status codes")
	require.Equal(t, "sbx-500-retried", got.ID)
	require.Equal(t, int32(2), attempts.Load())
}

func TestBackoff_UnsetMultiplierBehavesAsConstant(t *testing.T) {
	// Regression: a zero-value Multiplier used to collapse every delay to zero
	// via math.Pow(0, n), producing an immediate retry hammer.
	cfg := RetryConfig{
		InitialBackoff: 500 * time.Millisecond,
		Jitter:         0,
	}
	for _, attempt := range []int{0, 1, 2, 5} {
		got := cfg.backoff(attempt)
		if got != 500*time.Millisecond {
			assert.Fail(t, fmt.Sprintf("backoff(%d) = %v, want 500ms (constant)", attempt, got))
		}
	}
}

func TestBackoff_UnsetMaxBackoffDoesNotCapToZero(t *testing.T) {
	// Regression: an unset MaxBackoff used to cap every delay to zero.
	cfg := RetryConfig{
		InitialBackoff: 100 * time.Millisecond,
		Multiplier:     2.0,
		Jitter:         0,
	}
	got := cfg.backoff(4) // 100ms * 16 = 1.6s
	if got != 1600*time.Millisecond {
		assert.Fail(t, fmt.Sprintf("backoff(4) = %v, want 1.6s (uncapped)", got))
	}
}

func TestBackoff_SaturatesInsteadOfOverflowing(t *testing.T) {
	// Without a MaxBackoff, a long retry run must not wrap to a negative delay.
	exact := RetryConfig{InitialBackoff: 500 * time.Millisecond, Multiplier: 2.0}
	jittered := RetryConfig{InitialBackoff: 500 * time.Millisecond, Multiplier: 2.0, Jitter: 0.25}
	for _, attempt := range []int{35, 40, 64, 2000} {
		if got := exact.backoff(attempt); got != time.Duration(math.MaxInt64) {
			t.Errorf("backoff(%d) = %v, want the maximum duration", attempt, got)
		}
		if got := jittered.backoff(attempt); got < time.Duration(math.MaxInt64)/2 {
			t.Errorf("jittered backoff(%d) = %v, want a saturated delay", attempt, got)
		}
	}
}

func TestRetry_LargeWakeRetryAfterExhaustsDeadline(t *testing.T) {
	wait, present := parseRetryAfterValue("9223372036854775807")
	client := &Client{retry: &RetryConfig{WakeOverallDeadline: time.Millisecond}}
	attempts := 0
	err := client.withRetry(context.Background(), func(context.Context) error {
		attempts++
		return &APIError{StatusCode: http.StatusServiceUnavailable, WakeExpired: true,
			RetryAfter: wait, RetryAfterPresent: present}
	})
	if _, ok := err.(*SandboxWakeTimeoutError); !ok {
		t.Fatalf("expected wake timeout, got %T: %v", err, err)
	}
	if attempts != 1 {
		t.Fatalf("oversized Retry-After should exhaust the deadline before retrying; got %d attempts", attempts)
	}
}

func TestParseRetryAfterRejectsOverflowWithTrailingGarbage(t *testing.T) {
	for _, value := range []string{"999999999999999999999999x", "-999999999999999999999999x"} {
		if _, present := parseRetryAfterValue(value); present {
			t.Errorf("malformed Retry-After %q reported as present", value)
		}
	}
}

func TestRetryDelay_CapsRetryAfter(t *testing.T) {
	cfg := RetryConfig{InitialBackoff: 500 * time.Millisecond, Multiplier: 2.0}
	slowCfg := RetryConfig{InitialBackoff: 2 * time.Minute, Multiplier: 2.0}
	tests := []struct {
		name       string
		cfg        RetryConfig
		retryAfter time.Duration
		expected   time.Duration
	}{
		{"no retry-after", cfg, 0, 500 * time.Millisecond},
		{"retry-after below backoff", cfg, 100 * time.Millisecond, 500 * time.Millisecond},
		{"retry-after above backoff", cfg, 5 * time.Second, 5 * time.Second},
		{"retry-after above cap", cfg, 24 * time.Hour, retryAfterCap},
		{"backoff above cap", slowCfg, 24 * time.Hour, 2 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := &APIError{StatusCode: http.StatusServiceUnavailable, RetryAfter: tt.retryAfter}
			if got := retryDelay(&tt.cfg, 0, err); got != tt.expected {
				t.Errorf("retryDelay() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestBackoff_NonFiniteMultiplierFallsBackToConstant(t *testing.T) {
	for _, tc := range []struct {
		name       string
		multiplier float64
	}{
		{"NaN", math.NaN()},
		{"PosInf", math.Inf(1)},
		{"NegInf", math.Inf(-1)},
		{"Negative", -2.0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := RetryConfig{
				InitialBackoff: 200 * time.Millisecond,
				Multiplier:     tc.multiplier,
			}
			for _, attempt := range []int{0, 1, 3} {
				if got := cfg.backoff(attempt); got != 200*time.Millisecond {
					t.Fatalf("backoff(%d) = %v, want 200ms", attempt, got)
				}
			}

			capped := RetryConfig{
				InitialBackoff: 5 * time.Second,
				MaxBackoff:     1 * time.Second,
				Multiplier:     tc.multiplier,
			}
			if got := capped.backoff(2); got != time.Second {
				t.Fatalf("capped backoff(2) = %v, want 1s", got)
			}
		})
	}
}

func TestBackoff_NonPositiveInitialBackoffReturnsZero(t *testing.T) {
	for _, initial := range []time.Duration{0, -100 * time.Millisecond} {
		for _, mult := range []float64{0, 2.0, math.NaN(), math.Inf(1)} {
			cfg := RetryConfig{InitialBackoff: initial, Multiplier: mult, Jitter: 0.25}
			if got := cfg.backoff(2); got != 0 {
				t.Fatalf("initial=%v mult=%v: backoff(2) = %v, want 0", initial, mult, got)
			}
		}
	}
}

func TestBackoff_NonFiniteAndLargeJitterNeverNegativeOrOverflow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		jitter float64
		exact  bool
	}{
		{"NaN", math.NaN(), true},
		{"PosInf", math.Inf(1), true},
		{"NegInf", math.Inf(-1), true},
		{"Negative", -0.5, true},
		{"AboveOne", 2.0, false},
		{"HugeFinite", 1e300, false},
		{"MaxFloat64", math.MaxFloat64, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := RetryConfig{
				InitialBackoff: 500 * time.Millisecond,
				Multiplier:     2.0,
				Jitter:         tc.jitter,
			}
			for i := 0; i < 64; i++ {
				got := cfg.backoff(1)
				if tc.exact {
					if got != time.Second {
						t.Fatalf("backoff(1) = %v, want 1s (jitter disabled)", got)
					}
				} else if got < 0 {
					t.Fatalf("backoff(1) = %v, want non-negative duration", got)
				}
			}

			// Saturated delay with extreme jitter must also stay non-negative (no Inf-Inf -> NaN).
			sat := RetryConfig{
				InitialBackoff: 500 * time.Millisecond,
				Multiplier:     2.0,
				Jitter:         tc.jitter,
			}
			for i := 0; i < 32; i++ {
				if got := sat.backoff(2000); got < 0 {
					t.Fatalf("saturated backoff(2000) = %v, want non-negative", got)
				}
			}
		})
	}
}
