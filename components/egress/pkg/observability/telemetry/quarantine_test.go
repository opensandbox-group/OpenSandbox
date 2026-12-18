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
	t.Setenv(constants.EnvEgressProfile, "")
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
	t.Setenv(constants.EnvScanConfig, "")
	t.Setenv(constants.EnvScanDetection, "")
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

func TestSubjectQuarantineMetricsAreProfileScoped(t *testing.T) {
	t.Setenv(constants.EnvEgressProfile, constants.ProfileFastSandbox)
	for _, tc := range []struct {
		name, config, legacy string
		enabled              bool
	}{
		{"legacy", "", "quarantine", true},
		{"json-quarantine", `{"mode":"quarantine"}`, "", true},
		{"json-detect", `{"mode":"detect"}`, "", true},
		{"json-overrides-off", `{"mode":"quarantine"}`, "off", true},
		{"json-off", `{"mode":"off"}`, "quarantine", false},
		{"malformed-json", `{"mode":`, "quarantine", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvScanConfig, tc.config)
			t.Setenv(constants.EnvScanDetection, tc.legacy)
			checkSubjectQuarantineMetrics(t, tc.enabled)
		})
	}
}

func checkSubjectQuarantineMetrics(t *testing.T, enabled bool) {
	t.Helper()
	old := otel.GetMeterProvider()
	defer otel.SetMeterProvider(old)
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer provider.Shutdown(context.Background())
	otel.SetMeterProvider(provider)
	require.NoError(t, registerQuarantineMetrics())
	SetSubjectQuarantineActive(3)
	defer SetSubjectQuarantineActive(0)
	RecordSubjectQuarantine("ip_fanout")
	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &data))
	var active, total bool
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name == "egress.quarantine.active" {
				p := m.Data.(metricdata.Gauge[int64]).DataPoints[0]
				require.EqualValues(t, 3, p.Value)
				v, _ := p.Attributes.Value("profile")
				require.Equal(t, "fast-sandbox", v.AsString())
				active = true
			}
			if m.Name == "egress.quarantine.total" {
				p := m.Data.(metricdata.Sum[int64]).DataPoints[0]
				require.EqualValues(t, 1, p.Value)
				v, _ := p.Attributes.Value("profile")
				require.Equal(t, "fast-sandbox", v.AsString())
				trigger, _ := p.Attributes.Value("trigger")
				require.Equal(t, "ip_fanout", trigger.AsString())
				_, hasSubject := p.Attributes.Value("subject_id")
				require.False(t, hasSubject)
				total = true
			}
		}
	}
	require.Equal(t, enabled, active, "egress.quarantine.active")
	require.Equal(t, enabled, total, "egress.quarantine.total")
}
