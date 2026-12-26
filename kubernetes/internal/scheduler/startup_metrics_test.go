// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package scheduler

import (
	"context"
	"errors"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/telemetry"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

func TestStartupMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	oldProvider, oldDuration := otel.GetMeterProvider(), startupDuration
	otel.SetMeterProvider(provider)
	startupDuration = telemetry.NewControllerDuration(startupMetricName, "task startup")
	t.Cleanup(func() {
		startupDuration = oldDuration
		otel.SetMeterProvider(oldProvider)
		require.NoError(t, provider.Shutdown(context.Background()))
	})

	ctl := gomock.NewController(t)
	const ip = "192.0.2.1"
	collector := NewMocktaskStatusCollector(ctl)
	sch := &defaultTaskScheduler{taskStatusCollector: collector, logger: testLogger}
	require.NoError(t, sch.recover(nil))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-1"}, Status: corev1.PodStatus{PodIP: ip}}
	sch.allPods = []*corev1.Pod{pod}
	// An incomplete result fails recovery even if the collector returns no error.
	collector.EXPECT().Collect(gomock.Any(), []string{ip}).Return(nil, nil)
	require.Error(t, sch.recover(nil))
	collector.EXPECT().Collect(gomock.Any(), []string{ip}).Return(map[string]*api.Task{ip: nil}, nil)
	require.NoError(t, sch.recover(nil))

	client := NewMocktaskClient(ctl)
	send := func(node *taskNode) {
		scheduleSingleTaskNode(node, func(string) taskClient { return client }, "", testLogger)
	}
	newNode := func() *taskNode {
		node := &taskNode{}
		assignTaskNodes([]*taskNode{node}, []*corev1.Pod{pod}, testLogger)
		return node
	}
	node := newNode()
	client.EXPECT().Set(gomock.Any(), gomock.Not(nil)).Return(nil, errors.New("unreachable"))
	send(node)
	// Retries and regular resyncs must not add more dispatch observations.
	client.EXPECT().Set(gomock.Any(), gomock.Not(nil)).Return(nil, nil).Times(3)
	send(node)
	send(newNode())
	recovered := &taskNode{}
	recoverOneTaskNode(recovered, &api.Task{}, pod, testLogger)
	send(recovered)
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 1)
	m := rm.ScopeMetrics[0].Metrics[0]
	require.Equal(t, "controller.task.startup.duration", m.Name)
	require.Equal(t, "s", m.Unit)
	got := map[string]map[bool]uint64{"recovery": {}, "dispatch": {}}
	for _, d := range m.Data.(metricdata.Histogram[float64]).DataPoints {
		require.Equal(t, 2, d.Attributes.Len())
		stage, ok := d.Attributes.Value(attribute.Key("stage"))
		require.True(t, ok)
		success, ok := d.Attributes.Value(attribute.Key("success"))
		require.True(t, ok)
		require.Contains(t, got, stage.AsString())
		got[stage.AsString()][success.AsBool()] += d.Count
	}
	for stage, counts := range got {
		require.Equal(t, map[bool]uint64{true: 1, false: 1}, counts, stage)
	}
}
