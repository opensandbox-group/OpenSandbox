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
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// defaultTimeout is 0 (no global timeout) because a non-zero value kills
// long-lived SSE streaming connections. Use per-request context deadlines
// instead to control individual call timeouts.
const defaultTimeout = 0

// streamResponseHeaderTimeout bounds how long an SSE request waits for the
// server to send response headers after the connection is established. It does
// NOT bound reading the (potentially long-lived) event stream body. Without it,
// a server that accepts the connection but never sends headers would hang the
// stream forever for callers using context.Background().
const streamResponseHeaderTimeout = 30 * time.Second

// Client is the base HTTP client shared by LifecycleClient and EgressClient.
type Client struct {
	baseURL                  string
	apiKey                   string
	authHeader               string
	protectedRedirectHeaders []string
	httpClient               *http.Client
	timeout                  *time.Duration // stored separately, applied after all options
	headers                  map[string]string
	retry                    *RetryConfig

	// streamClient is a dedicated HTTP client for SSE streaming, created lazily.
	// It disables connection pooling/keep-alive and has no overall request
	// timeout (see streamHTTPClient).
	streamClient *http.Client
	streamOnce   sync.Once

	// transferClient is a dedicated HTTP client for file uploads and downloads,
	// created lazily. Like streamClient it has no overall request timeout, but
	// it keeps connection pooling (see transferHTTPClient).
	transferClient *http.Client
	transferOnce   sync.Once
}

func (c *Client) cloneWithBaseURL(baseURL string) *Client {
	// Streaming state contains sync.Once and must never be copied from a live client.
	cloned := &Client{
		baseURL:                  baseURL,
		apiKey:                   c.apiKey,
		authHeader:               c.authHeader,
		protectedRedirectHeaders: append([]string(nil), c.protectedRedirectHeaders...),
		httpClient:               c.httpClient,
		timeout:                  c.timeout,
		retry:                    c.retry,
	}
	if c.headers != nil {
		cloned.headers = make(map[string]string, len(c.headers))
		for k, v := range c.headers {
			cloned.headers[k] = v
		}
	}
	return cloned
}

// withTimeoutCap returns a client whose per-attempt timeout is at most d. The
// copy shares the transport, so requests still use the same connection pool.
func (c *Client) withTimeoutCap(d time.Duration) *Client {
	if t := c.httpClient.Timeout; t > 0 && t <= d {
		return c
	}
	capped := c.cloneWithBaseURL(c.baseURL)
	httpClient := *c.httpClient
	httpClient.Timeout = d
	capped.httpClient = &httpClient
	capped.timeout = &d
	return capped
}

// streamHTTPClient returns a dedicated HTTP client for SSE streaming.
//
// Streaming differs from normal requests in two ways that make the shared
// httpClient unsuitable:
//   - It must not be bounded by an overall request timeout (http.Client.Timeout),
//     because that timeout also covers reading the response body and would kill
//     a long-running command's event stream mid-flight.
//   - It must not reuse pooled keep-alive connections: a connection silently
//     dropped by a load balancer while idle would stall the stream until it
//     times out. Each stream therefore uses a fresh, non-pooled connection.
//
// Connection setup is still bounded by the transport's DialTimeout,
// TLSHandshakeTimeout, and ResponseHeaderTimeout (the wait for response
// headers); only the (unbounded) body read is uncapped.
//
// The dedicated client is a shallow copy of the configured httpClient, so any
// caller-provided CookieJar / CheckRedirect policy still applies to streams;
// only Timeout (cleared) and Transport (replaced) differ.
func (c *Client) streamHTTPClient() *http.Client {
	c.streamOnce.Do(func() {
		sc := *c.httpClient // shallow copy: keep Jar, CheckRedirect, etc.
		sc.Timeout = 0      // no overall request timeout for long-lived streams
		if tr, ok := c.httpClient.Transport.(*http.Transport); ok && tr != nil {
			clone := tr.Clone()
			clone.DisableKeepAlives = true // do not pool/reuse stream connections
			// Bound only the "connected -> first response header" phase.
			// DialTimeout/TLSHandshakeTimeout do not cover waiting for response
			// headers, so without this a server that accepts the connection but
			// never sends headers would hang forever for context.Background()
			// callers. The SSE body read stays uncapped (Client.Timeout == 0).
			// Only set it when unset, to preserve an explicit caller value.
			if clone.ResponseHeaderTimeout == 0 {
				clone.ResponseHeaderTimeout = streamResponseHeaderTimeout
			}
			sc.Transport = clone
		}
		// else: custom RoundTripper is kept as-is via the shallow copy
		// (cannot toggle keep-alives on an unknown transport).
		c.streamClient = &sc
	})
	return c.streamClient
}

// transferHTTPClient returns the HTTP client for file uploads and downloads.
//
// http.Client.Timeout covers the whole exchange, including sending the request
// body and reading the response body, so the shared httpClient would cut off
// any transfer that takes longer than the request timeout. Like
// streamHTTPClient, this client has no overall timeout and bounds only the wait
// for response headers; callers can still bound a transfer through ctx. Unlike
// streams, transfers keep connection pooling.
func (c *Client) transferHTTPClient() *http.Client {
	c.transferOnce.Do(func() {
		tc := *c.httpClient // shallow copy: keep Jar, CheckRedirect, etc.
		tc.Timeout = 0
		if tr, ok := c.httpClient.Transport.(*http.Transport); ok && tr != nil && tr.ResponseHeaderTimeout == 0 {
			clone := tr.Clone()
			clone.ResponseHeaderTimeout = streamResponseHeaderTimeout
			tc.Transport = clone
		}
		c.transferClient = &tc
	})
	return c.transferClient
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sets a custom http.Client.
func WithHTTPClient(c *http.Client) Option {
	return func(cl *Client) {
		cl.httpClient = c
	}
}

// WithTimeout sets the HTTP client timeout. The timeout is applied after all
// options, so it is safe to combine with WithHTTPClient in any order.
func WithTimeout(d time.Duration) Option {
	return func(cl *Client) {
		cl.timeout = &d
	}
}

// WithHeaders adds custom HTTP headers to all requests. These are applied
// before the content-type and accept headers, so they cannot override those.
// An entry matching the auth header name (case-insensitively) takes
// precedence over the configured API key.
func WithHeaders(headers map[string]string) Option {
	return func(cl *Client) {
		if cl.headers == nil {
			cl.headers = make(map[string]string, len(headers))
		}
		for k, v := range headers {
			cl.headers[k] = v
		}
	}
}

// hasHeaderName reports whether headers already carries a value for name,
// matched case-insensitively via MIME canonicalization. A present-but-empty
// value counts as present.
func hasHeaderName(headers http.Header, name string) bool {
	_, ok := headers[http.CanonicalHeaderKey(name)]
	return ok
}

// ErrUnexpectedEventStream is returned when a call that expects a JSON response
// gets an event stream instead, for example from an execd too old to support
// the request. The stream is closed without being read.
var ErrUnexpectedEventStream = errors.New("opensandbox: expected a JSON response, got an event stream")

// isEventStream reports whether a response is a server-sent event stream.
func isEventStream(headers http.Header) bool {
	mediaType, _, err := mime.ParseMediaType(headers.Get("Content-Type"))
	return err == nil && mediaType == "text/event-stream"
}

func withProtectedRedirectHeaders(names ...string) Option {
	return func(cl *Client) {
		for _, name := range names {
			if name != "" {
				cl.protectedRedirectHeaders = append(cl.protectedRedirectHeaders, name)
			}
		}
	}
}

// WithAuthHeader overrides the default auth header name. Use this when the
// server expects a different header (e.g. "X-API-Key" instead of
// "OPEN-SANDBOX-API-KEY").
func WithAuthHeader(header string) Option {
	return func(cl *Client) {
		cl.authHeader = header
	}
}

// NewClient creates a new base Client. The authHeader parameter specifies
// which HTTP header carries the API key (e.g. "OPEN-SANDBOX-API-KEY" for
// lifecycle, "OPENSANDBOX-EGRESS-AUTH" for egress).
func NewClient(baseURL, apiKey, authHeader string, opts ...Option) *Client {
	c := &Client{
		baseURL:    baseURL,
		apiKey:     apiKey,
		authHeader: authHeader,
		httpClient: &http.Client{
			Timeout:   defaultTimeout,
			Transport: DefaultTransport(),
		},
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.httpClient == nil {
		c.httpClient = &http.Client{
			Timeout:   defaultTimeout,
			Transport: DefaultTransport(),
		}
	}
	// Keep SDK redirect and timeout settings local, even when the caller's
	// client already has a transport and is shared with unrelated traffic.
	cloned := *c.httpClient
	c.httpClient = &cloned
	if c.httpClient.Transport == nil {
		c.httpClient.Transport = DefaultTransport()
	}
	extraProtected := append([]string{authHeader, c.authHeader}, c.protectedRedirectHeaders...)
	c.httpClient.CheckRedirect = protectedHeaderRedirectPolicy(c.httpClient.CheckRedirect, extraProtected...)
	// Apply deferred timeout after all options so it works regardless of
	// WithHTTPClient ordering and guards against a nil httpClient.
	if c.timeout != nil {
		c.httpClient.Timeout = *c.timeout
	}
	// Best-effort: attach the SDK host's own IP so the server can see the
	// client's self-reported address. Never overrides a user-supplied value
	// and is skipped silently when the IP cannot be determined.
	c.headers = applyClientIP(c.headers, detectedClientIP())
	return c
}

// redirectOrigin normalizes the URL components that define an HTTP origin.
func redirectOrigin(u *url.URL) [3]string {
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return [3]string{scheme, strings.ToLower(u.Hostname()), port}
}

func protectedHeaderRedirectPolicy(policy func(*http.Request, []*http.Request) error, authHeaders ...string) func(*http.Request, []*http.Request) error {
	protectedAuthHeaders := make(map[string]bool, len(authHeaders))
	for _, name := range authHeaders {
		if name != "" {
			protectedAuthHeaders[strings.ToUpper(name)] = true
		}
	}
	return func(req *http.Request, via []*http.Request) error {
		// Save the initial origin before a caller callback can change requests.
		origin := redirectOrigin(via[0].URL)
		if policy != nil {
			if err := policy(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			// Match net/http's default policy when no custom policy was supplied.
			return errors.New("stopped after 10 redirects")
		}
		if len(via) > 0 {
			previous := via[len(via)-1]
			// net/http changes every non-GET/HEAD method to GET on 301/302/303.
			// Reject that downgrade: callers must not see a failed write as a
			// successful redirected read. 307/308 preserve method and body.
			if previous.Method != http.MethodGet && previous.Method != http.MethodHead && req.Method == http.MethodGet {
				if req.Response != nil {
					return fmt.Errorf("opensandbox: refusing %d redirect that would change %s to GET", req.Response.StatusCode, previous.Method)
				}
				return fmt.Errorf("opensandbox: refusing redirect that would change %s to GET", previous.Method)
			}
		}
		if redirectOrigin(req.URL) != origin {
			// net/http copies the initial request's headers on every hop. Check
			// each destination, including later hops on the foreign origin.
			for name := range req.Header {
				upper := strings.ToUpper(name)
				if protectedAuthHeaders[upper] || strings.HasPrefix(upper, "OPEN-SANDBOX-") || strings.HasPrefix(upper, "OPENSANDBOX-") {
					delete(req.Header, name)
				}
			}
		}
		return nil
	}
}

// doRequest executes an HTTP request with JSON encoding and auth headers,
// retrying on transient errors if a RetryConfig is set.
// If body is nil, no request body is sent. If result is non-nil, the
// response body is decoded into it.
//
// For idempotent requests (GET/HEAD) it also transparently recovers from a
// stale pooled connection: some load balancers silently drop idle keep-alive
// connections without sending a FIN, so a reused connection can hang until the
// request timeout. When such a failure happens on a REUSED pooled connection
// the client purges idle connections and retries once on a fresh connection.
// The retry is gated on the failed attempt having reused a pooled connection
// (observed via httptrace), so a slow server hit over a brand-new connection is
// not retried and cannot double the effective timeout. This is always on and
// independent of the opt-in RetryConfig.
func (c *Client) doRequest(ctx context.Context, method, path string, body any, result any) error {
	return c.doRequestCapture(ctx, method, path, body, result, nil)
}

// doRequestCapture behaves like doRequest and additionally invokes capture
// with the response headers of the successful response when capture is
// non-nil. It exists for callers that need server-reported response metadata
// (e.g. the OPEN-SANDBOX-ORIGIN header) that is not part of the JSON body.
func (c *Client) doRequestCapture(ctx context.Context, method, path string, body, result any, capture func(http.Header)) error {
	return c.withRetryMethod(ctx, method, func(ctx context.Context) error {
		var reused bool
		err := c.doRequestOnce(ctx, method, path, body, result, &reused, capture)
		if err != nil && reused && c.shouldRetryOnFreshConn(ctx, method, err) {
			// The reused pooled connection was likely silently dropped by an
			// intermediary. Drop idle connections so the retry dials a new one.
			c.httpClient.CloseIdleConnections()
			err = c.doRequestOnce(ctx, method, path, body, result, nil, capture)
		}
		return err
	})
}

// shouldRetryOnFreshConn reports whether a failed request should be retried once
// on a fresh connection. It targets connection-level failures (timeouts waiting
// for response headers, connection resets/EOF) that typically mean a reused
// pooled connection was already dead. It is restricted to idempotent methods
// and never fires when the caller's context is done (respecting cancellation)
// or when the server actually responded with an error status. The caller
// additionally gates this on the failed attempt having reused a pooled
// connection.
func (c *Client) shouldRetryOnFreshConn(ctx context.Context, method string, err error) bool {
	if err == nil {
		return false
	}
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	// Respect caller cancellation / deadline: the caller gave up, don't retry.
	if ctx.Err() != nil {
		return false
	}
	// The server responded (4xx/5xx): not a connection problem.
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return false
	}
	// Network-level timeout (incl. http.Client.Timeout awaiting headers) or a
	// connection error (reset, closed) surfaced as a net.Error.
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	// Idle connection closed by the peer between pooling and reuse.
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// doRequestOnce is the single-attempt implementation of doRequest. If reused is
// non-nil it is set to whether this attempt was carried over a reused pooled
// connection (observed via httptrace GotConn). If capture is non-nil it is
// invoked with the response headers once the response is deemed successful.
func (c *Client) doRequestOnce(ctx context.Context, method, path string, body any, result any, reused *bool, capture func(http.Header)) error {
	var bodyReader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("opensandbox: marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(buf)
	}

	var sent atomic.Bool
	var traceStarted atomic.Bool
	var gotConn atomic.Bool
	var tlsHandshakeFailed atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn: func(string) {
			traceStarted.Store(true)
		},
		GotConn: func(info httptrace.GotConnInfo) {
			gotConn.Store(true)
			if reused != nil {
				*reused = info.Reused
			}
		},
		WroteHeaders: func() {
			sent.Store(true)
		},
		GotFirstResponseByte: func() {
			sent.Store(true)
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err != nil {
				tlsHandshakeFailed.Store(true)
			}
		},
	}
	ctx = httptrace.WithClientTrace(ctx, trace)

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("opensandbox: create request: %w", err)
	}

	req.Header.Set("User-Agent", "OpenSandbox-Go-SDK/"+Version)
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	// A caller-supplied auth header entry (any casing, including empty)
	// takes precedence over the configured API key.
	if c.apiKey != "" && !hasHeaderName(req.Header, c.authHeader) {
		req.Header.Set(c.authHeader, c.apiKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := doAttempt(c.httpClient, req)
	if err != nil {
		if sent.Load() {
			err = &requestSentError{err: err}
		} else if (traceStarted.Load() && !gotConn.Load()) || tlsHandshakeFailed.Load() {
			err = &preSendError{err: err}
		}
		return fmt.Errorf("opensandbox: do request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return handleError(resp)
	}

	// A missing Location or ErrUseLastResponse can leave a redirect as
	// the final response. Its body cannot confirm that the write succeeded.
	if resp.StatusCode >= 300 && method != http.MethodGet && method != http.MethodHead {
		apiErr := apiErrorFromHeaders(resp)
		apiErr.Response = ErrorResponse{
			Code:    http.StatusText(resp.StatusCode),
			Message: fmt.Sprintf("unexpected HTTP %d response to %s", resp.StatusCode, method),
		}
		return apiErr
	}

	// A JSON call answered with an event stream reached a server that does not
	// support it, such as an execd that predates isolated background runs and
	// runs the code in the foreground. Reading on would wait for the stream to
	// end; closing it instead also cancels that foreground run.
	if result != nil && isEventStream(resp.Header) {
		return fmt.Errorf("%w: %s %s returned status %d", ErrUnexpectedEventStream, method, path, resp.StatusCode)
	}

	if capture != nil {
		capture(resp.Header)
	}

	// No content (e.g. 204)
	if resp.StatusCode == http.StatusNoContent || result == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}

	if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
		return fmt.Errorf("opensandbox: decode response: %w", err)
	}
	io.Copy(io.Discard, resp.Body)
	return nil
}

// doStreamRequest builds an HTTP request, executes it, and streams SSE events
// through handler. SSE bootstraps bypass the generic retry loop: the stream may
// already have delivered partial data or submitted a command, and OSEP-0017
// requires the bootstrap to stay unwrapped by it. The OSEP-0024 wake retry
// still applies, as it does to every other request: the marker proves the
// gateway parked the bootstrap and never forwarded it, so replaying it cannot
// run anything twice, and older behavior that failed the call fast left the
// primary execution path unable to wake an auto-paused sandbox. Once streaming
// begins, errors are not retried.
func (c *Client) doStreamRequest(ctx context.Context, method, path string, body any, handler EventHandler) error {
	var resp *http.Response

	connectErr := c.withWakeRetry(ctx, method, func(ctx context.Context) error {
		var bodyReader io.Reader
		if body != nil {
			buf, err := json.Marshal(body)
			if err != nil {
				return fmt.Errorf("opensandbox: marshal request: %w", err)
			}
			bodyReader = bytes.NewReader(buf)
		}

		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
		if err != nil {
			return fmt.Errorf("opensandbox: create request: %w", err)
		}

		req.Header.Set("User-Agent", "OpenSandbox-Go-SDK/"+Version)
		for k, v := range c.headers {
			req.Header.Set(k, v)
		}
		// A caller-supplied auth header entry (any casing, including empty)
		// takes precedence over the configured API key.
		if c.apiKey != "" && !hasHeaderName(req.Header, c.authHeader) {
			req.Header.Set(c.authHeader, c.apiKey)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "text/event-stream")

		// SSE uses a dedicated non-pooled, timeout-free client so long streams
		// are not killed by the overall request timeout and are never carried
		// over a stale pooled connection.
		r, err := doAttempt(c.streamHTTPClient(), req)
		if err != nil {
			return fmt.Errorf("opensandbox: do request: %w", err)
		}

		if r.StatusCode >= 400 {
			defer r.Body.Close()
			return handleError(r)
		}

		r.Body = keepAttemptBody(ctx, r.Body)
		resp = r
		return nil
	})
	if connectErr != nil {
		return connectErr
	}

	return streamSSE(ctx, resp, handler)
}

// apiErrorFromHeaders captures Retry-After and the OSEP-0024 wake marker
// without waiting for the response body.
func apiErrorFromHeaders(resp *http.Response) *APIError {
	retryAfter, retryAfterPresent := parseRetryAfterValue(resp.Header.Get("Retry-After"))
	// Accept 429 alongside 503 when the gateway-owned wake marker is present so
	// deployments behind L7 gateways that intercept 503 can still wake-retry.
	wakeExpired := (resp.StatusCode == http.StatusServiceUnavailable ||
		resp.StatusCode == http.StatusTooManyRequests) &&
		resp.Header.Get(wakeMarkerHeader) == wakeMarkerExpired
	// The marker only proves that the final hop never forwarded the request.
	// When the client followed a redirect first, an earlier hop already
	// received the request (and may have processed it), so replaying the
	// original request is no longer provably free of a second execution.
	if wakeExpired && resp.Request != nil && resp.Request.Response != nil {
		wakeExpired = false
	}
	return &APIError{
		StatusCode:        resp.StatusCode,
		RequestID:         resp.Header.Get("X-Request-Id"),
		RetryAfter:        retryAfter,
		RetryAfterPresent: retryAfterPresent,
		WakeExpired:       wakeExpired,
	}
}

// handleError reads the response body and returns an *APIError.
func handleError(resp *http.Response) error {
	apiErr := apiErrorFromHeaders(resp)
	data, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		apiErr.Response = ErrorResponse{
			Code:    http.StatusText(resp.StatusCode),
			Message: fmt.Sprintf("failed to read error response body: %v", readErr),
		}
		return apiErr
	}

	// Try to decode as JSON ErrorResponse; fall back to raw body.
	if err := json.Unmarshal(data, &apiErr.Response); err != nil || apiErr.Response.Code == "" {
		apiErr.Response = ErrorResponse{
			Code:    http.StatusText(resp.StatusCode),
			Message: string(data),
		}
	}
	return apiErr
}
