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
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// OTLPEndpointHostPort returns the host and port of the configured OTLP
// endpoint. Endpoint precedence matches the exporters:
// OTEL_EXPORTER_OTLP_METRICS_ENDPOINT, then OTEL_EXPORTER_OTLP_ENDPOINT.
// The value must be a URL (scheme://host[:port][/path]), matching the
// OTLP exporter env-var form; bare host:port or host values are invalid
// because the exporter parses them as opaque URLs with an empty host.
// Without a port, gRPC uses its resolver default (443); HTTP uses the scheme default.
// Domain hosts are returned without the trailing dot, matching DNS policy
// normalization. ok is false when no endpoint is configured or it cannot
// be parsed.
func OTLPEndpointHostPort() (host, port string, ok bool) {
	raw := otlpEndpointFromEnv()
	if raw == "" {
		return "", "", false
	}
	host, port, ok = parseOTLPEndpoint(raw)
	if ok && otlpMetricsProtocol() == otlpGRPCProtocol {
		u, _ := url.Parse(strings.TrimSpace(raw))
		if u.Port() == "" {
			port = "443" // Match the gRPC DNS resolver, including plaintext URLs.
		}
	}
	return host, port, ok
}

// OTLPEndpointEnvSet reports whether any OTEL endpoint env var is non-blank,
// regardless of whether it parses. Callers that also use
// OTLPEndpointFallbackHostPort need this to distinguish "unset" from
// "configured but invalid": the exporter never falls back once an endpoint
// env var is set, so neither should the auto-allow logic.
func OTLPEndpointEnvSet() bool {
	return otlpEndpointFromEnv() != ""
}

// OTLPEndpointNodeFallbackHostPort returns the node-IP fallback destination used
// only when no OTEL endpoint env var is set: HOST_IP, then /etc/hostinfo, on
// port 4317 for gRPC or 4318 for HTTP. Unlike OTLPEndpointFallbackHostPort, it
// never probes sandbox.host.local (matching Config.DisableDNSFallback).
func OTLPEndpointNodeFallbackHostPort() (host, port string, ok bool) {
	ip, ok := resolveNodeIP()
	if !ok {
		return "", "", false
	}
	return ip, fallbackPort(), true
}

// OTLPEndpointFallbackHostPort returns the exporter fallback destination used
// only when no OTEL endpoint env var is set: the resolved node IP
// (HOST_IP, then /etc/hostinfo), or otherwise sandbox.host.local when it
// resolves via DNS and accepts a TCP connection on the fallback port (4317 for
// gRPC or 4318 for HTTP). ok is false when no fallback target is available.
func OTLPEndpointFallbackHostPort() (host, port string, ok bool) {
	return resolveFallbackHostPort(context.Background(), false, nil)
}

type fallbackProbeEntry struct {
	reachable bool
	expiresAt time.Time // zero means positive cache entry (no expiration)
}

type fallbackProbeCall struct {
	done      chan struct{}
	reachable bool
	cacheable bool
}

var (
	fallbackProbeMu       sync.Mutex
	fallbackProbeCache    = map[string]fallbackProbeEntry{}
	fallbackProbeInflight = map[string]*fallbackProbeCall{}
	fallbackProbeNow      = time.Now
	// probeFallbackEndpoint verifies that host:port resolves via DNS and accepts
	// a TCP connection within defaultFallbackProbeTimeout. Overridden in tests.
	probeFallbackEndpoint = defaultProbeFallbackEndpoint
)

func resolveFallbackHostPort(ctx context.Context, disableDNSFallback bool, dialControl func(network, address string, c syscall.RawConn) error) (host, port string, ok bool) {
	if host, port, ok := OTLPEndpointNodeFallbackHostPort(); ok {
		return host, port, true
	}
	if disableDNSFallback {
		return "", "", false
	}
	port = fallbackPort()
	if probeCachedFallbackEndpoint(ctx, defaultFallbackHost, port, dialControl) {
		return defaultFallbackHost, port, true
	}
	return "", "", false
}

func fallbackPort() string {
	if otlpMetricsProtocol() == otlpGRPCProtocol {
		return otlpGRPCPort
	}
	return otlpHTTPPort
}

func probeCachedFallbackEndpoint(ctx context.Context, host, port string, dialControl func(network, address string, c syscall.RawConn) error) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	key := net.JoinHostPort(host, port)
	fallbackProbeMu.Lock()
	if entry, ok := fallbackProbeCache[key]; ok {
		if entry.expiresAt.IsZero() || fallbackProbeNow().Before(entry.expiresAt) {
			fallbackProbeMu.Unlock()
			return entry.reachable
		}
		delete(fallbackProbeCache, key)
	}
	if call, ok := fallbackProbeInflight[key]; ok {
		fallbackProbeMu.Unlock()
		if ctx == nil {
			<-call.done
			return call.reachable
		}
		select {
		case <-call.done:
			return call.reachable
		case <-ctx.Done():
			return false
		}
	}
	call := &fallbackProbeCall{done: make(chan struct{})}
	fallbackProbeInflight[key] = call
	fallbackProbeMu.Unlock()

	defer func() {
		fallbackProbeMu.Lock()
		delete(fallbackProbeInflight, key)
		if call.cacheable {
			entry := fallbackProbeEntry{reachable: call.reachable}
			if !call.reachable {
				entry.expiresAt = fallbackProbeNow().Add(fallbackNegativeCacheTTL)
			}
			fallbackProbeCache[key] = entry
		}
		close(call.done)
		fallbackProbeMu.Unlock()
	}()

	call.reachable = probeFallbackEndpoint(ctx, host, port, dialControl)
	call.cacheable = ctx == nil || ctx.Err() == nil
	return call.reachable
}

func defaultProbeFallbackEndpoint(ctx context.Context, host, port string, dialControl func(network, address string, c syscall.RawConn) error) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, defaultFallbackProbeTimeout)
	defer cancel()
	dialer := &net.Dialer{
		Timeout: defaultFallbackProbeTimeout,
		Control: dialControl,
	}
	conn, err := dialer.DialContext(probeCtx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// otlpMetricsProtocol applies signal-specific precedence before normalization.
// Unsupported values are reported once by Init and use the HTTP fallback.
func otlpMetricsProtocol() string {
	protocol := strings.TrimSpace(os.Getenv(envOTLPMetricsProtocol))
	if protocol == "" {
		protocol = strings.TrimSpace(os.Getenv(envOTLPProtocol))
	}
	if protocol == "" {
		return otlpHTTPProtocol
	}
	return strings.ToLower(protocol)
}

func parseOTLPEndpoint(raw string) (host, port string, ok bool) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		return "", "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", false
	}
	host = strings.TrimRight(strings.TrimSpace(u.Hostname()), ".")
	if host == "" {
		return "", "", false
	}
	port = u.Port()
	if port == "" {
		port = defaultPortForScheme(u.Scheme)
	}
	return host, port, true
}

func defaultPortForScheme(scheme string) string {
	switch strings.ToLower(scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}
