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
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"testing"
)

func TestQuarantineMetricStateAndTrigger(t *testing.T) {
	old := otel.GetMeterProvider()
	defer otel.SetMeterProvider(old)
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer provider.Shutdown(context.Background())
	otel.SetMeterProvider(provider)
	require.NoError(t, registerQuarantineMetrics())
	SetQuarantineActive(true)
	defer SetQuarantineActive(false)
	RecordQuarantine("canary_cidr")
	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &data))
	var active, total bool
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name == "egress.quarantine.active" {
				active = true
				require.EqualValues(t, 1, m.Data.(metricdata.Gauge[int64]).DataPoints[0].Value)
			}
			if m.Name == "egress.quarantine.total" {
				total = true
				p := m.Data.(metricdata.Sum[int64]).DataPoints[0]
				require.EqualValues(t, 1, p.Value)
				v, ok := p.Attributes.Value("trigger")
				require.True(t, ok)
				require.Equal(t, "canary_cidr", v.AsString())
			}
		}
	}
	require.True(t, active)
	require.True(t, total)
}

func TestFastSandboxDoesNotExportSidecarQuarantine(t *testing.T) {
	t.Setenv(constants.EnvEgressProfile, constants.ProfileFastSandbox)
	old := otel.GetMeterProvider()
	defer otel.SetMeterProvider(old)
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer provider.Shutdown(context.Background())
	otel.SetMeterProvider(provider)
	require.NoError(t, registerQuarantineMetrics())
	SetQuarantineActive(true)
	defer SetQuarantineActive(false)
	RecordQuarantine("canary_cidr")
	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &data))
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			require.NotContains(t, m.Name, "egress.quarantine.")
		}
	}
}
