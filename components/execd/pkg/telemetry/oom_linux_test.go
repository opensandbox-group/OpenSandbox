//go:build linux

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
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/cgroupfs"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestCgroupV2SourceGuestRoot(t *testing.T) {
	scope := registerOOMScope(t)
	scope.ExternalDir = scope.SystemDir + "/../opensandbox-workload"
	cgroupfs.SetSandboxV2Scope(scope)
	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 1\n")
	writeOOMEvents(t, filepath.Join(scope.BaseDir, "unregistered"), "oom_kill 100\n")

	source, err := newCgroupV2Source()
	require.NoError(t, err)
	sample, err := source.sample(readOOMCounters)
	require.NoError(t, err)
	delta := diffOOMSample(oomSample{}, sample)
	require.EqualValues(t, 1, delta.total)
	require.EqualValues(t, 1, delta.descendant)
}

func TestCgroupV2SourcePrefersBaseEvents(t *testing.T) {
	scope := registerOOMScope(t)
	writeOOMEvents(t, scope.BaseDir, "oom_kill 5\n")
	require.NoError(t, os.WriteFile(filepath.Join(scope.BaseDir, "memory.events.local"), []byte("oom_kill 2\n"), 0o644))
	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 100\n")

	source, err := newCgroupV2Source()
	require.NoError(t, err)
	sample, err := source.sample(readOOMCounters)
	require.NoError(t, err)
	delta := diffOOMSample(oomSample{}, sample)
	require.EqualValues(t, 5, delta.total)
	require.EqualValues(t, 2, delta.local)
	require.EqualValues(t, 3, delta.descendant)
}

func TestCgroupV2SourceRejectsUnavailableBase(t *testing.T) {
	t.Run("no registered first-level events", func(t *testing.T) {
		scope := registerOOMScope(t)
		scope.ExternalDir = filepath.Join(scope.WorkloadDir, "nested")
		cgroupfs.SetSandboxV2Scope(scope)
		writeOOMEvents(t, scope.ExternalDir, "oom_kill 100\n")
		writeOOMEvents(t, filepath.Join(scope.BaseDir, "unregistered"), "oom_kill 100\n")

		_, err := newCgroupV2Source()
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("non-root base", func(t *testing.T) {
		scope := registerOOMScope(t)
		scope.BaseRelPath = "/container"
		scope.BaseDir = filepath.Join(scope.Mount, "container")
		scope.WorkloadDir = filepath.Join(scope.BaseDir, "opensandbox-workload")
		cgroupfs.SetSandboxV2Scope(scope)
		writeOOMEvents(t, scope.WorkloadDir, "oom_kill 1\n")

		_, err := newCgroupV2Source()
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("base stat error", func(t *testing.T) {
		scope := registerOOMScope(t)
		writeOOMEvents(t, scope.WorkloadDir, "oom_kill 1\n")
		require.NoError(t, os.Symlink("memory.events", filepath.Join(scope.BaseDir, "memory.events")))

		_, err := newCgroupV2Source()
		require.ErrorIs(t, err, syscall.ELOOP)
	})
}

func TestGuestRootOOMWatchReportsNestedKillOnce(t *testing.T) {
	scope := registerOOMScope(t)
	nested := filepath.Join(scope.WorkloadDir, "session")
	unregistered := filepath.Join(scope.BaseDir, "unregistered")
	writeOOMEvents(t, scope.SystemDir, "oom_kill 0\n")
	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 0\n")
	writeOOMEvents(t, nested, "oom_kill 0\n")
	writeOOMEvents(t, unregistered, "oom_kill 0\n")
	reader, logFile := captureOOMOutputs(t)
	state := startGuestRootOOMWatch(t)

	writeOOMEvents(t, scope.WorkloadDir, "oom 1\noom_kill 1\n")
	writeOOMEvents(t, nested, "oom 1\noom_kill 1\n")
	writeOOMEvents(t, unregistered, "oom_kill 9\n")
	state.tick(t.Context())
	state.tick(t.Context())
	state.tick(t.Context())

	detections := oomDetections(t, logFile)
	require.Len(t, detections, 1)
	require.Contains(t, detections[0], "detected 1 OOM kill(s) (local=0, descendant=1")
	require.Contains(t, detections[0], "events=[oom=1 oom_kill=1], kill_cgroups=opensandbox-workload)")
	requireDescendantKills(t, reader, 1)
}

func TestGuestRootOOMWatchRecoversCompleteSample(t *testing.T) {
	scope := registerOOMScope(t)
	writeOOMEvents(t, scope.SystemDir, "oom 1\n")
	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 4\n")
	reader, logFile := captureOOMOutputs(t)
	state := startGuestRootOOMWatch(t)
	writeOOMEvents(t, scope.SystemDir, "oom_kill 10\n")
	require.False(t, state.tick(t.Context()))
	require.Empty(t, oomDetections(t, logFile))
	require.NotContains(t, collectMetrics(t, reader), "execd.system.oom.kills")

	require.NoError(t, os.Remove(filepath.Join(scope.SystemDir, "memory.events")))
	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 5\n")
	require.True(t, state.tick(t.Context()))

	writeOOMEvents(t, scope.SystemDir, "oom 1\n")
	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 6\n")
	require.True(t, state.tick(t.Context()))

	writeOOMEvents(t, scope.SystemDir, "oom_kill -1\n")
	require.True(t, state.tick(t.Context()))
	require.Empty(t, oomDetections(t, logFile))
	require.NotContains(t, collectMetrics(t, reader), "execd.system.oom.kills")

	writeOOMEvents(t, scope.SystemDir, "oom_kill 10\n")
	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 7\n")
	require.False(t, state.tick(t.Context()))
	state.tick(t.Context())
	state.tick(t.Context())

	detections := oomDetections(t, logFile)
	require.Len(t, detections, 1)
	require.Contains(t, detections[0], "descendant=3")
	require.Contains(t, detections[0], "events=[oom_kill=3], kill_cgroups=opensandbox-workload)")
	requireDescendantKills(t, reader, 3)
}

func TestGuestRootOOMWatchDiffsEachSubtree(t *testing.T) {
	scope := registerOOMScope(t)
	scope.ExternalDir = filepath.Join(scope.BaseDir, "opensandbox-external")
	cgroupfs.SetSandboxV2Scope(scope)
	writeOOMEvents(t, scope.SystemDir, "oom 10\noom_kill 10\n")
	writeOOMEvents(t, scope.WorkloadDir, "oom 0\noom_kill 4\noom_group_kill 0\n")
	writeOOMEvents(t, scope.ExternalDir, "oom_kill 0\n")
	reader, logFile := captureOOMOutputs(t)
	state := startGuestRootOOMWatch(t)

	writeOOMEvents(t, scope.SystemDir, "oom 0\noom_kill 0\n")
	writeOOMEvents(t, scope.WorkloadDir, "oom 1\noom_kill 5\noom_group_kill 1\n")
	state.tick(t.Context())

	writeOOMEvents(t, scope.ExternalDir, "oom_kill 1\n")
	state.tick(t.Context())

	detections := oomDetections(t, logFile)
	require.Len(t, detections, 1)
	require.Contains(t, detections[0], "descendant=1")
	require.Contains(t, detections[0], "events=[oom=1 oom_kill=1 oom_group_kill=1], kill_cgroups=opensandbox-workload)")
	requireDescendantKills(t, reader, 1)

	state.tick(t.Context())
	detections = oomDetections(t, logFile)
	require.Len(t, detections, 2)
	require.Contains(t, detections[1], "events=[oom=0 oom_kill=1 oom_group_kill=0], kill_cgroups=opensandbox-external)")
	requireDescendantKills(t, reader, 2)
}

func TestCgroupV2OOMWatchReportsKillAcrossBindingRetry(t *testing.T) {
	scope := registerOOMScope(t)
	localEvents := filepath.Join(scope.BaseDir, "memory.events.local")
	writeOOMEvents(t, scope.BaseDir, "oom_kill 0\n")
	require.NoError(t, os.WriteFile(localEvents, []byte("oom_kill 0\n"), 0o644))
	newBinding := func() *binding.RuntimeBinding {
		return &binding.RuntimeBinding{
			SandboxID: "same", Generation: 1, TelemetryAttrs: map[string]string{"tenant": "same"},
		}
	}
	previous := binding.Apply(newBinding())
	t.Cleanup(func() { binding.Apply(previous) })
	reader, logFile := captureOOMOutputs(t)
	state := startGuestRootOOMWatch(t)

	writeOOMEvents(t, scope.BaseDir, "oom_kill 1\n")
	state.tick(t.Context())
	require.Empty(t, oomDetections(t, logFile))

	binding.ApplyPreservingTelemetry(newBinding())
	state.readCounters = func(path string) (map[string]int64, error) {
		if path == localEvents {
			binding.ApplyPreservingTelemetry(newBinding())
		}
		return readOOMCounters(path)
	}
	state.tick(t.Context())
	state.readCounters = readOOMCounters
	state.tick(t.Context())

	detections := oomDetections(t, logFile)
	require.Len(t, detections, 1)
	require.Contains(t, detections[0], "detected 1 OOM kill(s) (local=0, descendant=1")
	point := requireDescendantKills(t, reader, 1)
	require.Subset(t, point.Attributes.ToSlice(), []attribute.KeyValue{
		attribute.String("sandbox_id", "same"), attribute.Int64("generation", 1), attribute.String("tenant", "same"),
	})
}

func TestGuestRootOOMWatchDropsPendingKillOnRebind(t *testing.T) {
	scope := registerOOMScope(t)
	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 5\n")
	oldBinding := binding.Apply(&binding.RuntimeBinding{SandboxID: "before", Generation: 1})
	t.Cleanup(func() { binding.Apply(oldBinding) })
	reader, logFile := captureOOMOutputs(t)
	state := startGuestRootOOMWatch(t)

	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 6\n")
	state.tick(t.Context())

	binding.Apply(&binding.RuntimeBinding{SandboxID: "after", Generation: 2})
	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 7\n")
	require.True(t, state.tick(t.Context()))
	state.tick(t.Context())
	require.Empty(t, oomDetections(t, logFile))
	require.NotContains(t, collectMetrics(t, reader), "execd.system.oom.kills")

	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 8\n")
	state.tick(t.Context())
	state.tick(t.Context())

	require.Len(t, oomDetections(t, logFile), 1)
	point := requireDescendantKills(t, reader, 1)
	id, ok := point.Attributes.Value("sandbox_id")
	require.True(t, ok)
	require.Equal(t, "after", id.AsString())
}

func TestGuestRootOOMWatchRebindDuringSample(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rollback bool
	}{
		{name: "handoff"},
		{name: "rollback", rollback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := registerOOMScope(t)
			writeOOMEvents(t, scope.SystemDir, "oom_kill 0\n")
			writeOOMEvents(t, scope.WorkloadDir, "oom_kill 0\n")
			before := &binding.RuntimeBinding{SandboxID: "before", Generation: 1}
			after := &binding.RuntimeBinding{SandboxID: "after", Generation: 2}
			previous := binding.Apply(before)
			t.Cleanup(func() { binding.Apply(previous) })
			reader, logFile := captureOOMOutputs(t)
			state := startGuestRootOOMWatch(t)

			var killedDir string
			reads := 0
			state.readCounters = func(path string) (map[string]int64, error) {
				counters, err := readOOMCounters(path)
				require.NoError(t, err)
				reads++
				if reads == 1 {
					killedDir = filepath.Dir(path)
					writeOOMEvents(t, killedDir, "oom_kill 2\n")
					binding.Apply(after)
					if tc.rollback {
						binding.Apply(before)
					}
				}
				return counters, nil
			}

			state.tick(t.Context())
			require.Equal(t, 2, reads)
			state.readCounters = readOOMCounters
			state.tick(t.Context())
			state.tick(t.Context())
			state.tick(t.Context())
			require.Empty(t, oomDetections(t, logFile))
			require.NotContains(t, collectMetrics(t, reader), "execd.system.oom.kills")

			writeOOMEvents(t, killedDir, "oom_kill 3\n")
			state.tick(t.Context())
			state.tick(t.Context())
			state.tick(t.Context())

			detections := oomDetections(t, logFile)
			require.Len(t, detections, 1)
			require.Contains(t, detections[0], "events=[oom_kill=1], kill_cgroups="+filepath.Base(killedDir)+")")
			point := requireDescendantKills(t, reader, 1)
			want := after
			if tc.rollback {
				want = before
			}
			require.Subset(t, point.Attributes.ToSlice(), []attribute.KeyValue{
				attribute.String("sandbox_id", want.SandboxID),
				attribute.Int64("generation", int64(want.Generation)),
			})
		})
	}
}

func TestGuestRootOOMWatchRebindBeforeEmission(t *testing.T) {
	scope := registerOOMScope(t)
	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 0\n")
	previous := binding.Apply(&binding.RuntimeBinding{
		SandboxID: "before", Generation: 1, TelemetryAttrs: map[string]string{"tenant": "old"},
	})
	t.Cleanup(func() { binding.Apply(previous) })
	reader, logFile := captureOOMOutputs(t)
	state := startGuestRootOOMWatch(t)

	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 2\n")
	state.tick(t.Context())

	loads := 0
	state.currentBinding = func() *binding.Snapshot {
		snapshot := binding.CurrentSnapshot()
		loads++
		if loads == 2 {
			// The watcher has loaded the final snapshot but has yet to emit.
			binding.Apply(&binding.RuntimeBinding{
				SandboxID: "after", Generation: 2, TelemetryAttrs: map[string]string{"tenant": "new"},
			})
		}
		return snapshot
	}
	state.tick(t.Context())
	require.GreaterOrEqual(t, loads, 2)
	state.currentBinding = binding.CurrentSnapshot

	before := requireDescendantKills(t, reader, 2)
	require.Subset(t, before.Attributes.ToSlice(), []attribute.KeyValue{
		attribute.String("sandbox_id", "before"), attribute.Int64("generation", 1), attribute.String("tenant", "old"),
	})

	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 5\n")
	state.tick(t.Context())
	writeOOMEvents(t, scope.WorkloadDir, "oom_kill 6\n")
	state.tick(t.Context())
	state.tick(t.Context())
	state.tick(t.Context())

	detections := oomDetections(t, logFile)
	require.Len(t, detections, 2)
	require.Contains(t, detections[0], "events=[oom_kill=2], kill_cgroups=opensandbox-workload)")
	require.Contains(t, detections[1], "events=[oom_kill=1], kill_cgroups=opensandbox-workload)")

	points := oomKillPoints(t, reader)
	require.Len(t, points, 2)
	for _, point := range points {
		if point.Attributes.Equals(&before.Attributes) {
			require.EqualValues(t, 2, point.Value)
			continue
		}
		require.EqualValues(t, 1, point.Value)
		require.Subset(t, point.Attributes.ToSlice(), []attribute.KeyValue{
			attribute.String("sandbox_id", "after"), attribute.Int64("generation", 2),
			attribute.String("tenant", "new"), attribute.String("level", "descendant"),
		})
	}
}

func startGuestRootOOMWatch(t *testing.T) *oomWatchState {
	t.Helper()
	source, err := newOOMSource()
	require.NoError(t, err)
	state := newOOMWatchState(source)
	state.seed()
	return state
}

func captureOOMOutputs(t *testing.T) (*sdkmetric.ManualReader, string) {
	t.Helper()
	logFile := filepath.Join(t.TempDir(), "execd.log")
	require.NoError(t, os.WriteFile(logFile, nil, 0o644))
	t.Cleanup(func() { log.Init(6) })
	t.Setenv("EXECD_LOG_FILE", logFile)
	log.Init(6)
	return setupMetricsReader(t), logFile
}

func oomDetections(t *testing.T, logFile string) []string {
	t.Helper()
	data, err := os.ReadFile(logFile)
	require.NoError(t, err)
	var detections []string
	for line := range strings.Lines(string(data)) {
		if strings.Contains(line, "oom: detected ") {
			detections = append(detections, line)
		}
	}
	return detections
}

func requireDescendantKills(t *testing.T, reader *sdkmetric.ManualReader, count int64) metricdata.DataPoint[int64] {
	t.Helper()
	points := oomKillPoints(t, reader)
	require.Len(t, points, 1)
	point := points[0]
	level, ok := point.Attributes.Value("level")
	require.True(t, ok)
	require.Equal(t, "descendant", level.AsString())
	require.Equal(t, count, point.Value)
	return point
}

func oomKillPoints(t *testing.T, reader *sdkmetric.ManualReader) []metricdata.DataPoint[int64] {
	t.Helper()
	metric := collectMetrics(t, reader)["execd.system.oom.kills"]
	sum, ok := metric.Data.(metricdata.Sum[int64])
	require.True(t, ok, "expected execd.system.oom.kills")
	return sum.DataPoints
}

func registerOOMScope(t *testing.T) cgroupfs.SandboxV2Scope {
	t.Helper()
	dir := t.TempDir()
	scope := cgroupfs.SandboxV2Scope{
		Mount:       dir,
		BaseRelPath: "/",
		BaseDir:     dir,
		SystemDir:   filepath.Join(dir, "opensandbox-system"),
		WorkloadDir: filepath.Join(dir, "opensandbox-workload"),
	}
	cgroupfs.SetSandboxV2Scope(scope)
	t.Cleanup(cgroupfs.ResetSandboxV2Scope)
	return scope
}

func writeOOMEvents(t *testing.T, dir, data string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.events"), []byte(data), 0o644))
}
