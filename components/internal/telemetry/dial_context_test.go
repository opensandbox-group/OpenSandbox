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
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	collector "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	tracecollector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func TestInitScopedDialContext(t *testing.T) {
	for _, protocol := range []string{otlpHTTPProtocol, otlpGRPCProtocol} {
		for _, secure := range []bool{false, true} {
			name := protocol + "/http"
			if secure {
				name += "s"
			}
			t.Run(name, func(t *testing.T) {
				preserveTelemetryGlobals(t)
				var exports atomic.Int32
				var server *httptest.Server
				var address string
				if protocol == otlpGRPCProtocol {
					if secure {
						service := grpc.NewServer()
						collector.RegisterMetricsServiceServer(service, &testGRPCMetricsService{exported: make(chan grpcMetricsExport, 8)})
						server = httptest.NewUnstartedServer(service)
						server.EnableHTTP2 = true
						server.StartTLS()
						t.Cleanup(service.Stop)
						address = server.Listener.Addr().String()
					} else {
						endpoint, _ := newTestGRPCCollector(t)
						address = strings.TrimPrefix(endpoint, "http://")
					}
				} else {
					server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						exports.Add(1)
						w.Header().Set("Content-Type", "application/x-protobuf")
					}))
					if secure {
						server.StartTLS()
					} else {
						server.Start()
					}
					address = server.Listener.Addr().String()
				}
				if server != nil {
					t.Cleanup(server.Close)
				}
				scheme := "http"
				// The httptest certificate includes example.com, so TLS still checks the
				// original hostname even though our private dialer connects to loopback.
				if secure {
					scheme = "https"
					cert := filepath.Join(t.TempDir(), "ca.pem")
					if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
						t.Fatal(err)
					}
					t.Setenv(envOTLPMetricsCertificate, cert)
				}
				t.Setenv(envSDKDisabled, "")
				t.Setenv(envMetricsExporter, "")
				t.Setenv(envOTLPMetricsProtocol, protocol)
				endpoint := scheme + "://example.com:4318"
				expected := "example.com:4318"
				if secure {
					endpoint = scheme + "://example.com"
					expected = "example.com:443"
				}
				t.Setenv(envOTLPMetricsEndpoint, endpoint)
				t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "3600000")
				var globalDNS, dialed, controlled atomic.Int32
				original := net.DefaultResolver
				net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
					globalDNS.Add(1)
					return nil, errors.New("test default DNS blocked")
				}}
				t.Cleanup(func() { net.DefaultResolver = original })
				control := func(string, string, syscall.RawConn) error { controlled.Add(1); return nil }
				dialer := &net.Dialer{Control: control}
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				shutdown, err := Init(ctx, Config{ServiceName: "scoped-dial-test", DialControl: control, DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
					if target != expected {
						return nil, errors.New("unexpected OTLP destination: " + target)
					}
					dialed.Add(1)
					return dialer.DialContext(ctx, network, address)
				}})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = shutdown(context.Background()) }()
				counter, err := otel.Meter("test").Int64Counter("scoped.dial.count")
				if err != nil {
					t.Fatal(err)
				}
				counter.Add(ctx, 1)
				if err := ForceFlush(ctx); err != nil {
					t.Fatal(err)
				}
				if dialed.Load() == 0 || controlled.Load() == 0 || globalDNS.Load() != 0 {
					t.Fatalf("dial=%d control=%d globalDNS=%d", dialed.Load(), controlled.Load(), globalDNS.Load())
				}
				if protocol == otlpHTTPProtocol && exports.Load() == 0 {
					t.Fatal("missing HTTP export")
				}
				before := dialed.Load()
				ordinary := &net.Dialer{}
				conn, err := ordinary.DialContext(ctx, "tcp", "unrelated.invalid:80")
				if conn != nil {
					conn.Close()
				}
				if err == nil || globalDNS.Load() == 0 || dialed.Load() != before {
					t.Fatal("ordinary client inherited scoped dialer")
				}
			})
		}
	}
}

func TestScopedHTTPTransportBoundaries(t *testing.T) {
	t.Setenv(envOTLPMetricsEndpoint, "https://example.com:4318")
	t.Setenv(envOTLPMetricsTimeout, "25")
	original := http.DefaultTransport
	tr := original.(*http.Transport).Clone()
	// Cloning a process transport must not preserve a TLS-only escape route.
	tr.DialTLSContext = func(context.Context, string, string) (net.Conn, error) {
		t.Error("inherited TLS dial hook")
		return nil, errors.New("unexpected TLS hook")
	}
	tr.DialTLS = func(string, string) (net.Conn, error) {
		t.Error("inherited legacy TLS dial hook")
		return nil, errors.New("unexpected TLS hook")
	}
	http.DefaultTransport = tr
	defer func() { http.DefaultTransport = original }()
	var dialed atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("redirect followed") }))
	defer destination.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		dialed.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, redirect.Listener.Addr().String())
	}
	client, err := controlledOTLPHTTPClient(nil, dial)
	if err != nil {
		t.Fatal(err)
	}
	transport := client.Transport.(*http.Transport)
	defer transport.CloseIdleConnections()
	if transport.Proxy != nil || transport.DialTLS != nil || transport.DialTLSContext != nil || client.Timeout != 25*time.Millisecond {
		t.Fatal("custom transport bypass or timeout drift")
	}
	response, err := client.Get("http://example.com:4318")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusTemporaryRedirect || dialed.Load() != 1 {
		t.Fatal("redirect changed destination")
	}
	// A custom TCP dialer must not bypass certificate hostname verification.
	secure := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer secure.Close()
	roots := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: secure.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envOTLPMetricsCertificate, roots)
	tlsClient, err := controlledOTLPHTTPClient(nil, func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, secure.Listener.Addr().String())
	})
	if err != nil {
		t.Fatal(err)
	}
	defer tlsClient.Transport.(*http.Transport).CloseIdleConnections()
	if _, err := tlsClient.Get("https://wrong.invalid:4318"); err == nil {
		t.Fatal("TLS hostname verification bypassed")
	}
	timeoutClient, err := controlledOTLPHTTPClient(nil, func(ctx context.Context, _, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := timeoutClient.Get("https://example.com:4318"); err == nil {
		t.Fatal("custom dial ignored HTTP timeout")
	}
}

func TestMetricDialContextDoesNotOverrideTracing(t *testing.T) {
	for _, protocol := range []string{otlpHTTPProtocol, otlpGRPCProtocol} {
		t.Run(protocol, func(t *testing.T) {
			preserveTelemetryGlobals(t)
			clearTraceEnv(t)
			var metricAddress string
			var metricReceived func() bool
			traceReceived := make(chan string, 8)
			if protocol == otlpGRPCProtocol {
				endpoint, received := newTestGRPCCollector(t)
				metricAddress = strings.TrimPrefix(endpoint, "http://")
				metricReceived = func() bool {
					select {
					case <-received:
						return true
					default:
						return false
					}
				}
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				server := grpc.NewServer()
				tracecollector.RegisterTraceServiceServer(server, &fakeGRPCTraceService{exported: traceReceived})
				go func() { _ = server.Serve(listener) }()
				t.Cleanup(server.Stop)
				t.Setenv(envOTLPTracesEndpoint, "http://"+listener.Addr().String())
			} else {
				endpoint, received := newTestCollector(t)
				metricAddress = strings.TrimPrefix(endpoint, "http://")
				metricReceived = func() bool {
					select {
					case <-received:
						return true
					default:
						return false
					}
				}
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					data, _ := io.ReadAll(r.Body)
					request := new(tracecollector.ExportTraceServiceRequest)
					if proto.Unmarshal(data, request) == nil && len(request.ResourceSpans) > 0 {
						traceReceived <- "trace"
					}
					w.WriteHeader(200)
				}))
				t.Cleanup(server.Close)
				certificate := filepath.Join(t.TempDir(), "trace-ca.pem")
				if err := os.WriteFile(certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
					t.Fatal(err)
				}
				t.Setenv(envOTLPTracesEndpoint, server.URL+"/v1/traces")
				t.Setenv(envOTLPTracesCertificate, certificate)
				// Traces must use their own TLS environment rather than the metrics CA.
				t.Setenv(envOTLPMetricsCertificate, filepath.Join(t.TempDir(), "unused-metric-ca.pem"))
			}
			t.Setenv(envOTLPMetricsProtocol, protocol)
			t.Setenv(envOTLPTracesProtocol, protocol)
			t.Setenv(envOTLPMetricsEndpoint, "http://metrics.invalid:4318")
			t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "3600000")
			var metricDials, traceControls atomic.Int32
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			shutdown, err := Init(ctx, Config{ServiceName: "separate-signal-transports", EnableTracing: true,
				DialControl: func(string, string, syscall.RawConn) error { traceControls.Add(1); return nil },
				DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
					if address != "metrics.invalid:4318" {
						return nil, errors.New("metric dialer received another signal target")
					}
					metricDials.Add(1)
					return (&net.Dialer{}).DialContext(ctx, network, metricAddress)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = shutdown(context.Background()) }()
			counter, err := otel.Meter("test").Int64Counter("metric.transport")
			if err != nil {
				t.Fatal(err)
			}
			counter.Add(ctx, 1)
			_, span := otel.Tracer("test").Start(ctx, "trace.transport")
			span.End()
			if err := ForceFlush(ctx); err != nil {
				t.Fatal(err)
			}
			if metricDials.Load() == 0 || traceControls.Load() == 0 || !metricReceived() {
				t.Fatal("metrics and traces did not use separate working transports")
			}
			select {
			case <-traceReceived:
			case <-ctx.Done():
				t.Fatal("trace exporter did not flush")
			}
		})
	}
}
