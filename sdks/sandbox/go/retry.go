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
	"errors"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// RetryConfig controls automatic retry behavior for transient errors.
// A zero-value config disables retries.
type RetryConfig struct {
	// MaxRetries is the maximum number of retry attempts after the initial
	// request. 0 means no retries (only the original attempt).
	MaxRetries int

	// InitialBackoff is the delay before the first retry.
	InitialBackoff time.Duration

	// MaxBackoff caps the delay between retries. Zero means no cap.
	MaxBackoff time.Duration

	// Multiplier scales the backoff after each retry attempt. Values less
	// than or equal to zero, or non-finite values, are treated as 1 (constant
	// backoff).
	Multiplier float64

	// Jitter adds randomness to avoid thundering herd. Expressed as a
	// fraction of the computed delay: 0.0 = no jitter, 0.25 = +/-25%.
	// Non-positive or non-finite values disable jitter, and jittered delays
	// are clamped to be non-negative.
	Jitter float64

	// RetryableStatusCodes optionally overrides which HTTP status codes are
	// treated as transient for idempotent requests (GET, HEAD, PUT, DELETE,
	// and OPTIONS). When empty, SDK defaults are used (429, 502, 503, 504).
	RetryableStatusCodes []int

	// RetryableStatusCodesNonIdempotent lists HTTP status codes that may be
	// retried for POST and PATCH requests. It is empty by default because a
	// repeated write can duplicate its side effects. Set this only when the
	// operation is idempotent at the application layer or duplicate execution
	// is acceptable.
	RetryableStatusCodesNonIdempotent []int

	// WakeRetryEnabled controls automatic retry of gateway wake-timeout
	// responses (OSEP-0024): a 503 carrying the "OpenSandbox-Wake: expired"
	// marker proves the request was never forwarded, so the original request
	// is resent for any method after waiting per Retry-After. Bare 503
	// responses are never affected by this knob. A nil pointer means
	// enabled — hand-built configs keep the contract unless they opt out
	// explicitly via WakeRetryDisabled(). Wake retry requires WithRetry to
	// be configured.
	WakeRetryEnabled *bool

	// WakeMaxAttempts is the maximum number of marked wake-timeout responses
	// consumed before the wake retry gives up with a SandboxWakeTimeoutError.
	// Zero falls back to DefaultWakeMaxAttempts.
	WakeMaxAttempts int

	// WakeOverallDeadline is the wall-clock cap spanning all wake cycles of
	// one logical request: waits, retries, and request time. Wake retries
	// never reset it; a next Retry-After that does not fit the remaining
	// budget ends the wake retry with a SandboxWakeTimeoutError. Zero falls
	// back to DefaultWakeOverallDeadline; a negative value removes the time
	// bound (the attempt count still applies).
	WakeOverallDeadline time.Duration
}

// DefaultWakeMaxAttempts is the default wake-retry attempt budget.
const DefaultWakeMaxAttempts = 5

// DefaultWakeOverallDeadline is the default wall-clock cap spanning all wake
// cycles of one logical request.
const DefaultWakeOverallDeadline = 60 * time.Second

// WakeRetryDisabled returns a pointer to false, for callers opting out of
// the wake retry contract on a hand-built RetryConfig. nil (the zero-value
// pointer) means enabled.
func WakeRetryDisabled() *bool {
	f := false
	return &f
}

// wakeEnabled reports the effective wake switch for a config.
func (r *RetryConfig) wakeEnabled() bool {
	return r.WakeRetryEnabled == nil || *r.WakeRetryEnabled
}

// wakeMarkerHeader is the gateway-owned OSEP-0024 marker header. The gateway
// strips it from every upstream response, so its presence on a 503 proves
// gateway origin: the request was parked and never forwarded, which is what
// makes any-method retry safe.
const wakeMarkerHeader = "OpenSandbox-Wake"

// wakeMarkerExpired is the marked value of wakeMarkerHeader.
const wakeMarkerExpired = "expired"

// retryAfterCap is a fixed operational ceiling for server-supplied
// Retry-After waits. Not configurable: ignoring a server's back-pressure
// signal is never a safe default, and the 60s guard only defends against a
// pathological header.
const retryAfterCap = 60 * time.Second

// wakeDefaultRetryAfter is the fallback wait when a marked response arrives
// without a usable Retry-After header; the gateway emits Retry-After: 1.
const wakeDefaultRetryAfter = time.Second

// DefaultRetryConfig returns a retry configuration suitable for most SDK
// consumers: 5 retries, 200ms initial backoff, 2x multiplier, 30s cap.
func DefaultRetryConfig() RetryConfig {
	return RetryConfig{
		MaxRetries:     5,
		InitialBackoff: 200 * time.Millisecond, // short initial backoff for transient failures under high concurrency
		MaxBackoff:     30 * time.Second,
		Multiplier:     2.0,
		Jitter:         0.25,
		RetryableStatusCodes: []int{
			http.StatusTooManyRequests,     // 429
			http.StatusBadGateway,          // 502
			http.StatusServiceUnavailable,  // 503
			http.StatusGatewayTimeout,      // 504
			http.StatusInternalServerError, // 500
		},
		WakeRetryEnabled:    nil, // enabled by default
		WakeMaxAttempts:     DefaultWakeMaxAttempts,
		WakeOverallDeadline: DefaultWakeOverallDeadline,
	}
}

// WithRetry enables automatic retry with exponential backoff for transient
// errors and network failures. Idempotent requests retry 429/502/503/504 by
// default; override RetryConfig.RetryableStatusCodes to customize. POST and
// PATCH retry only transport failures provably raised before any request bytes
// are sent (dial, proxy-connect, and TLS-handshake failures), unless
// RetryConfig.RetryableStatusCodesNonIdempotent opts into specific status
// codes.
func WithRetry(cfg RetryConfig) Option {
	return func(c *Client) {
		c.retry = &cfg
	}
}

// IsTransient reports whether the API error represents a transient server
// condition that may succeed on retry.
func (e *APIError) IsTransient() bool {
	return isTransientStatus(e.StatusCode)
}

// isTransientStatus classifies HTTP status codes.
//
//	Retryable: 429 (rate limit), 502, 503, 504 (infrastructure).
//	Permanent: everything else (400, 401, 403, 404, 409, 422, ...).
func isTransientStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func isIdempotentMethod(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete, http.MethodOptions:
		return true
	default:
		return false
	}
}

func (r *RetryConfig) isRetryableStatus(method string, code int) bool {
	if !isIdempotentMethod(method) {
		for _, c := range r.RetryableStatusCodesNonIdempotent {
			if c == code {
				return true
			}
		}
		return false
	}

	codes := r.RetryableStatusCodes
	if len(codes) == 0 {
		return isTransientStatus(code)
	}
	for _, c := range codes {
		if c == code {
			return true
		}
	}
	return false
}

// requestSentError marks a transport failure after request bytes were written
// or a response was observed, including failures on a redirect hop. It keeps a
// later dial failure from being mistaken for a pre-send failure of the whole
// call.
type requestSentError struct{ err error }

func (e *requestSentError) Error() string { return e.err.Error() }
func (e *requestSentError) Unwrap() error { return e.err }

// preSendError marks a transport failure proven to have happened before any
// request bytes were written, such as a TLS handshake failure.
type preSendError struct{ err error }

func (e *preSendError) Error() string { return e.err.Error() }
func (e *preSendError) Unwrap() error { return e.err }

// isPreSendError reports whether err proves that no request bytes reached the
// server. Go surfaces dial failures (including DNS and TCP connect failures)
// and proxy CONNECT failures as *net.OpError; OSEP-0017 requires classifying
// those as safe to retry for any method.
func isPreSendError(err error) bool {
	var sentErr *requestSentError
	if errors.As(err, &sentErr) {
		return false
	}
	var preSendErr *preSendError
	if errors.As(err, &preSendErr) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && (opErr.Op == "dial" || opErr.Op == "proxyconnect")
}

// isTransientErrorForMethod checks whether err should trigger a generic retry
// for method. Status-code retries are method-specific, pre-send transport
// failures are safe for every method, and ambiguous transport failures are
// retried only for idempotent methods.
func isTransientErrorForMethod(err error, cfg *RetryConfig, method string) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if cfg != nil {
			return cfg.isRetryableStatus(method, apiErr.StatusCode)
		}
		return isIdempotentMethod(method) && apiErr.IsTransient()
	}
	if isPreSendError(err) {
		return true
	}
	if !isIdempotentMethod(method) {
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

// backoff computes the delay for attempt n (0-indexed) with optional jitter.
func (r *RetryConfig) backoff(attempt int) time.Duration {
	if r.InitialBackoff <= 0 {
		return 0
	}
	// Zero, negative, or non-finite Multipliers fall back to constant backoff
	// so NaN never converts to math.MinInt64 and +Inf does not stall uncapped retries.
	multiplier := r.Multiplier
	if multiplier <= 0 || math.IsNaN(multiplier) || math.IsInf(multiplier, 0) {
		multiplier = 1
	}
	delay := float64(r.InitialBackoff) * math.Pow(multiplier, float64(attempt))
	// An unset MaxBackoff still saturates at the largest Duration, which also
	// keeps an infinite delay from turning into NaN under jitter.
	maxDelay := float64(math.MaxInt64)
	if r.MaxBackoff > 0 {
		maxDelay = float64(r.MaxBackoff)
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	if r.Jitter > 0 && !math.IsInf(r.Jitter, 1) {
		// Apply jitter multiplicatively to avoid Inf - Inf cancellation on large values.
		factor := 1 + (rand.Float64()*2-1)*r.Jitter
		if factor <= 0 {
			return 0
		}
		delay *= factor
	}
	// Converting NaN or a float at/above 2^63 to Duration wraps to a negative value.
	if math.IsNaN(delay) || delay <= 0 {
		return 0
	}
	if delay >= float64(math.MaxInt64) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(delay)
}

// retryDelay returns the backoff duration, respecting Retry-After (capped at
// retryAfterCap) if present.
func retryDelay(cfg *RetryConfig, attempt int, err error) time.Duration {
	computed := cfg.backoff(attempt)

	var apiErr *APIError
	if errors.As(err, &apiErr) {
		wait := apiErr.RetryAfter
		if wait > retryAfterCap {
			wait = retryAfterCap
		}
		if wait > computed {
			return wait
		}
	}
	return computed
}

// parseRetryAfter extracts the Retry-After header value as a duration.
// Returns 0 if the header is absent or unparseable.
func parseRetryAfter(resp *http.Response) time.Duration {
	if resp == nil {
		return 0
	}
	if d, ok := parseRetryAfterValue(resp.Header.Get("Retry-After")); ok {
		return d
	}
	return 0
}

// parseRetryAfterValue parses a raw Retry-After value (delta-seconds or
// HTTP-date). ok is true only when the header is present and parseable;
// an explicit "0" (or a past date) yields (0, true).
func parseRetryAfterValue(val string) (time.Duration, bool) {
	if val == "" {
		return 0, false
	}
	number := strings.TrimSpace(val)
	secs, err := strconv.ParseInt(number, 10, 64)
	// ParseInt can report overflow before examining trailing non-digits.
	if errors.Is(err, strconv.ErrRange) {
		digits := strings.TrimLeft(number, "+-")
		if strings.Trim(digits, "0123456789") != "" {
			return 0, false
		}
		err = nil // ParseInt has already clamped the value to an int64 bound.
	}
	if err == nil {
		if secs < 0 {
			return 0, true
		}
		if secs > math.MaxInt64/int64(time.Second) {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(val); err == nil {
		if d := time.Until(t); d < 0 {
			return 0, true
		} else {
			return d, true
		}
	}
	return 0, false
}

// retrySleep waits for d or until ctx is cancelled.
func retrySleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// withRetry executes an idempotent operation, retrying on transient errors per
// the client's RetryConfig. Callers issuing POST or PATCH must use
// withRetryMethod so that method-aware retry safety applies.
//
// The OSEP-0024 wake contract is enforced on top of the generic policy: a
// marked wake-timeout error (503 + "OpenSandbox-Wake: expired") is retried
// for any method — request bodies are re-marshaled per attempt, so replay is
// always safe — under its own attempt count and wall-clock budget. Bare 503
// responses follow the generic rules untouched.
//
// fn must issue its request with the context it receives: after a marked wake
// response it is bounded by the remaining wake budget.
func (c *Client) withRetry(ctx context.Context, fn func(context.Context) error) error {
	return c.withRetryMethod(ctx, http.MethodGet, fn)
}

// withRetryMethod executes fn with the generic retry policy tailored to method.
func (c *Client) withRetryMethod(ctx context.Context, method string, fn func(context.Context) error) error {
	return c.withRetryWake(ctx, method, fn)
}

// withRetryWake applies the generic policy together with the OSEP-0024 wake
// contract.
func (c *Client) withRetryWake(ctx context.Context, method string, fn func(context.Context) error) error {
	return c.retryLoop(ctx, method, true, fn)
}

// withWakeRetry applies only the OSEP-0024 wake contract, never the generic
// policy. The marked wake-timeout 503 proves the gateway parked the request and
// never forwarded it, so replaying it cannot execute anything twice and is safe
// even for a streaming POST bootstrap. Every other failure, including a bare
// 503, is returned to the caller unwrapped (OSEP-0017).
func (c *Client) withWakeRetry(ctx context.Context, method string, fn func(context.Context) error) error {
	return c.retryLoop(ctx, method, false, fn)
}

// retryLoop is the shared retry engine. generic controls whether transient
// failures other than a marked wake timeout are retried according to method.
func (c *Client) retryLoop(ctx context.Context, method string, generic bool, fn func(context.Context) error) error {
	if c.retry == nil || (c.retry.MaxRetries == 0 && !c.retry.wakeEnabled()) {
		return fn(ctx)
	}

	wakeMaxAttempts := c.retry.WakeMaxAttempts
	if wakeMaxAttempts <= 0 {
		wakeMaxAttempts = DefaultWakeMaxAttempts
	}
	var wakeDeadline time.Duration
	switch {
	case c.retry.WakeOverallDeadline < 0:
		wakeDeadline = -1 // unbounded
	case c.retry.WakeOverallDeadline == 0:
		wakeDeadline = DefaultWakeOverallDeadline
	default:
		wakeDeadline = c.retry.WakeOverallDeadline
	}

	var lastErr error
	var lastWakeErr *APIError
	var wakeAttempts int
	retriesUsed := 0
	started := time.Now()
	for {
		// Once a marked wake response started the wake phase, every further
		// attempt's wait for response headers is bounded by the remaining
		// overall budget, not only the waits between attempts.
		if wakeAttempts > 0 && wakeDeadline >= 0 {
			// A wait or scheduler delay may have spent the rest of the budget.
			remaining := wakeDeadline - time.Since(started)
			if remaining <= 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				var apiErr *APIError
				if !errors.As(lastErr, &apiErr) || !apiErr.WakeExpired {
					// An ordinary failure may have reached the sandbox. Keep it
					// rather than claiming the request was never forwarded.
					return lastErr
				}
				return &SandboxWakeTimeoutError{
					Attempts: wakeAttempts,
					Waited:   time.Since(started),
					LastErr:  lastWakeErr,
				}
			}
			attemptCtx, attempt := startWakeAttempt(ctx, remaining)
			lastErr = fn(attemptCtx)
			if attempt.finish(lastErr == nil) && lastErr != nil && ctx.Err() == nil {
				// The attempt may already have reached the sandbox, so this is
				// not a SandboxWakeTimeoutError and must not be replayed.
				return &wakeBudgetExceededError{
					Attempts: wakeAttempts,
					Waited:   time.Since(started),
					Deadline: wakeDeadline,
				}
			}
		} else {
			lastErr = fn(ctx)
		}
		if lastErr == nil {
			return nil
		}

		var apiErr *APIError
		if c.retry.wakeEnabled() && errors.As(lastErr, &apiErr) && apiErr.WakeExpired {
			wakeAttempts++
			lastWakeErr = apiErr
			elapsed := time.Since(started)
			// An explicit Retry-After of 0 means retry immediately; only a
			// missing or unparseable header falls back to the 1s default.
			wait := wakeDefaultRetryAfter
			if apiErr.RetryAfterPresent {
				wait = apiErr.RetryAfter
			}
			if wait > retryAfterCap {
				wait = retryAfterCap
			}
			// Budget checks bound retries, not a committed resume: the
			// server-side restore is never canceled by giving up here.
			exhausted := wakeAttempts >= wakeMaxAttempts
			if !exhausted && wakeDeadline >= 0 && wait > wakeDeadline-elapsed {
				exhausted = true
			}
			if exhausted {
				return &SandboxWakeTimeoutError{
					Attempts: wakeAttempts,
					Waited:   elapsed,
					LastErr:  apiErr,
				}
			}
			if err := retrySleep(ctx, wait); err != nil {
				return err
			}
			continue
		}

		if !generic || !isTransientErrorForMethod(lastErr, c.retry, method) {
			return lastErr
		}
		if retriesUsed >= c.retry.MaxRetries {
			return lastErr
		}
		retriesUsed++
		delay := retryDelay(c.retry, retriesUsed-1, lastErr)
		if wakeAttempts > 0 && wakeDeadline >= 0 && delay >= wakeDeadline-time.Since(started) {
			if err := ctx.Err(); err != nil {
				return err
			}
			// Do not sleep past the wake budget or shorten server back-pressure
			// to squeeze in another request. Preserve the last ordinary failure.
			return lastErr
		}
		if err := retrySleep(ctx, delay); err != nil {
			return err
		}
	}
}

// wakeBudgetExceededError is returned when the overall wake budget expires
// while an attempt sent after a marked wake response is still waiting for
// response headers. Unlike SandboxWakeTimeoutError it does not prove the
// request was never forwarded.
type wakeBudgetExceededError struct {
	Attempts int
	Waited   time.Duration
	Deadline time.Duration
}

func (e *wakeBudgetExceededError) Error() string {
	return fmt.Sprintf(
		"opensandbox: wake overall deadline %s exceeded after %d marked wake attempt(s) and %s while waiting for a response; the request may have reached the sandbox",
		e.Deadline, e.Attempts, e.Waited,
	)
}

func (e *wakeBudgetExceededError) Unwrap() error { return context.DeadlineExceeded }

// Wake attempt states: the remaining budget either expires before the final
// response headers or the headers arrive first and the budget stops applying.
const (
	wakeAttemptPending int32 = iota
	wakeAttemptResponded
	wakeAttemptExpired
)

type wakeAttemptKey struct{}

// wakeAttempt bounds one attempt's wait for response headers by the remaining
// wake budget. The established response, notably an SSE stream or a download
// body, is not bounded by it.
type wakeAttempt struct {
	state  atomic.Int32
	timer  *time.Timer
	cancel context.CancelFunc
	kept   atomic.Bool
}

// startWakeAttempt derives the context of an attempt that must receive its
// response headers within remaining. An earlier caller deadline still applies.
func startWakeAttempt(ctx context.Context, remaining time.Duration) (context.Context, *wakeAttempt) {
	attemptCtx, cancel := context.WithCancel(ctx)
	a := &wakeAttempt{cancel: cancel}
	a.timer = time.AfterFunc(remaining, func() {
		if a.state.CompareAndSwap(wakeAttemptPending, wakeAttemptExpired) {
			cancel()
		}
	})
	return context.WithValue(attemptCtx, wakeAttemptKey{}, a), a
}

// doAttempt sends req with client. When req carries a bounded wake attempt,
// the wake budget stops applying once Do has returned the final response
// headers; a response that lost the race against the budget is discarded.
// The first response byte is not enough: the peer may stall mid-headers, or
// the byte may belong to a redirect hop.
func doAttempt(client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	a, _ := req.Context().Value(wakeAttemptKey{}).(*wakeAttempt)
	if a == nil {
		return resp, nil
	}
	if a.state.CompareAndSwap(wakeAttemptPending, wakeAttemptResponded) {
		a.timer.Stop()
		return resp, nil
	}
	// A fresh-connection replay in doRequestCapture re-sends on the same
	// attempt context after its headers already arrived once; the budget no
	// longer applies to it.
	if a.state.Load() == wakeAttemptResponded {
		return resp, nil
	}
	_ = resp.Body.Close()
	return nil, context.DeadlineExceeded
}

// finish releases the attempt context unless a successful attempt handed it
// to a response body via keepAttemptBody, and reports whether the wake budget
// expired before the response arrived.
func (a *wakeAttempt) finish(succeeded bool) bool {
	a.timer.Stop()
	if !succeeded || !a.kept.Load() {
		a.cancel()
	}
	return a.state.Load() == wakeAttemptExpired
}

// keepAttemptBody ties the attempt context's lifetime to body for responses
// read after the retry loop returns. Without a bounded wake attempt in ctx it
// returns body unchanged.
func keepAttemptBody(ctx context.Context, body io.ReadCloser) io.ReadCloser {
	a, _ := ctx.Value(wakeAttemptKey{}).(*wakeAttempt)
	if a == nil {
		return body
	}
	a.kept.Store(true)
	return &cancelOnCloseBody{ReadCloser: body, cancel: a.cancel}
}

// cancelOnCloseBody releases the request context once the body is closed.
type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}
