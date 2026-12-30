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

package opensandbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

// execd's /metrics/watch writes one JSON object per line, with no blank line
// between objects, and keeps the stream open until the client disconnects.
func TestWatchMetrics_DeliversNewlineDelimitedSnapshots(t *testing.T) {
	_, client := newExecdServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for _, msg := range []string{
			`{"cpu_count":1,"cpu_used_pct":0,"mem_total_mib":100,"mem_used_mib":0,"timestamp":1}`,
			`{"cpu_count":2,"cpu_used_pct":0,"mem_total_mib":100,"mem_used_mib":0,"timestamp":2,"cpu_nr_throttled":0,"cpu_throttled_usec":0,"workload_cpu_nr_throttled":0,"workload_cpu_throttled_usec":0,"cpu_some_pressure_avg10":0,"io_full_pressure_avg10":25.5}`,
			`{"cpu_count":3,"cpu_used_pct":0,"mem_total_mib":100,"mem_used_mib":0,"timestamp":3,"cpu_nr_throttled":7,"cpu_throttled_usec":900,"workload_cpu_nr_throttled":11,"workload_cpu_throttled_usec":2800,"cpu_some_pressure_avg10":12.5,"io_full_pressure_avg10":30.25,"mem_full_pressure_avg10":1.5}`,
		} {
			_, _ = w.Write([]byte(msg + "\n"))
			if flusher != nil {
				flusher.Flush()
			}
		}
		<-r.Context().Done()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	errDone := errors.New("got three snapshots")
	var got []MetricsWithPressure
	err := client.WatchMetrics(ctx, func(event StreamEvent) error {
		var m MetricsWithPressure
		if err := json.Unmarshal([]byte(event.Data), &m); err != nil {
			return err
		}
		got = append(got, m)
		if len(got) == 3 {
			return errDone
		}
		return nil
	})

	if !errors.Is(err, errDone) {
		t.Fatalf("WatchMetrics returned %v after %d snapshots, want 3 snapshots", err, len(got))
	}
	zero, basePeriods, baseTime, workloadPeriods, workloadTime := int64(0), int64(7), int64(900), int64(11), int64(2800)
	require.Equal(t, MetricsWithPressure{MetricsWithThrottling: MetricsWithThrottling{
		Metrics: Metrics{CPUCount: 1, MemTotalMB: 100, Timestamp: 1},
	}}, got[0])
	require.Equal(t, MetricsWithThrottling{
		Metrics:                  Metrics{CPUCount: 2, MemTotalMB: 100, Timestamp: 2},
		CPUNrThrottled:           &zero,
		CPUThrottledUsec:         &zero,
		WorkloadCPUNrThrottled:   &zero,
		WorkloadCPUThrottledUsec: &zero,
	}, got[1].MetricsWithThrottling)
	cpuZero, ioPressure := 0.0, 25.5
	require.Equal(t, &cpuZero, got[1].CPUSomePressureAvg10)
	require.Equal(t, (*float64)(nil), got[1].MemFullPressureAvg10)
	require.Equal(t, &ioPressure, got[1].IOFullPressureAvg10)
	require.Equal(t, MetricsWithThrottling{
		Metrics:                  Metrics{CPUCount: 3, MemTotalMB: 100, Timestamp: 3},
		CPUNrThrottled:           &basePeriods,
		CPUThrottledUsec:         &baseTime,
		WorkloadCPUNrThrottled:   &workloadPeriods,
		WorkloadCPUThrottledUsec: &workloadTime,
	}, got[2].MetricsWithThrottling)
	cpuPressure, memPressure, ioPressure := 12.5, 1.5, 30.25
	require.Equal(t, &cpuPressure, got[2].CPUSomePressureAvg10)
	require.Equal(t, &memPressure, got[2].MemFullPressureAvg10)
	require.Equal(t, &ioPressure, got[2].IOFullPressureAvg10)
}

func TestWatchMetrics_IndentedSnapshot(t *testing.T) {
	_, client := newExecdServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("{\"timestamp\":1}\n \t{\"timestamp\":2}\n{\"timestamp\":3}\n"))
	})
	var timestamps []int64
	err := client.WatchMetrics(context.Background(), func(event StreamEvent) error {
		var m struct{ Timestamp int64 }
		if err := json.Unmarshal([]byte(event.Data), &m); err != nil {
			return err
		}
		timestamps = append(timestamps, m.Timestamp)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []int64{1, 2, 3}, timestamps)
}
