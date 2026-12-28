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
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestFastSandboxTracingInitializationStillExports(t *testing.T) {
	old := otel.GetTracerProvider()
	defer otel.SetTracerProvider(old)
	t.Setenv(constants.EnvEgressProfile, "")
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_METRICS_EXPORTER", "none")
	t.Setenv("OTEL_TRACES_EXPORTER", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	var exported atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			exported.Add(1)
		}
		w.WriteHeader(200)
	}))
	defer server.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", server.URL+"/v1/traces")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ordinary, err := Init(ctx)
	require.NoError(t, err)
	_, ordinarySpan := otel.Tracer("sidecar-test").Start(ctx, "sidecar.no-trace")
	ordinarySpan.End()
	require.NoError(t, ForceFlush(ctx))
	require.Zero(t, exported.Load())
	require.NoError(t, ordinary(ctx))
	t.Setenv(constants.EnvEgressProfile, constants.ProfileFastSandbox)
	shutdown, err := InitWithTracing(ctx)
	require.NoError(t, err)
	defer func() { _ = shutdown(context.Background()) }()
	_, span := otel.Tracer("fast-sandbox-test").Start(ctx, "fast-sandbox.relay")
	span.End()
	require.NoError(t, ForceFlush(ctx))
	require.Positive(t, exported.Load())
}
