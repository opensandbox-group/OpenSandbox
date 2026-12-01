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

package proxy

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	fastpathv2 "github.com/alibaba/opensandbox/ingress/pkg/fastpath/v2"
	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
)

type proxyTraceFastPathServer struct {
	fastpathv2.UnimplementedFastPathServiceServer

	upstreamURL string
	mu          sync.Mutex
	traceparent string
}

func (s *proxyTraceFastPathServer) ResolveEndpoint(ctx context.Context, _ *fastpathv2.ResolveEndpointRequest) (*fastpathv2.ResolveEndpointResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.mu.Lock()
	if vals := md.Get("traceparent"); len(vals) > 0 {
		s.traceparent = vals[0]
	}
	s.mu.Unlock()
	return &fastpathv2.ResolveEndpointResponse{
		ProxyEndpoint:        s.upstreamURL,
		RequiredHeaders:      map[string]string{sandbox.FastSandboxCredential: "cred-1"},
		ExpiresAtUnixSeconds: time.Now().Add(time.Minute).Unix(),
	}, nil
}

func TestIngressProxyPropagatesW3CTraceToFastPathAndUpstreamProxy(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
	})

	var upstreamTraceparent string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamTraceparent = r.Header.Get("Traceparent")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(upstream.Close)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcSrv := grpc.NewServer()
	fpSrv := &proxyTraceFastPathServer{upstreamURL: upstream.URL}
	fastpathv2.RegisterFastPathServiceServer(grpcSrv, fpSrv)
	go func() { _ = grpcSrv.Serve(lis) }()
	t.Cleanup(grpcSrv.Stop)

	provider, err := sandbox.NewFastSandboxProvider(lis.Addr().String(), 5*time.Second, "central-proxy", sandbox.FastPathAuthConfig{Disabled: true})
	require.NoError(t, err)

	p := NewProxy(context.Background(), provider, ModeHeader, nil, nil, nil, WithFastSandboxNamespace("ns-1"))

	const (
		callerTraceID  = "4bf92f3577b34da6a3ce929d0e0e4736"
		callerParentID = "00f067aa0ba902b7"
	)
	req := httptest.NewRequest(http.MethodGet, "http://fsb-1-44772.example.com/ping", nil)
	req.Header.Set("Traceparent", "00-"+callerTraceID+"-"+callerParentID+"-01")

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	spans := exp.GetSpans()
	var serverSpan, rpcSpan *tracetest.SpanStub
	for i := range spans {
		switch spans[i].SpanKind {
		case oteltrace.SpanKindServer:
			serverSpan = &spans[i]
		case oteltrace.SpanKindClient:
			rpcSpan = &spans[i]
		}
	}
	require.NotNil(t, serverSpan)
	require.NotNil(t, rpcSpan)

	require.Equal(t, callerTraceID, serverSpan.SpanContext.TraceID().String())
	require.Equal(t, callerParentID, serverSpan.Parent.SpanID().String())

	require.Equal(t, callerTraceID, rpcSpan.SpanContext.TraceID().String())
	require.Equal(t, serverSpan.SpanContext.SpanID(), rpcSpan.Parent.SpanID())

	// FastPath ResolveEndpoint received CLIENT span's traceparent.
	fpSrv.mu.Lock()
	gotFPTraceparent := fpSrv.traceparent
	fpSrv.mu.Unlock()
	require.Contains(t, gotFPTraceparent, "00-"+callerTraceID+"-"+rpcSpan.SpanContext.SpanID().String()+"-")

	// Upstream Sandbox Proxy received ingress SERVER span's traceparent.
	require.Contains(t, upstreamTraceparent, "00-"+callerTraceID+"-"+serverSpan.SpanContext.SpanID().String()+"-")
}
