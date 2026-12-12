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
	"net/http"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
)

const (
	fastSandboxTracerName = "opensandbox.egress"
	maxSandboxUIDAttrLen  = 128
)

var w3cTracePropagator = propagation.TraceContext{}

type statusCapturingResponseWriter struct {
	http.ResponseWriter
	statusCode  int
	wroteHeader bool
}

func (w *statusCapturingResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.statusCode = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCapturingResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.statusCode = http.StatusOK
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusCapturingResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *statusCapturingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func classifyFastSandboxRoute(path string) (route string, sandboxUID string, isProbe bool) {
	switch path {
	case "/healthz":
		return "/healthz", "", true
	case constants.ActionsStatusPath:
		return constants.ActionsStatusPath, "", true
	case constants.ActionsV2StatusPath:
		return constants.ActionsV2StatusPath, "", true
	case constants.ActionsDispatchPath:
		return constants.ActionsDispatchPath, "", false
	case constants.ActionsV2DispatchPath:
		return constants.ActionsV2DispatchPath, "", false
	}

	for _, candidate := range []struct {
		prefix string
		route  string
	}{
		{constants.ActionsV2PolicyRelayPathPrefix, constants.ActionsV2PolicyRelayPathPrefix + "{uid}"},
		{constants.ActionsV2VaultRelayPathPrefix, constants.ActionsV2VaultRelayPathPrefix + "{uid}"},
		{constants.ActionsV2OwnerPathPrefix, constants.ActionsV2OwnerPathPrefix + "{uid}"},
		{constants.PolicyRelayPathPrefix, constants.PolicyRelayPathPrefix + "{uid}"},
		{constants.VaultRelayPathPrefix, constants.VaultRelayPathPrefix + "{uid}"},
		{"/vault-state/", "/vault-state/{uid}"},
		{vaultInitializationPrefix, vaultInitializationPrefix + "{uid}"},
		{vaultStatePrefix, vaultStatePrefix + "{uid}"},
	} {
		if strings.HasPrefix(path, candidate.prefix) {
			uid := strings.Trim(strings.TrimPrefix(path, candidate.prefix), "/")
			if slash := strings.IndexByte(uid, '/'); slash >= 0 {
				uid = uid[:slash]
			}
			return candidate.route, uid, false
		}
	}
	return "unknown", "", false
}

func sanitizeSandboxUID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) > maxSandboxUIDAttrLen {
		s = s[:maxSandboxUIDAttrLen]
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] >= 0x7f {
			return ""
		}
	}
	return s
}

// traceFastSandboxHTTP extracts W3C traceparent/tracestate injected by Fastlet's
// action.handler.{relay,invoke} client spans and wraps each non-probe request in
// a low-cardinality HTTP SERVER span.
func traceFastSandboxHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route, pathUID, isProbe := classifyFastSandboxRoute(r.URL.Path)
		if route == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}

		ctx := w3cTracePropagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		if isProbe && !oteltrace.SpanContextFromContext(ctx).IsValid() {
			next.ServeHTTP(w, r)
			return
		}

		attrs := []attribute.KeyValue{
			attribute.String("http.request.method", r.Method),
			attribute.String("http.route", route),
		}
		sandboxUID := sanitizeSandboxUID(r.Header.Get(constants.EgressActionsSandboxUIDHeader))
		if sandboxUID == "" {
			sandboxUID = sanitizeSandboxUID(pathUID)
		}
		if sandboxUID != "" {
			attrs = append(attrs, attribute.String("fast_sandbox.sandbox_uid", sandboxUID))
		}

		ctx, span := otel.Tracer(fastSandboxTracerName).Start(
			ctx,
			r.Method+" "+route,
			oteltrace.WithSpanKind(oteltrace.SpanKindServer),
			oteltrace.WithAttributes(attrs...),
		)
		defer span.End()

		rw := &statusCapturingResponseWriter{
			ResponseWriter: w,
			statusCode:     http.StatusOK,
		}
		next.ServeHTTP(rw, r.WithContext(ctx))

		span.SetAttributes(attribute.Int("http.response.status_code", rw.statusCode))
		if rw.statusCode >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, http.StatusText(rw.statusCode))
		}
	})
}
