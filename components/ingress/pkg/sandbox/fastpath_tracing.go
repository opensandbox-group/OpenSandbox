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
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	oteltrace "go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	fastpathv2 "github.com/alibaba/opensandbox/ingress/pkg/fastpath/v2"
	"github.com/alibaba/opensandbox/ingress/pkg/telemetry"
)

var fastPathTracePropagator = propagation.TraceContext{}

type grpcMetadataCarrier metadata.MD

func (c grpcMetadataCarrier) Get(key string) string {
	values := metadata.MD(c).Get(strings.ToLower(key))
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func (c grpcMetadataCarrier) Set(key, value string) {
	metadata.MD(c).Set(strings.ToLower(key), value)
}

func (c grpcMetadataCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

func parseGRPCMethod(fullMethod string) (spanName, service, method string) {
	trimmed := strings.TrimPrefix(fullMethod, "/")
	if idx := strings.IndexByte(trimmed, '/'); idx >= 0 {
		return trimmed, trimmed[:idx], trimmed[idx+1:]
	}
	if trimmed == "" {
		return "grpc", "", "grpc"
	}
	return trimmed, "", trimmed
}

func fastPathRequestAttributes(req any) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	addRef := func(ref *fastpathv2.SandboxReference) {
		if ref == nil {
			return
		}
		if nn := ref.GetNamespacedName(); nn != nil {
			if nn.GetNamespace() != "" {
				attrs = append(attrs, attribute.String("fast_sandbox.namespace", nn.GetNamespace()))
			}
			if nn.GetName() != "" {
				attrs = append(attrs, attribute.String("fast_sandbox.sandbox_name", nn.GetName()))
			}
		}
		if ref.GetExpectedUid() != "" {
			attrs = append(attrs, attribute.String("fast_sandbox.sandbox_uid", ref.GetExpectedUid()))
		}
	}

	switch r := req.(type) {
	case *fastpathv2.ResolveEndpointRequest:
		addRef(r.GetSandbox())
		if port := r.GetTarget().GetPort(); port > 0 {
			attrs = append(attrs, attribute.Int64("fast_sandbox.target_port", int64(port)))
		}
	case *fastpathv2.GetSandboxRequest:
		addRef(r.GetSandbox())
	case *fastpathv2.ResumeSandboxRequest:
		addRef(r.GetSandbox())
		if r.GetRequestId() != "" {
			attrs = append(attrs, attribute.String("fast_sandbox.request_id", r.GetRequestId()))
		}
	}
	return attrs
}

// fastPathTracingUnaryInterceptor records a gRPC CLIENT span for each FastPath
// RPC and injects W3C traceparent/tracestate into lowercase outgoing metadata.
func fastPathTracingUnaryInterceptor(
	ctx context.Context,
	fullMethod string,
	req, reply any,
	cc *grpc.ClientConn,
	invoker grpc.UnaryInvoker,
	opts ...grpc.CallOption,
) error {
	spanName, service, method := parseGRPCMethod(fullMethod)
	attrs := []attribute.KeyValue{
		attribute.String("rpc.system", "grpc"),
		attribute.String("rpc.service", service),
		attribute.String("rpc.method", method),
	}
	attrs = append(attrs, fastPathRequestAttributes(req)...)

	ctx, span := otel.Tracer(telemetry.TracerName).Start(
		ctx,
		spanName,
		oteltrace.WithSpanKind(oteltrace.SpanKindClient),
		oteltrace.WithAttributes(attrs...),
	)
	defer span.End()

	md, ok := metadata.FromOutgoingContext(ctx)
	if ok {
		md = md.Copy()
	} else {
		md = metadata.New(nil)
	}
	fastPathTracePropagator.Inject(ctx, grpcMetadataCarrier(md))
	if len(md) > 0 {
		ctx = metadata.NewOutgoingContext(ctx, md)
	}

	err := invoker(ctx, fullMethod, req, reply, cc, opts...)
	grpcCode := status.Code(err)
	span.SetAttributes(attribute.Int("rpc.grpc.status_code", int(grpcCode)))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(otelcodes.Error, err.Error())
	}
	return err
}
