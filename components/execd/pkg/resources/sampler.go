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
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
)

const (
	sampleInterval        = time.Second
	initialSampleInterval = 20 * time.Millisecond
)

// Snapshot holds one completed CPU and memory sample and any per-resource errors.
type Snapshot struct {
	CPUCount      float64
	CPUPercent    float64
	CPUErr        error
	Memory        MemoryUsage
	MemoryErr     error
	Timestamp     time.Time
	CPUThrottling CPUThrottling
	Pressure      Pressure

	// Binding and Revision identify the active binding used to return the sample.
	Binding  *binding.RuntimeBinding
	Revision *binding.Snapshot
}

type sampler struct {
	published  atomic.Pointer[Snapshot]
	throttling throttlingBaseline

	mu            sync.Mutex
	updated       chan struct{}
	roundRevision *binding.Snapshot
	cancelRound   context.CancelFunc
}

var defaultSampler sampler

// StartSampler starts the process-wide resource sampler. Call it once after
// cgroup initialization. Cancel ctx and wait on the returned channel to stop it.
func StartSampler(ctx context.Context) <-chan struct{} {
	source := newBackend()
	return defaultSampler.start(ctx, func(ctx context.Context, window time.Duration) (Snapshot, cpuThrottlingReadings) {
		return sampleBackend(ctx, window, source)
	}, sampleInterval)
}

func sampleBackend(ctx context.Context, window time.Duration, source backend) (Snapshot, cpuThrottlingReadings) {
	cpuPercent, throttling, cpuErr := source.sampleCPU(ctx, window)
	if ctx.Err() != nil {
		return Snapshot{}, cpuThrottlingReadings{}
	}
	memory, memoryErr := source.memoryStats()
	var pressure Pressure
	// Kernel averages persist across runtime bindings, including rollbacks.
	if binding.CurrentSnapshot() == nil && ctx.Err() == nil {
		pressure = source.pressure()
	}
	return Snapshot{
		CPUCount:   source.cpuCount(),
		CPUPercent: cpuPercent,
		CPUErr:     cpuErr,
		Memory:     memory,
		MemoryErr:  memoryErr,
		Pressure:   pressure,
	}, throttling
}

// Latest returns the most recent completed snapshot for the current binding.
func Latest() (Snapshot, bool) {
	return defaultSampler.latest()
}

func (s *sampler) latest() (Snapshot, bool) {
	revision := binding.CurrentSnapshot()
	snapshot := s.snapshotFor(revision)
	if snapshot == nil {
		return Snapshot{}, false
	}
	// Measurements survive a binding-only update within an allocation. Export
	// them with the active binding and keep the original collection timestamp.
	latest := *snapshot
	latest.Binding = revision.Binding()
	latest.Revision = revision
	return latest, true
}

func (s *sampler) snapshotFor(revision *binding.Snapshot) *Snapshot {
	snapshot := s.published.Load()
	if snapshot == nil || !snapshot.Revision.SameAllocation(revision) {
		return nil
	}
	return snapshot
}

// TriggerSample wakes the sampler immediately when the active allocation does
// not have a completed snapshot yet, without blocking the caller.
func TriggerSample() {
	defaultSampler.triggerSample()
}

func (s *sampler) triggerSample() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wakeForAllocationLocked(binding.CurrentSnapshot())
}

// wakeForAllocationLocked cancels an in-flight round for a different binding
// snapshot when the current allocation still lacks a completed sample.
// Callers must hold s.mu.
func (s *sampler) wakeForAllocationLocked(revision *binding.Snapshot) bool {
	if s.snapshotFor(revision) != nil {
		return true
	}
	// A new allocation needs a fresh baseline. Wake a sampler that is
	// still waiting in the previous allocation's CPU window.
	if s.cancelRound != nil && s.roundRevision != revision {
		s.cancelRound()
	}
	return false
}

// WaitForSnapshot waits for a completed sample for the active allocation.
// Runtime startup and on-demand metrics reads use it before serving cold data.
func WaitForSnapshot(ctx context.Context) error {
	return defaultSampler.waitForSnapshot(ctx)
}

func (s *sampler) waitForSnapshot(ctx context.Context) error {
	for {
		s.mu.Lock()
		revision := binding.CurrentSnapshot()
		if s.wakeForAllocationLocked(revision) {
			s.mu.Unlock()
			return nil
		}
		if s.updated == nil {
			s.updated = make(chan struct{})
		}
		updated := s.updated
		s.mu.Unlock()
		select {
		case <-updated:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *sampler) publish(snapshot *Snapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.published.Store(snapshot)
	if s.updated != nil {
		close(s.updated)
		s.updated = nil
	}
}

func (s *sampler) start(ctx context.Context, sample func(context.Context, time.Duration) (Snapshot, cpuThrottlingReadings), interval time.Duration) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			s.runRound(ctx, sample, interval)
		}
	}()
	return done
}

func (s *sampler) runRound(ctx context.Context, sample func(context.Context, time.Duration) (Snapshot, cpuThrottlingReadings), interval time.Duration) {
	s.mu.Lock()
	revision := binding.CurrentSnapshot()
	roundCtx, cancel := context.WithCancel(ctx)
	s.roundRevision, s.cancelRound = revision, cancel
	s.mu.Unlock()
	defer cancel()

	first := s.snapshotFor(revision) == nil
	window := interval
	if first {
		window = min(interval, initialSampleInterval)
	}
	started := time.Now()
	snapshot, throttling := sample(roundCtx, window)
	if roundCtx.Err() != nil || revision != binding.CurrentSnapshot() {
		return
	}
	if first {
		s.throttling = throttlingBaseline{}
	}
	snapshot.CPUThrottling = s.throttling.update(throttling)
	snapshot.Timestamp = time.Now()
	snapshot.Revision = revision
	s.publish(&snapshot)
	if first {
		return
	}

	// A failed CPU read can return before the measurement window elapses.
	timer := time.NewTimer(interval - time.Since(started))
	defer timer.Stop()
	select {
	case <-roundCtx.Done():
	case <-timer.C:
	}
}

type throttlingBaseline struct {
	basePeriods, baseTime, workloadPeriods, workloadTime counterBaseline
}

func (b *throttlingBaseline) update(raw cpuThrottlingReadings) CPUThrottling {
	baseTimeUnit := uint64(1)
	if raw.baseV1 {
		baseTimeUnit = 1000 // nanoseconds per microsecond
	}
	return CPUThrottling{
		CPUNrThrottled:           b.basePeriods.delta(raw.base.nrThrottled, 1),
		CPUThrottledUsec:         b.baseTime.delta(raw.base.throttledTime, baseTimeUnit),
		WorkloadCPUNrThrottled:   b.workloadPeriods.delta(raw.workload.nrThrottled, 1),
		WorkloadCPUThrottledUsec: b.workloadTime.delta(raw.workload.throttledTime, 1),
	}
}

type counterBaseline struct {
	start, last uint64
	set         bool
}

func (b *counterBaseline) delta(raw *uint64, unit uint64) *int64 {
	if raw == nil {
		return nil
	}
	value := *raw
	if !b.set {
		*b = counterBaseline{start: value, last: value, set: true}
	} else if value < b.last {
		*b = counterBaseline{start: value, last: value, set: true}
		return nil
	}
	b.last = value
	return new(int64((value - b.start) / unit))
}
