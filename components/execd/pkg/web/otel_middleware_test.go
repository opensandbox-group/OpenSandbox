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

package web

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

const sampledTraceparent = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"

// recordSpans enables tracing for the test and keeps the ended spans in memory.
func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	provider, propagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(provider)
		otel.SetTextMapPropagator(propagator)
	})
	return recorder
}

// traceRequest sends one request through the tracing middleware and returns
// the spans it ended and the span context the handler saw.
func traceRequest(t *testing.T, path, traceparent string, status int) ([]sdktrace.ReadOnlySpan, trace.SpanContext) {
	t.Helper()
	recorder := recordSpans(t)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(otelTracingMiddleware())
	var seen trace.SpanContext
	handler := func(ctx *gin.Context) {
		seen = trace.SpanContextFromContext(ctx.Request.Context())
		ctx.Status(status)
	}
	router.GET("/ping", handler)
	router.GET("/files/:name", handler)

	request := httptest.NewRequest(http.MethodGet, path, nil)
	if traceparent != "" {
		request.Header.Set("traceparent", traceparent)
	}
	router.ServeHTTP(httptest.NewRecorder(), request)
	return recorder.Ended(), seen
}

func TestTracingMiddlewareContinuesTheCallersTrace(t *testing.T) {
	spans, seen := traceRequest(t, "/files/secret.txt", sampledTraceparent, http.StatusOK)

	require.Len(t, spans, 1)
	require.Equal(t, "GET /files/:name", spans[0].Name(), "the name carries the route, not the requested path")
	require.Equal(t, "0af7651916cd43dd8448eb211c80319c", spans[0].SpanContext().TraceID().String())
	require.Equal(t, "b7ad6b7169203331", spans[0].Parent().SpanID().String())
	require.Equal(t, spans[0].SpanContext(), seen, "handlers run inside the request span")
}

func TestTracingMiddlewareStartsATraceWithoutACaller(t *testing.T) {
	spans, seen := traceRequest(t, "/files/a.txt", "", http.StatusOK)

	require.Len(t, spans, 1)
	require.False(t, spans[0].Parent().IsValid())
	require.True(t, seen.IsValid())
}

func TestTracingMiddlewareTracesPingOnlyForACaller(t *testing.T) {
	spans, seen := traceRequest(t, "/ping", "", http.StatusOK)
	require.Empty(t, spans, "a readiness poll must not start a trace of its own")
	require.False(t, seen.IsValid())

	spans, _ = traceRequest(t, "/ping", sampledTraceparent, http.StatusOK)
	require.Len(t, spans, 1)
	require.Equal(t, "GET /ping", spans[0].Name())
}

func TestRouterTracesTheStatusSentWhenAHandlerPanics(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler gin.HandlerFunc
		status  int
	}{
		{"before the response", func(*gin.Context) { panic("boom") }, http.StatusInternalServerError},
		{"after the headers were sent", func(ctx *gin.Context) {
			ctx.String(http.StatusOK, "partial")
			panic(http.ErrAbortHandler)
		}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := recordSpans(t)
			router := NewRouter("")
			router.GET("/panic", tc.handler)

			response := httptest.NewRecorder()
			func() {
				// ErrAbortHandler is passed on to the server.
				defer func() { _ = recover() }()
				router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/panic", nil))
			}()

			require.Equal(t, tc.status, response.Code)
			spans := recorder.Ended()
			require.Len(t, spans, 1)
			require.Contains(t, spans[0].Attributes(), attribute.Int("http.response.status_code", tc.status))
		})
	}
}
