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

//go:build !windows

package web

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/web/controller"
)

func TestRunCommandIsTracedWithoutItsContent(t *testing.T) {
	previousTimeout := flag.ApiGracefulShutdownTimeout
	flag.ApiGracefulShutdownTimeout = 0
	controller.InitCodeRunner()
	recorder := tracetest.NewSpanRecorder()
	provider, propagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		flag.ApiGracefulShutdownTimeout = previousTimeout
		otel.SetTracerProvider(provider)
		otel.SetTextMapPropagator(propagator)
	})

	srv := httptest.NewServer(NewRouter(""))
	t.Cleanup(srv.Close)

	const secret = "trace-secret-marker"
	body := fmt.Sprintf(`{"argv":["/bin/sh","-c","echo %s"],"envs":{"API_TOKEN":"%s"}}`, secret, secret)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/command", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("traceparent", sampledTraceparent)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	output, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	require.Contains(t, string(output), secret, "the command ran")

	require.Eventually(t, func() bool { return len(recorder.Ended()) == 2 }, 5*time.Second, 10*time.Millisecond)
	execution, request := recorder.Ended()[0], recorder.Ended()[1]
	require.Equal(t, "execd.run_command", execution.Name())
	require.Equal(t, "POST /command", request.Name())
	require.Equal(t, request.SpanContext().SpanID(), execution.Parent().SpanID())
	require.Equal(t, "b7ad6b7169203331", request.Parent().SpanID().String())
	for _, span := range recorder.Ended() {
		require.Empty(t, span.Events())
		for _, kv := range span.Attributes() {
			require.NotContains(t, kv.Value.Emit(), secret, "attribute %s", kv.Key)
		}
	}
}
