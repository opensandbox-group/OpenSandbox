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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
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
	} {
		t.Setenv(k, "")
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
