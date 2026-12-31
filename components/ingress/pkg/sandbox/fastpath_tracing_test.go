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

func (s *recordingFastPathServer) rec(ctx context.Context) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.mu.Lock()
	s.receivedMD = append(s.receivedMD, md.Copy())
	s.mu.Unlock()
}

func (s *recordingFastPathServer) ResolveEndpoint(ctx context.Context, _ *fastpathv2.ResolveEndpointRequest) (*fastpathv2.ResolveEndpointResponse, error) {
	s.rec(ctx)
	return &fastpathv2.ResolveEndpointResponse{
		ProxyEndpoint:        "http://sandbox-proxy:8080",
		RequiredHeaders:      map[string]string{FastSandboxCredential: "cred-1"},
		ExpiresAtUnixSeconds: time.Now().Add(time.Minute).Unix(),
	}, nil
}

func (s *recordingFastPathServer) GetSandbox(ctx context.Context, _ *fastpathv2.GetSandboxRequest) (*fastpathv2.GetSandboxResponse, error) {
	s.rec(ctx)
	if s.failGet {
		return nil, status.Error(codes.NotFound, "missing")
	}
	return &fastpathv2.GetSandboxResponse{Sandbox: &fastpathv2.SandboxInfo{}}, nil
}

func (s *recordingFastPathServer) ResumeSandbox(ctx context.Context, _ *fastpathv2.ResumeSandboxRequest) (*fastpathv2.ResumeSandboxResponse, error) {
	s.rec(ctx)
	return &fastpathv2.ResumeSandboxResponse{}, nil
}

func TestFastPathProviderTracePropagation(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	rec := &recordingFastPathServer{}
	fastpathv2.RegisterFastPathServiceServer(srv, rec)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	provider, err := NewFastSandboxProvider(lis.Addr().String(), 5*time.Second, "central-proxy", FastPathAuthConfig{Disabled: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = provider.connection.Close() })

	prevTP := otel.GetTracerProvider()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
	})

	ctx, root := otel.Tracer("test").Start(context.Background(), "ingress.proxy")
	tid := root.SpanContext().TraceID().String()
	target := EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "ns-1", SandboxID: "sbx-1", Port: 44772}

	_, err = provider.ResolveEndpoint(ctx, target)
	require.NoError(t, err)
	_, err = provider.ResumeSandbox(ctx, target, "cp-1", "wake-1")
	require.NoError(t, err)
	rec.failGet = true
	_, err = provider.ProbeSandbox(ctx, target)
	require.Error(t, err)
	root.End()

	var clientSpans []tracetest.SpanStub
	for _, s := range exp.GetSpans() {
		if s.SpanKind == oteltrace.SpanKindClient {
			clientSpans = append(clientSpans, s)
		}
	}
	require.Len(t, clientSpans, 3)
	for i, sp := range clientSpans {
		require.Equal(t, tid, sp.SpanContext.TraceID().String())
		require.Contains(t, rec.receivedMD[i].Get("traceparent")[0], "00-"+tid+"-"+sp.SpanContext.SpanID().String()+"-")
	}
	require.Equal(t, otelcodes.Error, clientSpans[2].Status.Code)

	// Noop provider still transparently forwards remote traceparent/tracestate.
	otel.SetTracerProvider(tracenoop.NewTracerProvider())
	provider.Invalidate(target)
	const remoteTP = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	passCtx := propagation.TraceContext{}.Extract(context.Background(), propagation.MapCarrier{"traceparent": remoteTP, "tracestate": "k=v"})
	_, err = provider.ResolveEndpoint(passCtx, target)
	require.NoError(t, err)
	require.Equal(t, []string{remoteTP}, rec.receivedMD[3].Get("traceparent"))
	require.Equal(t, []string{"k=v"}, rec.receivedMD[3].Get("tracestate"))
}
