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

package forward

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/egress/internal/scan"
	"github.com/alibaba/opensandbox/egress/internal/shared"
	"github.com/alibaba/opensandbox/egress/pkg/config"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/iptables"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/forwarder"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/mitmproxy"
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/startup"
	"github.com/alibaba/opensandbox/internal/safego"
	inttelemetry "github.com/alibaba/opensandbox/internal/telemetry"
)

// Mode is the validated OSEP-0030 forward-mode configuration.
type Mode struct {
	gateway      mitmproxy.UpstreamProxySpec
	fwd          *forwarder.Forwarder
	refusedFinal bool
}

// FromEnv validates forward mode before any network setup. Every missing or
// conflicting setting is an error: forward mode never degrades to dns-only or
// direct egress.
func FromEnv(profile string) (*Mode, error) {
	if profile == constants.ProfileFastSandbox {
		return nil, fmt.Errorf("%s=%s is not yet supported in the %s profile", constants.EnvEgressMode, constants.PolicyForward, constants.ProfileFastSandbox)
	}
	for _, key := range []string{constants.EnvMitmproxyTransparent, constants.EnvMitmproxySslInsecure, constants.EnvExperimentalRevisionRuntime} {
		if config.EnvBool(key) {
			return nil, fmt.Errorf("%s is incompatible with %s=%s", key, constants.EnvEgressMode, constants.PolicyForward)
		}
	}
	for _, key := range []string{constants.EnvMitmproxyPassthroughHosts, constants.EnvNameserverExempt, constants.EnvEgressRules} {
		if _, present := config.EnvLookup(key); present {
			return nil, fmt.Errorf("%s is incompatible with %s=%s", key, constants.EnvEgressMode, constants.PolicyForward)
		}
	}
	spec, err := mitmproxy.ForwardUpstreamProxyFromEnv()
	if err != nil {
		return nil, err
	}
	if spec == nil {
		return nil, fmt.Errorf("%s=%s requires %s", constants.EnvEgressMode, constants.PolicyForward, constants.EnvUpstreamProxy)
	}
	rootCAs, err := gatewayRootCAs(config.EnvGet(constants.EnvMitmproxyUpstreamExtraCA))
	if err != nil {
		return nil, err
	}
	fwd, err := forwarder.New(forwarder.Config{
		Scheme:        spec.Scheme,
		Host:          spec.Host,
		Port:          spec.Port,
		Authorization: config.EnvRaw(constants.EnvUpstreamProxyAuth),
		RootCAs:       rootCAs,
		Identity: forwarder.Identity{
			SandboxID:  config.EnvGet(constants.EnvSandboxID),
			Namespace:  config.EnvGet(constants.EnvSandboxNamespace),
			TenantName: config.EnvGet(constants.EnvTenantName),
		},
		Mark: constants.ForwarderMarkValue,
	})
	if err != nil {
		return nil, fmt.Errorf("forwarder: %w", err)
	}
	return &Mode{
		gateway: *spec,
		fwd:     fwd,
		// An operator-configured resolver is the policy DNS (R7): its
		// REFUSED is final. Without it, DNS behaves as in dns mode.
		refusedFinal: config.EnvGet(constants.EnvDNSUpstream) != "",
	}, nil
}

// gatewayRootCAs returns the system pool plus the optional extra CA bundle
// the server mounts for the gateway listener (same env as the MITM chain).
func gatewayRootCAs(extraCA string) (*x509.CertPool, error) {
	if extraCA == "" {
		return nil, nil // nil = system roots
	}
	pem, err := os.ReadFile(extraCA)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", constants.EnvMitmproxyUpstreamExtraCA, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s: no PEM certificates found", constants.EnvMitmproxyUpstreamExtraCA)
	}
	return pool, nil
}

// forwardTelemetryEndpoint resolves the OTLP collector destination (using the
// same env precedence as telemetryAllowRules) into a mark-scoped nftables
// endpoint and, for hostname endpoints, the domain to register as an infra
// DNS exemption. Returns (nil, "") when metrics are disabled or unconfigured.
func forwardTelemetryEndpoint() (*nftables.UpstreamProxyEndpoint, string) {
	if inttelemetry.MetricsDisabled() {
		return nil, ""
	}
	host, portStr, ok := inttelemetry.OTLPEndpointHostPort()
	if !ok {
		if inttelemetry.OTLPEndpointEnvSet() {
			log.Warnf("forward mode: configured OTLP endpoint is not a valid URL; skipping telemetry nft allow")
			return nil, ""
		}
		host, portStr, ok = inttelemetry.OTLPEndpointNodeFallbackHostPort()
	}
	if !ok {
		return nil, ""
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		log.Warnf("forward mode: invalid OTLP endpoint port %q for host %q; skipping telemetry nft allow", portStr, host)
		return nil, ""
	}
	ep := &nftables.UpstreamProxyEndpoint{Port: port, Mark: constants.TelemetryMarkValue}
	if ip, err := netip.ParseAddr(host); err == nil {
		ep.IPs = []netip.Addr{ip.Unmap()}
		return ep, ""
	}
	return ep, host
}

func buildForwardEndpoint(host string, port int, mark uint32, hostsPath string) (*nftables.UpstreamProxyEndpoint, bool) {
	ep := &nftables.UpstreamProxyEndpoint{Port: port, Mark: mark}
	if ip, err := netip.ParseAddr(host); err == nil {
		ep.IPs = []netip.Addr{ip.Unmap()}
		return ep, true
	}
	ep.IPs = dnsproxy.HostsFileIPs(host, hostsPath)
	return ep, false
}

func registerForwardInfraDomain(proxy *dnsproxy.Proxy, host, resolvPath string, onResolved func(string, []nftables.ResolvedIP)) []string {
	names := dnsproxy.ExpandInfraDomainNames(host, resolvPath)
	for _, name := range names {
		proxy.SetInfraDomain(name, onResolved)
	}
	return names
}

const forwardGatewayResolveTimeout = 10 * time.Second

var errForwardGatewayResolutionInterrupted = errors.New("forward gateway resolution interrupted")

// Each resolver serves one configured gateway with fixed candidates. The host
// argument only supplies error context. Returned addresses are read-only.
func newForwardGatewayResolver(
	sidecarCtx context.Context,
	staticIPs []netip.Addr,
	queryNames []string,
	resolveDomain func(context.Context, string) ([]nftables.ResolvedIP, error),
	onResolved func(context.Context, string, []nftables.ResolvedIP) error,
) func(context.Context, string) ([]netip.Addr, error) {
	resolve := shared.NewForwardHostResolver(staticIPs, queryNames, resolveDomain, onResolved)
	if len(staticIPs) > 0 {
		return resolve
	}
	type gatewayBatch struct {
		done    chan struct{}
		cancel  context.CancelFunc
		waiters int
		ips     []netip.Addr
		err     error
	}
	var mu sync.Mutex
	var pending *gatewayBatch
	return func(ctx context.Context, host string) ([]netip.Addr, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		mu.Lock()
		batch := pending
		if batch == nil {
			workCtx, cancel := context.WithTimeout(sidecarCtx, forwardGatewayResolveTimeout)
			batch = &gatewayBatch{
				done:   make(chan struct{}),
				cancel: cancel,
				err:    errForwardGatewayResolutionInterrupted,
			}
			pending = batch
			safego.Go(func() {
				defer cancel()
				defer func() {
					mu.Lock()
					if pending == batch {
						pending = nil
					}
					close(batch.done)
					mu.Unlock()
				}()
				var ips []netip.Addr
				err := workCtx.Err()
				if err == nil {
					ips, err = resolve(workCtx, host)
					if err == nil {
						err = workCtx.Err()
					}
				}
				// Keep the interruption error if the worker panics before publishing.
				batch.ips, batch.err = ips, err
			})
		}
		batch.waiters++
		mu.Unlock()

		select {
		case <-ctx.Done():
			mu.Lock()
			batch.waiters--
			if pending == batch && batch.waiters == 0 {
				// A new probe can retry while the abandoned lookup unwinds.
				pending = nil
				batch.cancel()
			}
			mu.Unlock()
			return nil, ctx.Err()
		case <-batch.done:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if batch.err != nil {
				return nil, batch.err
			}
			return batch.ips, nil
		}
	}
}

func forwardGatewayAuthorizer(nftMgr *nftables.Manager) func(context.Context, string, []nftables.ResolvedIP) error {
	return func(ctx context.Context, domain string, ips []nftables.ResolvedIP) error {
		err := nftMgr.AddUpstreamProxyIPs(ctx, ips)
		if err != nil && !errors.Is(err, nftables.ErrQuiesced) {
			log.Warnf("forward mode: gateway nft update for %q failed: %v", domain, err)
		}
		return err
	}
}

// newForwardTelemetryDialer isolates OTLP exporter resolution from the
// workload-writable /etc/hosts and loopback DNS socket even when scan
// detection is disabled (scan == nil), using the immutable hosts/resolv.conf
// snapshots and populating the mark-scoped @telemetry_v4/v6 nft sets before dialing.
func newForwardTelemetryDialer(
	ep *nftables.UpstreamProxyEndpoint,
	telemetryHost string,
	resolvPath string,
	resolveDomain func(ctx context.Context, name string) ([]nftables.ResolvedIP, error),
	onResolved func(ctx context.Context, domain string, ips []nftables.ResolvedIP) error,
	control func(string, string, syscall.RawConn) error,
	rawDial func(ctx context.Context, network, address string) (net.Conn, error),
) func(context.Context, string, string) (net.Conn, error) {
	if ep == nil {
		return nil
	}
	expectedPort := strconv.Itoa(ep.Port)
	isLiteral := telemetryHost == ""
	var expectedLiteral netip.Addr
	var expectedHost string
	var resolveHost func(context.Context, string) ([]netip.Addr, error)
	if isLiteral {
		if len(ep.IPs) == 0 {
			return nil
		}
		expectedLiteral = ep.IPs[0].Unmap()
		expectedHost = expectedLiteral.String()
		pinned := append([]netip.Addr(nil), ep.IPs...)
		resolveHost = func(context.Context, string) ([]netip.Addr, error) {
			return pinned, nil
		}
	} else {
		expectedHost = strings.TrimSuffix(telemetryHost, ".")
		queryNames := dnsproxy.ExpandInfraDomainNames(telemetryHost, resolvPath)
		resolveHost = shared.NewForwardHostResolver(ep.IPs, queryNames, resolveDomain, onResolved)
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: control}
	if rawDial == nil {
		rawDial = dialer.DialContext
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		requestedHost, port, err := net.SplitHostPort(address)
		if err != nil || port != expectedPort {
			return nil, fmt.Errorf("unexpected telemetry destination %q", address)
		}
		if isLiteral {
			reqIP, ipErr := netip.ParseAddr(requestedHost)
			if ipErr != nil || reqIP.Unmap() != expectedLiteral {
				return nil, fmt.Errorf("unexpected telemetry destination %q", address)
			}
		} else if !strings.EqualFold(strings.TrimSuffix(requestedHost, "."), expectedHost) {
			return nil, fmt.Errorf("unexpected telemetry destination %q", address)
		}
		ips, err := resolveHost(ctx, expectedHost)
		if err != nil {
			return nil, err
		}
		var lastErr error = errors.New("telemetry destination has no address")
		for _, ip := range ips {
			conn, dialErr := rawDial(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

// Run installs the forward-mode data plane in order: default deny filter,
// DNS proxy and redirect, forwarder, TCP capture, and only then /healthz.
// Enforcement is retained on shutdown (fail closed).
func Run(ctx context.Context, cfg config.Config, fm *Mode, scanRt *scan.Runtime) {
	log.Infof("enforcement mode: %s (gateway %s://%s:%d)", constants.PolicyForward, fm.gateway.Scheme, fm.gateway.Host, fm.gateway.Port)

	hostsPath := shared.PreferSnapshotFile(constants.ForwardSnapshotHostsPath, "/etc/hosts")
	resolvPath := shared.PreferSnapshotFile(constants.ForwardSnapshotResolvPath, "/etc/resolv.conf")

	// No local domain policy: every query is forwarded (R7). Construct proxy
	// ahead of OTLP exporter setup so telemetry hostname resolution uses
	// proxy.ResolveInfra over the snapshot resolv.conf rather than stdlib
	// resolution against workload-writable /etc/hosts.
	allowAll, err := policy.ParsePolicy(`{"defaultAction":"allow"}`)
	if err != nil {
		log.Fatalf("forward mode: dns policy: %v", err)
	}
	proxy, err := dnsproxy.NewWithResolvPath(allowAll, "", nil, nil, resolvPath)
	if err != nil {
		log.Fatalf("failed to init dns proxy: %v", err)
	}
	proxy.SetRefusedFinal(fm.refusedFinal)

	telemetryEP, telemetryHost := forwardTelemetryEndpoint()
	if telemetryEP != nil && len(telemetryEP.IPs) == 0 && telemetryHost != "" {
		telemetryEP.IPs = dnsproxy.HostsFileIPs(telemetryHost, hostsPath)
	}
	var nftMgr *nftables.Manager
	addTelemetryIPs := func(addCtx context.Context, domain string, ips []nftables.ResolvedIP) error {
		if nftMgr == nil {
			return nil
		}
		if err := nftMgr.AddTelemetryIPs(addCtx, ips); err != nil && !errors.Is(err, nftables.ErrQuiesced) {
			log.Warnf("forward mode: telemetry nft update for %q failed: %v", domain, err)
			return err
		}
		return nil
	}
	telemetryControl := forwarder.MarkControl(constants.TelemetryMarkValue)
	telemetryDial := scanRt.TelemetryDialer()
	if telemetryEP != nil {
		telemetryDial = newForwardTelemetryDialer(
			telemetryEP,
			telemetryHost,
			resolvPath,
			proxy.ResolveInfra,
			addTelemetryIPs,
			telemetryControl,
			nil,
		)
	}
	otelShutdown, err := telemetry.InitWithDialControl(ctx, telemetryControl, telemetryDial)
	if err != nil {
		log.Warnf("OpenTelemetry metrics disabled (continuing without OTLP): %v", err)
		otelShutdown = nil
		telemetryEP = nil
		telemetryHost = ""
	}
	if otelShutdown != nil {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = otelShutdown(shutdownCtx)
		}()
	}

	ep, gatewayIsLiteral := buildForwardEndpoint(fm.gateway.Host, fm.gateway.Port, constants.ForwarderMarkValue, hostsPath)
	dropRuntime, closeDrop, err := shared.StartDropTelemetry(ctx, nftables.TableName, nftables.RunDropProbe, nil, scanRt.Observe)
	if err != nil {
		log.Fatalf("drop telemetry configuration: %v", err)
	}
	defer closeDrop()
	nftMgr = nftables.NewManagerWithOptions(nftables.Options{
		DropTelemetry:           dropRuntime,
		ControlTraffic:          scanRt != nil,
		ContainmentIngressPorts: scanRt.ControlReplyPorts(),
		UpstreamProxy:           ep,
		Telemetry:               telemetryEP,
	})
	if err := nftMgr.ApplyStatic(ctx, policy.DefaultDenyPolicy()); err != nil {
		log.Fatalf("forward mode: nftables apply failed: %v", err)
	}

	if !gatewayIsLiteral {
		addGatewayIPs := forwardGatewayAuthorizer(nftMgr)
		gatewayNames := registerForwardInfraDomain(proxy, fm.gateway.Host, resolvPath, func(domain string, ips []nftables.ResolvedIP) {
			addCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = addGatewayIPs(addCtx, domain, ips)
		})
		fm.fwd.SetResolveHost(newForwardGatewayResolver(ctx, ep.IPs, gatewayNames, proxy.ResolveInfra, addGatewayIPs))
	}
	if telemetryEP != nil && telemetryHost != "" {
		registerForwardInfraDomain(proxy, telemetryHost, resolvPath, func(domain string, ips []nftables.ResolvedIP) {
			addCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = addTelemetryIPs(addCtx, domain, ips)
		})
	}
	scanRt.Start(ctx, proxy)
	if err := proxy.Start(ctx); err != nil {
		log.Fatalf("failed to start dns proxy: %v", err)
	}
	if err := iptables.SetupRedirect(constants.DefaultDNSProxyPort, nil); err != nil {
		log.Fatalf("failed to install DNS redirect: %v", err)
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", constants.DefaultForwarderPort))
	if err != nil {
		log.Fatalf("forward mode: listen: %v", err)
	}
	safego.Go(func() {
		if err := fm.fwd.Serve(ln); err != nil {
			log.Errorf("forward mode: forwarder stopped: %v", err)
		}
	})
	if err := iptables.SetupForwardRedirect(constants.DefaultForwarderPort); err != nil {
		log.Fatalf("forward mode: %v", err)
	}

	health := &gatewayHealth{}
	safego.Go(func() { health.run(ctx, fm.fwd.ProbeGateway) })

	httpAddr := cfg.HTTPAddr
	srv := &http.Server{Addr: httpAddr, Handler: forwardHTTPHandler(func() error {
		if scanRt != nil && scanRt.Active() {
			return nil
		}
		return health.err()
	}), ReadHeaderTimeout: 10 * time.Second}
	safego.Go(func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("forward mode: http server: %v", err)
		}
	})
	log.Infof("forward mode ready: http on %s, forwarder on 127.0.0.1:%d", httpAddr, constants.DefaultForwarderPort)

	if err := startup.RunPost(ctx); err != nil {
		log.Errorf("startup hooks (post) error: %v", err)
	}

	<-ctx.Done()
	log.Infof("received shutdown signal; retaining forward-mode enforcement")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), constants.DefaultPolicyShutdownTimeout)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	_ = ln.Close()
	if err := proxy.Shutdown(); err != nil {
		log.Errorf("dns proxy shutdown error: %v", err)
	}
	_ = os.Stderr.Sync()
}

const (
	gatewayProbeTimeout         = 3 * time.Second
	gatewayProbeUnhealthyPeriod = time.Second
	gatewayProbeHealthyPeriod   = 5 * time.Second
)

var errGatewayNotProbed = errors.New("gateway not probed yet")

// gatewayHealth tracks gateway reachability from a background prober, so
// /healthz never blocks on the network. It starts unhealthy: the server
// must not start a workload whose every connection would fail.
type gatewayHealth struct {
	mu      sync.RWMutex
	lastErr error
	probed  bool
}

func (h *gatewayHealth) err() error {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if !h.probed {
		return errGatewayNotProbed
	}
	return h.lastErr
}

func (h *gatewayHealth) record(err error) {
	h.mu.Lock()
	changed := !h.probed || (h.lastErr == nil) != (err == nil)
	h.lastErr, h.probed = err, true
	h.mu.Unlock()
	if !changed {
		return
	}
	if err != nil {
		log.Warnf("forward mode: gateway unreachable: %v", err)
	} else {
		log.Infof("forward mode: gateway reachable")
	}
}

func (h *gatewayHealth) run(ctx context.Context, probe func(context.Context) error) {
	for {
		probeCtx, cancel := context.WithTimeout(ctx, gatewayProbeTimeout)
		err := probe(probeCtx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		h.record(err)
		period := gatewayProbeHealthyPeriod
		if err != nil {
			period = gatewayProbeUnhealthyPeriod
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(period):
		}
	}
}

// forwardHTTPHandler serves /healthz and refuses the policy and credential
// vault APIs: forward mode has no local policy or MITM proxy, as the gateway
// is the only policy authority. /healthz is 503 while the gateway is
// unreachable (OSEP-0030 observability).
func forwardHTTPHandler(gatewayErr func() error) http.Handler {
	token := config.EnvRaw(constants.EnvEgressToken)
	mux := http.NewServeMux()
	health := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := gatewayErr(); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"unavailable","egressMode":"forward","gateway":"unreachable"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","egressMode":"forward","gateway":"reachable"}`))
	}
	mux.HandleFunc("/healthz", health)
	scan.RegisterReadiness(mux, health)
	mux.HandleFunc("/policy", func(w http.ResponseWriter, r *http.Request) {
		if !shared.AuthorizeToken(r, token) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			http.Error(w, "policy API is disabled in egress forward mode", http.StatusConflict)
		default:
			w.Header().Set("Allow", "GET, POST, PUT, PATCH, DELETE")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/credential-vault", func(w http.ResponseWriter, r *http.Request) {
		if !shared.AuthorizeToken(r, token) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete:
			http.Error(w, "credential vault API is disabled in egress forward mode", http.StatusConflict)
		default:
			w.Header().Set("Allow", "GET, POST, PATCH, DELETE")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/credential-vault/", func(w http.ResponseWriter, r *http.Request) {
		subpath := strings.TrimPrefix(r.URL.Path, "/credential-vault/")
		switch subpath {
		case "_active":
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", "GET")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		case "_resolve":
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if !shared.AuthorizeToken(r, token) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case subpath == "credentials",
			strings.HasPrefix(subpath, "credentials/") && subpath != "credentials/",
			subpath == "bindings",
			strings.HasPrefix(subpath, "bindings/") && subpath != "bindings/":
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", "GET")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			http.Error(w, "credential vault API is disabled in egress forward mode", http.StatusConflict)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	})
	return mux
}
