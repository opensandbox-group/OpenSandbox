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
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
)

const sampleInterval = time.Second

// Snapshot holds one completed CPU and memory sample and any per-resource errors.
type Snapshot struct {
	CPUCount   float64
	CPUPercent float64
	CPUErr     error
	Memory     MemoryUsage
	MemoryErr  error
	Timestamp  time.Time
	Binding    *binding.RuntimeBinding

	revision *binding.Snapshot
}

type sampler struct {
	published atomic.Pointer[Snapshot]
}

var defaultSampler sampler

// StartSampler starts the process-wide resource sampler. Call it once after
// cgroup initialization. Cancel ctx and wait on the returned channel to stop it.
func StartSampler(ctx context.Context) <-chan struct{} {
	source := newBackend()
	return defaultSampler.start(ctx, func(ctx context.Context) Snapshot {
		cpuPercent, cpuErr := source.cpuPercent(ctx, sampleInterval)
		if ctx.Err() != nil {
			return Snapshot{}
		}
		memory, memoryErr := source.memoryStats()
		return Snapshot{
			CPUCount:   source.cpuCount(),
			CPUPercent: cpuPercent,
			CPUErr:     cpuErr,
			Memory:     memory,
			MemoryErr:  memoryErr,
		}
	}, sampleInterval)
}

// Latest returns the most recent completed snapshot for the current binding.
func Latest() (Snapshot, bool) {
	return defaultSampler.latest()
}

func (s *sampler) latest() (Snapshot, bool) {
	snapshot := s.published.Load()
	if snapshot == nil || snapshot.revision != binding.CurrentSnapshot() {
		return Snapshot{}, false
	}
	return *snapshot, true
}

func (s *sampler) start(ctx context.Context, sample func(context.Context) Snapshot, interval time.Duration) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for ctx.Err() == nil {
			revision := binding.CurrentSnapshot()
			snapshot := sample(ctx)
			if ctx.Err() == nil && revision == binding.CurrentSnapshot() {
				snapshot.Timestamp = time.Now()
				snapshot.Binding = revision.Binding()
				snapshot.revision = revision
				s.published.Store(&snapshot)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return done
}
