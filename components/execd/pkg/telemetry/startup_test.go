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
	"errors"
	"testing"
	"testing/synctest"

	inttelemetry "github.com/alibaba/opensandbox/internal/telemetry"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/alibaba/opensandbox/execd/pkg/resources"
)

func clearTargets(t *testing.T) {
	t.Helper()
	for _, key := range []string{"OTEL_SDK_DISABLED", "OTEL_METRICS_EXPORTER", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT", "HOST_IP"} {
		t.Setenv(key, "")
	}
	if _, _, ok := inttelemetry.OTLPEndpointNodeFallbackHostPort(); ok {
		t.Skip("node fallback is configured in /etc/hostinfo")
	}
}

func TestInitKeepsConfiguredAndDisabledPathsSynchronous(t *testing.T) {
	for key, value := range map[string]string{
		"OTEL_SDK_DISABLED":                   "true",
		"OTEL_METRICS_EXPORTER":               "none",
		"OTEL_EXPORTER_OTLP_ENDPOINT":         "http://localhost:4318",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "http://localhost:4318/v1/metrics",
		"HOST_IP":                             "192.0.2.10",
	} {
		t.Run(key, func(t *testing.T) {
			clearTargets(t)
			t.Setenv(key, value)
			want := errors.New("synchronous result")
			_, err := initMetrics(t.Context(), func(context.Context) (func(context.Context) error, error) {
				return nil, want
			})
			require.ErrorIs(t, err, want)
		})
	}
}

func TestShutdownCancelsAndJoinsPendingFallback(t *testing.T) {
	clearTargets(t)
	synctest.Test(t, func(t *testing.T) {
		finished := make(chan struct{})
		stop, err := initMetrics(t.Context(), func(ctx context.Context) (func(context.Context) error, error) {
			<-ctx.Done()
			close(finished)
			return nil, ctx.Err()
		})
		require.NoError(t, err)
		require.NoError(t, stop(t.Context()))
		select {
		case <-finished:
		default:
			t.Fatal("shutdown returned before the probe finished")
		}
	})
}

func TestFallbackFailureLeavesRecordersInactive(t *testing.T) {
	clearTargets(t)
	original := active.Swap(nil)
	t.Cleanup(func() { active.Store(original) })
	synctest.Test(t, func(t *testing.T) {
		stop, err := initMetrics(t.Context(), func(context.Context) (func(context.Context) error, error) {
			return nil, errors.New("fallback exporter unavailable")
		})
		require.NoError(t, err)
		synctest.Wait()
		require.Nil(t, active.Load())
		require.NoError(t, stop(t.Context()))
	})
}

func TestLateMetricsRegistration(t *testing.T) {
	clearTargets(t)
	original := active.Swap(nil)
	oldProvider := otel.GetMeterProvider()
	t.Cleanup(func() {
		active.Store(original)
		otel.SetMeterProvider(oldProvider)
	})

	synctest.Test(t, func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		otel.SetMeterProvider(provider)
		release := make(chan struct{})
		registered := make(chan error, 1)
		stop, err := initMetrics(t.Context(), func(context.Context) (func(context.Context) error, error) {
			<-release
			registered <- registerExecdMetrics(resources.Latest)
			return provider.Shutdown, nil
		})
		require.NoError(t, err)
		// A synchronous fallback would deadlock here. Requests must still run.
		RecordHTTPRequest(t.Context(), "GET", "/ping", 200, 1)
		RecordExecutionDuration(t.Context(), "command", "success", 1)
		close(release)
		require.NoError(t, <-registered)
		RecordHTTPRequest(t.Context(), "GET", "/ping", 200, 2)
		RecordExecutionDuration(t.Context(), "command", "success", 2)
		metrics := collectMetrics(t, reader)
		for _, name := range []string{"execd.http.request.duration", "execd.execution.duration"} {
			h := metrics[name].Data.(metricdata.Histogram[float64])
			require.Len(t, h.DataPoints, 1)
			require.Equal(t, uint64(1), h.DataPoints[0].Count)
			require.Equal(t, 2.0, h.DataPoints[0].Sum)
		}
		require.NoError(t, stop(t.Context()))
		require.ErrorIs(t, reader.Collect(t.Context(), &metricdata.ResourceMetrics{}), sdkmetric.ErrReaderShutdown)
	})
}
