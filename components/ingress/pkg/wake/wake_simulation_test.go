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
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metrics "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
)

// simTimer is one scheduled timer on simClock.
type simTimer struct {
	deadline time.Time
	ch       chan time.Time
	onFire   func()
	stopped  bool
}

// simClock is a deterministic virtual clock for FoundationDB-style discrete
// time simulation of slow restores, park budgets, and flight lifetimes.
type simClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*simTimer
}

func newSimClock(start time.Time) *simClock {
	return &simClock{now: start}
}

func (c *simClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *simClock) activeTimerCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if !t.stopped {
			n++
		}
	}
	return n
}

func (c *simClock) After(d time.Duration) (<-chan time.Time, func()) {
	c.mu.Lock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
		c.mu.Unlock()
		return ch, func() {}
	}
	t := &simTimer{
		deadline: c.now.Add(d),
		ch:       ch,
	}
	c.timers = append(c.timers, t)
	c.mu.Unlock()
	return ch, func() {
		c.mu.Lock()
		t.stopped = true
		c.mu.Unlock()
	}
}

func (c *simClock) WithTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	if d <= 0 {
		cancel()
		return ctx, cancel
	}
	c.mu.Lock()
	t := &simTimer{
		deadline: c.now.Add(d),
		onFire:   cancel,
	}
	c.timers = append(c.timers, t)
	c.mu.Unlock()
	return ctx, func() {
		c.mu.Lock()
		t.stopped = true
		c.mu.Unlock()
		cancel()
	}
}

// Advance moves virtual time forward in small steps, yielding between fired
// timers so woken goroutines settle deterministically at each step.
func (c *simClock) Advance(step, total time.Duration) {
	advanced := time.Duration(0)
	for advanced < total {
		delta := step
		if remaining := total - advanced; remaining < delta {
			delta = remaining
		}
		c.advanceOnce(delta)
		advanced += delta
		for range 8 {
			runtime.Gosched()
		}
	}
}

func (c *simClock) advanceOnce(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	remaining := c.timers[:0]
	var toFire []*simTimer
	for _, t := range c.timers {
		if t.stopped {
			continue
		}
		if !now.Before(t.deadline) {
			toFire = append(toFire, t)
			continue
		}
		remaining = append(remaining, t)
	}
	c.timers = remaining
	c.mu.Unlock()

	for _, t := range toFire {
		if t.ch != nil {
			t.ch <- now
		}
		if t.onFire != nil {
			t.onFire()
		}
	}
}

type simSandboxState struct {
	readyOffset time.Duration
	startedAt   time.Time
	started     bool
	resumes     int
	probes      int
}

type simClusterLifecycle struct {
	clk       *simClock
	mu        sync.Mutex
	sandboxes map[string]*simSandboxState
}

func (l *simClusterLifecycle) ProbeSandbox(_ context.Context, target sandbox.EndpointTarget) (sandbox.SandboxProbe, error) {
	now := l.clk.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.sandboxes[target.SandboxID]
	st.probes++
	if st.started && !now.Before(st.startedAt.Add(st.readyOffset)) {
		return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseReady}, nil
	}
	return sandbox.SandboxProbe{
		Phase:        sandbox.SandboxPhaseWakeable,
		RuntimeState: 10,
		CheckpointID: "ckpt-" + target.SandboxID,
	}, nil
}

func (l *simClusterLifecycle) ResumeSandbox(_ context.Context, target sandbox.EndpointTarget, _, _ string) (sandbox.ResumeOutcome, error) {
	now := l.clk.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.sandboxes[target.SandboxID]
	st.resumes++
	if !st.started {
		st.started = true
		st.startedAt = now
		return sandbox.ResumeAccepted, nil
	}
	return sandbox.ResumeAlreadyRunning, nil
}

func TestSimulationSlowRestore30sSinglePermitAndZeroPeerStarvation(t *testing.T) {
	clk := newSimClock(time.Unix(2_000_000_000, 0))
	lc := &simClusterLifecycle{
		clk: clk,
		sandboxes: map[string]*simSandboxState{
			"sb-slow":   {readyOffset: 30 * time.Second},
			"sb-peer-1": {readyOffset: 200 * time.Millisecond},
			"sb-peer-2": {readyOffset: 200 * time.Millisecond},
			"sb-peer-3": {readyOffset: 200 * time.Millisecond},
		},
	}

	waker, err := NewWaker(Config{
		ParkBudget:        5 * time.Second,
		ParkMax:           64,
		RestoreMax:        2,
		MaxFlightLifetime: 5 * time.Minute,
		RetryInterval:     500 * time.Millisecond,
		RetryFactor:       1.2,
		RetryJitter:       0,
	}, lc, nil, AllowAll())
	require.NoError(t, err)
	waker.clock = clk

	slowTarget := sandbox.EndpointTarget{RouteKind: sandbox.RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-slow", Port: 8080}

	type waveResult struct {
		sec int
		err error
	}
	resultsCh := make(chan waveResult, 64)
	var wg sync.WaitGroup
	t.Cleanup(func() {
		clk.Advance(time.Second, 10*time.Minute)
		wg.Wait()
	})

	// Simulate 30 seconds of continuous arrivals (2 requests/sec) to sb-slow,
	// plus 3 healthy peer sandboxes waking at t=12s, t=18s, and t=24s (well
	// past the initial 5s ParkBudget, when upstream/main would have exhausted
	// both RestoreMax=2 permits on duplicate sb-slow flights).
	for sec := range 30 {
		if sec >= 5 {
			expectedExpired := (sec - 4) * 2
			require.Eventually(t, func() bool {
				return len(resultsCh) == expectedExpired && len(waker.lot.slots) == 8
			}, time.Second, 100*time.Microsecond)
		}
		expectedParked := min((sec+1)*2, 10)
		for range 2 {
			wg.Add(1)
			go func(arrivalSec int) {
				defer wg.Done()
				wakeErr := waker.Wake(context.Background(), slowTarget)
				resultsCh <- waveResult{sec: arrivalSec, err: wakeErr}
			}(sec)
		}

		// Wait deterministically until both arrivals have registered their
		// ParkBudget timers inside flight.wait before advancing virtual time.
		require.Eventually(t, func() bool {
			return len(waker.lot.slots) == expectedParked &&
				len(waker.permits) == 1 &&
				clk.activeTimerCount() == expectedParked+2
		}, time.Second, 100*time.Microsecond)

		if sec == 12 || sec == 18 || sec == 24 {
			peerIdx := sec / 6 // 2->peer-1, 3->peer-2, 4->peer-3
			peerID := fmt.Sprintf("sb-peer-%d", peerIdx-1)
			peerErrCh := make(chan error, 1)
			go func(id string) {
				peerErrCh <- waker.Wake(context.Background(), sandbox.EndpointTarget{
					RouteKind: sandbox.RouteKindFastSandbox,
					Namespace: "tenant-a",
					SandboxID: id,
					Port:      8080,
				})
			}(peerID)
			// Wait until the peer starts its own flight using the second permit.
			require.Eventually(t, func() bool {
				lc.mu.Lock()
				defer lc.mu.Unlock()
				return lc.sandboxes[peerID].started && clk.activeTimerCount() >= expectedParked+3
			}, time.Second, 100*time.Microsecond)
			require.LessOrEqual(t, len(waker.permits), 2)
			clk.Advance(100*time.Millisecond, 1*time.Second)
			require.NoError(t, <-peerErrCh, "peer %s starved behind slow restore", peerID)
			require.Eventually(t, func() bool { return len(waker.permits) == 1 }, time.Second, 100*time.Microsecond)
			continue
		}

		require.Equal(t, 1, len(waker.permits), "sb-slow must hold exactly 1 restore permit at t=%ds", sec)
		slowFlight := waker.flights.lookup(flightKey{namespace: slowTarget.Namespace, sandboxID: slowTarget.SandboxID})
		require.NotNil(t, slowFlight)
		require.Equal(t, uint64(1), slowFlight.epoch, "sb-slow must stay on flight epoch 1 at t=%ds", sec)

		clk.Advance(100*time.Millisecond, 1*time.Second)
	}

	// Advance past t=30s + maxBackoffStep (2s) so pollUntilReady is guaranteed
	// to execute its post-30s readiness probe.
	clk.Advance(100*time.Millisecond, 3*time.Second)
	wg.Wait()
	close(resultsCh)

	require.Eventually(t, func() bool { return len(waker.permits) == 0 }, time.Second, time.Millisecond)
	require.Empty(t, waker.lot.slots)

	lc.mu.Lock()
	slowResumes := lc.sandboxes["sb-slow"].resumes
	lc.mu.Unlock()
	require.Equal(t, 1, slowResumes, "30s restore must issue exactly 1 ResumeSandbox RPC")

	earlyBudgetExhausted := 0
	lateServed := 0
	for res := range resultsCh {
		switch {
		case res.sec <= 24:
			require.ErrorIs(t, res.err, ErrBudgetExhausted, "arrival at t=%ds must shed at its 5s ParkBudget", res.sec)
			earlyBudgetExhausted++
		case res.sec >= 27:
			require.NoError(t, res.err, "arrival at t=%ds (deadline >= 30s + maxBackoffStep) must succeed on shared flight", res.sec)
			lateServed++
		default:
			// t=25s..26s falls inside the [30s, 30s+maxBackoffStep] poll window.
			if res.err != nil {
				require.ErrorIs(t, res.err, ErrBudgetExhausted)
			} else {
				lateServed++
			}
		}
	}
	require.Equal(t, 50, earlyBudgetExhausted)
	require.GreaterOrEqual(t, lateServed, 6)
}

func TestSimulationFlightJoinFinishBoundaryRaces(t *testing.T) {
	t.Run("ready_and_failure_handoff_under_contention", func(t *testing.T) {
		for iter := range 40 {
			terminalErr := error(nil)
			if iter%2 == 1 {
				terminalErr = fmt.Errorf("%w: sandbox expired mid-restore", sandbox.ErrSandboxNotFound)
			}

			enteredPoll := make(chan struct{})
			releaseFinish := make(chan struct{})
			var once sync.Once
			var postFinishReady atomic.Bool

			lc := &boundaryLifecycle{
				onResume: func() (sandbox.ResumeOutcome, error) {
					return sandbox.ResumeAccepted, nil
				},
				onProbe: func(_ int, inFlight bool) (sandbox.SandboxProbe, error) {
					if inFlight {
						once.Do(func() { close(enteredPoll) })
						<-releaseFinish
						if terminalErr != nil {
							return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseTerminal}, nil
						}
						postFinishReady.Store(true)
						return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseReady}, nil
					}
					if postFinishReady.Load() {
						return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseReady}, nil
					}
					if terminalErr != nil && hasClosed(releaseFinish) {
						return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseTerminal}, nil
					}
					return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseWakeable, RuntimeState: 10, CheckpointID: "ckpt-1"}, nil
				},
			}

			waker, err := NewWaker(Config{
				ParkBudget:        2 * time.Second,
				ParkMax:           64,
				RestoreMax:        8,
				MaxFlightLifetime: 10 * time.Second,
				RetryInterval:     time.Millisecond,
			}, lc, nil, AllowAll())
			require.NoError(t, err)

			ownerErr := make(chan error, 1)
			go func() {
				ownerErr <- waker.Wake(context.Background(), wakeTarget)
			}()
			<-enteredPoll

			const racers = 24
			racerErrs := make([]error, racers)
			startRace := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(racers)
			for i := range racers {
				go func(idx int) {
					defer wg.Done()
					<-startRace
					racerErrs[idx] = waker.Wake(context.Background(), wakeTarget)
				}(i)
			}
			// Release both the finishing flight and the incoming joiners simultaneously.
			close(startRace)
			close(releaseFinish)
			wg.Wait()

			if terminalErr == nil {
				require.NoError(t, <-ownerErr)
				for i := range racers {
					require.NoError(t, racerErrs[i])
				}
			} else {
				require.ErrorIs(t, <-ownerErr, sandbox.ErrSandboxNotFound)
				for i := range racers {
					require.ErrorIs(t, racerErrs[i], sandbox.ErrSandboxNotFound)
				}
			}
			require.Eventually(t, func() bool { return len(waker.permits) == 0 }, time.Second, time.Millisecond)
			require.Empty(t, waker.lot.slots)
		}
	})

	t.Run("max_flight_lifetime_expiry_hands_off_to_successor", func(t *testing.T) {
		clk := newSimClock(time.Unix(2_000_000_000, 0))
		readyAt := clk.Now().Add(21 * time.Second)
		var resumes atomic.Int32

		lc := &boundaryLifecycle{
			onResume: func() (sandbox.ResumeOutcome, error) {
				resumes.Add(1)
				return sandbox.ResumeAccepted, nil
			},
			onProbe: func(_ int, _ bool) (sandbox.SandboxProbe, error) {
				if !clk.Now().Before(readyAt) {
					return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseReady}, nil
				}
				return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseWakeable, RuntimeState: 10, CheckpointID: "ckpt-life"}, nil
			},
		}

		waker, err := NewWaker(Config{
			ParkBudget:        5 * time.Second,
			ParkMax:           16,
			RestoreMax:        2,
			MaxFlightLifetime: 20 * time.Second,
			RetryInterval:     500 * time.Millisecond,
			RetryFactor:       1.2,
			RetryJitter:       0,
		}, lc, nil, AllowAll())
		require.NoError(t, err)
		waker.clock = clk

		// Starter at t=0 times out its 5s ParkBudget while flight 1 keeps running up to t=20s.
		starterErr := make(chan error, 1)
		go func() {
			starterErr <- waker.Wake(context.Background(), wakeTarget)
		}()
		require.Eventually(t, func() bool {
			return resumes.Load() == 1 && clk.activeTimerCount() >= 3
		}, time.Second, 100*time.Microsecond)
		clk.Advance(500*time.Millisecond, 6*time.Second)
		require.ErrorIs(t, <-starterErr, ErrBudgetExhausted)
		require.Equal(t, int32(1), resumes.Load())

		// Advance to t=18s; a late joiner arrives with ParkBudget deadline t=23s.
		clk.Advance(500*time.Millisecond, 12*time.Second)
		lateJoinerErr := make(chan error, 1)
		go func() {
			lateJoinerErr <- waker.Wake(context.Background(), wakeTarget)
		}()
		require.Eventually(t, func() bool {
			return len(waker.lot.slots) == 1 && clk.activeTimerCount() >= 3
		}, time.Second, 100*time.Microsecond)

		// Crossing t=20s expires flight 1's MaxFlightLifetime; wait for the
		// late joiner to start successor flight 2, then advance past t=21s!
		clk.Advance(250*time.Millisecond, 2*time.Second+250*time.Millisecond)
		require.Eventually(t, func() bool {
			return resumes.Load() == 2 && clk.activeTimerCount() >= 3
		}, time.Second, 100*time.Microsecond)
		clk.Advance(250*time.Millisecond, 2*time.Second)
		require.NoError(t, <-lateJoinerErr)
		require.Equal(t, int32(2), resumes.Load())
		require.Eventually(t, func() bool { return len(waker.permits) == 0 }, time.Second, time.Millisecond)
		require.Empty(t, waker.lot.slots)
	})
}

func TestSimulationBurst500ShedsAndCoalescesPreParkProbes(t *testing.T) {
	t.Run("lot_full_sheds_500_requests_with_zero_fastpath_probes", func(t *testing.T) {
		const parkMax = 8
		const burst = 500
		beforeMetrics := collectWakeMetrics(t)

		holdOwners := make(chan struct{})
		var probeCalls atomic.Int64
		var resumeCalls atomic.Int64

		var shuttingDown atomic.Bool
		lc := &boundaryLifecycle{
			onProbe: func(_ int, _ bool) (sandbox.SandboxProbe, error) {
				if shuttingDown.Load() {
					return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseReady}, nil
				}
				probeCalls.Add(1)
				return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseWakeable, RuntimeState: 10, CheckpointID: "ckpt-1"}, nil
			},
			onResume: func() (sandbox.ResumeOutcome, error) {
				resumeCalls.Add(1)
				<-holdOwners
				return sandbox.ResumeAccepted, nil
			},
		}

		waker, err := NewWaker(Config{
			ParkBudget:        10 * time.Second,
			ParkMax:           parkMax,
			RestoreMax:        parkMax,
			MaxFlightLifetime: time.Minute,
			RetryInterval:     10 * time.Millisecond,
		}, lc, nil, AllowAll())
		require.NoError(t, err)

		ownerCtx, cancelOwners := context.WithCancel(context.Background())
		var ownerWG sync.WaitGroup
		for i := range parkMax {
			ownerWG.Add(1)
			go func(idx int) {
				defer ownerWG.Done()
				_ = waker.Wake(ownerCtx, sandbox.EndpointTarget{
					RouteKind: sandbox.RouteKindFastSandbox,
					Namespace: "tenant-a",
					SandboxID: fmt.Sprintf("owner-%d", idx),
					Port:      8080,
				})
			}(i)
		}
		require.Eventually(t, func() bool {
			return len(waker.lot.slots) == parkMax && resumeCalls.Load() == parkMax
		}, 2*time.Second, time.Millisecond)

		// Snapshot RPC counters once ParkMax is completely full.
		probesBeforeBurst := probeCalls.Load()
		resumesBeforeBurst := resumeCalls.Load()

		startBurst := make(chan struct{})
		errs := make([]error, burst)
		var burstWG sync.WaitGroup
		burstWG.Add(burst)
		for i := range burst {
			go func(idx int) {
				defer burstWG.Done()
				<-startBurst
				sbID := fmt.Sprintf("burst-sb-%d", idx)
				if idx%2 == 0 {
					sbID = fmt.Sprintf("owner-%d", idx%parkMax)
				}
				errs[idx] = waker.Wake(context.Background(), sandbox.EndpointTarget{
					RouteKind: sandbox.RouteKindFastSandbox,
					Namespace: "tenant-a",
					SandboxID: sbID,
					Port:      8080,
				})
			}(i)
		}
		close(startBurst)
		burstWG.Wait()

		for i := range burst {
			require.ErrorIs(t, errs[i], ErrParkingLotFull)
		}
		require.Equal(t, probesBeforeBurst, probeCalls.Load(), "shed burst must issue 0 ProbeSandbox RPCs")
		require.Equal(t, resumesBeforeBurst, resumeCalls.Load(), "shed burst must issue 0 ResumeSandbox RPCs")

		afterMetrics := collectWakeMetrics(t)
		shedBefore := counterTotal(beforeMetrics["ingress.park.shed"])
		shedAfter := counterTotal(afterMetrics["ingress.park.shed"])
		require.Equal(t, int64(burst), shedAfter-shedBefore)

		shuttingDown.Store(true)
		cancelOwners()
		close(holdOwners)
		ownerWG.Wait()
		require.Eventually(t, func() bool { return len(waker.permits) == 0 }, 2*time.Second, time.Millisecond)
	})

	t.Run("concurrent_pre_park_probes_coalesce_and_isolate_caller_cancellation", func(t *testing.T) {
		const callers = 200
		probeEntered := make(chan struct{})
		releaseProbe := make(chan struct{})
		var preParkProbes atomic.Int32
		var probeCtxCanceled atomic.Bool
		var resumed atomic.Bool

		lc := &boundaryLifecycle{
			onProbeCtx: func(ctx context.Context) (sandbox.SandboxProbe, error) {
				if resumed.Load() {
					return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseReady}, nil
				}
				if preParkProbes.Add(1) == 1 {
					close(probeEntered)
					<-releaseProbe
					if ctx.Err() != nil {
						probeCtxCanceled.Store(true)
						return sandbox.SandboxProbe{}, ctx.Err()
					}
				}
				return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseWakeable, RuntimeState: 10, CheckpointID: "ckpt-coalesced"}, nil
			},
			onResume: func() (sandbox.ResumeOutcome, error) {
				resumed.Store(true)
				return sandbox.ResumeAccepted, nil
			},
		}

		waker, err := NewWaker(Config{
			ParkBudget:        5 * time.Second,
			ParkMax:           512,
			RestoreMax:        64,
			MaxFlightLifetime: time.Minute,
			RetryInterval:     time.Millisecond,
		}, lc, nil, AllowAll())
		require.NoError(t, err)

		target := sandbox.EndpointTarget{RouteKind: sandbox.RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-probe-sf", Port: 8080}
		key := flightKey{namespace: target.Namespace, sandboxID: target.SandboxID}

		firstCtx, cancelFirst := context.WithCancel(context.Background())
		firstErrCh := make(chan error, 1)
		go func() {
			firstErrCh <- waker.Wake(firstCtx, target)
		}()
		<-probeEntered

		coErrs := make([]error, callers-1)
		var wg sync.WaitGroup
		wg.Add(callers - 1)
		for i := range callers - 1 {
			go func(idx int) {
				defer wg.Done()
				coErrs[idx] = waker.Wake(context.Background(), target)
			}(i)
		}
		require.Eventually(t, func() bool {
			waker.probesMu.Lock()
			defer waker.probesMu.Unlock()
			pf := waker.probes[key]
			return pf != nil && pf.waiters == callers
		}, 2*time.Second, 100*time.Microsecond)

		// Cancel starter while 199 co-waiters remain; shared ProbeSandbox must stay alive.
		cancelFirst()
		require.ErrorIs(t, <-firstErrCh, context.Canceled)

		close(releaseProbe)
		wg.Wait()

		require.False(t, probeCtxCanceled.Load())
		require.Equal(t, int32(1), preParkProbes.Load(), "200 concurrent arrivals must coalesce into 1 pre-park ProbeSandbox RPC")
		for i := range callers - 1 {
			require.NoError(t, coErrs[i])
		}
		require.Eventually(t, func() bool { return len(waker.permits) == 0 }, time.Second, time.Millisecond)
		require.Empty(t, waker.lot.slots)
	})

	t.Run("all_waiters_canceling_aborts_shared_pre_park_probe", func(t *testing.T) {
		probeEntered := make(chan struct{})
		probeCanceled := make(chan struct{})

		lc := &boundaryLifecycle{
			onProbeCtx: func(ctx context.Context) (sandbox.SandboxProbe, error) {
				close(probeEntered)
				<-ctx.Done()
				close(probeCanceled)
				return sandbox.SandboxProbe{}, ctx.Err()
			},
			onResume: func() (sandbox.ResumeOutcome, error) {
				return sandbox.ResumeAccepted, nil
			},
		}

		waker, err := NewWaker(Config{
			ParkBudget:        5 * time.Second,
			ParkMax:           32,
			RestoreMax:        8,
			MaxFlightLifetime: time.Minute,
			RetryInterval:     time.Millisecond,
		}, lc, nil, AllowAll())
		require.NoError(t, err)

		const callers = 8
		cancels := make([]context.CancelFunc, callers)
		errs := make([]error, callers)
		var wg sync.WaitGroup
		wg.Add(callers)
		for i := range callers {
			ctx, cancel := context.WithCancel(context.Background())
			cancels[i] = cancel
			go func(idx int, reqCtx context.Context) {
				defer wg.Done()
				errs[idx] = waker.Wake(reqCtx, wakeTarget)
			}(i, ctx)
		}
		<-probeEntered
		key := flightKey{namespace: wakeTarget.Namespace, sandboxID: wakeTarget.SandboxID}
		require.Eventually(t, func() bool {
			waker.probesMu.Lock()
			defer waker.probesMu.Unlock()
			return waker.probes[key] != nil && waker.probes[key].waiters == callers
		}, 2*time.Second, 100*time.Microsecond)

		for _, cancel := range cancels {
			cancel()
		}
		select {
		case <-probeCanceled:
		case <-time.After(time.Second):
			t.Fatal("shared pre-park probe was not canceled when all waiters detached")
		}
		wg.Wait()
		for i := range callers {
			require.ErrorIs(t, errs[i], context.Canceled)
		}
		require.Empty(t, waker.lot.slots)
	})
}

type boundaryLifecycle struct {
	calls      atomic.Int32
	inResume   atomic.Bool
	onProbe    func(call int, inFlight bool) (sandbox.SandboxProbe, error)
	onProbeCtx func(ctx context.Context) (sandbox.SandboxProbe, error)
	onResume   func() (sandbox.ResumeOutcome, error)
}

func (b *boundaryLifecycle) ProbeSandbox(ctx context.Context, _ sandbox.EndpointTarget) (sandbox.SandboxProbe, error) {
	n := int(b.calls.Add(1))
	if b.onProbeCtx != nil {
		return b.onProbeCtx(ctx)
	}
	return b.onProbe(n, b.inResume.Load())
}

func (b *boundaryLifecycle) ResumeSandbox(context.Context, sandbox.EndpointTarget, string, string) (sandbox.ResumeOutcome, error) {
	b.inResume.Store(true)
	return b.onResume()
}

func hasClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func counterTotal(m *metrics.Metric) int64 {
	var total int64
	for _, point := range m.GetSum().GetDataPoints() {
		total += point.GetAsInt()
	}
	return total
}
