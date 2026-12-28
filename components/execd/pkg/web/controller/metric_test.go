// Copyright 2025 The OpenSandbox Authors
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

package controller

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/resources"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func setupMetricController(method, path string) (*MetricController, *httptest.ResponseRecorder) {
	ctx, w := newTestContext(method, path, nil)
	ctrl := NewMetricController(ctx, binding.CurrentSnapshot())
	return ctrl, w
}

func TestGetMetricsReturnsPublishedSampleDuringNextCPUWindow(t *testing.T) {
	previous := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(previous) })
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		done := resources.StartSampler(ctx)
		defer func() {
			cancel()
			<-done
		}()
		var snapshot resources.Snapshot
		require.Eventually(t, func() bool {
			var ok bool
			snapshot, ok = resources.Latest()
			return ok
		}, 6*time.Second, 10*time.Millisecond)
		// The first sample is published and the sampler is waiting in its
		// next CPU window. The clock would advance if GET joined that wait.
		synctest.Wait()
		ctrl, w := setupMetricController(http.MethodGet, "/metrics")
		start := time.Now()
		ctrl.GetMetrics()
		require.Zero(t, time.Since(start), "GET waited for CPU sampling")
		require.Equal(t, http.StatusOK, w.Code)
		var metrics model.Metrics
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &metrics))
		assert.Equal(t, snapshot.Timestamp.UnixMilli(), metrics.Timestamp)
		assert.Greater(t, metrics.CpuCount, 0.0)
		assert.GreaterOrEqual(t, metrics.CpuUsedPct, 0.0)
		assert.Greater(t, metrics.MemTotalMiB, 0.0)
		assert.GreaterOrEqual(t, metrics.MemUsedMiB, 0.0)
		assert.LessOrEqual(t, metrics.MemUsedMiB, metrics.MemTotalMiB)
	})
}

func TestGetMetricsWaitsForInitialSnapshot(t *testing.T) {
	previous := binding.Apply(&binding.RuntimeBinding{SandboxID: "wait-test"})
	t.Cleanup(func() { binding.Apply(previous) })
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		done := resources.StartSampler(ctx)
		defer func() {
			cancel()
			<-done
		}()
		_, ok := resources.Latest()
		require.False(t, ok, "cold allocation must not have a snapshot yet")

		ctrl, w := setupMetricController(http.MethodGet, "/metrics")
		start := time.Now()
		ctrl.GetMetrics()
		elapsed := time.Since(start)
		require.Equal(t, http.StatusOK, w.Code)
		assert.Greater(t, elapsed, time.Duration(0))
		assert.Less(t, elapsed, metricSnapshotWaitTimeout)

		var metrics model.Metrics
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &metrics))
		assert.Greater(t, metrics.CpuCount, 0.0)
		assert.Greater(t, metrics.MemTotalMiB, 0.0)
	})
}

func TestGetMetricsDoesNotWaitAfterAccessChange(t *testing.T) {
	previous := binding.Apply(&binding.RuntimeBinding{SandboxID: "original"})
	t.Cleanup(func() { binding.Apply(previous) })

	ctrl, w := setupMetricController(http.MethodGet, "/metrics")
	ctrl.readSnapshot = func() (resources.Snapshot, bool) { return resources.Snapshot{}, false }
	waitCalled := false
	ctrl.waitSnapshot = func(context.Context) error {
		waitCalled = true
		return nil
	}

	binding.Apply(&binding.RuntimeBinding{SandboxID: "new"})
	ctrl.GetMetrics()
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.False(t, waitCalled, "must not wait once request admission is invalidated")
}

func TestGetMetricsWaitFailureReturns500(t *testing.T) {
	ctrl, w := setupMetricController(http.MethodGet, "/metrics")
	ctrl.readSnapshot = func() (resources.Snapshot, bool) { return resources.Snapshot{}, false }
	waitCalled := false
	ctrl.waitSnapshot = func(ctx context.Context) error {
		waitCalled = true
		_, hasDeadline := ctx.Deadline()
		assert.True(t, hasDeadline, "wait must be bounded by a deadline")
		return context.DeadlineExceeded
	}
	ctrl.GetMetrics()
	require.True(t, waitCalled)
	require.Equal(t, http.StatusInternalServerError, w.Code)
	var response model.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.Equal(t, model.ErrorCodeRuntimeError, response.Code)
	assert.Equal(t, "error reading runtime metrics. resource snapshot unavailable", response.Message)
}

func TestGetMetricsUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ok      bool
		sample  resources.Snapshot
		message string
	}{
		{name: "cold start", message: "resource snapshot unavailable"},
		{name: "CPU failure", ok: true, sample: resources.Snapshot{CPUErr: errors.New("unavailable")}, message: "failed to get CPU percent: unavailable"},
		{name: "memory failure", ok: true, sample: resources.Snapshot{MemoryErr: errors.New("unavailable")}, message: "failed to get memory info: unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, w := setupMetricController(http.MethodGet, "/metrics")
			tc.sample.Revision = binding.CurrentSnapshot()
			ctrl.readSnapshot = func() (resources.Snapshot, bool) { return tc.sample, tc.ok }
			ctrl.waitSnapshot = nil
			ctrl.GetMetrics()
			require.Equal(t, http.StatusInternalServerError, w.Code)
			var response model.ErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			assert.Equal(t, model.ErrorCodeRuntimeError, response.Code)
			assert.Equal(t, "error reading runtime metrics. "+tc.message, response.Message)
		})
	}
}

func TestGetMetricsRejectsSnapshotForNewBinding(t *testing.T) {
	previous := binding.Apply(&binding.RuntimeBinding{SandboxID: "original"})
	t.Cleanup(func() { binding.Apply(previous) })
	ctrl, w := setupMetricController(http.MethodGet, "/metrics")
	ctrl.readSnapshot = func() (resources.Snapshot, bool) {
		newBinding := &binding.RuntimeBinding{SandboxID: "new"}
		binding.Apply(newBinding)
		return resources.Snapshot{CPUCount: 4, Revision: binding.CurrentSnapshot()}, true
	}
	ctrl.GetMetrics()
	require.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestWatchMetricsHeaders(t *testing.T) {
	ctrl, w := setupMetricController("GET", "/api/watch-metrics")

	ctrl.setupSSEResponse()

	contentType := w.Header().Get("Content-Type")
	assert.Equal(t, "text/event-stream", contentType)

	cacheControl := w.Header().Get("Cache-Control")
	assert.Equal(t, "no-cache", cacheControl)

	connection := w.Header().Get("Connection")
	assert.Equal(t, "keep-alive", connection)

	buffering := w.Header().Get("X-Accel-Buffering")
	assert.Equal(t, "no", buffering)
}

func TestMetricSerialization(t *testing.T) {
	metrics := &model.Metrics{
		CpuCount:             4,
		CpuUsedPct:           25.5,
		MemTotalMiB:          8192,
		MemUsedMiB:           4096,
		Timestamp:            time.Now().UnixMilli(),
		CPUSomePressureAvg10: new(0.0),
		IOFullPressureAvg10:  new(7.25),
	}

	// Serialize under the JSON keys defined by the model tags so that
	// external consumers (SDKs, dashboards) see a stable wire format.
	data, err := json.Marshal(metrics)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, float64(4), decoded["cpu_count"])
	assert.Equal(t, 25.5, decoded["cpu_used_pct"])
	assert.Equal(t, float64(8192), decoded["mem_total_mib"])
	assert.Equal(t, float64(4096), decoded["mem_used_mib"])
	assert.NotEmpty(t, decoded["timestamp"])
	assert.Equal(t, 0.0, decoded["cpu_some_pressure_avg10"])
	assert.NotContains(t, decoded, "mem_full_pressure_avg10")
	assert.Equal(t, 7.25, decoded["io_full_pressure_avg10"])
}

func TestWatchMetricsCadenceRecoveryAndDisconnect(t *testing.T) {
	initial := binding.RuntimeBinding{SandboxID: "sandbox", Generation: 1}
	previous := binding.Apply(&initial)
	t.Cleanup(func() { binding.Apply(previous) })
	var published atomic.Pointer[resources.Snapshot]
	checked := make(chan time.Time, 6)
	readSnapshot := func() (resources.Snapshot, bool) {
		snapshot := published.Load()
		select {
		case checked <- time.Now():
		default:
		}
		if snapshot == nil {
			return resources.Snapshot{}, false
		}
		return *snapshot, true
	}
	done := make(chan struct{})
	router := gin.New()
	router.GET("/metrics/watch", func(ctx *gin.Context) {
		defer close(done)
		ctrl := NewMetricController(ctx, binding.CurrentSnapshot())
		ctrl.readSnapshot = readSnapshot
		ctrl.WatchMetrics()
	})
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/metrics/watch", nil)
	require.NoError(t, err)
	response, err := server.Client().Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	type receivedFrame struct {
		body string
		at   time.Time
	}
	frames := make(chan receivedFrame, 6)
	go func() {
		defer close(frames)
		scanner := bufio.NewScanner(response.Body)
		for scanner.Scan() {
			select {
			case frames <- receivedFrame{body: scanner.Text(), at: time.Now()}:
			case <-ctx.Done():
				return
			}
		}
	}()

	cold := waitMetricEvent(t, checked)
	published.Store(&resources.Snapshot{MemoryErr: errors.New("unavailable"), Revision: binding.CurrentSnapshot()})
	failed := waitMetricEvent(t, checked)
	require.JSONEq(t, `{"error":"failed to get memory info: unavailable"}`, waitMetricEvent(t, frames).body)
	assert.InDelta(t, 1, failed.Sub(cold).Seconds(), 0.4)

	sample := resources.Snapshot{
		CPUCount: 2, Memory: resources.MemoryUsage{TotalBytes: 4 << 20}, Timestamp: time.UnixMilli(12345),
		CPUThrottling: resources.CPUThrottling{
			CPUNrThrottled: new(int64(0)), WorkloadCPUNrThrottled: new(int64(5)), WorkloadCPUThrottledUsec: new(int64(500)),
		},
		Pressure: resources.Pressure{CPUSomeAvg10: new(0.0), IOFullAvg10: new(7.25)},
		Revision: binding.CurrentSnapshot(),
	}
	published.Store(&sample)
	recovered := waitMetricEvent(t, checked)
	frame := waitMetricEvent(t, frames)
	assert.InDelta(t, 1, recovered.Sub(failed).Seconds(), 0.4)
	require.JSONEq(t, `{"cpu_count":2,"cpu_used_pct":0,"mem_total_mib":4,"mem_used_mib":0,"timestamp":12345,"cpu_nr_throttled":0,"workload_cpu_nr_throttled":5,"workload_cpu_throttled_usec":500,"cpu_some_pressure_avg10":0,"io_full_pressure_avg10":7.25}`, frame.body)
	ctrl, recorder := setupMetricController(http.MethodGet, "/metrics")
	ctrl.readSnapshot = func() (resources.Snapshot, bool) { return sample, true }
	ctrl.GetMetrics()
	require.Equal(t, http.StatusOK, recorder.Code)
	require.JSONEq(t, frame.body, recorder.Body.String())

	renewed := initial
	renewed.Generation++
	binding.ApplyPreservingRuntime(&renewed)
	waitMetricEvent(t, checked)
	repeated := waitMetricEvent(t, frames)
	require.Equal(t, frame.body, repeated.body)
	assert.InDelta(t, 1, repeated.at.Sub(frame.at).Seconds(), 0.4)

	renewedSample := sample
	renewedSample.Timestamp = time.UnixMilli(67890)
	renewedSample.Pressure = resources.Pressure{}
	renewedSample.Revision = binding.CurrentSnapshot()
	published.Store(&renewedSample)
	waitMetricEvent(t, checked)
	newFrame := waitMetricEvent(t, frames)
	require.JSONEq(t, `{"cpu_count":2,"cpu_used_pct":0,"mem_total_mib":4,"mem_used_mib":0,"timestamp":67890,"cpu_nr_throttled":0,"workload_cpu_nr_throttled":5,"workload_cpu_throttled_usec":500}`, newFrame.body)
	assert.InDelta(t, 1, newFrame.at.Sub(repeated.at).Seconds(), 0.4)

	// A full reinitialization is a separate allocation even with the same ID and credentials.
	binding.Apply(&renewed)
	published.Store(&resources.Snapshot{CPUCount: 8, Revision: binding.CurrentSnapshot()})
	waitMetricEvent(t, checked)
	select {
	case frame, ok := <-frames:
		t.Fatalf("stream for the old binding sent %q (open: %t)", frame.body, ok)
	case <-time.After(150 * time.Millisecond):
	}
	cancel()
	waitMetricEvent(t, done)
}

func waitMetricEvent[T any](t *testing.T, events <-chan T) T {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for metrics")
		var zero T
		return zero
	}
}
