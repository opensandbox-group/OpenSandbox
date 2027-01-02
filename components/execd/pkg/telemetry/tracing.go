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
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "opensandbox.execd"

// The tracer is looked up per span because Init can install the provider
// after the first request (see initMetrics).
func tracer() trace.Tracer {
	return otel.Tracer(tracerName)
}

// StartServerSpan starts the span of one HTTP request as a child of the span
// in parent, if there is one. route is the route template, never the
// requested path, and is empty for an unmatched request.
func StartServerSpan(parent context.Context, method, route string) (context.Context, trace.Span) {
	name := method
	attrs := append([]attribute.KeyValue{}, sharedAttrs()...)
	attrs = append(attrs, attribute.String("http.request.method", method))
	if route != "" {
		name += " " + route
		attrs = append(attrs, attribute.String("http.route", route))
	}
	return tracer().Start(parent, name, //nolint:spancheck // EndServerSpan ends it
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attrs...),
	)
}

// EndServerSpan ends a span from StartServerSpan with the response status.
func EndServerSpan(span trace.Span, statusCode int) {
	span.SetAttributes(attribute.Int("http.response.status_code", statusCode))
	if statusCode >= http.StatusInternalServerError {
		span.SetStatus(codes.Error, http.StatusText(statusCode))
	}
	span.End()
}

// Execution measures one code or command execution as a duration metric and a
// span. The span carries the operation and the result only: code, commands
// and environment values can hold credentials and stay out of it.
type Execution struct {
	ctx       context.Context
	operation string
	start     time.Time
	span      trace.Span
}

// StartExecution starts measuring operation as a child of the span in ctx.
func StartExecution(ctx context.Context, operation string) *Execution {
	execution := &Execution{ctx: ctx, operation: operation, start: time.Now()}
	_, execution.span = tracer().Start(ctx, "execd."+operation, trace.WithAttributes(sharedAttrs()...)) //nolint:spancheck // End ends it
	return execution
}

// End records the duration and ends the span. result is "success" or
// "failure". Call it once.
func (e *Execution) End(result string) {
	RecordExecutionDuration(e.ctx, e.operation, result, float64(time.Since(e.start))/float64(time.Millisecond))
	e.span.SetAttributes(attribute.String("execd.execution.result", result))
	if result == "failure" {
		e.span.SetStatus(codes.Error, "")
	}
	e.span.End()
}
