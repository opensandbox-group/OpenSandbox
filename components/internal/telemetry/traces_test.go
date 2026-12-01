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
		envSDKDisabled,
		envMetricsExporter,
		envTracesExporter,
		envOTLPEndpoint,
		envOTLPMetricsEndpoint,
		envOTLPTracesEndpoint,
		envOTLPProtocol,
		envOTLPMetricsProtocol,
		envOTLPTracesProtocol,
		envHostIP,
	} {
		t.Setenv(k, "")
	}
}

func TestInitTracingDisabledByDefaultOrEnv(t *testing.T) {
	t.Run("opt-in false keeps noop even with endpoint", func(t *testing.T) {
		preserveTelemetryGlobals(t)
		clearTraceEnv(t)
		t.Setenv(envMetricsExporter, "none")
		t.Setenv(envOTLPTracesEndpoint, "http://127.0.0.1:4318/v1/traces")

		shutdown, err := Init(context.Background(), Config{
			ServiceName:             "trace-optout-test",
			DisableEndpointFallback: true,
		})
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
		defer func() { _ = shutdown(context.Background()) }()

		if _, ok := otel.GetTracerProvider().(tracenoop.TracerProvider); !ok || tracerProvider.Load() != nil {
			t.Fatal("expected noop TracerProvider when EnableTracing is false")
		}
	})

	t.Run("enabled without endpoint keeps noop and installs W3C propagator", func(t *testing.T) {
		preserveTelemetryGlobals(t)
		clearTraceEnv(t)
		t.Setenv(envMetricsExporter, "none")

		shutdown, err := Init(context.Background(), Config{
			ServiceName:             "trace-no-endpoint-test",
			DisableEndpointFallback: true,
			EnableTracing:           true,
		})
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
		defer func() { _ = shutdown(context.Background()) }()

		if _, ok := otel.GetTracerProvider().(tracenoop.TracerProvider); !ok || tracerProvider.Load() != nil {
			t.Fatal("expected noop TracerProvider without OTLP traces endpoint")
		}
		if _, ok := otel.GetTextMapPropagator().(propagation.TraceContext); !ok {
			t.Fatalf("expected W3C TraceContext propagator, got %T", otel.GetTextMapPropagator())
		}
	})

	for _, tc := range []struct {
		name string
		envK string
		envV string
	}{
		{name: "OTEL_SDK_DISABLED=true", envK: envSDKDisabled, envV: "true"},
		{name: "OTEL_TRACES_EXPORTER=none", envK: envTracesExporter, envV: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preserveTelemetryGlobals(t)
			clearTraceEnv(t)
			t.Setenv(envMetricsExporter, "none")
			t.Setenv(envOTLPTracesEndpoint, "http://127.0.0.1:4318/v1/traces")
			t.Setenv(tc.envK, tc.envV)

			shutdown, err := Init(context.Background(), Config{
				ServiceName:             "trace-disabled-test",
				DisableEndpointFallback: true,
				EnableTracing:           true,
			})
			if err != nil {
				t.Fatalf("Init: %v", err)
			}
			defer func() { _ = shutdown(context.Background()) }()

			if _, ok := otel.GetTracerProvider().(tracenoop.TracerProvider); !ok || tracerProvider.Load() != nil {
				t.Fatalf("expected noop TracerProvider when %s=%s", tc.envK, tc.envV)
			}
		})
	}
}

func TestInitTracingExportsOverHTTP(t *testing.T) {
	preserveTelemetryGlobals(t)
	clearTraceEnv(t)
	t.Setenv(envMetricsExporter, "none")

	exported := make(chan *tracecollector.ExportTraceServiceRequest, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		req := &tracecollector.ExportTraceServiceRequest{}
		if err := proto.Unmarshal(data, req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		exported <- req
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	t.Setenv(envOTLPTracesEndpoint, srv.URL+"/v1/traces")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	shutdown, err := Init(ctx, Config{
		ServiceName:             "egress-http-trace-test",
		DisableEndpointFallback: true,
		EnableTracing:           true,
	})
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
	case req := <-exported:
		if len(req.ResourceSpans) == 0 || len(req.ResourceSpans[0].ScopeSpans) == 0 {
			t.Fatalf("expected exported span payload, got %+v", req)
		}
		gotName := req.ResourceSpans[0].ScopeSpans[0].Spans[0].Name
		if gotName != "egress.relay.policy" {
			t.Fatalf("exported span name = %q, want %q", gotName, "egress.relay.policy")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for HTTP OTLP trace export")
	}
}

type fakeGRPCTraceService struct {
	tracecollector.UnimplementedTraceServiceServer
	exported chan *tracecollector.ExportTraceServiceRequest
}

func (s *fakeGRPCTraceService) Export(_ context.Context, req *tracecollector.ExportTraceServiceRequest) (*tracecollector.ExportTraceServiceResponse, error) {
	s.exported <- req
	return &tracecollector.ExportTraceServiceResponse{}, nil
}

func TestInitTracingExportsOverGRPC(t *testing.T) {
	preserveTelemetryGlobals(t)
	clearTraceEnv(t)
	t.Setenv(envMetricsExporter, "none")

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	grpcSrv := grpc.NewServer()
	svc := &fakeGRPCTraceService{exported: make(chan *tracecollector.ExportTraceServiceRequest, 4)}
	tracecollector.RegisterTraceServiceServer(grpcSrv, svc)
	go func() { _ = grpcSrv.Serve(lis) }()
	t.Cleanup(grpcSrv.Stop)

	t.Setenv(envOTLPTracesEndpoint, "http://"+lis.Addr().String())
	t.Setenv(envOTLPTracesProtocol, "grpc")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shutdown, err := Init(ctx, Config{
		ServiceName:             "egress-grpc-trace-test",
		DisableEndpointFallback: true,
		EnableTracing:           true,
	})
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
	case req := <-svc.exported:
		if len(req.ResourceSpans) == 0 || len(req.ResourceSpans[0].ScopeSpans) == 0 {
			t.Fatalf("expected exported gRPC span payload, got %+v", req)
		}
		gotName := req.ResourceSpans[0].ScopeSpans[0].Spans[0].Name
		if gotName != "egress.relay.vault" {
			t.Fatalf("exported span name = %q, want %q", gotName, "egress.relay.vault")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for gRPC OTLP trace export")
	}
}
