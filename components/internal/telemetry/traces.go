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
	"crypto/tls"
	"crypto/x509"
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
)

// tracerProvider holds the provider Init installed when tracing is enabled.
var tracerProvider atomic.Pointer[sdktrace.TracerProvider]

// TracesDisabled reports whether a standard environment switch disables traces.
func TracesDisabled() bool {
	return strings.EqualFold(os.Getenv(envSDKDisabled), "true") ||
		strings.EqualFold(os.Getenv(envTracesExporter), "none")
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
		httpClient, err := controlledOTLPTracesHTTPClient(dialControl)
		if err != nil {
			return nil, err
		}
		opts = append(opts, otlptracehttp.WithHTTPClient(httpClient))
	}
	return otlptracehttp.New(ctx, opts...)
}

func controlledOTLPTracesHTTPClient(dialControl func(network, address string, c syscall.RawConn) error) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   dialControl,
	}).DialContext

	if endpoint := otlpTracesEndpointFromEnv(); endpoint != "" {
		if parsed, err := url.Parse(endpoint); err == nil && strings.EqualFold(parsed.Scheme, "https") {
			var tlsCfg *tls.Config
			if certPath := firstEndpoint(os.Getenv(envOTLPTracesCertificate), os.Getenv(envOTLPCertificate)); certPath != "" {
				pemBytes, err := os.ReadFile(certPath)
				if err != nil {
					return nil, fmt.Errorf("telemetry: read OTLP traces certificate %q: %w", certPath, err)
				}
				pool := x509.NewCertPool()
				if !pool.AppendCertsFromPEM(pemBytes) {
					return nil, fmt.Errorf("telemetry: OTLP traces certificate %q contains no valid PEM certificates", certPath)
				}
				tlsCfg = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
			}
			if clientCert, clientKey := otlpTracesClientCertPair(); clientCert != "" && clientKey != "" {
				pair, err := tls.LoadX509KeyPair(clientCert, clientKey)
				if err != nil {
					return nil, fmt.Errorf("telemetry: load OTLP traces client certificate/key: %w", err)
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
	if rawTimeout := firstEndpoint(os.Getenv(envOTLPTracesTimeout), os.Getenv(envOTLPTimeout)); rawTimeout != "" {
		if ms, err := strconv.Atoi(rawTimeout); err == nil && ms > 0 {
			timeout = time.Duration(ms) * time.Millisecond
		}
	}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

func otlpTracesClientCertPair() (certPath, keyPath string) {
	if c, k := strings.TrimSpace(os.Getenv(envOTLPTracesClientCert)), strings.TrimSpace(os.Getenv(envOTLPTracesClientKey)); c != "" && k != "" {
		return c, k
	}
	if c, k := strings.TrimSpace(os.Getenv(envOTLPClientCert)), strings.TrimSpace(os.Getenv(envOTLPClientKey)); c != "" && k != "" {
		return c, k
	}
	return "", ""
}
