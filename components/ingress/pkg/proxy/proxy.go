// Copyright 2025 The OpenSandbox Authors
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

package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	slogger "github.com/alibaba/opensandbox/internal/logger"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/alibaba/opensandbox/ingress/pkg/activity"
	"github.com/alibaba/opensandbox/ingress/pkg/renewintent"
	"github.com/alibaba/opensandbox/ingress/pkg/routescope"
	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
	"github.com/alibaba/opensandbox/ingress/pkg/signature"
	"github.com/alibaba/opensandbox/ingress/pkg/telemetry"
	"github.com/alibaba/opensandbox/ingress/pkg/wake"
)

const (
	httpScheme           = "http"
	outcomeRoutingError  = "routing_error"
	outcomeWakeError     = "wake_error"
	outcomeUpstreamError = "upstream_error"
)

var ingressTracePropagator = propagation.TraceContext{}

// Mode selects how the target sandbox is discovered from an incoming request.
type Mode string

const (
	// ModeHeader resolves the target from the OpenSandbox-Ingress-To header or Host.
	ModeHeader Mode = "header"
	// ModeURI resolves the target from leading URI path segments.
	ModeURI Mode = "uri"
)

type Proxy struct {
	sandboxProvider      sandbox.Provider
	mode                 Mode
	renewIntentPublisher renewintent.Publisher
	activity             activity.Recorder
	waker                *wake.Waker

	secure               *signature.Verifier
	scope                *routescope.Verifier
	fastSandboxNamespace string

	httpTransport             http.RoundTripper
	grpcTransport             http.RoundTripper
	fastPathHTTPTransport     http.RoundTripper
	fastPathTransportOnce     sync.Once
	websocketClient           *http.Client
	fastPathWebSocketClient   *http.Client
	fastPathWebSocketOnce     sync.Once
	websocketMessageSizeLimit int64
	wsSessions                *wsSessionRegistry
}

func NewProxy(sandboxProvider sandbox.Provider, mode Mode, renewIntentPublisher renewintent.Publisher, secure *signature.Verifier, scope *routescope.Verifier, opts ...Option) *Proxy {
	options := proxyOptions{webSocketMessageSizeLimit: defaultWebSocketMessageSizeLimit}
	for _, opt := range opts {
		opt(&options)
	}
	if options.activity == nil {
		options.activity = activity.Noop{}
	}

	httpTransport := newHTTPTransport(options.connectObserver, options.httpConnectionPool)
	if transport, ok := httpTransport.(*http.Transport); ok {
		enableFastPathDialTimeout(transport)
	}
	grpcTransport := newGRPCTransport(options.connectObserver, options.httpConnectionPool)
	if transport, ok := grpcTransport.(*http.Transport); ok {
		enableFastPathDialTimeout(transport)
	}
	websocketClient := newObservedWebSocketHTTPClient(options.connectObserver)
	if websocketClient != nil {
		if transport, ok := websocketClient.Transport.(*http.Transport); ok {
			enableFastPathDialTimeout(transport)
		}
	}
	return &Proxy{
		sandboxProvider:           sandboxProvider,
		mode:                      mode,
		renewIntentPublisher:      renewIntentPublisher,
		activity:                  options.activity,
		waker:                     options.waker,
		secure:                    secure,
		scope:                     scope,
		fastSandboxNamespace:      options.fastSandboxNamespace,
		httpTransport:             httpTransport,
		grpcTransport:             grpcTransport,
		websocketClient:           websocketClient,
		websocketMessageSizeLimit: options.webSocketMessageSizeLimit,
		wsSessions:                newWSSessionRegistry(),
	}
}

// Shutdown drains active hijacked WebSocket sessions by sending a 1001 GoingAway
// close frame and waiting for sessions to exit within ctx's deadline.
func (p *Proxy) Shutdown(ctx context.Context) error {
	if p == nil || p.wsSessions == nil {
		return nil
	}
	return p.wsSessions.shutdown(ctx)
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Prevent net/http from closing a request body still being read by the upstream transport.
	_ = http.NewResponseController(w).EnableFullDuplex()

	start := time.Now()
	sw := &statusCapturingResponseWriter{ResponseWriter: w, statusCode: http.StatusOK, outcome: "ingress_error", http1: r.ProtoMajor == 1}
	// Full duplex disables net/http's unread-body close announcement; restore it in the writer.
	if r.Body != nil && r.ContentLength != 0 {
		body := &requestBody{ReadCloser: r.Body, size: r.ContentLength}
		r.Body = body
		sw.requestBody = body
	}
	proxyType := httpScheme
	if p.isWebSocketRequest(r) {
		proxyType = "websocket"
	}

	parentCtx := ingressTracePropagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx, span := otel.Tracer(telemetry.TracerName).Start(
		parentCtx,
		r.Method,
		oteltrace.WithSpanKind(oteltrace.SpanKindServer),
		oteltrace.WithAttributes(
			attribute.String("http.request.method", r.Method),
			attribute.String("ingress.proxy_type", proxyType),
		),
	)
	r = r.WithContext(ctx)

	telemetry.RecordRequestDelta(proxyType, 1)
	defer func() {
		telemetry.RecordRequestDelta(proxyType, -1)
		if r.Context().Err() != nil {
			sw.outcome = "canceled"
		}
		span.SetAttributes(
			attribute.Int("http.response.status_code", sw.statusCode),
			attribute.String("ingress.outcome", sw.outcome),
		)
		if sw.statusCode >= http.StatusInternalServerError {
			span.SetStatus(otelcodes.Error, http.StatusText(sw.statusCode))
		}
		span.End()
		telemetry.RecordHTTPRequest(r.Method, sw.statusCode, proxyType, sw.outcome, float64(time.Since(start))/float64(time.Millisecond))
	}()
	defer func() {
		if rcv := recover(); rcv != nil {
			// Let net/http abort broken upstream streams without injecting an error body.
			if err, ok := rcv.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				sw.outcome = "stream_aborted"
				panic(http.ErrAbortHandler)
			}
			sw.outcome = "ingress_error"

			panicErr := fmt.Sprintf("%v", rcv)
			if err, ok := rcv.(error); ok {
				panicErr = err.Error()
			}
			Logger.With(
				slogger.Field{Key: "error", Value: panicErr},
				slogger.Field{Key: "uri", Value: r.RequestURI},
				slogger.Field{Key: "host", Value: r.Host},
				slogger.Field{Key: "method", Value: r.Method},
			).Errorf("ingress: proxy causes panic")

			// Never append an error to an already-committed stream.
			if !sw.written {
				writeIngressError(sw, r, errors.New("internal proxy error"), http.StatusBadGateway)
			}
		}
	}()

	p.handle(sw, r)
}

func (p *Proxy) handle(sw *statusCapturingResponseWriter, r *http.Request) {
	host, status, err := p.getSandboxHostDefinition(r)
	if err != nil {
		sw.outcome = outcomeRoutingError
		var wakeErr *wakeGateError
		if errors.As(err, &wakeErr) {
			sw.outcome = outcomeWakeError
		}
		var detailed interface{ InternalCause() error }
		if errors.As(err, &detailed) {
			Logger.With(slogger.Field{Key: "error", Value: detailed.InternalCause()}).Errorf("ingress: provider resolution failed")
		}
		if respondWakeTimeout(sw, r, err) {
			return
		}
		if status == 0 {
			status = http.StatusBadRequest
		}
		writeIngressError(sw, r, err, status)
		return
	}

	// Skipping renewal does not suppress activity.
	if span := oteltrace.SpanFromContext(r.Context()); span.IsRecording() {
		span.SetAttributes(
			attribute.String("fast_sandbox.namespace", host.namespace),
			attribute.String("fast_sandbox.sandbox_name", host.ingressKey),
			attribute.Int("fast_sandbox.target_port", host.port),
		)
	}
	if p.activity != nil && !IsSkipActivity(r.Header) {
		p.activity.Record(host.namespace, host.ingressKey)
	}

	targetURL, code, err := p.resolveRealHost(host, r.URL)
	if err != nil {
		sw.outcome = outcomeRoutingError
		writeIngressError(sw, r, err, code)
		return
	}

	if p.renewIntentPublisher != nil && !IsAccessRenewSkip(r.Header) {
		p.renewIntentPublisher.PublishIntent(host.namespace, host.ingressKey, host.port, host.requestURI)
	}

	// Keep the client-facing URL so a stale-route replay can restore and
	// re-resolve from the original request shape.
	originalURL := *r.URL
	originalHost := r.Host

	p.applyUpstreamRequest(r, host, targetURL)

	target := sandbox.EndpointTarget{RouteKind: host.routeKind, Namespace: host.namespace, SandboxID: host.ingressKey, Port: host.port}

	Logger.With(
		slogger.Field{Key: "target", Value: targetURL.String()},
		slogger.Field{Key: "client", Value: p.getClientIP(r)},
		slogger.Field{Key: "uri", Value: r.RequestURI},
		slogger.Field{Key: "method", Value: r.Method},
	).Infof("ingress requested")

	// A cached route may be paused, migrated or superseded by a resume between
	// resolution and forwarding; a stale-route refusal is replayed once on a
	// fresh route even without wake-on-access.
	isWS := p.isWebSocketRequest(r)
	var replay *wakeReplay
	if host.routeKind == sandbox.RouteKindFastSandbox && !isWS && (p.waker != nil || (host.info != nil && host.info.FromCache)) {
		replay = newWakeReplay(p, sw, host, r, target)
	}
	if !p.serveWithDialRetry(sw, replay, r, host, target, originalURL, originalHost, targetURL, isWS) {
		return
	}
	if replay != nil && replay.intercepted.Load() {
		p.finishWakeReplay(sw, replay, r, host, target, originalURL, originalHost)
	}
}

func (p *Proxy) serveWithDialRetry(
	sw *statusCapturingResponseWriter,
	replay *wakeReplay,
	r *http.Request,
	host *sandboxHost,
	target sandbox.EndpointTarget,
	originalURL url.URL,
	originalHost string,
	targetURL *url.URL,
	isWS bool,
) bool {
	var dialRetryErr error
	var bodyTracker *bodyReadTracker
	var interceptDialRetry func(*http.Request, error) bool
	if host.routeKind == sandbox.RouteKindFastSandbox && host.info != nil && host.info.FromCache {
		if !isWS && r.Body != nil && r.Body != http.NoBody {
			bodyTracker = &bodyReadTracker{ReadCloser: r.Body}
			r.Body = bodyTracker
		}
		interceptDialRetry = func(req *http.Request, err error) bool {
			config := fastPathDialConfigFromContext(req.Context())
			if !config.isPreConnectDialFailure(err) || sw.written || req.Context().Err() != nil {
				return false
			}
			if bodyTracker != nil && bodyTracker.didRead.Load() {
				return false
			}
			dialRetryErr = err
			return true
		}
	}
	p.serveAttempt(sw, replay, r, target, host.info, interceptDialRetry)
	if bodyTracker != nil {
		r.Body = bodyTracker.ReadCloser
	}
	if dialRetryErr == nil {
		return true
	}
	return p.retryAfterPreConnectDialError(sw, replay, r, host, target, originalURL, originalHost, targetURL, isWS, dialRetryErr)
}

func (p *Proxy) finishWakeReplay(
	sw *statusCapturingResponseWriter,
	replay *wakeReplay,
	r *http.Request,
	host *sandboxHost,
	target sandbox.EndpointTarget,
	originalURL url.URL,
	originalHost string,
) {
	if replay.wakeErr != nil {
		sw.outcome = outcomeWakeError
		if errors.Is(replay.wakeErr, wake.ErrSandboxNotWakeable) {
			sw.outcome = outcomeRoutingError
		}
		if status := httpStatusForWakeErr(replay.wakeErr); status != 0 {
			writeIngressError(sw, r, replay.wakeErr, status)
		}
		return
	}

	// Replay once on a fresh route; the client has received nothing and the body is buffered.
	*r.URL = originalURL
	r.Host = originalHost
	r.Body = io.NopCloser(bytes.NewReader(replay.copied))
	endpoint, err := p.resolveEndpoint(r.Context(), target)
	if err != nil {
		sw.outcome = outcomeRoutingError
		writeIngressError(sw, r, err, providerErrHTTPStatus(err))
		return
	}
	if !sameSandboxAuthorization(host.info, endpoint) {
		// Authorized for the instance behind the old route only: answer as
		// an unreplayed refusal so the retry is authorized afresh.
		sw.outcome = outcomeRoutingError
		sw.Header().Set("Retry-After", "1")
		sw.Header().Set(RouteRefusedHeader, RouteRefusedPreForward)
		sw.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	clearUpstreamHeaders(r.Header, host.info)
	host.info = endpoint
	host.endpoint = endpoint.Endpoint
	targetURL, code, err := p.resolveRealHost(host, r.URL)
	if err != nil {
		sw.outcome = outcomeRoutingError
		writeIngressError(sw, r, err, code)
		return
	}
	p.applyUpstreamRequest(r, host, targetURL)
	p.serve(sw, r, target, host.info, sw.setOutcome, nil)
}

// bodyReadTracker detects whether attempt 1 read any bytes and suppresses
// Close so the underlying server request body stays reusable across a single
// pre-connect dial retry without relying on ReverseProxy's noopCloseReader.
type bodyReadTracker struct {
	io.ReadCloser
	didRead atomic.Bool
}

func (b *bodyReadTracker) Read(p []byte) (int, error) {
	b.didRead.Store(true)
	return b.ReadCloser.Read(p)
}

func (*bodyReadTracker) Close() error {
	return nil
}

func clearUpstreamHeaders(header http.Header, info *sandbox.EndpointInfo) {
	if info == nil {
		return
	}
	for name := range info.UpstreamHeaders {
		header.Del(name)
	}
}

// sameSandboxAuthorization reports whether a re-resolved endpoint still
// belongs to the sandbox instance and access policy the request was authorized
// against in getSandboxHostDefinition. A recreated sandbox (new UID) or changed
// secure-access settings must not receive a replay of that request.
func sameSandboxAuthorization(a, b *sandbox.EndpointInfo) bool {
	if a == nil || b == nil {
		return false
	}
	return a.SandboxUID == b.SandboxUID &&
		a.SandboxNamespace == b.SandboxNamespace &&
		a.SandboxName == b.SandboxName &&
		a.SecureAccessToken == b.SecureAccessToken &&
		a.SecureAccessKeyID == b.SecureAccessKeyID &&
		a.AccessVerificationRequired() == b.AccessVerificationRequired()
}

// sameDialAuthority reports whether two endpoints dial the same scheme+host.
// Refreshing credentials for the same unreachable host cannot recover a TCP dial failure.
func sameDialAuthority(a, b *sandbox.EndpointInfo) bool {
	if a == nil || b == nil {
		return false
	}
	if a.UpstreamURL != "" || b.UpstreamURL != "" {
		ua, errA := url.Parse(a.UpstreamURL)
		ub, errB := url.Parse(b.UpstreamURL)
		if errA != nil || errB != nil {
			return a.UpstreamURL == b.UpstreamURL
		}
		return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
	}
	return a.Endpoint == b.Endpoint
}

func (p *Proxy) serveAttempt(sw *statusCapturingResponseWriter, replay *wakeReplay, r *http.Request, target sandbox.EndpointTarget, expected *sandbox.EndpointInfo, interceptDialRetry func(*http.Request, error) bool) {
	if replay != nil {
		p.serve(replay, r, target, expected, sw.setOutcome, interceptDialRetry, replay.observeStale()) //nolint:bodyclose // httputil.ReverseProxy owns response bodies.
		return
	}
	p.serve(sw, r, target, expected, sw.setOutcome, interceptDialRetry) //nolint:bodyclose // httputil.ReverseProxy owns response bodies.
}

// retryAfterPreConnectDialError invalidates a stale cached FastPath route and
// retries the upstream forward at most once when re-resolution yields a fresh
// dial authority (or wakes a paused sandbox). Returns true when a retry attempt
// was executed.
func (p *Proxy) retryAfterPreConnectDialError(
	sw *statusCapturingResponseWriter,
	replay *wakeReplay,
	r *http.Request,
	host *sandboxHost,
	target sandbox.EndpointTarget,
	originalURL url.URL,
	originalHost string,
	failedURL *url.URL,
	isWS bool,
	dialErr error,
) bool {
	p.invalidateRoute(target, host.info)

	endpoint, woke, ok := p.resolveOrWakeForDialRetry(sw, r, target)
	if !ok {
		return false
	}
	if !woke && sameDialAuthority(host.info, endpoint) {
		p.invalidateRoute(target, endpoint)
		writePreConnectDialError(sw, r, isWS, dialErr)
		return false
	}
	if !sameSandboxAuthorization(host.info, endpoint) {
		writePreConnectDialError(sw, r, isWS, dialErr)
		return false
	}

	clearUpstreamHeaders(r.Header, host.info)
	*r.URL = originalURL
	r.Host = originalHost
	host.info = endpoint
	host.endpoint = endpoint.Endpoint
	targetURL, code, err := p.resolveRealHost(host, r.URL)
	if err != nil {
		sw.outcome = outcomeRoutingError
		writeIngressError(sw, r, err, code)
		return false
	}
	p.applyUpstreamRequest(r, host, targetURL)

	Logger.With(
		slogger.Field{Key: "failed_target", Value: failedURL.String()},
		slogger.Field{Key: "retry_target", Value: targetURL.String()},
		slogger.Field{Key: "error", Value: fmt.Sprintf("%v", dialErr)},
		slogger.Field{Key: "uri", Value: r.RequestURI},
		slogger.Field{Key: "method", Value: r.Method},
	).Infof("ingress: retrying FastPath request once after pre-connect dial error")

	p.serveAttempt(sw, replay, r, target, host.info, nil)
	return true
}

func (p *Proxy) resolveOrWakeForDialRetry(sw *statusCapturingResponseWriter, r *http.Request, target sandbox.EndpointTarget) (*sandbox.EndpointInfo, bool, bool) {
	woke := false
	endpoint, err := p.resolveEndpoint(r.Context(), target)
	if err != nil && p.waker != nil && errors.Is(err, sandbox.ErrSandboxNotReady) {
		if wakeErr := p.waker.Wake(r.Context(), target); wakeErr == nil {
			woke = true
			endpoint, err = p.resolveEndpoint(r.Context(), target)
		} else {
			p.writePreForwardWakeError(sw, r, target, wakeErr)
			return nil, false, false
		}
	}
	if err != nil {
		if r.Context().Err() != nil {
			return nil, false, false
		}
		sw.outcome = outcomeRoutingError
		writeIngressError(sw, r, err, providerErrHTTPStatus(err))
		return nil, false, false
	}
	return endpoint, woke, true
}

func (p *Proxy) writePreForwardWakeError(sw *statusCapturingResponseWriter, r *http.Request, target sandbox.EndpointTarget, wakeErr error) {
	if errors.Is(wakeErr, wake.ErrSandboxNotWakeable) {
		sw.outcome = outcomeRoutingError
		writeIngressError(sw, r, wakeErr, httpStatusForWakeErr(wakeErr))
		return
	}
	sw.outcome = outcomeWakeError
	gateErr := &wakeGateError{target: target, err: fmt.Errorf("wake sandbox: %w", wakeErr)}
	if respondWakeTimeout(sw, r, gateErr) {
		return
	}
	if status := httpStatusForWakeErr(wakeErr); status != 0 {
		writeIngressError(sw, r, gateErr, status)
	}
}

func writePreConnectDialError(sw *statusCapturingResponseWriter, r *http.Request, isWS bool, err error) {
	sw.setOutcome(outcomeUpstreamError)
	if isWS {
		Logger.With(slogger.Field{Key: "error", Value: err}).Errorf("WebSocketProxy: couldn't dial to remote backend")
		http.Error(sw, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	Logger.With(
		slogger.Field{Key: "error", Value: fmt.Sprintf("%v", err)},
		slogger.Field{Key: "uri", Value: r.RequestURI},
		slogger.Field{Key: "method", Value: r.Method},
	).Errorf("ingress: reverse proxy upstream error")
	if isGRPCRequest(r) {
		writeGRPCTrailersOnly(sw, http.StatusBadGateway, "OpenSandbox Ingress: upstream unavailable")
		return
	}
	sw.WriteHeader(http.StatusBadGateway)
}

// Rewriting must be idempotent for stale-route replay.
func (p *Proxy) applyUpstreamRequest(r *http.Request, host *sandboxHost, targetURL *url.URL) {
	rewriteRequestURL(r, targetURL)
	r.Header.Del(SandboxIngress)
	r.Header.Del(DeprecatedSandboxIngress)
	r.Header.Del(AccessRenew)
	r.Header.Del(SkipActivity)
	r.Header.Del(signature.OpenSandboxSecureAccessCanonical)
	r.Header.Del(sandbox.FastSandboxCredential)
	stripProtectedConnectionTokens(r.Header, host.info.UpstreamHeaders)
	// Replace client-supplied credentials before injecting provider-owned values.
	for name, values := range host.info.UpstreamHeaders {
		r.Header.Del(name)
		for _, value := range values {
			r.Header.Add(name, value)
		}
	}
}

// stripProtectedConnectionTokens prevents client Connection headers from naming
// provider-injected credentials or trace headers as hop-by-hop fields to strip.
func stripProtectedConnectionTokens(header http.Header, upstreamHeaders http.Header) {
	rawValues := header[hopByHopConnection]
	if len(rawValues) == 0 {
		return
	}
	isProtected := func(tok string) bool {
		if strings.EqualFold(tok, sandbox.FastSandboxCredential) ||
			strings.EqualFold(tok, "Traceparent") ||
			strings.EqualFold(tok, "Tracestate") {
			return true
		}
		for name := range upstreamHeaders {
			if strings.EqualFold(name, tok) {
				return true
			}
		}
		return false
	}
	needsRewrite := false
	for _, raw := range rawValues {
		for _, tok := range strings.Split(raw, ",") {
			if tok = strings.TrimSpace(tok); tok != "" && isProtected(tok) {
				needsRewrite = true
				break
			}
		}
		if needsRewrite {
			break
		}
	}
	if !needsRewrite {
		return
	}
	kept := make([]string, 0, len(rawValues))
	for _, raw := range rawValues {
		parts := make([]string, 0, 2)
		for _, tok := range strings.Split(raw, ",") {
			trimmed := strings.TrimSpace(tok)
			if trimmed == "" || isProtected(trimmed) {
				continue
			}
			parts = append(parts, trimmed)
		}
		if len(parts) > 0 {
			kept = append(kept, strings.Join(parts, ", "))
		}
	}
	if len(kept) == 0 {
		header.Del(hopByHopConnection)
		return
	}
	header[hopByHopConnection] = kept
}

//nolint:bodyclose // HTTP and WebSocket proxies own upstream response bodies.
func (p *Proxy) serve(w http.ResponseWriter, r *http.Request, target sandbox.EndpointTarget, expected *sandbox.EndpointInfo, recordOutcome func(string), interceptDialRetry func(*http.Request, error) bool, extraResponseObservers ...func(*http.Response)) {
	recordOutcome("ingress_error")
	errorObserver := p.upstreamErrorObserver(target, expected)
	observeError := func(err error) {
		recordOutcome(outcomeUpstreamError)
		if errorObserver != nil {
			errorObserver(err)
		}
	}
	observeResponse := func(response *http.Response) {
		recordOutcome("upstream_response")
		if target.RouteKind == sandbox.RouteKindFastSandbox && response.StatusCode >= http.StatusBadRequest && sandbox.IsStaleFastPathResponse(response.Header) {
			recordOutcome(outcomeRoutingError)
		}
	}
	transport := p.httpTransport
	websocketClient := p.websocketClient
	if target.RouteKind == sandbox.RouteKindFastSandbox {
		config := &fastPathDialConfig{timeout: fastPathDialTimeout, onError: errorObserver}
		r = r.WithContext(withFastPathDialConfig(r.Context(), config))
		if websocketClient == nil && p.isWebSocketRequest(r) {
			p.fastPathWebSocketOnce.Do(func() {
				p.fastPathWebSocketClient = &http.Client{Transport: cloneFastPathTransport(http.DefaultTransport)}
			})
			websocketClient = p.fastPathWebSocketClient
		}
		if transport == nil && !p.isWebSocketRequest(r) {
			p.fastPathTransportOnce.Do(func() {
				p.fastPathHTTPTransport = cloneFastPathTransport(http.DefaultTransport)
			})
			transport = p.fastPathHTTPTransport
		}
	}
	if p.isWebSocketRequest(r) {
		if r.URL == nil {
			http.Error(w, "invalid request URL", http.StatusBadRequest)
			return
		}

		switch r.URL.Scheme {
		case httpScheme:
			r.URL.Scheme = "ws"
		case "https":
			r.URL.Scheme = "wss"
		case "":
			if r.TLS != nil {
				r.URL.Scheme = "wss"
			} else {
				r.URL.Scheme = "ws"
			}
		}
		responseObserver := p.upstreamResponseObserver(target, expected)
		websocketProxy := newWebSocketProxy(r.URL, func(response *http.Response) {
			observeResponse(response)
			if responseObserver != nil {
				responseObserver(response)
			}
		})
		websocketProxy.errorObserver = observeError
		websocketProxy.outcomeObserver = recordOutcome
		websocketProxy.interceptDialRetry = interceptDialRetry
		websocketProxy.httpClient = websocketClient
		websocketProxy.messageSizeLimit = p.websocketMessageSizeLimit
		websocketProxy.sessions = p.wsSessions
		websocketProxy.ServeHTTP(w, r)
	} else {
		if r.URL.Scheme == "" {
			if r.TLS != nil {
				r.URL.Scheme = "https"
			} else {
				r.URL.Scheme = httpScheme
			}
		}
		observers := []func(*http.Response){observeResponse, stripWakeMarkerObserver()}
		observers = append(observers, extraResponseObservers...)
		observers = append(observers, p.upstreamResponseObserver(target, expected))
		proxy := &httpProxy{
			responseObservers:  observers,
			errorObserver:      observeError,
			transport:          p.requestTransport(r, transport),
			interceptDialRetry: interceptDialRetry,
		}
		proxy.ServeHTTP(w, r)
	}
}

// requestTransport picks the upstream transport for r: native gRPC needs the
// HTTP/2 transport, everything else keeps the transport serve selected.
func (p *Proxy) requestTransport(r *http.Request, transport http.RoundTripper) http.RoundTripper {
	if isGRPCRequest(r) && p.grpcTransport != nil {
		return p.grpcTransport
	}
	return transport
}

func (p *Proxy) upstreamResponseObserver(target sandbox.EndpointTarget, expected *sandbox.EndpointInfo) func(*http.Response) {
	if target.RouteKind != sandbox.RouteKindFastSandbox {
		return nil
	}
	return func(response *http.Response) {
		stale := sandbox.IsStaleFastPathResponse(response.Header)
		if response.StatusCode < http.StatusBadRequest || (!stale && !sandbox.IsTransientFastPathUpstreamResponse(response.Header)) {
			return
		}
		if stale {
			p.invalidateRoute(target, expected)
		}
		if response.Body != nil {
			_ = response.Body.Close()
		}
		response.Body = http.NoBody
		response.ContentLength = 0
		for name := range response.Header {
			delete(response.Header, name)
		}
		response.Trailer = nil
		response.StatusCode = http.StatusServiceUnavailable
		response.Status = fmt.Sprintf("%d %s", http.StatusServiceUnavailable, http.StatusText(http.StatusServiceUnavailable))
		response.Header.Set("Retry-After", "1")
		if stale {
			response.Header.Set(RouteRefusedHeader, RouteRefusedPreForward)
		}
	}
}

func (p *Proxy) upstreamErrorObserver(target sandbox.EndpointTarget, expected *sandbox.EndpointInfo) func(error) {
	if target.RouteKind != sandbox.RouteKindFastSandbox {
		return nil
	}
	_, ok := p.sandboxProvider.(sandbox.EndpointInvalidator)
	if !ok {
		return nil
	}
	return func(error) {
		p.invalidateRoute(target, expected)
	}
}

func (p *Proxy) invalidateRoute(target sandbox.EndpointTarget, expected *sandbox.EndpointInfo) {
	if expected != nil {
		if conditional, ok := p.sandboxProvider.(sandbox.ConditionalEndpointInvalidator); ok {
			conditional.InvalidateIfCurrent(target, *expected)
			return
		}
	}
	if invalidator, ok := p.sandboxProvider.(sandbox.EndpointInvalidator); ok {
		invalidator.Invalidate(target)
	}
}

// Accept RFC 6455 GET upgrades, not RFC 8441 Extended CONNECT.
func (p *Proxy) isWebSocketRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	if !strings.EqualFold(r.Header.Get(hopByHopUpgrade), "websocket") {
		return false
	}
	return connectionHasToken(r, "upgrade")
}

// Connection headers carry comma-separated tokens (RFC 7230 §6.1).
func connectionHasToken(r *http.Request, token string) bool {
	for _, v := range r.Header.Values(hopByHopConnection) {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), token) {
				return true
			}
		}
	}
	return false
}

func (p *Proxy) getClientIP(r *http.Request) string {
	if xff := r.Header.Get(xForwardedFor); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		if first = strings.TrimSpace(first); first != "" {
			return first
		}
	}
	if realIP := r.Header.Get(xRealIP); realIP != "" {
		return realIP
	}
	clientIP, _, _ := net.SplitHostPort(r.RemoteAddr)
	return clientIP
}
