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

// Package router authenticates E2B data-plane requests, confirms the sandbox
// with the native lifecycle API and forwards the requests to envd unchanged.
package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alibaba/opensandbox/e2b-shim/pkg/adapter"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/config"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/native"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/rules"
)

const (
	sandboxIDHeader   = "E2b-Sandbox-Id"
	sandboxPortHeader = "E2b-Sandbox-Port"
	accessTokenHeader = "X-Access-Token" // #nosec G101 -- HTTP header name, not a credential
	connectTimeout    = 10 * time.Second
)

// denial is a response produced by the router instead of envd.
type denial struct {
	status  int
	message string
}

func (d *denial) Error() string { return d.message }

// The pinned SDK's is_running reports false for any 502. Command and file
// calls treat a 502 as not running only when its message contains "was not
// found"; other 502s surface as unreachable. Use errNotFound only when
// absence, termination or expiration is confirmed.
var (
	errBadRequest     = &denial{http.StatusBadRequest, "The sandbox request is invalid"}
	errUnauthorized   = &denial{http.StatusUnauthorized, "The sandbox access token is missing or invalid"}
	errForbidden      = &denial{http.StatusForbidden, "The sandbox port or operation is not available"}
	errNotFound       = &denial{http.StatusBadGateway, "The sandbox was not found"}
	errNotReady       = &denial{http.StatusServiceUnavailable, "The sandbox is not ready"}
	errUnavailable    = &denial{http.StatusServiceUnavailable, "The sandbox state could not be confirmed"}
	errRouteChanged   = &denial{http.StatusServiceUnavailable, "The sandbox route changed"}
	errEnvdConnection = &denial{http.StatusBadGateway, "The connection to the sandbox failed"}
)

// Backend is the part of native.Lifecycle that the router reads. Calls must
// return soon after ctx is done. Access still ends on time if they do not, but
// stuck calls can keep closed admissions in memory.
type Backend interface {
	GetSandbox(ctx context.Context, sandboxID string) (*native.Sandbox, error)
	GetEndpoint(ctx context.Context, sandboxID string, port int) (*native.Endpoint, error)
}

// Options configures the router. Config and Native are required.
type Options struct {
	Config *config.Config
	Native Backend
	Logger *slog.Logger
}

// Handler forwards E2B data-plane requests. It also implements
// adapter.AdmissionController. Close can only confirm requests handled by the
// same Handler, so the adapter must use this instance. Construct one with New.
type Handler struct {
	native                        Backend
	tokens                        *rules.TokenDeriver
	catalog                       *rules.TemplateCatalog
	adapterID, keyVersion, domain string
	logger                        *slog.Logger
	transport                     http.RoundTripper
	retention                     time.Duration
	confirms                      chan struct{} // Holds one slot per confirmation read.

	mu         sync.Mutex
	admissions map[string]*admission
}

var _ adapter.AdmissionController = (*Handler)(nil)

// New validates opts and builds a Handler.
func New(opts Options) (*Handler, error) {
	if opts.Config == nil || opts.Native == nil {
		return nil, errors.New("router: config and native are required")
	}
	// Validate normalizes paths in place. Keep the caller's configuration intact.
	cfg := *opts.Config
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	tokens, err := rules.NewTokenDeriver(cfg.HMACKey, cfg.HMACKeyVersion, cfg.AdapterID)
	if err != nil {
		return nil, err
	}
	catalog, err := rules.NewTemplateCatalog(cfg.Templates, rules.TimeoutPolicy{
		DefaultSeconds: cfg.TimeoutDefaultSeconds, MinSeconds: cfg.TimeoutMinSeconds, MaxSeconds: cfg.TimeoutMaxSeconds,
	})
	if err != nil {
		return nil, err
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Handler{
		native: opts.Native, tokens: tokens, catalog: catalog,
		adapterID: cfg.AdapterID, keyVersion: cfg.HMACKeyVersion,
		domain: strings.ToLower(strings.TrimSuffix(cfg.Domain, ".")), logger: logger,
		// Without connection reuse, net/http never resends a request. This transport
		// also uses HTTP/1.1 only, ignores proxy variables and keeps bodies as sent.
		transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: connectTimeout}).DialContext,
			TLSHandshakeTimeout: connectTimeout,
			DisableKeepAlives:   true,
			DisableCompression:  true,
		},
		retention:  time.Duration(cfg.TimeoutMaxSeconds) * time.Second,
		confirms:   make(chan struct{}, maxCloseConfirms),
		admissions: make(map[string]*admission),
	}, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id, err := h.authorize(r)
	if err != nil {
		writeError(w, err)
		return
	}
	a, target, err := h.acquire(r.Context(), id)
	if err != nil {
		writeError(w, err)
		return
	}
	defer h.release(id, a)
	h.forward(w, r, id, a, target)
}

// authorize returns the selected sandbox once the token is verified for it. It
// makes no native request.
func (h *Handler) authorize(r *http.Request) (string, error) {
	id, port, err := h.selectors(r)
	if err != nil {
		return "", err
	}
	if port != strconv.Itoa(adapter.EnvdPort) {
		return "", errForbidden
	}
	token := r.Header.Values(accessTokenHeader)
	if len(token) != 1 {
		return "", errUnauthorized
	}
	if ok, err := h.tokens.Verify(id, token[0]); err != nil || !ok {
		return "", errUnauthorized
	}
	return id, checkPath(r)
}

// selectors reads the sandbox ID and port from the host name, the E2B headers or
// both. When both are present they must agree.
func (h *Handler) selectors(r *http.Request) (id, port string, err error) {
	ids, ports := r.Header.Values(sandboxIDHeader), r.Header.Values(sandboxPortHeader)
	if len(ids) > 1 || len(ids) != len(ports) {
		return "", "", errBadRequest
	}
	if len(ids) == 1 {
		id, port = ids[0], ports[0]
	}
	host, _, splitErr := net.SplitHostPort(r.Host)
	if splitErr != nil {
		host = r.Host
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if label, ok := strings.CutSuffix(host, "."+h.domain); ok && h.domain != "" {
		hostPort, hostID, found := strings.Cut(label, "-")
		if !found || hostID == "" || strings.Contains(label, ".") ||
			len(ids) == 1 && (port != hostPort || !strings.EqualFold(id, hostID)) {
			return "", "", errBadRequest
		}
		if len(ids) == 0 {
			id, port = hostID, hostPort
		}
	}
	if id == "" {
		return "", "", errBadRequest
	}
	return id, port, nil
}

// checkPath keeps envd's management operations private. Other envd methods pass
// even when the shim does not advertise them.
func checkPath(r *http.Request) error {
	if r.Method == http.MethodConnect {
		return errBadRequest
	}
	first := ""
	for segment := range strings.SplitSeq(strings.ReplaceAll(r.URL.Path, `\`, "/"), "/") {
		// The native route can be a path prefix that a dot segment would leave.
		if segment == "." || segment == ".." {
			return errBadRequest
		}
		if first == "" {
			first = segment
		}
	}
	switch first {
	case "init", "upgrade", "freeze", "unfreeze", "collapse", "fsfreeze", "fsthaw":
		return errForbidden
	}
	return nil
}

// forward proxies one request and stops it in both directions when a ends.
func (h *Handler) forward(w http.ResponseWriter, r *http.Request, id string, a *admission, target *route) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	interrupted := make(chan struct{})
	stop := context.AfterFunc(a.ctx, func() {
		defer close(interrupted)
		cancel()
		// Canceling the context does not unblock reads from or writes to the client.
		control := http.NewResponseController(w)
		_ = control.SetReadDeadline(time.Now())
		_ = control.SetWriteDeadline(time.Now())
	})
	defer func() {
		if !stop() {
			<-interrupted // w must not be used after the handler returns.
		}
	}()

	proxy := &httputil.ReverseProxy{
		Transport:     h.transport,
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			if ctx.Err() == nil {
				// Do not log the error itself: it can contain response content.
				h.logger.Warn("sandbox connection failed", slog.String("sandbox_id", id))
			}
			writeError(w, errEnvdConnection)
		},
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.RawQuery = p.In.URL.RawQuery // Keep parameters that Go cannot parse.
			p.SetURL(target.url)
			for name := range p.Out.Header {
				if isNativeHeader(name) {
					delete(p.Out.Header, name)
				}
			}
			p.Out.Header.Del("X-API-KEY") // It belongs to the control plane.
			// An upgraded connection would carry requests that the router never checks.
			p.Out.Header.Del("Connection")
			p.Out.Header.Del("Upgrade")
			for name, value := range target.headers {
				p.Out.Header.Set(name, value)
			}
		},
	}
	proxy.ServeHTTP(w, r.WithContext(ctx))
}

// isNativeHeader reports whether a header can carry native routing or credentials.
func isNativeHeader(name string) bool {
	name = strings.ToLower(name)
	return strings.HasPrefix(name, "opensandbox-") || strings.HasPrefix(name, "open-sandbox-") ||
		strings.HasPrefix(name, "x-fast-sandbox-")
}

// route is one native observation of a running sandbox.
type route struct {
	url       *url.URL
	headers   map[string]string
	revision  string
	createdAt time.Time
	deadline  time.Time // The sandbox's native expiration.
	expires   time.Time // The observation must not be used from this time on.
	reread    time.Time // When to start the next observation.
}

func (r *route) same(other *route) bool {
	return r.url.String() == other.url.String() && maps.Equal(r.headers, other.headers) &&
		r.revision == other.revision && r.createdAt.Equal(other.createdAt)
}

// expiryReason returns why access ends when r expires: the sandbox expired, or
// its state was not confirmed again in time.
func (r *route) expiryReason() error {
	if r.expires.Before(r.deadline) {
		return errUnavailable
	}
	return errNotFound
}

// observe reads the state, expiration and route of a sandbox. It returns
// errUnavailable when the result is unknown and another denial when native state
// rules the sandbox out. When a is non-nil, an earlier native expiration caps a
// before waiting for the endpoint lookup.
func (h *Handler) observe(ctx context.Context, id string, a *admission, limit time.Time) (*route, error) {
	ctx, cancel := context.WithDeadline(ctx, limit)
	defer cancel()
	started := time.Now()
	sbx, err := h.native.GetSandbox(ctx, id)
	if native.IsNotFound(err) {
		return nil, errNotFound
	}
	if err != nil || sbx == nil || sbx.ID != id {
		return nil, errUnavailable
	}
	own := rules.DecodeSandboxOwnership(sbx.Metadata, h.adapterID, h.keyVersion, h.catalog)
	if !own.Owned || sbx.Status.State == native.StateTerminated {
		return nil, errNotFound
	}
	if sbx.ExpiresAt != nil && !time.Now().Before(*sbx.ExpiresAt) {
		return nil, errNotFound
	}
	if sbx.Status.State != native.StateRunning || sbx.ExpiresAt == nil {
		return nil, errNotReady
	}
	h.capExpiration(id, a, *sbx.ExpiresAt)
	if sbx.ExpiresAt.Before(limit) {
		var cancelEndpoint context.CancelFunc
		ctx, cancelEndpoint = context.WithDeadline(ctx, *sbx.ExpiresAt)
		defer cancelEndpoint()
	}
	endpoint, err := h.native.GetEndpoint(ctx, id, adapter.EnvdPort)
	if !time.Now().Before(*sbx.ExpiresAt) { // It can expire during the read.
		return nil, errNotFound
	}
	if err != nil || endpoint == nil {
		return nil, errUnavailable
	}
	target, err := url.Parse(endpoint.URL)
	if err != nil || target.Host == "" {
		return nil, errUnavailable
	}
	next := &route{
		url: target, headers: maps.Clone(endpoint.Headers), revision: own.Revision,
		createdAt: sbx.CreatedAt, deadline: *sbx.ExpiresAt, expires: started.Add(staleness),
	}
	if next.deadline.Before(next.expires) {
		next.expires = next.deadline
	}
	next.reread = nextRead(started, next.expires)
	return next, nil
}

func writeError(w http.ResponseWriter, err error) {
	d := errUnavailable
	errors.As(err, &d)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(d.status)
	_ = json.NewEncoder(w).Encode(struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}{d.status, d.message})
}
