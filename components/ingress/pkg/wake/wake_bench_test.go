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

package wake

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	slogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
)

type benchWakeLifecycle struct {
	rpcLatency    time.Duration
	slowReadyAt   time.Time
	fastReadyDur  time.Duration
	probeCalls    atomic.Int64
	burstProbes   atomic.Int64
	resumeCalls   atomic.Int64
	slowResumes   atomic.Int64
	mu            sync.Mutex
	fastStartedAt map[string]time.Time
}

func (l *benchWakeLifecycle) ProbeSandbox(ctx context.Context, target sandbox.EndpointTarget) (sandbox.SandboxProbe, error) {
	l.probeCalls.Add(1)
	if target.Namespace == "tenant-burst" {
		l.burstProbes.Add(1)
	}
	if l.rpcLatency > 0 {
		t := time.NewTimer(l.rpcLatency)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return sandbox.SandboxProbe{}, ctx.Err()
		}
	}
	now := time.Now()
	if target.SandboxID == "sb-slow" {
		if !now.Before(l.slowReadyAt) {
			return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseReady}, nil
		}
		return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseWakeable, RuntimeState: 10, CheckpointID: "ckpt-slow"}, nil
	}
	l.mu.Lock()
	started, ok := l.fastStartedAt[target.SandboxID]
	l.mu.Unlock()
	if ok && now.Sub(started) >= l.fastReadyDur {
		return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseReady}, nil
	}
	return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseWakeable, RuntimeState: 10, CheckpointID: "ckpt-fast"}, nil
}

func (l *benchWakeLifecycle) ResumeSandbox(ctx context.Context, target sandbox.EndpointTarget, _, _ string) (sandbox.ResumeOutcome, error) {
	l.resumeCalls.Add(1)
	if target.SandboxID == "sb-slow" {
		l.slowResumes.Add(1)
	} else {
		l.mu.Lock()
		if _, exists := l.fastStartedAt[target.SandboxID]; !exists {
			l.fastStartedAt[target.SandboxID] = time.Now()
		}
		l.mu.Unlock()
	}
	if l.rpcLatency > 0 {
		t := time.NewTimer(l.rpcLatency)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return 0, ctx.Err()
		}
	}
	return sandbox.ResumeAccepted, nil
}

func silenceBenchLogger(b *testing.B) {
	b.Helper()
	prev := Logger
	Logger = slogger.MustNew(slogger.Config{Level: "error"})
	b.Cleanup(func() { Logger = prev })
}

func BenchmarkWakeSlowRestoreNoisyNeighbor(b *testing.B) {
	silenceBenchLogger(b)
	var totalSlowResumes int64
	var totalProbes int64
	var peakSlowPermitsSum int64
	var fastServed int64
	var fastTotal int64
	var fastLatencySum time.Duration

	b.ReportAllocs()
	b.ResetTimer()

	for range b.N {
		start := time.Now()
		lc := &benchWakeLifecycle{
			slowReadyAt:   start.Add(120 * time.Millisecond),
			fastReadyDur:  4 * time.Millisecond,
			fastStartedAt: make(map[string]time.Time),
		}
		waker, err := NewWaker(Config{
			ParkBudget:        20 * time.Millisecond,
			ParkMax:           64,
			RestoreMax:        4,
			MaxFlightLifetime: 500 * time.Millisecond,
			RetryInterval:     3 * time.Millisecond,
			RetryFactor:       1.1,
			RetryJitter:       0,
		}, lc, nil, AllowAll())
		require.NoError(b, err)

		var peakSlowPermits atomic.Int64
		stopSample := make(chan struct{})
		sampleDone := make(chan struct{})
		go func() {
			defer close(sampleDone)
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopSample:
					return
				case <-ticker.C:
					// Sample before t=72ms when only sb-slow is active.
					if time.Since(start) < 70*time.Millisecond {
						cur := int64(len(waker.permits))
						for {
							old := peakSlowPermits.Load()
							if cur <= old || peakSlowPermits.CompareAndSwap(old, cur) {
								break
							}
						}
					}
				}
			}
		}()

		slowTarget := sandbox.EndpointTarget{RouteKind: sandbox.RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-slow", Port: 8080}
		var wg sync.WaitGroup
		for wave := range 6 {
			wg.Add(2)
			for range 2 {
				go func(delay time.Duration) {
					defer wg.Done()
					if delay > 0 {
						time.Sleep(delay)
					}
					_ = waker.Wake(context.Background(), slowTarget)
				}(time.Duration(wave) * 22 * time.Millisecond)
			}
		}

		// At t=75ms (after 4 slow waves), 3 fast sandboxes wake concurrently.
		for idx := range 3 {
			fastTotal++
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				time.Sleep(75 * time.Millisecond)
				t0 := time.Now()
				wakeErr := waker.Wake(context.Background(), sandbox.EndpointTarget{
					RouteKind: sandbox.RouteKindFastSandbox,
					Namespace: "tenant-a",
					SandboxID: fmt.Sprintf("sb-fast-%d", id),
					Port:      8080,
				})
				dur := time.Since(t0)
				if wakeErr == nil {
					atomic.AddInt64(&fastServed, 1)
				}
				atomic.AddInt64((*int64)(&fastLatencySum), int64(dur))
			}(idx)
		}

		wg.Wait()
		close(stopSample)
		<-sampleDone
		require.Eventually(b, func() bool { return len(waker.permits) == 0 }, time.Second, time.Millisecond)

		totalSlowResumes += lc.slowResumes.Load()
		totalProbes += lc.probeCalls.Load()
		peakSlowPermitsSum += peakSlowPermits.Load()
	}

	b.StopTimer()
	b.ReportMetric(float64(totalSlowResumes)/float64(b.N), "slow_resumes/op")
	b.ReportMetric(float64(totalProbes)/float64(b.N), "probes/op")
	b.ReportMetric(float64(peakSlowPermitsSum)/float64(b.N), "slow_permits/op")
	b.ReportMetric(100.0*float64(fastServed)/float64(fastTotal), "fast_served_%")
	b.ReportMetric(float64(fastLatencySum.Microseconds())/float64(fastTotal)/1000.0, "fast_avg_ms")
}

func BenchmarkWakePreParkBurst(b *testing.B) {
	silenceBenchLogger(b)

	b.Run("same_sandbox_burst_200", func(b *testing.B) {
		const burst = 200
		var totalProbes int64
		var totalResumes int64
		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			now := time.Now()
			lc := &benchWakeLifecycle{
				rpcLatency:    2 * time.Millisecond,
				slowReadyAt:   now.Add(6 * time.Millisecond),
				fastStartedAt: make(map[string]time.Time),
			}
			waker, err := NewWaker(Config{
				ParkBudget:        time.Second,
				ParkMax:           256,
				RestoreMax:        64,
				MaxFlightLifetime: 10 * time.Second,
				RetryInterval:     2 * time.Millisecond,
			}, lc, nil, AllowAll())
			require.NoError(b, err)

			target := sandbox.EndpointTarget{RouteKind: sandbox.RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-slow", Port: 8080}
			startCh := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(burst)
			for range burst {
				go func() {
					defer wg.Done()
					<-startCh
					_ = waker.Wake(context.Background(), target)
				}()
			}
			close(startCh)
			wg.Wait()
			totalProbes += lc.probeCalls.Load()
			totalResumes += lc.resumeCalls.Load()
		}

		b.StopTimer()
		b.ReportMetric(float64(totalProbes)/float64(b.N), "probe_rpcs/wave")
		b.ReportMetric(float64(totalResumes)/float64(b.N), "resume_rpcs/wave")
	})

	b.Run("lot_full_burst_500", func(b *testing.B) {
		const parkMax = 16
		const burst = 500

		lc := &benchWakeLifecycle{
			rpcLatency:    2 * time.Millisecond,
			slowReadyAt:   time.Now().Add(time.Hour),
			fastReadyDur:  time.Hour,
			fastStartedAt: make(map[string]time.Time),
		}
		waker, err := NewWaker(Config{
			ParkBudget:        time.Minute,
			ParkMax:           parkMax,
			RestoreMax:        parkMax,
			MaxFlightLifetime: 5 * time.Minute,
			RetryInterval:     50 * time.Millisecond,
		}, lc, nil, AllowAll())
		require.NoError(b, err)

		ownerCtx, cancelOwners := context.WithCancel(context.Background())
		var ownerWG sync.WaitGroup
		for i := range parkMax {
			ownerWG.Add(1)
			go func(idx int) {
				defer ownerWG.Done()
				_ = waker.Wake(ownerCtx, sandbox.EndpointTarget{
					RouteKind: sandbox.RouteKindFastSandbox,
					Namespace: "tenant-occupied",
					SandboxID: fmt.Sprintf("occupied-%d", idx),
					Port:      8080,
				})
			}(i)
		}
		require.Eventually(b, func() bool { return len(waker.lot.slots) == parkMax }, 2*time.Second, time.Millisecond)
		lc.burstProbes.Store(0)

		b.ReportAllocs()
		b.ResetTimer()

		for wave := range b.N {
			startCh := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(burst)
			for i := range burst {
				go func(idx int) {
					defer wg.Done()
					<-startCh
					shedErr := waker.Wake(context.Background(), sandbox.EndpointTarget{
						RouteKind: sandbox.RouteKindFastSandbox,
						Namespace: "tenant-burst",
						SandboxID: fmt.Sprintf("sb-%d-%d", wave, idx),
						Port:      8080,
					})
					if shedErr != ErrParkingLotFull {
						b.Errorf("expected ErrParkingLotFull, got %v", shedErr)
					}
				}(i)
			}
			close(startCh)
			wg.Wait()
		}

		b.StopTimer()
		b.ReportMetric(float64(lc.burstProbes.Load())/float64(b.N), "probe_rpcs/wave")

		cancelOwners()
		ownerWG.Wait()
	})
}
