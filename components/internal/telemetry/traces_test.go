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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	oteltrace "go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	tracecollector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func clearTraceEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		envSDKDisabled, envMetricsExporter, envTracesExporter,
		envOTLPEndpoint, envOTLPMetricsEndpoint, envOTLPTracesEndpoint,
		envOTLPProtocol, envOTLPMetricsProtocol, envOTLPTracesProtocol, envHostIP,
		envTracesSampler, envTracesSamplerArg,
	} {
		t.Setenv(k, "")
	}
}

func TestOTLPTracesEndpointEnvSet(t *testing.T) {
	clearTraceEnv(t)
	t.Setenv(envOTLPEndpoint, "http://127.0.0.1:4318")
	if OTLPTracesEndpointEnvSet() {
		t.Fatal("the shared endpoint must not count as a traces endpoint")
	}
	t.Setenv(envOTLPTracesEndpoint, " ")
	if OTLPTracesEndpointEnvSet() {
		t.Fatal("a blank traces endpoint must not count")
	}
	t.Setenv(envOTLPTracesEndpoint, "http://127.0.0.1:4318/v1/traces")
	if !OTLPTracesEndpointEnvSet() {
		t.Fatal("want the traces endpoint to be reported")
	}
}

func TestInitTracingDisabledCases(t *testing.T) {
	for _, tc := range []struct {
		name   string
		enable bool
		envs   map[string]string
	}{
		{name: "opt-in false", enable: false, envs: map[string]string{envOTLPTracesEndpoint: "http://127.0.0.1:4318/v1/traces"}},
		{name: "no endpoint", enable: true},
		{name: "OTEL_SDK_DISABLED", enable: true, envs: map[string]string{envOTLPTracesEndpoint: "http://127.0.0.1:4318/v1/traces", envSDKDisabled: "true"}},
		{name: "OTEL_TRACES_EXPORTER=none", enable: true, envs: map[string]string{envOTLPTracesEndpoint: "http://127.0.0.1:4318/v1/traces", envTracesExporter: "none"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preserveTelemetryGlobals(t)
			clearTraceEnv(t)
			t.Setenv(envMetricsExporter, "none")
			for k, v := range tc.envs {
				t.Setenv(k, v)
			}
			shutdown, err := Init(context.Background(), Config{ServiceName: "trace-test", DisableEndpointFallback: true, EnableTracing: tc.enable})
			if err != nil {
				t.Fatalf("Init: %v", err)
			}
			defer func() { _ = shutdown(context.Background()) }()
			if _, ok := otel.GetTracerProvider().(tracenoop.TracerProvider); !ok || tracerProvider.Load() != nil {
				t.Fatal("expected noop TracerProvider")
			}
			if tc.enable {
				if _, ok := otel.GetTextMapPropagator().(propagation.TraceContext); !ok {
					t.Fatalf("expected W3C TraceContext propagator, got %T", otel.GetTextMapPropagator())
				}
			}
		})
	}
}

type fakeGRPCTraceService struct {
	tracecollector.UnimplementedTraceServiceServer
	exported chan string
}

func (s *fakeGRPCTraceService) Export(_ context.Context, req *tracecollector.ExportTraceServiceRequest) (*tracecollector.ExportTraceServiceResponse, error) {
	if len(req.ResourceSpans) > 0 && len(req.ResourceSpans[0].ScopeSpans) > 0 {
		s.exported <- req.ResourceSpans[0].ScopeSpans[0].Spans[0].Name
	}
	return &tracecollector.ExportTraceServiceResponse{}, nil
}

func TestInitTracingExportsHTTPAndGRPC(t *testing.T) {
	t.Run("http/protobuf", func(t *testing.T) {
		preserveTelemetryGlobals(t)
		clearTraceEnv(t)
		t.Setenv(envMetricsExporter, "none")

		exported := make(chan string, 2)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			req := &tracecollector.ExportTraceServiceRequest{}
			if proto.Unmarshal(data, req) == nil && len(req.ResourceSpans) > 0 && len(req.ResourceSpans[0].ScopeSpans) > 0 {
				exported <- req.ResourceSpans[0].ScopeSpans[0].Spans[0].Name
			}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)
		t.Setenv(envOTLPTracesEndpoint, srv.URL+"/v1/traces")

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdown, err := Init(ctx, Config{ServiceName: "http-trace-test", DisableEndpointFallback: true, EnableTracing: true})
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
		defer func() { _ = shutdown(context.Background()) }()

		_, span := otel.Tracer("test").Start(ctx, "egress.relay.policy")
		span.End()
		if err := ForceFlush(ctx); err != nil {
			t.Fatalf("ForceFlush: %v", err)
		}
		select {
		case got := <-exported:
			if got != "egress.relay.policy" {
				t.Fatalf("got span %q, want egress.relay.policy", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for HTTP trace export")
		}
	})

	t.Run("grpc", func(t *testing.T) {
		preserveTelemetryGlobals(t)
		clearTraceEnv(t)
		t.Setenv(envMetricsExporter, "none")

		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		grpcSrv := grpc.NewServer()
		svc := &fakeGRPCTraceService{exported: make(chan string, 2)}
		tracecollector.RegisterTraceServiceServer(grpcSrv, svc)
		go func() { _ = grpcSrv.Serve(lis) }()
		t.Cleanup(grpcSrv.Stop)

		t.Setenv(envOTLPTracesEndpoint, "http://"+lis.Addr().String())
		t.Setenv(envOTLPTracesProtocol, "grpc")

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdown, err := Init(ctx, Config{ServiceName: "grpc-trace-test", DisableEndpointFallback: true, EnableTracing: true})
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
		defer func() { _ = shutdown(context.Background()) }()

		_, span := otel.Tracer("test").Start(ctx, "egress.relay.vault")
		span.End()
		if err := ForceFlush(ctx); err != nil {
			t.Fatalf("ForceFlush: %v", err)
		}
		select {
		case got := <-svc.exported:
			if got != "egress.relay.vault" {
				t.Fatalf("got span %q, want egress.relay.vault", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for gRPC trace export")
		}
	})
}

func TestBuildResourceIncludesServiceInstanceID(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=test,service.instance.id=attr-id-1")
	t.Setenv("POD_NAME", "pod-ignored")
	res, err := buildResource(context.Background(), "svc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := res.Set().Value(semconv.ServiceInstanceIDKey); !ok || v.AsString() != "attr-id-1" {
		t.Fatalf("got service.instance.id=%q (ok=%v), want attr-id-1", v.AsString(), ok)
	}

	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	t.Setenv("POD_NAME", "pod-name-2")
	res, err = buildResource(context.Background(), "svc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := res.Set().Value(semconv.ServiceInstanceIDKey); !ok || v.AsString() != "pod-name-2" {
		t.Fatalf("got service.instance.id=%q (ok=%v), want pod-name-2", v.AsString(), ok)
	}

	t.Setenv("POD_NAME", "")
	res, err = buildResource(context.Background(), "svc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := res.Set().Value(semconv.ServiceInstanceIDKey); !ok || v.AsString() == "" {
		t.Fatal("expected non-empty fallback service.instance.id")
	}
}

func TestInitTraceFailureDegradesWithoutDisablingMetrics(t *testing.T) {
	preserveTelemetryGlobals(t)
	clearTraceEnv(t)
	collectorURL, _ := newTestCollector(t)
	t.Setenv(envOTLPMetricsEndpoint, collectorURL+"/v1/metrics")
	t.Setenv(envOTLPTracesEndpoint, "https://127.0.0.1:4318/v1/traces")
	t.Setenv(envOTLPTracesCertificate, filepath.Join(t.TempDir(), "missing.pem"))

	shutdown, err := Init(context.Background(), Config{
		ServiceName:             "degrade-test",
		DisableEndpointFallback: true,
		EnableTracing:           true,
		DialControl:             func(string, string, syscall.RawConn) error { return nil },
	})
	if err != nil {
		t.Fatalf("Init must not fail when only traces exporter fails: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	if _, ok := otel.GetTracerProvider().(tracenoop.TracerProvider); !ok || tracerProvider.Load() != nil {
		t.Fatal("expected noop TracerProvider after traces init error")
	}
	if meterProvider.Load() == nil {
		t.Fatal("expected active MeterProvider despite traces init error")
	}
}

func TestInitTracingAppliesDialControlWithMTLS(t *testing.T) {
	preserveTelemetryGlobals(t)
	clearTraceEnv(t)
	t.Setenv(envMetricsExporter, "none")

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(caPEM)

	issue := func(serial int64, isServer bool) ([]byte, []byte) {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature,
		}
		if isServer {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
			tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		} else {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caTmpl, &k.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		kDER, _ := x509.MarshalECPrivateKey(k)
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kDER})
	}

	sCert, sKey := issue(2, true)
	sPair, err := tls.X509KeyPair(sCert, sKey)
	if err != nil {
		t.Fatal(err)
	}
	cCert, cKey := issue(3, false)
	dir := t.TempDir()
	caFile, certFile, keyFile := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "c.pem"), filepath.Join(dir, "c.key")
	for p, b := range map[string][]byte{caFile: caPEM, certFile: cCert, keyFile: cKey} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	exported := make(chan string, 2)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		req := &tracecollector.ExportTraceServiceRequest{}
		if proto.Unmarshal(data, req) == nil && len(req.ResourceSpans) > 0 && len(req.ResourceSpans[0].ScopeSpans) > 0 {
			exported <- req.ResourceSpans[0].ScopeSpans[0].Spans[0].Name
		}
		w.WriteHeader(http.StatusOK)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{sPair}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: caPool, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	t.Setenv(envOTLPTracesEndpoint, srv.URL+"/v1/traces")
	t.Setenv(envOTLPTracesCertificate, caFile)
	t.Setenv(envOTLPTracesClientCert, certFile)
	t.Setenv(envOTLPTracesClientKey, keyFile)
	t.Setenv(envOTLPTracesTimeout, "5000")

	var dialed atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shutdown, err := Init(ctx, Config{
		ServiceName:             "mtls-trace-test",
		DisableEndpointFallback: true,
		EnableTracing:           true,
		DialControl: func(string, string, syscall.RawConn) error {
			dialed.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	_, span := otel.Tracer("test").Start(ctx, "mtls.span")
	span.End()
	if err := ForceFlush(ctx); err != nil {
		t.Fatalf("ForceFlush: %v", err)
	}
	select {
	case got := <-exported:
		if got != "mtls.span" {
			t.Fatalf("got %q, want mtls.span", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for mTLS trace export")
	}
	if dialed.Load() == 0 {
		t.Fatal("expected DialControl to be called for mTLS trace export")
	}
}

func TestResolveTracesSampler(t *testing.T) {
	sampledParent := oteltrace.ContextWithRemoteSpanContext(context.Background(), oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    oteltrace.TraceID{1},
		SpanID:     oteltrace.SpanID{1},
		TraceFlags: oteltrace.FlagsSampled,
		Remote:     true,
	}))
	for _, tc := range []struct {
		name           string
		sampler        string
		arg            string
		parent         context.Context
		wantRecordSpan bool
	}{
		{"default root", "", "", context.Background(), true},
		{"ratio 0 drops root", "parentbased_traceidratio", "0", context.Background(), false},
		{"ratio 0 honors sampled parent", "parentbased_traceidratio", "0", sampledParent, true},
		{"always_off drops sampled parent", "always_off", "", sampledParent, false},
		{"traceidratio 0 drops sampled parent", "traceidratio", "0", sampledParent, false},
		{"invalid ratio falls back to 1.0", "parentbased_traceidratio", "not-a-float", context.Background(), true},
		{"unknown sampler falls back", "bogus", "", context.Background(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envTracesSampler, tc.sampler)
			t.Setenv(envTracesSamplerArg, tc.arg)
			res := resolveTracesSampler().ShouldSample(sdktrace.SamplingParameters{
				ParentContext: tc.parent,
				TraceID:       oteltrace.TraceID{2},
			})
			got := res.Decision == sdktrace.RecordAndSample
			if got != tc.wantRecordSpan {
				t.Fatalf("decision=%v, want sampled=%v", res.Decision, tc.wantRecordSpan)
			}
		})
	}
}
