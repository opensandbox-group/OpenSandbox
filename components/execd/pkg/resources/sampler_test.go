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

package resources

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
)

func TestSamplerReadsPublishedSnapshotWhileNextRoundIsBlocked(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	started := make(chan int32, 2)
	releaseFirst := make(chan struct{})
	var s sampler
	done := s.start(ctx, func(ctx context.Context, _ time.Duration) (Snapshot, cpuThrottlingReadings) {
		round := calls.Add(1)
		started <- round
		if round == 1 {
			select {
			case <-releaseFirst:
			case <-ctx.Done():
			}
		} else {
			<-ctx.Done()
		}
		return Snapshot{CPUCount: 2}, cpuThrottlingReadings{}
	}, 20*time.Millisecond)
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("sampler did not stop")
		}
	})

	require.Equal(t, int32(1), awaitSampleEvent(t, started))
	_, ok := s.latest()
	require.False(t, ok, "cold start must not look like measured zero")
	ready := make(chan error, 1)
	go func() { ready <- s.waitForSnapshot(ctx) }()
	select {
	case err := <-ready:
		t.Fatalf("readiness returned before the first publication: %v", err)
	default:
	}
	close(releaseFirst)
	require.NoError(t, awaitSampleEvent(t, ready))
	require.Equal(t, int32(2), awaitSampleEvent(t, started))

	var readers sync.WaitGroup
	results := make(chan Snapshot, 16)
	for range cap(results) {
		readers.Go(func() {
			snapshot, _ := s.latest()
			results <- snapshot
		})
	}
	first := awaitSampleEvent(t, results)
	require.NotZero(t, first.Timestamp)
	require.Equal(t, 2.0, first.CPUCount)
	require.Zero(t, first.CPUPercent)
	require.NoError(t, first.CPUErr)
	require.Zero(t, first.Memory.UsedBytes)
	require.NoError(t, first.MemoryErr)
	for range cap(results) - 1 {
		require.Equal(t, first, awaitSampleEvent(t, results))
	}
	readers.Wait()
	require.Equal(t, int32(2), calls.Load())
}

func TestSamplerDiscardsRoundsAcrossBindingChangesAndRecovers(t *testing.T) {
	first := &binding.RuntimeBinding{SandboxID: "first", Generation: 1}
	next := &binding.RuntimeBinding{SandboxID: "next", Generation: 2}
	previous := binding.Apply(first)
	t.Cleanup(func() { binding.Apply(previous) })

	var s sampler
	started := make(chan struct{})
	release := make(chan Snapshot)
	ctx, cancel := context.WithCancel(t.Context())
	done := s.start(ctx, func(ctx context.Context, _ time.Duration) (Snapshot, cpuThrottlingReadings) {
		select {
		case started <- struct{}{}:
		case <-ctx.Done():
			return Snapshot{}, cpuThrottlingReadings{}
		}
		select {
		case sample := <-release:
			return sample, cpuThrottlingReadings{base: cpuStatThrottling{nrThrottled: new(uint64(sample.CPUCount))}}
		case <-ctx.Done():
			return Snapshot{}, cpuThrottlingReadings{}
		}
	}, 20*time.Millisecond)
	t.Cleanup(func() {
		cancel()
		awaitSampleEvent(t, done)
	})

	awaitSampleEvent(t, started)
	release <- Snapshot{CPUCount: 1}
	awaitSampleEvent(t, started)
	old, ok := s.latest()
	require.True(t, ok)
	require.Same(t, first, old.Binding)
	require.Equal(t, new(int64(0)), old.CPUThrottling.CPUNrThrottled)

	renewed := &binding.RuntimeBinding{SandboxID: first.SandboxID, Generation: 2}
	binding.ApplyPreservingRuntime(renewed)
	sameAllocation, ok := s.latest()
	require.True(t, ok)
	require.Same(t, renewed, sameAllocation.Binding)
	require.Equal(t, old.Timestamp, sameAllocation.Timestamp)
	require.Equal(t, old.CPUCount, sameAllocation.CPUCount)
	release <- Snapshot{CPUCount: 99} // Discard the round that crossed renewal.
	awaitSampleEvent(t, started)
	release <- Snapshot{CPUCount: 5}
	awaitSampleEvent(t, started)
	sameAllocation, ok = s.latest()
	require.True(t, ok)
	require.Equal(t, new(int64(4)), sameAllocation.CPUThrottling.CPUNrThrottled)

	binding.ApplyPreservingRuntime(next)
	_, ok = s.latest()
	require.False(t, ok)
	binding.Apply(first)
	release <- Snapshot{CPUCount: 2}
	awaitSampleEvent(t, started)
	_, ok = s.latest()
	require.False(t, ok, "a rolled-back binding must still invalidate the old sample and the in-flight round")

	binding.Apply(next)
	release <- Snapshot{CPUCount: 3}
	awaitSampleEvent(t, started)
	_, ok = s.latest()
	require.False(t, ok, "discard the round started under the previous binding")

	cpuErr := errors.New("CPU unavailable")
	memoryErr := errors.New("memory unavailable")
	release <- Snapshot{CPUErr: cpuErr, MemoryErr: memoryErr}
	awaitSampleEvent(t, started)
	failed, ok := s.latest()
	require.True(t, ok)
	require.Same(t, next, failed.Binding)
	require.ErrorIs(t, failed.CPUErr, cpuErr)
	require.ErrorIs(t, failed.MemoryErr, memoryErr)
	require.Equal(t, new(int64(0)), failed.CPUThrottling.CPUNrThrottled)

	release <- Snapshot{CPUCount: 4, CPUPercent: 50, Memory: MemoryUsage{UsedBytes: 25, TotalBytes: 100}}
	awaitSampleEvent(t, started)
	recovered, ok := s.latest()
	require.True(t, ok)
	require.Same(t, next, recovered.Binding)
	require.NoError(t, recovered.CPUErr)
	require.NoError(t, recovered.MemoryErr)
	require.Equal(t, 50.0, recovered.CPUPercent)
	require.Equal(t, int64(25), recovered.Memory.UsedBytes)
	require.False(t, recovered.Timestamp.Before(failed.Timestamp))
}

func TestSamplerTriggerSampleWakesNewAllocationWithoutCancellingRenewal(t *testing.T) {
	first := &binding.RuntimeBinding{SandboxID: "first", Generation: 1}
	next := &binding.RuntimeBinding{SandboxID: "next", Generation: 1}
	previous := binding.Apply(first)
	t.Cleanup(func() { binding.Apply(previous) })

	synctest.Test(t, func(t *testing.T) {
		var s sampler
		var aborted atomic.Int32
		windows := make(chan time.Duration, 2)
		ctx, cancel := context.WithCancel(t.Context())
		done := s.start(ctx, func(ctx context.Context, window time.Duration) (Snapshot, cpuThrottlingReadings) {
			windows <- window
			timer := time.NewTimer(window)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				aborted.Add(1)
				return Snapshot{CPUCount: 99}, cpuThrottlingReadings{}
			case <-timer.C:
				return Snapshot{CPUCount: 2}, cpuThrottlingReadings{}
			}
		}, sampleInterval)
		defer func() {
			cancel()
			<-done
		}()

		require.Equal(t, initialSampleInterval, awaitSampleEvent(t, windows))
		require.Equal(t, sampleInterval, awaitSampleEvent(t, windows))
		synctest.Wait()

		// A same-sandbox renewal keeps the allocation, so TriggerSample must not cancel the active round.
		binding.ApplyPreservingRuntime(&binding.RuntimeBinding{SandboxID: "first", Generation: 2})
		s.triggerSample()
		synctest.Wait()
		require.Zero(t, aborted.Load())

		// A new allocation wakes the sampler asynchronously without calling waitForSnapshot.
		binding.Apply(next)
		start := time.Now()
		s.triggerSample()
		require.Equal(t, initialSampleInterval, awaitSampleEvent(t, windows))
		require.Equal(t, int32(1), aborted.Load())
		time.Sleep(initialSampleInterval)
		synctest.Wait()
		snapshot, ok := s.latest()
		require.True(t, ok)
		require.Same(t, next, snapshot.Binding)
		require.Equal(t, 2.0, snapshot.CPUCount)
		require.GreaterOrEqual(t, time.Since(start), initialSampleInterval)
	})
}

func TestSamplerPrimesNewAllocationDuringPreviousCPUWindow(t *testing.T) {
	previous := binding.Apply(&binding.RuntimeBinding{SandboxID: "first"})
	t.Cleanup(func() { binding.Apply(previous) })
	next := &binding.RuntimeBinding{SandboxID: "next"}
	synctest.Test(t, func(t *testing.T) {
		var s sampler
		windows := make(chan time.Duration, 1)
		ctx, cancel := context.WithCancel(t.Context())
		done := s.start(ctx, func(ctx context.Context, window time.Duration) (Snapshot, cpuThrottlingReadings) {
			select {
			case windows <- window:
			case <-ctx.Done():
				return Snapshot{}, cpuThrottlingReadings{}
			}
			timer := time.NewTimer(window)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return Snapshot{CPUCount: 99}, cpuThrottlingReadings{}
			case <-timer.C:
				return Snapshot{CPUCount: 2}, cpuThrottlingReadings{}
			}
		}, sampleInterval)
		defer func() {
			cancel()
			<-done
		}()

		start := time.Now()
		require.Equal(t, initialSampleInterval, awaitSampleEvent(t, windows))
		require.NoError(t, s.waitForSnapshot(ctx))
		require.Equal(t, initialSampleInterval, time.Since(start))
		require.Equal(t, sampleInterval, awaitSampleEvent(t, windows))

		binding.Apply(next)
		start = time.Now()
		require.NoError(t, s.waitForSnapshot(ctx))
		require.Equal(t, initialSampleInterval, time.Since(start))
		require.Equal(t, initialSampleInterval, awaitSampleEvent(t, windows))
		snapshot, ok := s.latest()
		require.True(t, ok)
		require.Same(t, next, snapshot.Binding)
		require.Equal(t, 2.0, snapshot.CPUCount)
	})
}

type pressureBackend struct {
	hostBackend
	reads int
}

func (b *pressureBackend) pressure() Pressure {
	b.reads++
	return Pressure{CPUSomeAvg10: new(12.0)}
}

func TestSampleBackendSkipsPressureAfterBindingAndRollback(t *testing.T) {
	source := &pressureBackend{}
	previous := binding.Apply(&binding.RuntimeBinding{SandboxID: "pooled"})
	defer binding.Apply(previous)
	sample, _ := sampleBackend(t.Context(), time.Millisecond, source)
	require.Empty(t, sample.Pressure)
	binding.Apply(nil)
	sample, _ = sampleBackend(t.Context(), time.Millisecond, source)
	require.Empty(t, sample.Pressure)
	require.Zero(t, source.reads)
}

func TestThrottlingBaselinesTrackCountersIndependently(t *testing.T) {
	var baselines throttlingBaseline
	raw := cpuThrottlingReadings{
		base:     cpuStatThrottling{nrThrottled: new(uint64(100))},
		workload: cpuStatThrottling{nrThrottled: new(uint64(70)), throttledTime: new(uint64(8000))},
	}
	require.Equal(t, CPUThrottling{
		CPUNrThrottled:         new(int64(0)),
		WorkloadCPUNrThrottled: new(int64(0)), WorkloadCPUThrottledUsec: new(int64(0)),
	}, baselines.update(raw))

	raw.base = cpuStatThrottling{throttledTime: new(uint64(92000))}
	raw.workload = cpuStatThrottling{nrThrottled: new(uint64(72)), throttledTime: new(uint64(8500))}
	require.Equal(t, CPUThrottling{
		CPUThrottledUsec:       new(int64(0)),
		WorkloadCPUNrThrottled: new(int64(2)), WorkloadCPUThrottledUsec: new(int64(500)),
	}, baselines.update(raw))

	raw.base = cpuStatThrottling{nrThrottled: new(uint64(108)), throttledTime: new(uint64(93000))}
	raw.workload.nrThrottled = new(uint64(71)) // A rollback can still be above the baseline.
	require.Equal(t, CPUThrottling{
		CPUNrThrottled: new(int64(8)), CPUThrottledUsec: new(int64(1000)),
		WorkloadCPUThrottledUsec: new(int64(500)),
	}, baselines.update(raw))

	raw.workload.nrThrottled = new(uint64(73))
	require.Equal(t, new(int64(2)), baselines.update(raw).WorkloadCPUNrThrottled)
}

func awaitSampleEvent[T any](t *testing.T, events <-chan T) T {
	t.Helper()
	select {
	case value := <-events:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for sampler")
		var zero T
		return zero
	}
}
