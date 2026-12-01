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

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
)

func installTestTracer(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	prev := otel.GetTracerProvider()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
	})
	return exp
}

func TestTraceFastSandboxHTTPExtractsW3CTraceContextAndRecordsAttributes(t *testing.T) {
	exp := installTestTracer(t)

	const (
		traceIDHex  = "4bf92f3577b34da6a3ce929d0e0e4736"
		parentIDHex = "00f067aa0ba902b7"
		traceparent = "00-" + traceIDHex + "-" + parentIDHex + "-01"
	)

	var handlerTraceID string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlerTraceID = oteltrace.SpanContextFromContext(r.Context()).TraceID().String()
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/policy/uid-sbx-1":
			w.WriteHeader(http.StatusAccepted)
		case "/_fastlet/v2/relay/vault/uid-sbx-2":
			w.WriteHeader(http.StatusInternalServerError)
		case constants.ActionsDispatchPath:
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	wrapped := traceFastSandboxHTTP(next)

	// 1. /healthz is skipped even with traceparent.
	healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthReq.Header.Set("Traceparent", traceparent)
	wrapped.ServeHTTP(httptest.NewRecorder(), healthReq)
	require.Empty(t, exp.GetSpans())

	// 2. Policy relay inherits Fastlet's traceparent and extracts low-cardinality route + uid.
	policyReq := httptest.NewRequest(http.MethodPut, "/policy/uid-sbx-1", nil)
	policyReq.Header.Set("Traceparent", traceparent)
	policyReq.Header.Set("Tracestate", "vendor=1")
	wrapped.ServeHTTP(httptest.NewRecorder(), policyReq)
	require.Equal(t, traceIDHex, handlerTraceID)

	// 3. v2 vault relay uses X-Fast-Sandbox-UID header and marks 5xx as Error.
	vaultReq := httptest.NewRequest(http.MethodPut, "/_fastlet/v2/relay/vault/uid-sbx-2", nil)
	vaultReq.Header.Set("Traceparent", traceparent)
	vaultReq.Header.Set(fastSandboxSandboxUIDHdr, "uid-header-override")
	wrapped.ServeHTTP(httptest.NewRecorder(), vaultReq)

	// 4. Actions dispatch carries X-Fast-Sandbox-UID and shares the same trace.
	actionReq := httptest.NewRequest(http.MethodPost, constants.ActionsDispatchPath, nil)
	actionReq.Header.Set("Traceparent", traceparent)
	actionReq.Header.Set(fastSandboxSandboxUIDHdr, "uid-action-1")
	wrapped.ServeHTTP(httptest.NewRecorder(), actionReq)

	spans := exp.GetSpans()
	require.Len(t, spans, 3)

	policySpan := spans[0]
	require.Equal(t, "PUT /policy/{uid}", policySpan.Name)
	require.Equal(t, oteltrace.SpanKindServer, policySpan.SpanKind)
	require.Equal(t, traceIDHex, policySpan.SpanContext.TraceID().String())
	require.Equal(t, parentIDHex, policySpan.Parent.SpanID().String())
	require.Contains(t, policySpan.Attributes, attribute.String("http.request.method", http.MethodPut))
	require.Contains(t, policySpan.Attributes, attribute.String("http.route", "/policy/{uid}"))
	require.Contains(t, policySpan.Attributes, attribute.Int("http.response.status_code", http.StatusAccepted))
	require.Contains(t, policySpan.Attributes, attribute.String("fast_sandbox.sandbox_uid", "uid-sbx-1"))
	require.Equal(t, codes.Unset, policySpan.Status.Code)

	vaultSpan := spans[1]
	require.Equal(t, "PUT /_fastlet/v2/relay/vault/{uid}", vaultSpan.Name)
	require.Equal(t, traceIDHex, vaultSpan.SpanContext.TraceID().String())
	require.Contains(t, vaultSpan.Attributes, attribute.String("fast_sandbox.sandbox_uid", "uid-header-override"))
	require.Contains(t, vaultSpan.Attributes, attribute.Int("http.response.status_code", http.StatusInternalServerError))
	require.Equal(t, codes.Error, vaultSpan.Status.Code)

	actionSpan := spans[2]
	require.Equal(t, "POST /_fastlet/v1/actions", actionSpan.Name)
	require.Equal(t, traceIDHex, actionSpan.SpanContext.TraceID().String())
	require.Contains(t, actionSpan.Attributes, attribute.String("fast_sandbox.sandbox_uid", "uid-action-1"))
}

func TestTraceFastSandboxHTTPSkipsUntracedStatusProbes(t *testing.T) {
	exp := installTestTracer(t)
	wrapped := traceFastSandboxHTTP(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Untraced actions/status probe emits no span.
	req := httptest.NewRequest(http.MethodGet, constants.ActionsStatusPath, nil)
	wrapped.ServeHTTP(httptest.NewRecorder(), req)
	require.Empty(t, exp.GetSpans())

	// Traced actions/status request (caller explicitly passed traceparent) records a span.
	tracedReq := httptest.NewRequest(http.MethodGet, constants.ActionsV2StatusPath, nil)
	tracedReq.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	wrapped.ServeHTTP(httptest.NewRecorder(), tracedReq)
	require.Len(t, exp.GetSpans(), 1)
	require.Equal(t, "GET /_fastlet/v2/actions/status", exp.GetSpans()[0].Name)
}
