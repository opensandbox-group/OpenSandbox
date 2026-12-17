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

// Package resources reports sandbox-scoped CPU and memory usage.
//
// On Linux, /proc/stat and /proc/meminfo are not virtualized per cgroup:
// inside a container they describe the host. When the sandbox runs in a
// cgroup with configured resource limits, this package therefore reads the
// sandbox's own cgroup instead, so the numbers reflect what the sandbox can
// actually use. When no such cgroup is visible — for example execd running
// directly in a microVM guest, where /proc already describes the whole
// machine — it falls back to /proc through gopsutil.
package resources

import (
	"context"
	"errors"
	"runtime"
	"time"

	"github.com/shirou/gopsutil/cpu"
	"github.com/shirou/gopsutil/mem"
)

// MemoryUsage is a sandbox memory snapshot.
type MemoryUsage struct {
	// Cgroup readings subtract reclaimable file cache when available; the host fallback reports system used memory.
	UsedBytes int64
	// TotalBytes is the sandbox memory capacity: the cgroup limit when one
	// is configured, otherwise the host (or VM) total.
	TotalBytes int64
}

// CPUThrottling holds allocation-relative CPU throttling counters. A nil
// field means the corresponding counter was unavailable for this sample.
type CPUThrottling struct {
	CPUNrThrottled           *int64
	CPUThrottledUsec         *int64
	WorkloadCPUNrThrottled   *int64
	WorkloadCPUThrottledUsec *int64
}

// Pressure holds kernel avg10 stall percentages. Nil denotes an unavailable reading.
type Pressure struct {
	CPUSomeAvg10 *float64
	MemFullAvg10 *float64
	IOFullAvg10  *float64
}

type cpuStatThrottling struct {
	nrThrottled   *uint64
	throttledTime *uint64
}

type cpuThrottlingReadings struct {
	base, workload cpuStatThrottling
	baseV1         bool
}

// backend is the active data source, selected when the sampler starts: Linux
// prefers the sandbox cgroup when it carries a real resource limit,
// everything else reads /proc through gopsutil.
type backend interface {
	// sampleCPU reports utilization relative to cpuCount() and raw throttling counters.
	sampleCPU(ctx context.Context, interval time.Duration) (float64, cpuThrottlingReadings, error)
	cpuCount() float64
	memoryStats() (MemoryUsage, error)
	pressure() Pressure
}

// hostBackend reads /proc through gopsutil. In a microVM guest /proc already
// describes the whole machine, which is exactly the sandbox scope.
type hostBackend struct{}

func (hostBackend) pressure() Pressure { return Pressure{} }

func (b hostBackend) sampleCPU(ctx context.Context, interval time.Duration) (float64, cpuThrottlingReadings, error) {
	percent, err := b.cpuPercent(ctx, interval)
	return percent, cpuThrottlingReadings{}, err
}

func (hostBackend) cpuPercent(ctx context.Context, interval time.Duration) (float64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	usage, err := cpu.PercentWithContext(ctx, interval, false)
	if err != nil {
		return 0, err
	}
	if len(usage) == 0 {
		return 0, errors.New("host CPU usage unavailable")
	}
	return usage[0], nil
}

func (hostBackend) cpuCount() float64 {
	return float64(runtime.GOMAXPROCS(-1))
}

func (hostBackend) memoryStats() (MemoryUsage, error) {
	stats, err := mem.VirtualMemory()
	if err != nil {
		return MemoryUsage{}, err
	}
	return MemoryUsage{UsedBytes: int64(stats.Used), TotalBytes: int64(stats.Total)}, nil
}

// cpuDeltaPercent converts a cumulative CPU-time delta (microseconds)
// against a wall-clock window into a percent of the sandbox CPU capacity.
func cpuDeltaPercent(prevUSec, curUSec uint64, wall time.Duration, capacity float64) float64 {
	if wall <= 0 || capacity <= 0 || curUSec <= prevUSec {
		return 0
	}
	usedCores := float64(curUSec-prevUSec) / 1e6 / wall.Seconds()
	return usedCores / capacity * 100
}
