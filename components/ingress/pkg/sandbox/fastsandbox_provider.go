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

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	fastpathv2 "github.com/alibaba/opensandbox/ingress/pkg/fastpath/v2"
)

const (
	// Reserved component ports inside a sandbox.
	ExecdPort  = 44772
	EgressPort = 18080

	// FastPath proxy response headers.
	FastSandboxCredential = "X-Fast-Sandbox-Route-Credential"
	FastSandboxProxyError = "X-Fast-Sandbox-Proxy-Error"

	// Proxy-error values marking a stale or otherwise unusable cached route.
	fastSandboxStaleRoute     = "stale_route"
	fastSandboxCredentialFail = "credential_rejected"
	fastSandboxRouteMissing   = "route_unavailable"
	fastSandboxUpstreamFailed = "upstream_unavailable"

	// Connection and cache maintenance timings.
	fastPathConnectTimeout  = 5 * time.Second
	routeCacheSweepInterval = time.Minute
)

// FastPathResolver is the FastPath v2 route-resolution RPC surface the
// provider uses. It is the generated client in production and a fake in
// tests.
type FastPathResolver interface {
	ResolveEndpoint(context.Context, *fastpathv2.ResolveEndpointRequest, ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error)
}

// FastPathLifecycle is the FastPath v2 lifecycle RPC surface used by
// wake-on-access (OSEP-0024): state probing and resume. It is deliberately
// separate from route resolution so deployments can inject an alternative
// implementation of the lifecycle RPCs without touching the routing path.
type FastPathLifecycle interface {
	GetSandbox(context.Context, *fastpathv2.GetSandboxRequest, ...grpc.CallOption) (*fastpathv2.GetSandboxResponse, error)
	ResumeSandbox(context.Context, *fastpathv2.ResumeSandboxRequest, ...grpc.CallOption) (*fastpathv2.ResumeSandboxResponse, error)
}

type fastPathResolutionError struct {
	public error
	cause  error
}

func (e *fastPathResolutionError) Error() string        { return e.public.Error() }
func (e *fastPathResolutionError) Unwrap() error        { return e.public }
func (e *fastPathResolutionError) InternalCause() error { return e.cause }

type routeIdentity struct {
	upstreamURL string
	credential  string
}

func routeIdentityOf(info EndpointInfo) routeIdentity {
	return routeIdentity{
		upstreamURL: info.UpstreamURL,
		credential:  info.UpstreamHeaders.Get(FastSandboxCredential),
	}
}

type resolveFlight struct {
	done              chan struct{}
	cancel            context.CancelFunc
	waiters           int
	doneClosed        bool
	invalidated       bool
	invalidatedRoutes []routeIdentity
	info              *EndpointInfo
	err               error
}

func (f *resolveFlight) markRouteInvalidated(route routeIdentity) {
	for _, existing := range f.invalidatedRoutes {
		if existing == route {
			return
		}
	}
	f.invalidatedRoutes = append(f.invalidatedRoutes, route)
}

func (f *resolveFlight) isRouteInvalidated(info *EndpointInfo) bool {
	if len(f.invalidatedRoutes) == 0 {
		return false
	}
	route := routeIdentityOf(*info)
	for _, existing := range f.invalidatedRoutes {
		if existing == route {
			return true
		}
	}
	return false
}

type FastSandboxProvider struct {
	resolver     FastPathResolver
	lifecycleRPC FastPathLifecycle
	connection   *grpc.ClientConn
	tokens       *fastPathTokenSource
	waitTimeout  time.Duration
	accessMode   fastpathv2.EndpointAccessMode
	now          func() time.Time

	mu       sync.RWMutex
	cache    map[EndpointTarget]EndpointInfo
	inflight map[EndpointTarget]*resolveFlight
}

func NewFastSandboxProvider(endpoint string, waitTimeout time.Duration, accessMode string, auth FastPathAuthConfig) (*FastSandboxProvider, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return nil, errors.New("FastPath endpoint is required")
	}
	if waitTimeout > 5*time.Minute {
		return nil, errors.New("FastPath wait timeout cannot exceed five minutes")
	}
	parsedAccessMode, err := parseFastPathAccessMode(accessMode)
	if err != nil {
		return nil, err
	}
	var conn *grpc.ClientConn
	var tokens *fastPathTokenSource
	if auth.Disabled {
		conn, err = grpc.NewClient(
			endpoint,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithUnaryInterceptor(fastPathTracingUnaryInterceptor),
		)
	} else {
		tokens, err = newFastPathTokenSource(auth)
		if err != nil {
			return nil, err
		}
		transport, tlsErr := newFastPathTLS(auth.CAFile, auth.ServerName)
		if tlsErr != nil {
			return nil, tlsErr
		}
		conn, err = grpc.NewClient(
			endpoint,
			grpc.WithTransportCredentials(transport),
			grpc.WithPerRPCCredentials(tokens),
			grpc.WithUnaryInterceptor(fastPathTracingUnaryInterceptor),
		)
	}
	if err != nil {
		return nil, fmt.Errorf("create FastPath client: %w", err)
	}
	provider := NewFastSandboxProviderWithResolver(fastpathv2.NewFastPathServiceClient(conn), waitTimeout, parsedAccessMode)
	provider.connection = conn
	provider.tokens = tokens
	return provider, nil
}

func NewFastSandboxProviderWithResolver(resolver FastPathResolver, waitTimeout time.Duration, accessMode fastpathv2.EndpointAccessMode) *FastSandboxProvider {
	// The generated FastPath client satisfies both surfaces; fakes that
	// only resolve routes leave the lifecycle RPCs unconfigured.
	var lifecycle FastPathLifecycle
	if lifecycleRPC, ok := resolver.(FastPathLifecycle); ok {
		lifecycle = lifecycleRPC
	}
	return newFastSandboxProvider(resolver, lifecycle, waitTimeout, accessMode)
}

// NewFastSandboxProviderWithLifecycle injects an explicit lifecycle RPC
// implementation (for example an internal variant of GetSandbox and
// ResumeSandbox) while keeping the stock route resolver. A nil lifecycle is
// rejected: explicit injection with nothing behind it is a caller bug, and
// surfacing it at construction beats a per-request not-ready 503.
func NewFastSandboxProviderWithLifecycle(resolver FastPathResolver, lifecycle FastPathLifecycle, waitTimeout time.Duration, accessMode fastpathv2.EndpointAccessMode) (*FastSandboxProvider, error) {
	if lifecycle == nil {
		return nil, errors.New("FastSandbox provider: explicit lifecycle must not be nil; use NewFastSandboxProviderWithResolver for resolver-only routing")
	}
	return newFastSandboxProvider(resolver, lifecycle, waitTimeout, accessMode), nil
}

func newFastSandboxProvider(resolver FastPathResolver, lifecycle FastPathLifecycle, waitTimeout time.Duration, accessMode fastpathv2.EndpointAccessMode) *FastSandboxProvider {
	if waitTimeout <= 0 {
		waitTimeout = 2 * time.Second
	}
	return &FastSandboxProvider{
		resolver:     resolver,
		lifecycleRPC: lifecycle,
		waitTimeout:  waitTimeout,
		accessMode:   accessMode,
		now:          time.Now,
		cache:        make(map[EndpointTarget]EndpointInfo),
		inflight:     make(map[EndpointTarget]*resolveFlight),
	}
}

func parseFastPathAccessMode(value string) (fastpathv2.EndpointAccessMode, error) {
	switch strings.TrimSpace(value) {
	case "central-proxy":
		return fastpathv2.EndpointAccessMode_CENTRAL_PROXY, nil
	case "direct-fastlet-proxy":
		return fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY, nil
	default:
		return 0, fmt.Errorf("unsupported FastPath access mode %q", value)
	}
}

func (p *FastSandboxProvider) Start(ctx context.Context) error {
	if p.resolver == nil {
		return errors.New("FastPath resolver is required")
	}
	if p.connection != nil {
		connectCtx, cancel := context.WithTimeout(ctx, fastPathConnectTimeout)
		defer cancel()
		if err := waitForFastPathReady(connectCtx, p.connection); err != nil {
			_ = p.connection.Close()
			return fmt.Errorf("connect to FastPath: %w", err)
		}
		if p.tokens != nil {
			preflightCtx, preflightCancel := context.WithTimeout(ctx, fastPathConnectTimeout)
			defer preflightCancel()
			if _, err := p.tokens.GetRequestMetadata(preflightCtx); err != nil {
				_ = p.connection.Close()
				return fmt.Errorf("FastPath caller credential preflight: %w", err)
			}
		}
		go func() {
			<-ctx.Done()
			_ = p.connection.Close()
		}()
	}
	go p.runCacheJanitor(ctx)
	return nil
}

func waitForFastPathReady(ctx context.Context, connection *grpc.ClientConn) error {
	connection.Connect()
	for {
		state := connection.GetState()
		switch state {
		case connectivity.Ready:
			return nil
		case connectivity.Shutdown:
			return errors.New("gRPC channel shut down before becoming ready")
		case connectivity.Idle:
			connection.Connect()
		}
		if !connection.WaitForStateChange(ctx, state) {
			return fmt.Errorf("FastPath channel stuck in state %s: %w", state, ctx.Err())
		}
	}
}

func (p *FastSandboxProvider) runCacheJanitor(ctx context.Context) {
	ticker := time.NewTicker(routeCacheSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.sweepExpired(p.now())
		}
	}
}

func (p *FastSandboxProvider) sweepExpired(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for target, info := range p.cache {
		if !p.fresh(info, now) {
			delete(p.cache, target)
		}
	}
}

func (*FastSandboxProvider) RequiresAuthenticatedRouteScope() {}

func (p *FastSandboxProvider) ResolveEndpoint(ctx context.Context, target EndpointTarget) (*EndpointInfo, error) {
	if target.Namespace == "" || target.SandboxID == "" {
		return nil, errors.New("Fast Sandbox endpoint target requires namespace and sandbox ID")
	}
	if target.Port < 1 || target.Port > 65535 {
		return nil, fmt.Errorf("invalid target port %d", target.Port)
	}
	if target.Port == EgressPort {
		return nil, fmt.Errorf("%w: use the lifecycle networkpolicy API instead of port %d", ErrTargetUnsupported, EgressPort)
	}
	if cached, ok := p.cached(target); ok {
		cached.FromCache = true
		return &cached, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	now := p.now()
	p.mu.Lock()
	if info, ok := p.cache[target]; ok {
		if p.fresh(info, now) {
			p.mu.Unlock()
			info.FromCache = true
			return &info, nil
		}
		delete(p.cache, target)
	}
	f := p.inflight[target]
	if f != nil {
		f.waiters++
		p.mu.Unlock()
	} else {
		// Detach caller cancellation so one short-timeout client does not abort
		// a shared RPC while co-waiters are still waiting; cancel explicitly
		// when the last waiter leaves.
		rpcCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.waitTimeout)
		f = &resolveFlight{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		p.inflight[target] = f
		p.mu.Unlock()
		go p.runResolveFlight(rpcCtx, target, f)
	}

	select {
	case <-f.done:
		if f.err != nil {
			return nil, f.err
		}
		info := *f.info
		return &info, nil
	case <-ctx.Done():
		var cancelFlight bool
		p.mu.Lock()
		f.waiters--
		if f.waiters == 0 && !f.doneClosed {
			cancelFlight = true
			if p.inflight[target] == f {
				delete(p.inflight, target)
			}
		}
		p.mu.Unlock()
		if cancelFlight {
			f.cancel()
		}
		return nil, ctx.Err()
	}
}

func (p *FastSandboxProvider) runResolveFlight(rpcCtx context.Context, target EndpointTarget, f *resolveFlight) {
	defer f.cancel()

	request := &fastpathv2.ResolveEndpointRequest{
		Sandbox: &fastpathv2.SandboxReference{
			NamespacedName: &fastpathv2.NamespacedName{Namespace: target.Namespace, Name: target.SandboxID},
		},
		AccessMode: p.accessMode,
	}
	// Execd is part of the workload image/template, not a runtime Infra Component.
	request.Target = &fastpathv2.EndpointTarget{Target: &fastpathv2.EndpointTarget_Port{Port: uint32(target.Port)}}

	response, err := p.resolver.ResolveEndpoint(rpcCtx, request)
	if err != nil && isTransientResolveErr(err) && sleepRetry(rpcCtx, min(25*time.Millisecond, p.waitTimeout/4)) {
		response, err = p.resolver.ResolveEndpoint(rpcCtx, request)
	}
	var info *EndpointInfo
	if err != nil {
		err = mapFastPathError(err)
	} else {
		info, err = p.endpointInfo(response)
	}

	p.mu.Lock()
	if err == nil && f.waiters > 0 && !f.invalidated && !f.isRouteInvalidated(info) {
		p.cache[target] = *info
	}
	if p.inflight[target] == f {
		delete(p.inflight, target)
	}
	f.info = info
	f.err = err
	f.doneClosed = true
	close(f.done)
	p.mu.Unlock()
}

func (p *FastSandboxProvider) Invalidate(target EndpointTarget) {
	p.mu.Lock()
	delete(p.cache, target)
	if f := p.inflight[target]; f != nil {
		f.invalidated = true
		delete(p.inflight, target)
	}
	p.mu.Unlock()
}

// InvalidateIfCurrent retires the matching route from both the cache and any
// in-flight resolution so a concurrent RPC returning the same stale route
// cannot repopulate the cache.
func (p *FastSandboxProvider) InvalidateIfCurrent(target EndpointTarget, expected EndpointInfo) {
	expectedRoute := routeIdentityOf(expected)
	p.mu.Lock()
	defer p.mu.Unlock()
	current, ok := p.cache[target]
	if ok && routeIdentityOf(current) == expectedRoute {
		delete(p.cache, target)
	}
	if f := p.inflight[target]; f != nil {
		f.markRouteInvalidated(expectedRoute)
	}
}

func (p *FastSandboxProvider) cached(target EndpointTarget) (EndpointInfo, bool) {
	p.mu.RLock()
	info, ok := p.cache[target]
	p.mu.RUnlock()
	if !ok {
		return EndpointInfo{}, false
	}
	// Refresh before the credential's final five seconds so a stream is not
	// started with a route that is about to expire.
	now := p.now()
	if !p.fresh(info, now) {
		p.mu.Lock()
		if current, exists := p.cache[target]; exists && !p.fresh(current, now) {
			delete(p.cache, target)
		}
		p.mu.Unlock()
		return EndpointInfo{}, false
	}
	return info, true
}

func (*FastSandboxProvider) fresh(info EndpointInfo, now time.Time) bool {
	return !info.ExpiresAt.IsZero() && now.Add(5*time.Second).Before(info.ExpiresAt)
}

func (p *FastSandboxProvider) endpointInfo(response *fastpathv2.ResolveEndpointResponse) (*EndpointInfo, error) {
	if response == nil || response.ProxyEndpoint == "" {
		return nil, errors.New("FastPath returned an empty proxy endpoint")
	}
	parsed, err := url.Parse(response.ProxyEndpoint)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		cause := fmt.Errorf("FastPath returned an invalid proxy endpoint %q without scheme or host", response.ProxyEndpoint)
		if err != nil {
			cause = fmt.Errorf("FastPath returned an invalid proxy endpoint %q: %w", response.ProxyEndpoint, err)
		}
		return nil, &fastPathResolutionError{
			public: errors.New("FastPath returned an invalid proxy endpoint"),
			cause:  cause,
		}
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, &fastPathResolutionError{
			public: errors.New("FastPath returned an unsupported proxy scheme"),
			cause:  fmt.Errorf("FastPath returned unsupported proxy scheme %q", parsed.Scheme),
		}
	}
	credential := ""
	seenCredential := false
	for name, value := range response.RequiredHeaders {
		if !strings.EqualFold(name, FastSandboxCredential) {
			return nil, &fastPathResolutionError{
				public: errors.New("FastPath returned unsupported required headers"),
				cause:  fmt.Errorf("FastPath returned unsupported required header %q", name),
			}
		}
		if seenCredential {
			return nil, &fastPathResolutionError{
				public: errors.New("FastPath returned duplicate route credentials"),
				cause:  fmt.Errorf("FastPath returned duplicate %s headers", FastSandboxCredential),
			}
		}
		seenCredential = true
		credential = value
	}
	if credential == "" {
		return nil, &fastPathResolutionError{
			public: errors.New("FastPath returned an invalid route credential"),
			cause:  fmt.Errorf("FastPath response is missing %s", FastSandboxCredential),
		}
	}
	upstreamHeaders := make(http.Header, 1)
	upstreamHeaders.Set(FastSandboxCredential, credential)
	expiresAt := time.Unix(response.ExpiresAtUnixSeconds, 0)
	if response.ExpiresAtUnixSeconds <= 0 || !p.fresh(EndpointInfo{ExpiresAt: expiresAt}, p.now()) {
		return nil, errors.New("FastPath returned an expired or near-expiry route credential")
	}
	secureRequired, secureKeyID, parseErr := ParseSecureAccessAnnotation(response.GetAnnotations())
	if parseErr != nil {
		return nil, &fastPathResolutionError{
			public: fmt.Errorf("%w: FastPath returned invalid secure-access annotation", ErrResolutionUnavailable),
			cause:  parseErr,
		}
	}
	sandboxUID := strings.TrimSpace(response.GetSandboxUid())
	if secureRequired && sandboxUID == "" {
		return nil, &fastPathResolutionError{
			public: fmt.Errorf("%w: FastPath returned incomplete secure-access metadata", ErrResolutionUnavailable),
			cause:  fmt.Errorf("FastPath %s set with empty sandbox_uid", AnnotationSecureAccess),
		}
	}
	return &EndpointInfo{
		UpstreamURL:          parsed.String(),
		UpstreamHeaders:      upstreamHeaders,
		ExpiresAt:            expiresAt,
		SecureAccessRequired: secureRequired,
		SecureAccessKeyID:    secureKeyID,
		SandboxUID:           sandboxUID,
	}, nil
}

// isTransientResolveErr excludes unassigned/paused sandboxes ("assignment is not
// ready"), which fast-sandbox reports as Unavailable and must enter Waker.Wake
// without a pointless retry delay.
func isTransientResolveErr(err error) bool {
	switch status.Code(err) {
	case codes.DeadlineExceeded, codes.ResourceExhausted:
		return true
	case codes.Unavailable:
		return !strings.Contains(status.Convert(err).Message(), "assignment is not ready")
	default:
		return false
	}
}

func sleepRetry(ctx context.Context, d time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func mapFastPathError(err error) error {
	var public error
	switch status.Code(err) {
	case codes.NotFound:
		public = fmt.Errorf("%w: sandbox not found", ErrSandboxNotFound)
	case codes.FailedPrecondition, codes.Unavailable:
		public = fmt.Errorf("%w: FastPath resolution temporarily unavailable", ErrSandboxNotReady)
	case codes.DeadlineExceeded, codes.ResourceExhausted:
		public = fmt.Errorf("%w: FastPath resolution temporarily unavailable", ErrResolutionUnavailable)
	case codes.Canceled:
		public = errors.New("FastPath resolution canceled")
	default:
		public = fmt.Errorf("FastPath ResolveEndpoint failed: %s", status.Code(err))
	}
	return &fastPathResolutionError{public: public, cause: err}
}

func IsStaleFastPathResponse(header http.Header) bool {
	switch header.Get(FastSandboxProxyError) {
	case fastSandboxStaleRoute, fastSandboxCredentialFail, fastSandboxRouteMissing:
		return true
	default:
		return false
	}
}

func IsTransientFastPathUpstreamResponse(header http.Header) bool {
	return header.Get(FastSandboxProxyError) == fastSandboxUpstreamFailed
}
