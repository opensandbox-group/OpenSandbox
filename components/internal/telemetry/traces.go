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
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
)

const (
	envOTLPTracesEndpoint    = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	envOTLPTracesProtocol    = "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"
	envOTLPTracesCertificate = "OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE"
	envOTLPTracesClientCert  = "OTEL_EXPORTER_OTLP_TRACES_CLIENT_CERTIFICATE"
	envOTLPTracesClientKey   = "OTEL_EXPORTER_OTLP_TRACES_CLIENT_KEY"
	envOTLPTracesTimeout     = "OTEL_EXPORTER_OTLP_TRACES_TIMEOUT"
	envTracesExporter        = "OTEL_TRACES_EXPORTER"
	envTracesSampler         = "OTEL_TRACES_SAMPLER"
	envTracesSamplerArg      = "OTEL_TRACES_SAMPLER_ARG"
)

// tracerProvider holds the provider Init installed when tracing is enabled.
var tracerProvider atomic.Pointer[sdktrace.TracerProvider]

// TracesDisabled reports whether a standard environment switch disables traces.
func TracesDisabled() bool {
	return strings.EqualFold(os.Getenv(envSDKDisabled), "true") ||
		strings.EqualFold(os.Getenv(envTracesExporter), "none")
}

// OTLPTracesEndpointEnvSet reports whether OTEL_EXPORTER_OTLP_TRACES_ENDPOINT
// is set. A component that exports metrics by default uses it to keep traces
// an explicit choice.
func OTLPTracesEndpointEnvSet() bool {
	return strings.TrimSpace(os.Getenv(envOTLPTracesEndpoint)) != ""
}

func otlpTracesEndpointFromEnv() string {
	return firstEndpoint(os.Getenv(envOTLPTracesEndpoint), os.Getenv(envOTLPEndpoint))
}

func otlpTracesProtocol() string {
	protocol := firstEndpoint(os.Getenv(envOTLPTracesProtocol), os.Getenv(envOTLPProtocol))
	if protocol == "" {
		return otlpHTTPProtocol
	}
	return strings.ToLower(protocol)
}

func initTracing(ctx context.Context, cfg Config, res *resource.Resource) (func(context.Context) error, error) {
	if !cfg.EnableTracing {
		otel.SetTracerProvider(tracenoop.NewTracerProvider())
		tracerProvider.Store(nil)
		return nil, nil
	}

	// Match fast-sandbox's wire contract: W3C Trace Context (traceparent/tracestate) only.
	otel.SetTextMapPropagator(propagation.TraceContext{})

	if TracesDisabled() || otlpTracesEndpointFromEnv() == "" {
		otel.SetTracerProvider(tracenoop.NewTracerProvider())
		tracerProvider.Store(nil)
		return nil, nil
	}

	exp, err := newTracesExporter(ctx, cfg.DialControl)
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(resolveTracesSampler()),
		sdktrace.WithBatcher(exp),
	)
	otel.SetTracerProvider(tp)
	tracerProvider.Store(tp)
	return func(shutdownCtx context.Context) error {
		tracerProvider.Store(nil)
		return tp.Shutdown(shutdownCtx)
	}, nil
}

func newTracesExporter(ctx context.Context, dialControl func(network, address string, c syscall.RawConn) error) (sdktrace.SpanExporter, error) {
	protocol := otlpTracesProtocol()
	if protocol == otlpGRPCProtocol {
		var opts []otlptracegrpc.Option
		if endpoint := otlpTracesEndpointFromEnv(); endpoint != "" {
			opts = append(opts, otlptracegrpc.WithEndpointURL(endpoint))
			if parsed, err := url.Parse(endpoint); err == nil {
				if parsed.Host != "" {
					target := url.URL{Scheme: "dns", Path: "/" + parsed.Host}
					opts = append(opts, otlptracegrpc.WithEndpoint(target.String()))
				}
				if parsed.Scheme == "http" {
					opts = append(opts, otlptracegrpc.WithTLSCredentials(nil))
				}
			}
		}
		if dialControl != nil {
			dialer := &net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
				Control:   dialControl,
			}
			opts = append(opts, otlptracegrpc.WithDialOption(grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
				return dialer.DialContext(ctx, "tcp", addr)
			})))
		}
		return otlptracegrpc.New(ctx, opts...)
	}
	if protocol != otlpHTTPProtocol {
		slog.Warn("telemetry: unsupported OTLP traces protocol; using http/protobuf", "protocol", protocol)
	}
	var opts []otlptracehttp.Option
	if dialControl != nil {
		httpClient, err := controlledOTLPHTTPClientForSignal(dialControl, otlpHTTPClientEnv{
			endpoint:      otlpTracesEndpointFromEnv(),
			certEnv:       envOTLPTracesCertificate,
			clientCertEnv: envOTLPTracesClientCert,
			clientKeyEnv:  envOTLPTracesClientKey,
			timeoutEnv:    envOTLPTracesTimeout,
		})
		if err != nil {
			return nil, err
		}
		opts = append(opts, otlptracehttp.WithHTTPClient(httpClient))
	}
	return otlptracehttp.New(ctx, opts...)
}

// resolveTracesSampler parses standard OTEL_TRACES_SAMPLER and
// OTEL_TRACES_SAMPLER_ARG environment variables (Go's sdktrace does not read
// them automatically). Defaults to ParentBased(AlwaysSample).
func resolveTracesSampler() sdktrace.Sampler {
	name := strings.ToLower(strings.TrimSpace(os.Getenv(envTracesSampler)))
	switch name {
	case "", "parentbased_always_on":
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	case "always_on":
		return sdktrace.AlwaysSample()
	case "always_off":
		return sdktrace.NeverSample()
	case "parentbased_always_off":
		return sdktrace.ParentBased(sdktrace.NeverSample())
	case "traceidratio":
		return sdktrace.TraceIDRatioBased(parseTracesSamplerRatio())
	case "parentbased_traceidratio":
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(parseTracesSamplerRatio()))
	default:
		slog.Warn("telemetry: unsupported OTEL_TRACES_SAMPLER; using parentbased_always_on", "sampler", name)
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	}
}

func parseTracesSamplerRatio() float64 {
	raw := strings.TrimSpace(os.Getenv(envTracesSamplerArg))
	if raw == "" {
		return 1.0
	}
	ratio, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < 0.0 || ratio > 1.0 {
		slog.Warn("telemetry: invalid OTEL_TRACES_SAMPLER_ARG; using 1.0", "arg", raw)
		return 1.0
	}
	return ratio
}
