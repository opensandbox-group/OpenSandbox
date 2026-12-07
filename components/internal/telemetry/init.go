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

// Package telemetry provides shared OpenTelemetry OTLP metrics setup for OpenSandbox binaries.
package telemetry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
)

// meterProvider holds the provider Init installed, so ForceFlush can reach it. Set only
// when metrics are enabled; nil otherwise.
var meterProvider atomic.Pointer[sdkmetric.MeterProvider]

// ForceFlush flushes pending metrics and traces before os.Exit, which skips deferred shutdown.
func ForceFlush(ctx context.Context) error {
	var errs []error
	if mp := meterProvider.Load(); mp != nil {
		if err := mp.ForceFlush(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if tp := tracerProvider.Load(); tp != nil {
		if err := tp.ForceFlush(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Config controls OTLP metrics export. Endpoints follow standard OTEL env vars; see metricsEnabled.
type Config struct {
	ServiceName        string
	ResourceAttributes []attribute.KeyValue
	RegisterMetrics    func() error
	// DisableEndpointFallback prevents HOST_IP, /etc/hostinfo, and
	// sandbox.host.local from enabling metrics export when no standard OTLP
	// endpoint is configured. Components keep the historical fallback behavior
	// unless they opt in to this flag.
	DisableEndpointFallback bool
	// DisableDNSFallback prevents the sandbox.host.local DNS+TCP fallback while
	// keeping HOST_IP and /etc/hostinfo fallback enabled. Used by egress, which
	// serves sandbox.host.local locally from HOST_IP and therefore should not
	// probe sandbox.host.local as its own fallback target.
	DisableDNSFallback bool
	// EnableTracing installs an OTLP TracerProvider and W3C TraceContext
	// propagator when OTEL_EXPORTER_OTLP_TRACES_ENDPOINT or
	// OTEL_EXPORTER_OTLP_ENDPOINT is configured (and tracing is not disabled).
	// When false, TracerProvider stays noop to preserve historical behavior.
	EnableTracing bool
	// DialControl, when non-nil, is applied to net.Dialer.Control for OTLP
	// exporter connections (e.g. setting SO_MARK in egress forward mode so
	// sidecar telemetry bypasses sandbox capture while staying endpoint-scoped).
	DialControl func(network, address string, c syscall.RawConn) error
	// DialContext overrides only the metrics exporter endpoint/DNS dialer.
	// The caller owns its socket controls. Traces retain their existing
	// transport; DialControl still governs fallback probes and default dials.
	DialContext func(context.Context, string, string) (net.Conn, error)
}

const (
	envOTLPMetricsEndpoint      = "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"
	envOTLPEndpoint             = "OTEL_EXPORTER_OTLP_ENDPOINT"
	envOTLPMetricsProtocol      = "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL"
	envOTLPProtocol             = "OTEL_EXPORTER_OTLP_PROTOCOL"
	envOTLPMetricsCertificate   = "OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE"
	envOTLPCertificate          = "OTEL_EXPORTER_OTLP_CERTIFICATE"
	envOTLPMetricsClientCert    = "OTEL_EXPORTER_OTLP_METRICS_CLIENT_CERTIFICATE"
	envOTLPClientCert           = "OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE"
	envOTLPMetricsClientKey     = "OTEL_EXPORTER_OTLP_METRICS_CLIENT_KEY"
	envOTLPClientKey            = "OTEL_EXPORTER_OTLP_CLIENT_KEY"
	envOTLPMetricsTimeout       = "OTEL_EXPORTER_OTLP_METRICS_TIMEOUT"
	envOTLPTimeout              = "OTEL_EXPORTER_OTLP_TIMEOUT"
	envHostIP                   = "HOST_IP"
	envSDKDisabled              = "OTEL_SDK_DISABLED"
	envMetricsExporter          = "OTEL_METRICS_EXPORTER"
	envTemporality              = "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"
	otlpHTTPPort                = "4318"
	otlpGRPCPort                = "4317"
	otlpHTTPProtocol            = "http/protobuf"
	otlpGRPCProtocol            = "grpc"
	defaultOTLPHTTPTimeout      = 10 * time.Second
	hostInfoPath                = "/etc/hostinfo"
	defaultFallbackHost         = "sandbox.host.local"
	defaultFallbackProbeTimeout = time.Second
	fallbackNegativeCacheTTL    = 30 * time.Second
)

// Init configures OTLP MeterProvider and (when EnableTracing is true) TracerProvider;
// unconfigured or disabled signals stay noop. Shutdown must be called on exit.
func Init(ctx context.Context, cfg Config) (shutdown func(context.Context) error, err error) {
	if strings.TrimSpace(cfg.ServiceName) == "" {
		return nil, errors.New("telemetry: ServiceName is required")
	}

	otel.SetTracerProvider(tracenoop.NewTracerProvider())

	res, err := buildResource(ctx, cfg.ServiceName, cfg.ResourceAttributes)
	if err != nil {
		return nil, err
	}

	var (
		mp            *sdkmetric.MeterProvider
		shutdownFuncs []func(context.Context) error
	)

	// Trace exporter misconfiguration must not disable metrics export.
	traceShutdown, err := initTracing(ctx, cfg, res)
	if err != nil {
		slog.Warn("telemetry: failed to initialize OTLP traces exporter; continuing with noop tracer", "error", err)
		otel.SetTracerProvider(tracenoop.NewTracerProvider())
		tracerProvider.Store(nil)
	} else if traceShutdown != nil {
		shutdownFuncs = append(shutdownFuncs, traceShutdown)
	}

	if enabled, fallbackHost, fallbackPort := resolveMetricsTarget(ctx, cfg); enabled {
		mexp, err := newMetricsExporter(ctx, fallbackHost, fallbackPort, cfg.DialControl, cfg.DialContext)
		if err != nil {
			if traceShutdown != nil {
				_ = traceShutdown(ctx)
				otel.SetTracerProvider(tracenoop.NewTracerProvider())
				tracerProvider.Store(nil)
			}
			return nil, err
		}
		reader := sdkmetric.NewPeriodicReader(mexp)
		mp = sdkmetric.NewMeterProvider(
			sdkmetric.WithResource(res),
			sdkmetric.WithReader(reader),
		)
		otel.SetMeterProvider(mp)
		meterProvider.Store(mp)
		shutdownFuncs = append(shutdownFuncs, mp.Shutdown)
		if cfg.RegisterMetrics != nil {
			if err := cfg.RegisterMetrics(); err != nil {
				_ = mp.Shutdown(ctx)
				otel.SetMeterProvider(noop.NewMeterProvider())
				meterProvider.Store(nil)
				if traceShutdown != nil {
					_ = traceShutdown(ctx)
					otel.SetTracerProvider(tracenoop.NewTracerProvider())
					tracerProvider.Store(nil)
				}
				return nil, err
			}
		}
	} else {
		otel.SetMeterProvider(noop.NewMeterProvider())
		meterProvider.Store(nil)
	}

	shutdown = func(ctx context.Context) error {
		var errs []error
		for i := len(shutdownFuncs) - 1; i >= 0; i-- {
			if err := shutdownFuncs[i](ctx); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	return shutdown, nil
}

func buildResource(ctx context.Context, serviceName string, extra []attribute.KeyValue) (*resource.Resource, error) {
	attrs := make([]attribute.KeyValue, 0, len(extra)+2)
	attrs = append(attrs, semconv.ServiceName(serviceName))
	hasInstanceID := false
	for _, kv := range extra {
		if kv.Key == semconv.ServiceInstanceIDKey && strings.TrimSpace(kv.Value.AsString()) != "" {
			hasInstanceID = true
		}
		attrs = append(attrs, kv)
	}
	if !hasInstanceID {
		attrs = append(attrs, semconv.ServiceInstanceID(resolveServiceInstanceID()))
	}
	return resource.New(ctx, resource.WithAttributes(attrs...))
}

// resolveServiceInstanceID ensures multi-replica Go services emit a unique
// service.instance.id so OTel Collector prometheusexporter does not drop
// colliding cumulative histograms.
func resolveServiceInstanceID() string {
	if raw := strings.TrimSpace(os.Getenv("OTEL_RESOURCE_ATTRIBUTES")); raw != "" {
		for _, pair := range strings.Split(raw, ",") {
			k, v, ok := strings.Cut(pair, "=")
			if ok && strings.TrimSpace(k) == string(semconv.ServiceInstanceIDKey) {
				if val := strings.TrimSpace(v); val != "" {
					return val
				}
			}
		}
	}
	if pod := strings.TrimSpace(os.Getenv("POD_NAME")); pod != "" {
		return pod
	}
	if host, err := os.Hostname(); err == nil {
		if host = strings.TrimSpace(host); host != "" {
			return host
		}
	}
	return uuid.NewString()
}

// Endpoint precedence: OTEL_EXPORTER_OTLP_*_ENDPOINT -> HOST_IP -> /etc/hostinfo -> sandbox.host.local.
func resolveMetricsTarget(ctx context.Context, cfg Config) (enabled bool, fallbackHost, fallbackPort string) {
	if MetricsDisabled() {
		return false, "", ""
	}
	if otlpEndpointFromEnv() != "" {
		return true, "", ""
	}
	if cfg.DisableEndpointFallback {
		return false, "", ""
	}
	host, port, ok := resolveFallbackHostPort(ctx, cfg.DisableDNSFallback, cfg.DialControl)
	return ok, host, port
}

func metricsEnabled(disableEndpointFallback bool) bool {
	enabled, _, _ := resolveMetricsTarget(context.Background(), Config{DisableEndpointFallback: disableEndpointFallback})
	return enabled
}

// MetricsDisabled reports whether a standard environment switch disables metrics.
// Exporter initialization and telemetry-specific network policy must use the same
// decision, so disabling export cannot leave an automatic collector allow rule.
func MetricsDisabled() bool {
	return strings.EqualFold(os.Getenv(envSDKDisabled), "true") ||
		strings.EqualFold(os.Getenv(envMetricsExporter), "none")
}

// newMetricsExporter keeps protocol selection separate from provider ownership.
func newMetricsExporter(ctx context.Context, fallbackHost, fallbackPort string, dialControl func(network, address string, c syscall.RawConn) error, custom ...func(context.Context, string, string) (net.Conn, error)) (sdkmetric.Exporter, error) {
	var dialContext func(context.Context, string, string) (net.Conn, error)
	if len(custom) > 0 {
		dialContext = custom[0]
	}

	protocol := otlpMetricsProtocol()
	if protocol == otlpGRPCProtocol {
		var opts []otlpmetricgrpc.Option
		if endpoint := otlpEndpointFromEnv(); endpoint != "" {
			// Let the URL scheme select TLS, then resolve its authority as a DNS target.
			opts = append(opts, otlpmetricgrpc.WithEndpointURL(endpoint))
			if parsed, err := url.Parse(endpoint); err == nil {
				if parsed.Host != "" {
					// A hostname such as dns:4317 can otherwise look like a resolver scheme.
					scheme := "dns"
					authority := parsed.Host
					if dialContext != nil {
						scheme = "passthrough"
						// Passthrough does not supply the DNS resolver's default port.
						if parsed.Port() == "" {
							authority = net.JoinHostPort(parsed.Hostname(), "443")
						}
					}
					target := url.URL{Scheme: scheme, Path: "/" + authority}
					opts = append(opts, otlpmetricgrpc.WithEndpoint(target.String()))
				}
				if parsed.Scheme == "http" {
					// Certificate env vars must not override an explicitly plaintext URL.
					opts = append(opts, otlpmetricgrpc.WithTLSCredentials(nil))
				}
			}
		} else if fallbackHost != "" {
			endpoint := grpcFallbackEndpoint(fallbackHost, fallbackPort)
			if dialContext != nil {
				endpoint = (&url.URL{Scheme: "passthrough", Path: "/" + net.JoinHostPort(fallbackHost, fallbackPort)}).String()
			}
			opts = append(opts, otlpmetricgrpc.WithEndpoint(endpoint), otlpmetricgrpc.WithInsecure(), otlpmetricgrpc.WithTLSCredentials(nil))
		}
		if dialControl != nil || dialContext != nil {
			dialer := &net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
				Control:   dialControl,
			}
			dial := dialer.DialContext
			if dialContext != nil {
				dial = dialContext
				opts = append(opts, otlpmetricgrpc.WithDialOption(grpc.WithNoProxy()))
			}
			opts = append(opts, otlpmetricgrpc.WithDialOption(grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
				return dial(ctx, "tcp", addr)
			})))
		}
		if strings.TrimSpace(os.Getenv(envTemporality)) == "" {
			opts = append(opts, otlpmetricgrpc.WithTemporalitySelector(deltaTemporalitySelector))
		}
		return otlpmetricgrpc.New(ctx, opts...)
	}
	if protocol != otlpHTTPProtocol {
		slog.Warn("telemetry: unsupported OTLP metrics protocol; using http/protobuf", "protocol", protocol)
	}
	opts := metricsClientOptions(fallbackHost, fallbackPort)
	if dialControl != nil || dialContext != nil {
		httpClient, err := controlledOTLPHTTPClient(dialControl, dialContext)
		if err != nil {
			return nil, err
		}
		opts = append(opts, otlpmetrichttp.WithHTTPClient(httpClient))
	}
	// Preserve historical aggregation only when no preference is supplied.
	// Otherwise let the exporter parse the standard environment variable.
	if strings.TrimSpace(os.Getenv(envTemporality)) == "" {
		opts = append(opts, otlpmetrichttp.WithTemporalitySelector(deltaTemporalitySelector))
	}
	return otlpmetrichttp.New(ctx, opts...)
}

func grpcFallbackEndpoint(host, port string) string {
	addr := net.JoinHostPort(host, port)
	if net.ParseIP(host) == nil {
		return (&url.URL{Scheme: "dns", Path: "/" + addr}).String()
	}
	return addr
}

type otlpHTTPClientEnv struct {
	endpoint      string
	certEnv       string
	clientCertEnv string
	clientKeyEnv  string
	timeoutEnv    string
}

func controlledOTLPHTTPClient(dialControl func(network, address string, c syscall.RawConn) error, custom ...func(context.Context, string, string) (net.Conn, error)) (*http.Client, error) {
	return controlledOTLPHTTPClientForSignal(dialControl, otlpHTTPClientEnv{
		endpoint:      otlpEndpointFromEnv(),
		certEnv:       envOTLPMetricsCertificate,
		clientCertEnv: envOTLPMetricsClientCert,
		clientKeyEnv:  envOTLPMetricsClientKey,
		timeoutEnv:    envOTLPMetricsTimeout,
	}, custom...)
}

// controlledOTLPHTTPClientForSignal builds an HTTP client with a custom
// net.Dialer.Control while preserving standard OTLP TLS certificate and timeout
// env vars (which WithHTTPClient otherwise supersedes).
func controlledOTLPHTTPClientForSignal(dialControl func(network, address string, c syscall.RawConn) error, env otlpHTTPClientEnv, custom ...func(context.Context, string, string) (net.Conn, error)) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   dialControl,
	}).DialContext
	if len(custom) > 0 && custom[0] != nil {
		tr.DialContext = custom[0]
		tr.DialTLS = nil
		tr.DialTLSContext = nil
		tr.Proxy = nil
	}

	if env.endpoint != "" {
		if parsed, err := url.Parse(env.endpoint); err == nil && strings.EqualFold(parsed.Scheme, "https") {
			var tlsCfg *tls.Config
			if certPath := firstEndpoint(os.Getenv(env.certEnv), os.Getenv(envOTLPCertificate)); certPath != "" {
				pemBytes, err := os.ReadFile(certPath)
				if err != nil {
					return nil, fmt.Errorf("telemetry: read OTLP certificate %q: %w", certPath, err)
				}
				pool := x509.NewCertPool()
				if !pool.AppendCertsFromPEM(pemBytes) {
					return nil, fmt.Errorf("telemetry: OTLP certificate %q contains no valid PEM certificates", certPath)
				}
				tlsCfg = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
			}
			if clientCert, clientKey := otlpClientCertPairForSignal(env.clientCertEnv, env.clientKeyEnv); clientCert != "" && clientKey != "" {
				pair, err := tls.LoadX509KeyPair(clientCert, clientKey)
				if err != nil {
					return nil, fmt.Errorf("telemetry: load OTLP client certificate/key: %w", err)
				}
				if tlsCfg == nil {
					tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
				}
				tlsCfg.Certificates = []tls.Certificate{pair}
			}
			if tlsCfg != nil {
				tr.TLSClientConfig = tlsCfg
			}
		}
	}

	timeout := defaultOTLPHTTPTimeout
	if rawTimeout := firstEndpoint(os.Getenv(env.timeoutEnv), os.Getenv(envOTLPTimeout)); rawTimeout != "" {
		if ms, err := strconv.Atoi(rawTimeout); err == nil && ms > 0 {
			timeout = time.Duration(ms) * time.Millisecond
		}
	}
	client := &http.Client{Transport: tr, Timeout: timeout}
	if len(custom) > 0 && custom[0] != nil {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return client, nil
}

func otlpClientCertPairForSignal(certEnv, keyEnv string) (certPath, keyPath string) {
	if c, k := strings.TrimSpace(os.Getenv(certEnv)), strings.TrimSpace(os.Getenv(keyEnv)); c != "" && k != "" {
		return c, k
	}
	if c, k := strings.TrimSpace(os.Getenv(envOTLPClientCert)), strings.TrimSpace(os.Getenv(envOTLPClientKey)); c != "" && k != "" {
		return c, k
	}
	return "", ""
}

func metricsClientOptions(fallbackHost, fallbackPort string) []otlpmetrichttp.Option {
	if otlpEndpointFromEnv() != "" || fallbackHost == "" {
		return nil
	}
	return []otlpmetrichttp.Option{
		otlpmetrichttp.WithEndpoint(net.JoinHostPort(fallbackHost, fallbackPort)),
		otlpmetrichttp.WithInsecure(),
	}
}

func otlpEndpointFromEnv() string {
	return firstEndpoint(os.Getenv(envOTLPMetricsEndpoint), os.Getenv(envOTLPEndpoint))
}

// MetricsDialEndpoint retains the exporter's transport hostname, including its
// DNS root or IPv6 zone. The ordinary sidecar only uses node IP fallback.
func MetricsDialEndpoint() string {
	if raw := otlpEndpointFromEnv(); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Hostname() == "" {
			return ""
		}
		if u.Port() == "" && otlpMetricsProtocol() == otlpGRPCProtocol {
			u.Host = net.JoinHostPort(u.Hostname(), "443")
		}
		return u.String()
	}
	if host, port, ok := OTLPEndpointNodeFallbackHostPort(); ok {
		return (&url.URL{Scheme: "http", Host: net.JoinHostPort(host, port)}).String()
	}
	return ""
}

func resolveNodeIP() (string, bool) {
	if ip := strings.TrimSpace(os.Getenv(envHostIP)); ip != "" && net.ParseIP(ip) != nil {
		return ip, true
	}
	return readHostInfoIP(hostInfoPath)
}

func readHostInfoIP(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if net.ParseIP(line) != nil {
			return line, true
		}
	}
	return "", false
}

func firstEndpoint(primary, fallback string) string {
	if s := strings.TrimSpace(primary); s != "" {
		return s
	}
	return strings.TrimSpace(fallback)
}

// deltaTemporalitySelector preserves the historical default: delta for synchronous
// Counter and Histogram, cumulative for observable instruments and UpDownCounters.
func deltaTemporalitySelector(kind sdkmetric.InstrumentKind) metricdata.Temporality {
	switch kind {
	case sdkmetric.InstrumentKindCounter,
		sdkmetric.InstrumentKindHistogram:
		return metricdata.DeltaTemporality
	default:
		return metricdata.CumulativeTemporality
	}
}
