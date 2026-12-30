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
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// recordSpans installs a tracer provider that keeps ended spans in memory.
func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	return recorder
}

func spanAttributes(span sdktrace.ReadOnlySpan) map[attribute.Key]attribute.Value {
	attrs := make(map[attribute.Key]attribute.Value)
	for _, kv := range span.Attributes() {
		attrs[kv.Key] = kv.Value
	}
	return attrs
}

func TestInitExportsTracesOnlyForTracesEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     string
		tracing bool
	}{
		{"shared endpoint keeps metrics only", "OTEL_EXPORTER_OTLP_ENDPOINT", false},
		{"traces endpoint", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range []string{
				"OTEL_SDK_DISABLED", "OTEL_TRACES_EXPORTER", "OTEL_EXPORTER_OTLP_ENDPOINT",
				"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
			} {
				t.Setenv(key, "")
			}
			t.Setenv("OTEL_METRICS_EXPORTER", "none")
			t.Setenv(tc.env, "http://127.0.0.1:4318")
			previous, propagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
			t.Cleanup(func() {
				otel.SetTracerProvider(previous)
				otel.SetTextMapPropagator(propagator)
			})

			shutdown, err := Init(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() { _ = shutdown(context.Background()) })

			_, exporting := otel.GetTracerProvider().(*sdktrace.TracerProvider)
			require.Equal(t, tc.tracing, exporting)
		})
	}
}

func TestServerSpan(t *testing.T) {
	shared := execdSharedAttrs
	execdSharedAttrs = func() []attribute.KeyValue {
		return []attribute.KeyValue{attribute.String("sandbox_id", "sb-123")}
	}
	t.Cleanup(func() { execdSharedAttrs = shared })
	recorder := recordSpans(t)
	parent := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{2},
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})

	ctx, span := StartServerSpan(trace.ContextWithSpanContext(context.Background(), parent), http.MethodPost, "/command")
	require.Equal(t, span.SpanContext(), trace.SpanContextFromContext(ctx))
	EndServerSpan(span, http.StatusOK)

	ended := recorder.Ended()
	require.Len(t, ended, 1)
	require.Equal(t, "POST /command", ended[0].Name())
	require.Equal(t, trace.SpanKindServer, ended[0].SpanKind())
	require.Equal(t, parent.TraceID(), ended[0].SpanContext().TraceID())
	require.Equal(t, parent.SpanID(), ended[0].Parent().SpanID())
	require.Equal(t, codes.Unset, ended[0].Status().Code)
	require.Equal(t, map[attribute.Key]attribute.Value{
		"http.request.method":       attribute.StringValue("POST"),
		"http.route":                attribute.StringValue("/command"),
		"http.response.status_code": attribute.IntValue(200),
		"sandbox_id":                attribute.StringValue("sb-123"),
	}, spanAttributes(ended[0]))
}

func TestServerSpanMarksServerErrorsOnly(t *testing.T) {
	for status, code := range map[int]codes.Code{
		http.StatusNotFound:            codes.Unset,
		http.StatusInternalServerError: codes.Error,
		http.StatusServiceUnavailable:  codes.Error,
	} {
		recorder := recordSpans(t)
		_, span := StartServerSpan(context.Background(), http.MethodGet, "")
		EndServerSpan(span, status)

		ended := recorder.Ended()
		require.Len(t, ended, 1)
		require.Equal(t, "GET", ended[0].Name(), "an unmatched route must not put the raw path in the name")
		require.NotContains(t, spanAttributes(ended[0]), attribute.Key("http.route"))
		require.Equal(t, code, ended[0].Status().Code, "status %d", status)
	}
}

func TestExecutionSpan(t *testing.T) {
	for result, code := range map[string]codes.Code{"success": codes.Unset, "failure": codes.Error} {
		t.Run(result, func(t *testing.T) {
			recorder := recordSpans(t)
			ctx, request := otel.Tracer("test").Start(context.Background(), "request")

			execution := StartExecution(ctx, "run_command")
			require.Empty(t, recorder.Ended(), "the span stays open while the execution runs")
			execution.End(result)
			request.End()

			ended := recorder.Ended()
			require.Len(t, ended, 2)
			require.Equal(t, "execd.run_command", ended[0].Name())
			require.Equal(t, request.SpanContext().SpanID(), ended[0].Parent().SpanID())
			require.Equal(t, code, ended[0].Status().Code)
			require.Equal(t, attribute.StringValue(result), spanAttributes(ended[0])["execd.execution.result"])
		})
	}
}
