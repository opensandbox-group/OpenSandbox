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

func TestTraceFastSandboxHTTP(t *testing.T) {
	prev := otel.GetTracerProvider()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
	})

	const (
		traceID     = "4bf92f3577b34da6a3ce929d0e0e4736"
		parentID    = "00f067aa0ba902b7"
		traceparent = "00-" + traceID + "-" + parentID + "-01"
	)
	wrapped := traceFastSandboxHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_fastlet/v2/relay/vault/u2" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))

	// /healthz and untraced status probes emit no spans.
	for _, p := range []string{"/healthz", constants.ActionsStatusPath} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		if p == "/healthz" {
			req.Header.Set("Traceparent", traceparent)
		}
		wrapped.ServeHTTP(httptest.NewRecorder(), req)
	}
	require.Empty(t, exp.GetSpans())

	// Policy relay + v1 /vault-state/{uid} + v2 vault relay (header UID + 5xx error) + actions dispatch.
	for _, tc := range []struct {
		method, path, uidHdr string
	}{
		{http.MethodPut, "/policy/u1", ""},
		{http.MethodGet, "/vault-state/u-v1", ""},
		{http.MethodPut, "/_fastlet/v2/relay/vault/u2", "u-hdr"},
		{http.MethodPost, constants.ActionsDispatchPath, "u-act"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Traceparent", traceparent)
		if tc.uidHdr != "" {
			req.Header.Set(constants.EgressActionsSandboxUIDHeader, tc.uidHdr)
		}
		wrapped.ServeHTTP(httptest.NewRecorder(), req)
	}

	spans := exp.GetSpans()
	require.Len(t, spans, 4)
	for _, s := range spans {
		require.Equal(t, oteltrace.SpanKindServer, s.SpanKind)
		require.Equal(t, traceID, s.SpanContext.TraceID().String())
		require.Equal(t, parentID, s.Parent.SpanID().String())
	}
	require.Equal(t, "PUT /policy/{uid}", spans[0].Name)
	require.Contains(t, spans[0].Attributes, attribute.String("fast_sandbox.sandbox_uid", "u1"))
	require.Equal(t, "GET /vault-state/{uid}", spans[1].Name)
	require.Contains(t, spans[1].Attributes, attribute.String("fast_sandbox.sandbox_uid", "u-v1"))
	require.Equal(t, "PUT /_fastlet/v2/relay/vault/{uid}", spans[2].Name)
	require.Contains(t, spans[2].Attributes, attribute.String("fast_sandbox.sandbox_uid", "u-hdr"))
	require.Equal(t, codes.Error, spans[2].Status.Code)
	require.Equal(t, "POST /_fastlet/v1/actions", spans[3].Name)
	require.Contains(t, spans[3].Attributes, attribute.String("fast_sandbox.sandbox_uid", "u-act"))
}
