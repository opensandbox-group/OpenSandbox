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

package telemetry

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func stubFallbackProbe(t *testing.T, fn func(context.Context, string, string, func(string, string, syscall.RawConn) error) bool) {
	t.Helper()
	prevProbe := probeFallbackEndpoint
	prevNow := fallbackProbeNow
	resetFallbackProbeCache()
	probeFallbackEndpoint = fn
	t.Cleanup(func() {
		probeFallbackEndpoint = prevProbe
		fallbackProbeNow = prevNow
		resetFallbackProbeCache()
	})
}

func resetFallbackProbeCache() {
	fallbackProbeMu.Lock()
	clear(fallbackProbeCache)
	clear(fallbackProbeInflight)
	fallbackProbeMu.Unlock()
}

func TestParseOTLPEndpoint(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		host string
		port string
		ok   bool
	}{
		{name: "empty", raw: "", ok: false},
		{name: "whitespace", raw: "   ", ok: false},
		{name: "url with port and path", raw: "https://collector.example:4318/v1/metrics", host: "collector.example", port: "4318", ok: true},
		{name: "url without port", raw: "https://collector.example/v1/metrics", host: "collector.example", port: "443", ok: true},
		{name: "http url without port", raw: "http://collector.example/v1/metrics", host: "collector.example", port: "80", ok: true},
		{name: "ip url", raw: "http://10.0.0.1:4317", host: "10.0.0.1", port: "4317", ok: true},
		{name: "ipv6 url", raw: "http://[::1]:4318/v1/metrics", host: "::1", port: "4318", ok: true},
		{name: "host port without scheme", raw: "collector.example:4318", ok: false},
		{name: "ip port without scheme", raw: "10.0.0.1:4318", ok: false},
		{name: "bare host", raw: "collector.example", ok: false},
		{name: "bare ip", raw: "10.0.0.1", ok: false},
		{name: "fqdn url trailing dot", raw: "http://otel-collector.ns.svc.cluster.local.:4318", host: "otel-collector.ns.svc.cluster.local", port: "4318", ok: true},
		{name: "fqdn trailing dot without scheme", raw: "otel-collector.ns.svc.cluster.local.:4318", ok: false},
		{name: "bare fqdn trailing dot", raw: "collector.example.", ok: false},
		{name: "scheme only", raw: "http://", ok: false},
		{name: "malformed url", raw: "https://:443", ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, port, ok := parseOTLPEndpoint(tc.raw)
			if ok != tc.ok {
				t.Fatalf("parseOTLPEndpoint(%q) ok=%v, want %v", tc.raw, ok, tc.ok)
			}
			if host != tc.host || port != tc.port {
				t.Fatalf("parseOTLPEndpoint(%q) = (%q, %q), want (%q, %q)", tc.raw, host, port, tc.host, tc.port)
			}
		})
	}
}

func TestOTLPEndpointHostPortPrecedence(t *testing.T) {
	t.Setenv(envOTLPMetricsEndpoint, "")
	t.Setenv(envOTLPEndpoint, "")
	host, _, ok := OTLPEndpointHostPort()
	if ok {
		t.Fatal("expected no endpoint when both env vars are unset")
	}
	if host != "" {
		t.Fatalf("expected empty host, got %q", host)
	}

	t.Setenv(envOTLPEndpoint, "https://fallback.example:4318")
	host, port, ok := OTLPEndpointHostPort()
	if !ok || host != "fallback.example" || port != "4318" {
		t.Fatalf("fallback endpoint parsed as (%q, %q, %v)", host, port, ok)
	}

	t.Setenv(envOTLPMetricsEndpoint, "https://primary.example:4317/v1/metrics")
	host, port, ok = OTLPEndpointHostPort()
	if !ok || host != "primary.example" || port != "4317" {
		t.Fatalf("metrics endpoint should win; parsed as (%q, %q, %v)", host, port, ok)
	}

	t.Setenv(envOTLPMetricsEndpoint, "   ")
	host, port, ok = OTLPEndpointHostPort()
	if !ok || host != "fallback.example" || port != "4318" {
		t.Fatalf("blank metrics endpoint should fall back; parsed as (%q, %q, %v)", host, port, ok)
	}
}

func TestOTLPEndpointEnvSet(t *testing.T) {
	t.Setenv(envOTLPMetricsEndpoint, "")
	t.Setenv(envOTLPEndpoint, "")
	if OTLPEndpointEnvSet() {
		t.Fatal("expected env unset")
	}

	t.Setenv(envOTLPEndpoint, "http://")
	if !OTLPEndpointEnvSet() {
		t.Fatal("expected env set even when unparseable")
	}

	t.Setenv(envOTLPEndpoint, "")
	t.Setenv(envOTLPMetricsEndpoint, "https://collector.example:4318")
	if !OTLPEndpointEnvSet() {
		t.Fatal("expected metrics endpoint env set")
	}
}

func TestOTLPEndpointFallbackHostPort(t *testing.T) {
	t.Setenv(envOTLPMetricsProtocol, "")
	t.Setenv(envOTLPProtocol, "")

	var probeCalls atomic.Int32
	stubFallbackProbe(t, func(_ context.Context, host, port string, _ func(string, string, syscall.RawConn) error) bool {
		probeCalls.Add(1)
		return host == defaultFallbackHost && port == otlpHTTPPort
	})

	t.Setenv(envHostIP, "10.0.0.9")
	host, port, ok := OTLPEndpointFallbackHostPort()
	if !ok || host != "10.0.0.9" || port != otlpHTTPPort {
		t.Fatalf("fallback from HOST_IP parsed as (%q, %q, %v)", host, port, ok)
	}
	if probeCalls.Load() != 0 {
		t.Fatalf("HOST_IP fallback must not probe %s (got %d probes)", defaultFallbackHost, probeCalls.Load())
	}

	t.Setenv(envHostIP, "   ")
	host, port, ok = OTLPEndpointFallbackHostPort()
	if !ok || host != defaultFallbackHost || port != otlpHTTPPort {
		t.Fatalf("reachable DNS fallback = (%q, %q, %v), want (%q, %q, true)", host, port, ok, defaultFallbackHost, otlpHTTPPort)
	}
	if probeCalls.Load() != 1 {
		t.Fatalf("expected 1 probe call, got %d", probeCalls.Load())
	}

	// Second call reuses the cached probe result for the same host:port.
	host, port, ok = OTLPEndpointFallbackHostPort()
	if !ok || host != defaultFallbackHost || port != otlpHTTPPort {
		t.Fatalf("cached DNS fallback = (%q, %q, %v), want (%q, %q, true)", host, port, ok, defaultFallbackHost, otlpHTTPPort)
	}
	if probeCalls.Load() != 1 {
		t.Fatalf("expected cached probe result without extra dial, got %d probes", probeCalls.Load())
	}

	// gRPC uses port 4317 and probes independently of 4318; probe returns false here.
	t.Setenv(envOTLPProtocol, otlpGRPCProtocol)
	host, port, ok = OTLPEndpointFallbackHostPort()
	if ok || host != "" || port != "" {
		t.Fatalf("unreachable gRPC DNS fallback = (%q, %q, %v), want empty/false", host, port, ok)
	}
	if probeCalls.Load() != 2 {
		t.Fatalf("expected separate probe for gRPC port, got %d probes", probeCalls.Load())
	}
}

func TestOTLPEndpointFallbackProbeCanceledDoesNotCache(t *testing.T) {
	t.Setenv(envOTLPMetricsProtocol, "")
	t.Setenv(envOTLPProtocol, "")
	t.Setenv(envHostIP, "")

	var probeCalls atomic.Int32
	stubFallbackProbe(t, func(_ context.Context, host, port string, _ func(string, string, syscall.RawConn) error) bool {
		probeCalls.Add(1)
		return host == defaultFallbackHost && port == otlpHTTPPort
	})

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, ok := resolveFallbackHostPort(canceledCtx, false, nil); ok {
		t.Fatal("expected canceled context to fail fallback probe")
	}
	if probeCalls.Load() != 0 {
		t.Fatalf("pre-canceled context should not invoke probe, got %d", probeCalls.Load())
	}

	host, port, ok := resolveFallbackHostPort(context.Background(), false, nil)
	if !ok || host != defaultFallbackHost || port != otlpHTTPPort {
		t.Fatalf("subsequent live probe = (%q, %q, %v), want (%q, %q, true)", host, port, ok, defaultFallbackHost, otlpHTTPPort)
	}
	if probeCalls.Load() != 1 {
		t.Fatalf("expected 1 live probe call, got %d", probeCalls.Load())
	}
}

func TestOTLPEndpointNodeFallbackSkipsDNSProbe(t *testing.T) {
	t.Setenv(envOTLPMetricsProtocol, "")
	t.Setenv(envOTLPProtocol, "")

	var probeCalls atomic.Int32
	stubFallbackProbe(t, func(context.Context, string, string, func(string, string, syscall.RawConn) error) bool {
		probeCalls.Add(1)
		return true
	})

	t.Setenv(envHostIP, "")
	if host, port, ok := OTLPEndpointNodeFallbackHostPort(); ok || host != "" || port != "" {
		t.Fatalf("node fallback without HOST_IP = (%q, %q, %v), want empty/false", host, port, ok)
	}
	if probeCalls.Load() != 0 {
		t.Fatalf("OTLPEndpointNodeFallbackHostPort must not probe DNS, got %d calls", probeCalls.Load())
	}

	t.Setenv(envHostIP, "10.0.0.12")
	host, port, ok := OTLPEndpointNodeFallbackHostPort()
	if !ok || host != "10.0.0.12" || port != otlpHTTPPort {
		t.Fatalf("node fallback with HOST_IP = (%q, %q, %v), want (10.0.0.12, %s, true)", host, port, ok, otlpHTTPPort)
	}
	if probeCalls.Load() != 0 {
		t.Fatalf("OTLPEndpointNodeFallbackHostPort must not probe DNS, got %d calls", probeCalls.Load())
	}
}

func TestOTLPEndpointFallbackSingleflight(t *testing.T) {
	t.Setenv(envOTLPMetricsProtocol, "")
	t.Setenv(envOTLPProtocol, "")
	t.Setenv(envHostIP, "")

	started := make(chan struct{})
	release := make(chan struct{})
	var probeCalls atomic.Int32
	stubFallbackProbe(t, func(context.Context, string, string, func(string, string, syscall.RawConn) error) bool {
		if probeCalls.Add(1) == 1 {
			close(started)
		}
		<-release
		return true
	})

	const callers = 16
	var wg sync.WaitGroup
	results := make([]bool, callers)
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, ok := resolveFallbackHostPort(context.Background(), false, nil)
			results[idx] = ok
		}(i)
	}
	<-started

	// A waiter whose context cancels must unblock without poisoning the leader.
	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	cancelWaiter()
	if _, _, ok := resolveFallbackHostPort(waiterCtx, false, nil); ok {
		t.Fatal("expected canceled waiter to return false")
	}

	close(release)
	wg.Wait()

	if probeCalls.Load() != 1 {
		t.Fatalf("expected 1 deduplicated probe call across %d concurrent callers, got %d", callers, probeCalls.Load())
	}
	for i, ok := range results {
		if !ok {
			t.Fatalf("caller %d got ok=false, want true", i)
		}
	}
}

func TestOTLPEndpointFallbackNegativeCacheExpires(t *testing.T) {
	t.Setenv(envOTLPMetricsProtocol, "")
	t.Setenv(envOTLPProtocol, "")
	t.Setenv(envHostIP, "")

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var reachable atomic.Bool
	var probeCalls atomic.Int32
	stubFallbackProbe(t, func(context.Context, string, string, func(string, string, syscall.RawConn) error) bool {
		probeCalls.Add(1)
		return reachable.Load()
	})
	fallbackProbeNow = func() time.Time { return now }

	// First probe fails and caches the negative result for fallbackNegativeCacheTTL.
	if _, _, ok := OTLPEndpointFallbackHostPort(); ok {
		t.Fatal("expected initial unreachable probe to return false")
	}
	if probeCalls.Load() != 1 {
		t.Fatalf("expected 1 probe call, got %d", probeCalls.Load())
	}

	// Within the negative TTL, the cached failure is returned without re-probing.
	reachable.Store(true)
	now = now.Add(fallbackNegativeCacheTTL - time.Second)
	if _, _, ok := OTLPEndpointFallbackHostPort(); ok {
		t.Fatal("expected cached negative result before TTL expiry")
	}
	if probeCalls.Load() != 1 {
		t.Fatalf("expected cached negative result without extra probe, got %d", probeCalls.Load())
	}

	// Once the negative TTL expires, the next lookup re-probes and caches the success.
	now = now.Add(2 * time.Second)
	host, port, ok := OTLPEndpointFallbackHostPort()
	if !ok || host != defaultFallbackHost || port != otlpHTTPPort {
		t.Fatalf("re-probe after negative TTL = (%q, %q, %v), want (%q, %q, true)", host, port, ok, defaultFallbackHost, otlpHTTPPort)
	}
	if probeCalls.Load() != 2 {
		t.Fatalf("expected 2 probe calls after negative TTL expiry, got %d", probeCalls.Load())
	}

	// Positive cache persists past fallbackNegativeCacheTTL.
	now = now.Add(10 * fallbackNegativeCacheTTL)
	if _, _, ok := OTLPEndpointFallbackHostPort(); !ok {
		t.Fatal("expected positive fallback cache to persist")
	}
	if probeCalls.Load() != 2 {
		t.Fatalf("expected positive cache hit without re-probe, got %d", probeCalls.Load())
	}
}

func TestDefaultProbeFallbackEndpoint(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	var controlled atomic.Int32
	if !defaultProbeFallbackEndpoint(context.Background(), host, port, func(string, string, syscall.RawConn) error {
		controlled.Add(1)
		return nil
	}) {
		t.Fatal("expected listening local TCP endpoint to pass probe")
	}
	if controlled.Load() == 0 {
		t.Fatal("expected dialControl to be invoked during probe")
	}

	_ = ln.Close()
	if defaultProbeFallbackEndpoint(context.Background(), host, port, nil) {
		t.Fatal("expected closed TCP port to fail probe")
	}

	if defaultProbeFallbackEndpoint(context.Background(), "nonexistent.sandbox.invalid", otlpHTTPPort, nil) {
		t.Fatal("expected unresolvable DNS name to fail probe")
	}
}

func TestOTLPProtocolFallbackPort(t *testing.T) {
	for _, tc := range []struct {
		name, general, metrics, port string
	}{
		{"default HTTP", "", "", "4318"},
		{"general gRPC", "grpc", "", "4317"},
		{"metrics gRPC", "http/protobuf", "grpc", "4317"},
		{"metrics HTTP", "grpc", "http/protobuf", "4318"},
		{"blank metrics", "grpc", " \t", "4317"},
		{"case insensitive", "", "GRPC", "4317"},
		{"unknown protocol", "", "unknown", "4318"},
		{"unsupported metrics overrides general", "grpc", "http/json", "4318"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envOTLPProtocol, tc.general)
			t.Setenv(envOTLPMetricsProtocol, tc.metrics)
			t.Setenv(envHostIP, "2001:db8::1")
			host, port, ok := OTLPEndpointFallbackHostPort()
			if !ok || host != "2001:db8::1" || port != tc.port {
				t.Fatalf("fallback = (%q, %q, %v), want node IP port %s", host, port, ok, tc.port)
			}
		})
	}
}

func TestOTLPGRPCEndpointPort(t *testing.T) {
	t.Setenv(envOTLPProtocol, "grpc")
	t.Setenv(envOTLPMetricsProtocol, "")
	t.Setenv(envOTLPMetricsEndpoint, "")
	for _, tc := range []struct{ endpoint, port string }{
		{"http://collector.example:4318", "4318"},
		{"https://collector.example:4317", "4317"},
		{"http://collector.example", "443"},
		{"https://collector.example", "443"},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			t.Setenv(envOTLPEndpoint, tc.endpoint)
			host, port, ok := OTLPEndpointHostPort()
			if !ok || host != "collector.example" || port != tc.port {
				t.Fatalf("gRPC endpoint = (%q, %q, %v), want port %s", host, port, ok, tc.port)
			}
		})
	}
}
