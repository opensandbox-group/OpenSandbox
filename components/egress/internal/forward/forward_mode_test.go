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
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/internal/shared"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
)

func setForwardEnv(t *testing.T) {
	t.Helper()
	t.Setenv(constants.EnvMitmproxyTransparent, "")
	t.Setenv(constants.EnvEgressMode, constants.PolicyForward)
	t.Setenv(constants.EnvUpstreamProxy, "https://gateway.example.com:3000")
	t.Setenv(constants.EnvUpstreamProxyAuth, "Bearer token")
	t.Setenv(constants.EnvSandboxID, "sbx-1")
}

type forwardGatewayWaitingContext struct {
	context.Context
	waiting chan<- struct{}
}

func (ctx forwardGatewayWaitingContext) Done() <-chan struct{} {
	// The resolver asks for Done after registering this waiter.
	ctx.waiting <- struct{}{}
	return ctx.Context.Done()
}

func awaitForwardGatewayTestValue[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for gateway test event")
		var zero T
		return zero
	}
}

func TestForwardGatewayResolverWaiterCancellation(t *testing.T) {
	sidecarCtx, stop := context.WithCancel(context.Background())
	defer stop()
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	var queries, authorizations atomic.Int32
	ip := netip.MustParseAddr("192.0.2.10")
	resolve := newForwardGatewayResolver(sidecarCtx, nil, []string{"gateway.example."},
		func(ctx context.Context, _ string) ([]nftables.ResolvedIP, error) {
			queries.Add(1)
			started <- ctx
			select {
			case <-release:
				return []nftables.ResolvedIP{{Addr: ip}}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		func(context.Context, string, []nftables.ResolvedIP) error {
			authorizations.Add(1)
			return nil
		},
	)
	type result struct {
		ips []netip.Addr
		err error
	}
	join := func(parent context.Context) <-chan result {
		waiting := make(chan struct{}, 1)
		finished := make(chan result, 1)
		go func() {
			ips, err := resolve(forwardGatewayWaitingContext{parent, waiting}, "gateway.example.")
			finished <- result{ips, err}
		}()
		awaitForwardGatewayTestValue(t, waiting)
		return finished
	}
	firstCtx, cancelFirst := context.WithTimeout(context.Background(), gatewayProbeTimeout)
	defer cancelFirst()
	first := join(firstCtx)
	workCtx := awaitForwardGatewayTestValue(t, started)
	deadline, ok := workCtx.Deadline()
	require.True(t, ok)
	require.WithinDuration(t, time.Now().Add(10*time.Second), deadline, time.Second)
	survivor := join(context.Background())
	cancelFirst()
	got := awaitForwardGatewayTestValue(t, first)
	require.ErrorIs(t, got.err, context.Canceled)
	require.Empty(t, got.ips)
	require.NoError(t, workCtx.Err())
	close(release)
	got = awaitForwardGatewayTestValue(t, survivor)
	require.NoError(t, got.err)
	require.Equal(t, []netip.Addr{ip}, got.ips)
	_, err := resolve(context.Background(), "gateway.example.")
	require.NoError(t, err)
	require.EqualValues(t, 2, queries.Load())
	require.EqualValues(t, 2, authorizations.Load())
}

func TestForwardGatewayHealthRetriesAfterLastWaiterTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		lateReply := make(chan struct{}, 1)
		defer close(lateReply)
		var queries, authorizations atomic.Int32
		var firstLookup context.Context
		resolve := newForwardGatewayResolver(ctx, nil, []string{"gateway.example."},
			func(ctx context.Context, _ string) ([]nftables.ResolvedIP, error) {
				if queries.Add(1) == 1 {
					firstLookup = ctx
					<-lateReply
				}
				return []nftables.ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.10")}}, nil
			},
			func(context.Context, string, []nftables.ResolvedIP) error {
				authorizations.Add(1)
				return nil
			},
		)
		health := &gatewayHealth{}
		handler := forwardHTTPHandler(health.err)
		go health.run(ctx, func(probeCtx context.Context) error {
			_, err := resolve(probeCtx, "gateway.example.")
			return err
		})
		synctest.Wait()
		require.EqualValues(t, 1, queries.Load())

		time.Sleep(gatewayProbeTimeout)
		synctest.Wait()
		require.ErrorIs(t, health.err(), context.DeadlineExceeded)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)

		time.Sleep(gatewayProbeUnhealthyPeriod)
		synctest.Wait()
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.EqualValues(t, 2, queries.Load())
		require.EqualValues(t, 1, authorizations.Load())
		require.ErrorIs(t, firstLookup.Err(), context.Canceled)

		lateReply <- struct{}{}
		synctest.Wait()
		require.EqualValues(t, 1, authorizations.Load(), "the abandoned lookup must not authorize a late answer")
	})
}

func TestForwardGatewayResolverAuthorizationFailure(t *testing.T) {
	for _, authErr := range []error{
		nftables.ErrQuiesced,
		context.DeadlineExceeded,
		&nftables.ApplyError{Effect: nftables.ApplyUnknown, Err: errors.New("nft failed")},
		errForwardGatewayResolutionInterrupted,
	} {
		t.Run(authErr.Error(), func(t *testing.T) {
			ip := netip.MustParseAddr("192.0.2.10")
			var calls atomic.Int32
			allow := make(chan struct{})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			resolve := newForwardGatewayResolver(ctx, nil, []string{"gateway.example."},
				func(context.Context, string) ([]nftables.ResolvedIP, error) {
					return []nftables.ResolvedIP{{Addr: ip}}, nil
				},
				func(ctx context.Context, _ string, _ []nftables.ResolvedIP) error {
					if calls.Add(1) == 1 {
						select {
						case <-allow:
							if authErr == errForwardGatewayResolutionInterrupted {
								panic("gateway authorization panic")
							}
							return authErr
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return nil
				},
			)
			waiting := make(chan struct{}, 2)
			type result struct {
				ips []netip.Addr
				err error
			}
			finished := make(chan result, 2)
			for range 2 {
				go func() {
					ips, err := resolve(forwardGatewayWaitingContext{ctx, waiting}, "gateway.example.")
					finished <- result{ips, err}
				}()
				awaitForwardGatewayTestValue(t, waiting)
			}
			close(allow)
			for range 2 {
				got := awaitForwardGatewayTestValue(t, finished)
				require.Equal(t, authErr, got.err)
				require.Empty(t, got.ips)
			}
			require.EqualValues(t, 1, calls.Load())
			ips, err := resolve(ctx, "gateway.example.")
			require.NoError(t, err)
			require.Equal(t, []netip.Addr{ip}, ips)
			require.EqualValues(t, 2, calls.Load())
		})
	}
}

func TestForwardGatewayResolverQuiescedManager(t *testing.T) {
	manager := nftables.NewManagerWithOptions(nftables.Options{})
	manager.Quiesce()
	resolve := newForwardGatewayResolver(context.Background(), nil, []string{"gateway.example."},
		func(context.Context, string) ([]nftables.ResolvedIP, error) {
			return []nftables.ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.10")}}, nil
		}, forwardGatewayAuthorizer(manager))
	ips, err := resolve(context.Background(), "gateway.example.")
	require.ErrorIs(t, err, nftables.ErrQuiesced)
	require.Empty(t, ips)
}

func TestForwardGatewayResolverSidecarCancellationAndIsolation(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	started := make(chan struct{}, 1)
	ip := netip.MustParseAddr("192.0.2.10")
	names := []string{"gateway.example."}
	authorize := func(context.Context, string, []nftables.ResolvedIP) error { return nil }
	first := newForwardGatewayResolver(ctx, nil, names, func(ctx context.Context, _ string) ([]nftables.ResolvedIP, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}, authorize)
	second := newForwardGatewayResolver(context.Background(), nil, names, func(context.Context, string) ([]nftables.ResolvedIP, error) {
		return []nftables.ResolvedIP{{Addr: ip}}, nil
	}, authorize)
	failed := make(chan error, 1)
	go func() {
		_, err := first(context.Background(), names[0])
		failed <- err
	}()
	awaitForwardGatewayTestValue(t, started)
	otherCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ips, err := second(otherCtx, names[0])
	require.NoError(t, err)
	require.Equal(t, []netip.Addr{ip}, ips)
	stop()
	require.ErrorIs(t, awaitForwardGatewayTestValue(t, failed), context.Canceled)
	ips, err = first(context.Background(), names[0])
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, ips)
	require.Empty(t, started)
}

func TestForwardModeFromEnvAccepts(t *testing.T) {
	setForwardEnv(t)
	fm, err := FromEnv("")
	require.NoError(t, err)
	require.Equal(t, "gateway.example.com", fm.gateway.Host)
	require.Equal(t, 3000, fm.gateway.Port)
	require.False(t, fm.refusedFinal)

	t.Setenv(constants.EnvDNSUpstream, "10.96.0.53")
	fm, err = FromEnv("")
	require.NoError(t, err)
	require.True(t, fm.refusedFinal, "configured policy resolver makes REFUSED final")

	// In-namespace Kubernetes Service hostnames (dotless) are supported in forward mode.
	t.Setenv(constants.EnvUpstreamProxy, "http://gateway:3000")
	fm, err = FromEnv("")
	require.NoError(t, err)
	require.Equal(t, "gateway", fm.gateway.Host)
	require.Equal(t, 3000, fm.gateway.Port)
}

func TestForwardModeFromEnvFailsClosed(t *testing.T) {
	cases := map[string]func(t *testing.T){
		"fast-sandbox profile": func(t *testing.T) {},
		"missing upstream":     func(t *testing.T) { t.Setenv(constants.EnvUpstreamProxy, "") },
		"missing auth":         func(t *testing.T) { t.Setenv(constants.EnvUpstreamProxyAuth, "") },
		"missing sandbox id":   func(t *testing.T) { t.Setenv(constants.EnvSandboxID, "") },
		"bad tenant header":    func(t *testing.T) { t.Setenv(constants.EnvTenantName, "acme corp") },
		"transparent mitm":     func(t *testing.T) { t.Setenv(constants.EnvMitmproxyTransparent, "true") },
		"ssl insecure":         func(t *testing.T) { t.Setenv(constants.EnvMitmproxySslInsecure, "true") },
		"revision runtime":     func(t *testing.T) { t.Setenv(constants.EnvExperimentalRevisionRuntime, "1") },
		"passthrough hosts":    func(t *testing.T) { t.Setenv(constants.EnvMitmproxyPassthroughHosts, "") },
		"nameserver exempt":    func(t *testing.T) { t.Setenv(constants.EnvNameserverExempt, "10.0.0.2") },
		"local policy rules":   func(t *testing.T) { t.Setenv(constants.EnvEgressRules, `{"defaultAction":"allow"}`) },
		"unreadable extra CA": func(t *testing.T) {
			t.Setenv(constants.EnvMitmproxyUpstreamExtraCA, filepath.Join(t.TempDir(), "missing.pem"))
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			setForwardEnv(t)
			mutate(t)
			profile := ""
			if name == "fast-sandbox profile" {
				profile = constants.ProfileFastSandbox
			}
			_, err := FromEnv(profile)
			require.Error(t, err)
		})
	}
}

func TestGatewayRootCAsRejectsNonPEM(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(path, []byte("not a certificate"), 0o600))
	_, err := gatewayRootCAs(path)
	require.Error(t, err)

	pool, err := gatewayRootCAs("")
	require.NoError(t, err)
	require.Nil(t, pool, "empty path keeps system roots")
}

func TestForwardHTTPHandler(t *testing.T) {
	var gatewayErr error
	h := forwardHTTPHandler(func() error { return gatewayErr })

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.JSONEq(t, `{"status":"ok","egressMode":"forward","gateway":"reachable"}`, rec.Body.String())

	gatewayErr = errors.New("dial tcp: connection refused")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.JSONEq(t, `{"status":"unavailable","egressMode":"forward","gateway":"unreachable"}`, rec.Body.String())

	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/policy", nil))
		require.Equal(t, http.StatusConflict, rec.Code, method)
	}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/credential-vault", nil))
		require.Equal(t, http.StatusConflict, rec.Code, method)
	}
	for _, path := range []string{
		"/credential-vault/credentials",
		"/credential-vault/credentials/tok",
		"/credential-vault/bindings",
		"/credential-vault/bindings/api",
	} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusConflict, rec.Code, path)
	}

	// Token-protected forward-mode control plane rejects unauthenticated requests before 409.
	t.Setenv(constants.EnvEgressToken, "secret-token")
	authed := forwardHTTPHandler(func() error { return nil })
	for _, path := range []string{"/policy", "/credential-vault", "/credential-vault/credentials", "/credential-vault/bindings/api"} {
		rec = httptest.NewRecorder()
		authed.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusUnauthorized, rec.Code, path)

		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set(constants.EgressAuthTokenHeader, "secret-token")
		rec = httptest.NewRecorder()
		authed.ServeHTTP(rec, req)
		require.Equal(t, http.StatusConflict, rec.Code, path)
	}

	// Socket-only subpaths remain 403 on TCP even without an auth token.
	rec = httptest.NewRecorder()
	authed.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/credential-vault/_active", nil))
	require.Equal(t, http.StatusForbidden, rec.Code)
	rec = httptest.NewRecorder()
	authed.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/credential-vault/_resolve", nil))
	require.Equal(t, http.StatusForbidden, rec.Code)
}

func TestGatewayHealthStartsUnhealthyAndTracksProbe(t *testing.T) {
	h := &gatewayHealth{}
	require.ErrorIs(t, h.err(), errGatewayNotProbed, "unprobed gateway must not report healthy")

	results := make(chan error, 2)
	results <- errors.New("refused")
	results <- nil
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probed := make(chan struct{}, 2)
	go h.run(ctx, func(context.Context) error {
		select {
		case err := <-results:
			probed <- struct{}{}
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	<-probed
	require.Eventually(t, func() bool { return h.err() != nil && h.err() != errGatewayNotProbed }, time.Second, 10*time.Millisecond)
	<-probed // second probe after the unhealthy period
	require.Eventually(t, func() bool { return h.err() == nil }, 3*time.Second, 10*time.Millisecond)
}

func TestForwardTelemetryEndpoint(t *testing.T) {
	clearOTLPEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"OTEL_SDK_DISABLED",
			"OTEL_METRICS_EXPORTER",
			"OTEL_EXPORTER_OTLP_ENDPOINT",
			"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
			"OTEL_EXPORTER_OTLP_PROTOCOL",
			"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL",
			"HOST_IP",
		} {
			t.Setenv(k, "")
		}
	}

	t.Run("literal ip endpoint", func(t *testing.T) {
		clearOTLPEnv(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://172.17.0.1:4318")
		ep, host := forwardTelemetryEndpoint()
		require.NotNil(t, ep)
		require.Empty(t, host)
		require.Equal(t, 4318, ep.Port)
		require.Equal(t, uint32(constants.TelemetryMarkValue), ep.Mark)
		require.Equal(t, []netip.Addr{netip.MustParseAddr("172.17.0.1")}, ep.IPs)
	})

	t.Run("hostname endpoint", func(t *testing.T) {
		clearOTLPEnv(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://otel.monitoring.svc:4318/v1/metrics")
		ep, host := forwardTelemetryEndpoint()
		require.NotNil(t, ep)
		require.Equal(t, "otel.monitoring.svc", host)
		require.Equal(t, 4318, ep.Port)
		require.Equal(t, uint32(constants.TelemetryMarkValue), ep.Mark)
		require.Empty(t, ep.IPs)
	})

	t.Run("host ip fallback", func(t *testing.T) {
		clearOTLPEnv(t)
		t.Setenv("HOST_IP", "10.0.0.5")
		ep, host := forwardTelemetryEndpoint()
		require.NotNil(t, ep)
		require.Empty(t, host)
		require.Equal(t, 4318, ep.Port)
		require.Equal(t, []netip.Addr{netip.MustParseAddr("10.0.0.5")}, ep.IPs)
	})

	t.Run("unconfigured skips sandbox.host.local fallback", func(t *testing.T) {
		clearOTLPEnv(t)
		ep, host := forwardTelemetryEndpoint()
		require.Nil(t, ep)
		require.Empty(t, host)
	})

	t.Run("explicit sandbox.host.local endpoint uses infra domain", func(t *testing.T) {
		clearOTLPEnv(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://sandbox.host.local:4318")
		ep, host := forwardTelemetryEndpoint()
		require.NotNil(t, ep)
		require.Equal(t, "sandbox.host.local", host)
		require.Equal(t, 4318, ep.Port)
		require.Equal(t, uint32(constants.TelemetryMarkValue), ep.Mark)
		require.Empty(t, ep.IPs)
	})

	t.Run("disabled metrics skips allow", func(t *testing.T) {
		clearOTLPEnv(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://172.17.0.1:4318")
		t.Setenv("OTEL_SDK_DISABLED", "true")
		ep, host := forwardTelemetryEndpoint()
		require.Nil(t, ep)
		require.Empty(t, host)
	})

	t.Run("invalid endpoint does not fall back to host ip", func(t *testing.T) {
		clearOTLPEnv(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "172.17.0.1:4318")
		t.Setenv("HOST_IP", "10.0.0.5")
		ep, host := forwardTelemetryEndpoint()
		require.Nil(t, ep)
		require.Empty(t, host)
	})
}

func TestBuildForwardEndpointSeedsHostsFileIPs(t *testing.T) {
	hostsPath := filepath.Join(t.TempDir(), "hosts")
	require.NoError(t, os.WriteFile(hostsPath, []byte("10.20.30.40 gateway.private\n"), 0o600))

	ep, isLiteral := buildForwardEndpoint("gateway.private", 3128, constants.ForwarderMarkValue, hostsPath)
	require.False(t, isLiteral)
	require.Equal(t, 3128, ep.Port)
	require.Equal(t, uint32(constants.ForwarderMarkValue), ep.Mark)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("10.20.30.40")}, ep.IPs)

	epLit, isLiteral := buildForwardEndpoint("10.20.30.40", 3128, constants.ForwarderMarkValue, hostsPath)
	require.True(t, isLiteral)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("10.20.30.40")}, epLit.IPs)

	epDNSOnly, isLiteral := buildForwardEndpoint("gateway.svc.cluster.local", 3128, constants.ForwarderMarkValue, hostsPath)
	require.False(t, isLiteral)
	require.Empty(t, epDNSOnly.IPs)
}

func TestNewForwardHostResolverUsesStaticSnapshotAndInProcessDNS(t *testing.T) {
	// Static snapshot IPs are returned directly without invoking DNS resolution.
	staticResolve := shared.NewForwardHostResolver(
		[]netip.Addr{netip.MustParseAddr("10.20.30.40")},
		[]string{"gateway.private"},
		func(context.Context, string) ([]nftables.ResolvedIP, error) {
			t.Fatal("DNS resolver must not run when static snapshot IPs exist")
			return nil, nil
		},
		nil,
	)
	ips, err := staticResolve(context.Background(), "gateway.private")
	require.NoError(t, err)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("10.20.30.40")}, ips)

	// Without static IPs, resolves in-process in search order, filters out
	// loopback/unspecified addresses, and populates the scoped nft set directly.
	var queried []string
	var installedDomain string
	var installed []nftables.ResolvedIP
	dnsResolve := shared.NewForwardHostResolver(
		nil,
		[]string{"gateway.team-a.svc.cluster.local", "gateway"},
		func(_ context.Context, name string) ([]nftables.ResolvedIP, error) {
			queried = append(queried, name)
			if name == "gateway.team-a.svc.cluster.local" {
				return []nftables.ResolvedIP{
					{Addr: netip.MustParseAddr("127.0.0.1"), TTL: 30 * time.Second},
					{Addr: netip.MustParseAddr("10.96.50.10"), TTL: 30 * time.Second},
					{Addr: netip.MustParseAddr("fd00::50"), TTL: 30 * time.Second},
				}, nil
			}
			return nil, nil
		},
		func(_ context.Context, domain string, resolved []nftables.ResolvedIP) error {
			installedDomain = domain
			installed = resolved
			return nil
		},
	)
	ips, err = dnsResolve(context.Background(), "gateway")
	require.NoError(t, err)
	require.Equal(t, []netip.Addr{
		netip.MustParseAddr("10.96.50.10"),
		netip.MustParseAddr("fd00::50"),
	}, ips)
	require.Equal(t, []string{"gateway.team-a.svc.cluster.local"}, queried)
	require.Equal(t, "gateway.team-a.svc.cluster.local", installedDomain)
	require.Len(t, installed, 2)
}

func TestNewForwardTelemetryDialerIsolatesHostsAndUpdatesNft(t *testing.T) {
	dir := t.TempDir()
	snapshotHosts := filepath.Join(dir, "snapshot-hosts")
	resolvPath := filepath.Join(dir, "resolv.conf")
	require.NoError(t, os.WriteFile(snapshotHosts, []byte("10.42.0.9 otel.monitoring.svc\n"), 0o600))
	require.NoError(t, os.WriteFile(resolvPath, []byte("search monitoring.svc.cluster.local\nnameserver 10.96.0.10\n"), 0o600))

	// 1. Static snapshot hosts entry pins the address in memory without DNS or /etc/hosts reads.
	epStatic := &nftables.UpstreamProxyEndpoint{
		Port: 4318,
		Mark: constants.TelemetryMarkValue,
		IPs:  dnsproxy.HostsFileIPs("otel.monitoring.svc", snapshotHosts),
	}
	var dialedAddr string
	staticDial := newForwardTelemetryDialer(
		epStatic,
		"otel.monitoring.svc",
		resolvPath,
		func(context.Context, string) ([]nftables.ResolvedIP, error) {
			t.Fatal("DNS must not run when immutable snapshot hosts provides static IPs")
			return nil, nil
		},
		nil,
		nil,
		func(_ context.Context, _, address string) (net.Conn, error) {
			dialedAddr = address
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	)
	conn, err := staticDial(context.Background(), "tcp", "otel.monitoring.svc:4318")
	require.NoError(t, err)
	_ = conn.Close()
	require.Equal(t, "10.42.0.9:4318", dialedAddr)

	// Unexpected host or port must be rejected even if the caller tries to redirect.
	_, err = staticDial(context.Background(), "tcp", "evil.example.com:4318")
	require.Error(t, err)
	_, err = staticDial(context.Background(), "tcp", "otel.monitoring.svc:9999")
	require.Error(t, err)

	// 2. Hostname without static snapshot entry resolves via in-process DNS,
	// rejects loopback rebinding, and installs allowed IPs into nft before dialing.
	epDNS := &nftables.UpstreamProxyEndpoint{Port: 4317, Mark: constants.TelemetryMarkValue}
	var nftAdded []nftables.ResolvedIP
	dnsDial := newForwardTelemetryDialer(
		epDNS,
		"collector",
		resolvPath,
		func(_ context.Context, name string) ([]nftables.ResolvedIP, error) {
			if name == "collector.monitoring.svc.cluster.local" {
				return []nftables.ResolvedIP{
					{Addr: netip.MustParseAddr("127.0.0.1"), TTL: 60 * time.Second},
					{Addr: netip.MustParseAddr("10.96.77.88"), TTL: 60 * time.Second},
				}, nil
			}
			return nil, nil
		},
		func(_ context.Context, _ string, ips []nftables.ResolvedIP) error {
			nftAdded = append(nftAdded, ips...)
			return nil
		},
		nil,
		func(_ context.Context, _, address string) (net.Conn, error) {
			require.Len(t, nftAdded, 1, "nft telemetry allow set must be updated before dialing")
			dialedAddr = address
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	)
	conn, err = dnsDial(context.Background(), "tcp", "collector:4317")
	require.NoError(t, err)
	_ = conn.Close()
	require.Equal(t, "10.96.77.88:4317", dialedAddr)

	// 3. Literal IPv6 endpoint accepts uncompressed IPv6 spelling in DialContext.
	epV6 := &nftables.UpstreamProxyEndpoint{
		Port: 4318,
		Mark: constants.TelemetryMarkValue,
		IPs:  []netip.Addr{netip.MustParseAddr("2001:db8::1")},
	}
	v6Dial := newForwardTelemetryDialer(
		epV6,
		"",
		resolvPath,
		nil,
		nil,
		nil,
		func(_ context.Context, _, address string) (net.Conn, error) {
			dialedAddr = address
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	)
	conn, err = v6Dial(context.Background(), "tcp", "[2001:0db8::1]:4318")
	require.NoError(t, err)
	_ = conn.Close()
	require.Equal(t, "[2001:db8::1]:4318", dialedAddr)
}
