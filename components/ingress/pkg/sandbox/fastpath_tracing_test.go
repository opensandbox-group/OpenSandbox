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

package sandbox

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	fastpathv2 "github.com/alibaba/opensandbox/ingress/pkg/fastpath/v2"
)

type recordingFastPathServer struct {
	fastpathv2.UnimplementedFastPathServiceServer

	mu         sync.Mutex
	receivedMD []metadata.MD
	failGet    bool
}

func (s *recordingFastPathServer) record(ctx context.Context) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.mu.Lock()
	s.receivedMD = append(s.receivedMD, md.Copy())
	s.mu.Unlock()
}

func (s *recordingFastPathServer) ResolveEndpoint(ctx context.Context, req *fastpathv2.ResolveEndpointRequest) (*fastpathv2.ResolveEndpointResponse, error) {
	s.record(ctx)
	return &fastpathv2.ResolveEndpointResponse{
		ProxyEndpoint:        "http://sandbox-proxy.opensandbox.svc:8080",
		RequiredHeaders:      map[string]string{FastSandboxCredential: "cred-1"},
		ExpiresAtUnixSeconds: time.Now().Add(time.Minute).Unix(),
	}, nil
}

func (s *recordingFastPathServer) GetSandbox(ctx context.Context, req *fastpathv2.GetSandboxRequest) (*fastpathv2.GetSandboxResponse, error) {
	s.record(ctx)
	if s.failGet {
		return nil, status.Error(codes.NotFound, "missing")
	}
	return &fastpathv2.GetSandboxResponse{
		Sandbox: &fastpathv2.SandboxInfo{
			Runtime:   &fastpathv2.RuntimeInfo{State: fastpathv2.RuntimeState_RUNTIME_STATE_READY},
			DataPlane: &fastpathv2.DataPlaneInfo{State: fastpathv2.DataPlaneState_DATA_PLANE_STATE_READY},
		},
	}, nil
}

func (s *recordingFastPathServer) ResumeSandbox(ctx context.Context, req *fastpathv2.ResumeSandboxRequest) (*fastpathv2.ResumeSandboxResponse, error) {
	s.record(ctx)
	return &fastpathv2.ResumeSandboxResponse{}, nil
}

func startRecordingFastPathServer(t *testing.T) (string, *recordingFastPathServer) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	rec := &recordingFastPathServer{}
	fastpathv2.RegisterFastPathServiceServer(srv, rec)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String(), rec
}

func TestFastPathProviderPropagatesW3CTraceAndRecordsClientSpans(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
	})

	addr, rec := startRecordingFastPathServer(t)
	provider, err := NewFastSandboxProvider(addr, 5*time.Second, "central-proxy", FastPathAuthConfig{Disabled: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = provider.connection.Close() })

	ctx, rootSpan := otel.Tracer("test").Start(context.Background(), "ingress.proxy")
	rootTraceID := rootSpan.SpanContext().TraceID().String()

	target := EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "ns-1", SandboxID: "sbx-1", Port: 44772}
	_, err = provider.ResolveEndpoint(ctx, target)
	require.NoError(t, err)
	_, err = provider.ProbeSandbox(ctx, target)
	require.NoError(t, err)
	_, err = provider.ResumeSandbox(ctx, target, "cp-1", "wake-req-1")
	require.NoError(t, err)

	rec.failGet = true
	_, err = provider.ProbeSandbox(ctx, target)
	require.Error(t, err)
	rootSpan.End()

	spans := exp.GetSpans()
	var clientSpans []tracetest.SpanStub
	for _, s := range spans {
		if s.SpanKind == oteltrace.SpanKindClient {
			clientSpans = append(clientSpans, s)
		}
	}
	require.Len(t, clientSpans, 4)
	require.Len(t, rec.receivedMD, 4)

	for i, sp := range clientSpans {
		require.Equal(t, rootTraceID, sp.SpanContext.TraceID().String())
		require.Equal(t, rootSpan.SpanContext().SpanID(), sp.Parent.SpanID())
		tps := rec.receivedMD[i].Get("traceparent")
		require.Len(t, tps, 1)
		require.Contains(t, tps[0], "00-"+rootTraceID+"-"+sp.SpanContext.SpanID().String()+"-")
	}

	require.Equal(t, "fastpath.v2.FastPathService/ResolveEndpoint", clientSpans[0].Name)
	require.Contains(t, clientSpans[0].Attributes, attribute.String("fast_sandbox.namespace", "ns-1"))
	require.Contains(t, clientSpans[0].Attributes, attribute.String("fast_sandbox.sandbox_name", "sbx-1"))
	require.Contains(t, clientSpans[0].Attributes, attribute.Int64("fast_sandbox.target_port", 44772))

	require.Equal(t, "fastpath.v2.FastPathService/ResumeSandbox", clientSpans[2].Name)
	require.Contains(t, clientSpans[2].Attributes, attribute.String("fast_sandbox.request_id", "wake-req-1"))

	require.Equal(t, otelcodes.Error, clientSpans[3].Status.Code)
	require.Contains(t, clientSpans[3].Attributes, attribute.Int("rpc.grpc.status_code", int(codes.NotFound)))
}

func TestFastPathProviderPassesThroughRemoteTraceWhenNoopProvider(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tracenoop.NewTracerProvider())
	t.Cleanup(func() { otel.SetTracerProvider(prevTP) })

	addr, rec := startRecordingFastPathServer(t)
	provider, err := NewFastSandboxProvider(addr, 5*time.Second, "central-proxy", FastPathAuthConfig{Disabled: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = provider.connection.Close() })

	const tpHeader = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	ctx := propagation.TraceContext{}.Extract(context.Background(), propagation.MapCarrier{
		"traceparent": tpHeader,
		"tracestate":  "k=v",
	})

	target := EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "ns-1", SandboxID: "sbx-1", Port: 44772}
	_, err = provider.ResolveEndpoint(ctx, target)
	require.NoError(t, err)

	require.Len(t, rec.receivedMD, 1)
	require.Equal(t, []string{tpHeader}, rec.receivedMD[0].Get("traceparent"))
	require.Equal(t, []string{"k=v"}, rec.receivedMD[0].Get("tracestate"))
}
