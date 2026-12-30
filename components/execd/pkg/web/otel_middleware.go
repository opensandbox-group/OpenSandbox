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
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/alibaba/opensandbox/execd/pkg/telemetry"
)

// otelTracingMiddleware runs each request in a server span that continues the
// caller's W3C trace. Until telemetry.Init enables tracing, no trace context
// is read and the spans are no-ops.
func otelTracingMiddleware() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		parent := otel.GetTextMapPropagator().Extract(ctx.Request.Context(), propagation.HeaderCarrier(ctx.Request.Header))
		// Readiness polls would otherwise each start a trace of their own.
		if ctx.FullPath() == "/ping" && !trace.SpanContextFromContext(parent).IsValid() {
			ctx.Next()
			return
		}

		spanCtx, span := telemetry.StartServerSpan(parent, ctx.Request.Method, ctx.FullPath())
		ctx.Request = ctx.Request.WithContext(spanCtx)
		// A panic unwinds through here before recoveryMiddleware answers 500.
		status := http.StatusInternalServerError
		defer func() { telemetry.EndServerSpan(span, status) }()
		ctx.Next()
		status = ctx.Writer.Status()
	}
}

func otelHTTPMetricsMiddleware() gin.HandlerFunc {
	return httpMetricsMiddleware(telemetry.RecordHTTPRequest)
}

func httpMetricsMiddleware(record func(context.Context, string, string, int, float64)) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		start := time.Now()
		ctx.Next()
		if ctx.FullPath() == "/metrics/watch" {
			return
		}

		record(
			ctx.Request.Context(),
			ctx.Request.Method,
			ctx.FullPath(),
			ctx.Writer.Status(),
			float64(time.Since(start))/float64(time.Millisecond),
		)
	}
}
