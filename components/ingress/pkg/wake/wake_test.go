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
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	fastpathv2 "github.com/alibaba/opensandbox/ingress/pkg/fastpath/v2"
	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
	"github.com/alibaba/opensandbox/ingress/pkg/telemetry"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metrics "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

var wakeTarget = sandbox.EndpointTarget{RouteKind: sandbox.RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-1", Port: 8080}

type probeCall struct {
	probe sandbox.SandboxProbe
	err   error
}

// scriptedLifecycle scripts ProbeSandbox responses in order (the last one
// repeats) and records every ResumeSandbox call.
type scriptedLifecycle struct {
	mu          sync.Mutex
	probes      []probeCall
	probeCalls  int
	resumeOut   []sandbox.ResumeOutcome
	resumeErrs  []error
	resumeCalls int
	resumeIDs   []string
	resumeCkpts []string
	lastReqID   string
	lastCkpt    string
	resumeHook  func() // optional; runs inside ResumeSandbox under lock
	probeHook   func() // optional; runs after each ProbeSandbox, outside the lock
}

func (s *scriptedLifecycle) ProbeSandbox(context.Context, sandbox.EndpointTarget) (sandbox.SandboxProbe, error) {
	s.mu.Lock()
	call := s.probeCalls
	s.probeCalls++
	if call >= len(s.probes) {
		call = len(s.probes) - 1
	}
	probe, probeErr := s.probes[call].probe, s.probes[call].err
	s.mu.Unlock()
	if s.probeHook != nil {
		s.probeHook()
	}
	return probe, probeErr
}

func (s *scriptedLifecycle) ResumeSandbox(_ context.Context, _ sandbox.EndpointTarget, checkpointID, requestID string) (sandbox.ResumeOutcome, error) {
	s.mu.Lock()
	s.resumeCalls++
	s.resumeIDs = append(s.resumeIDs, requestID)
	s.resumeCkpts = append(s.resumeCkpts, checkpointID)
	s.lastReqID = requestID
	s.lastCkpt = checkpointID
	call := s.resumeCalls - 1
	if call >= len(s.resumeOut) {
		call = len(s.resumeOut) - 1
	}
	outcome, err := s.resumeOut[call], s.resumeErrs[call]
	s.mu.Unlock()
	if s.resumeHook != nil {
		// Runs outside the lock so concurrent probes can proceed.
		s.resumeHook()
	}
	return outcome, err
}

func (s *scriptedLifecycle) snapshot() (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resumeCalls, s.lastCkpt
}

func pausedProbe(checkpoint string) probeCall {
	return probeCall{probe: sandbox.SandboxProbe{
		Phase:        sandbox.SandboxPhaseWakeable,
		RuntimeState: 10, // RUNTIME_STATE_PAUSED
		CheckpointID: checkpoint,
	}}
}

func readyProbe() probeCall {
	return probeCall{probe: sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseReady}}
}

func newTestWaker(t *testing.T, cfg Config, lifecycle *scriptedLifecycle) (*Waker, *scriptedLifecycle) {
	t.Helper()
	// Tests shrink the parking lot; keep the permit pool inside it.
	if cfg.RestoreMax <= 0 {
		cfg.RestoreMax = cfg.ParkMax
	}
	return newTestWakerWithPolicy(t, cfg, lifecycle, AllowAll())
}

func newTestWakerWithPolicy(t *testing.T, cfg Config, lifecycle *scriptedLifecycle, policy PolicySource) (*Waker, *scriptedLifecycle) {
	t.Helper()
	if cfg.RestoreMax <= 0 {
		cfg.RestoreMax = cfg.ParkMax
	}
	waker, err := NewWaker(cfg, lifecycle, nil, policy)
	require.NoError(t, err)
	t.Cleanup(func() {
		// Drain background flights so their terminal metrics cannot leak into later tests.
		lifecycle.mu.Lock()
		lifecycle.probes = []probeCall{readyProbe()}
		lifecycle.mu.Unlock()
		if waker.epoch.Load() > 0 {
			require.Eventually(t, func() bool { return len(waker.permits) == 0 }, 2*time.Second, time.Millisecond)
		}
		require.Eventually(t, func() bool {
			waker.convergeMu.Lock()
			defer waker.convergeMu.Unlock()
			return len(waker.converging) == 0
		}, 2*time.Second, time.Millisecond)
	})
	return waker, lifecycle
}

func TestWakeServesImmediatelyWhenSandboxReady(t *testing.T) {
	lifecycle := &scriptedLifecycle{probes: []probeCall{readyProbe()}}
	waker, scripted := newTestWaker(t, Config{ParkBudget: time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	require.NoError(t, waker.Wake(context.Background(), wakeTarget))
	resumeCalls, _ := scripted.snapshot()
	require.Zero(t, resumeCalls)
}

func TestWakeFailsFastOnTerminalSandbox(t *testing.T) {
	lifecycle := &scriptedLifecycle{probes: []probeCall{{probe: sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseTerminal}}}}
	waker, _ := newTestWaker(t, Config{ParkBudget: time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	err := waker.Wake(context.Background(), wakeTarget)
	require.ErrorIs(t, err, sandbox.ErrSandboxNotFound)
}

func TestWakeKeepsNotReadyBehavior(t *testing.T) {
	lifecycle := &scriptedLifecycle{probes: []probeCall{{probe: sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseNotReady}}}}
	waker, _ := newTestWaker(t, Config{ParkBudget: time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	err := waker.Wake(context.Background(), wakeTarget)
	require.ErrorIs(t, err, sandbox.ErrSandboxNotReady)
}

// countingPolicy records every lookup and answers from a set.
type countingPolicy struct {
	mu      sync.Mutex
	allowed map[string]bool
	lookups []string
}

func (p *countingPolicy) WakeAllowed(_ context.Context, namespace, sandboxID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lookups = append(p.lookups, namespace+"/"+sandboxID)
	return p.allowed[namespace+"/"+sandboxID]
}

func (p *countingPolicy) lookupCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.lookups)
}

func TestWakeDeniesSandboxWithoutWakePolicy(t *testing.T) {
	lifecycle := &scriptedLifecycle{probes: []probeCall{pausedProbe("ckpt-1")}}
	policy := &countingPolicy{allowed: map[string]bool{}}
	waker, scripted := newTestWakerWithPolicy(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle, policy)

	err := waker.Wake(context.Background(), wakeTarget)
	require.ErrorIs(t, err, sandbox.ErrSandboxNotReady)
	resumeCalls, _ := scripted.snapshot()
	require.Zero(t, resumeCalls)
	// Denied before admission: no slot, no permit consumed.
	require.Empty(t, waker.lot.slots)
	require.Empty(t, waker.permits)
}

func TestWakePolicyConsultedOnlyForWakeable(t *testing.T) {
	policy := &countingPolicy{allowed: map[string]bool{"tenant-a/sb-1": true}}
	lifecycle := &scriptedLifecycle{probes: []probeCall{readyProbe()}}
	waker, _ := newTestWakerWithPolicy(t, Config{ParkBudget: time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle, policy)

	require.NoError(t, waker.Wake(context.Background(), wakeTarget))
	require.Zero(t, policy.lookupCount()) // Ready needs no gate

	lifecycle.mu.Lock()
	lifecycle.probes = []probeCall{{probe: sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseTerminal}}}
	lifecycle.mu.Unlock()
	require.ErrorIs(t, waker.Wake(context.Background(), wakeTarget), sandbox.ErrSandboxNotFound)
	require.Zero(t, policy.lookupCount()) // terminal fails fast before the gate

	// Repeated probes clamp to the last entry; place the paused entry at
	// the index the next probe lands on.
	lifecycle.mu.Lock()
	lifecycle.probes = []probeCall{readyProbe(), {probe: sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseTerminal}}, pausedProbe("ckpt-1"), readyProbe()}
	lifecycle.resumeOut = []sandbox.ResumeOutcome{sandbox.ResumeAccepted}
	lifecycle.resumeErrs = []error{nil}
	lifecycle.mu.Unlock()
	require.NoError(t, waker.Wake(context.Background(), wakeTarget))
	require.Equal(t, 1, policy.lookupCount()) // exactly one lookup per wakeable wake
}

func TestWakeParksUntilReadyAndResumesWithCheckpointFence(t *testing.T) {
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	waker, scripted := newTestWaker(t, Config{ParkBudget: 2 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	require.NoError(t, waker.Wake(context.Background(), wakeTarget))
	resumeCalls, checkpoint := scripted.snapshot()
	require.Equal(t, 1, resumeCalls)
	require.Equal(t, "ckpt-1", checkpoint)
	scripted.mu.Lock()
	require.Regexp(t, `^wake-tenant-a-sb-1-[0-9a-f]{16}-1-1$`, scripted.lastReqID)
	scripted.mu.Unlock()
}

func TestWakeSingleflightCollapsesConcurrentRequests(t *testing.T) {
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	waker, scripted := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 64, RetryInterval: time.Millisecond}, lifecycle)

	var wg sync.WaitGroup
	errs := make([]error, 16)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = waker.Wake(context.Background(), wakeTarget)
		}(i)
	}
	wg.Wait()
	for i := range errs {
		require.NoError(t, errs[i])
	}
	resumeCalls, _ := scripted.snapshot()
	require.Equal(t, 1, resumeCalls)
}

func TestWakeBudgetExhaustionShedsWithoutCancelingResume(t *testing.T) {
	// The sandbox stays paused for the whole budget; the flight keeps
	// polling and is never canceled, then a later request finds it Ready.
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1")},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	waker, _ := newTestWaker(t, Config{ParkBudget: 150 * time.Millisecond, ParkMax: 8, RetryInterval: 10 * time.Millisecond}, lifecycle)

	err := waker.Wake(context.Background(), wakeTarget)
	require.ErrorIs(t, err, ErrBudgetExhausted)
	// Held to flight terminal, not to budget exhaustion.
	require.Equal(t, 1, len(waker.permits))

	// The restore converges in the background; the next request is served
	// on the fast path without a new resume.
	lifecycle.mu.Lock()
	lifecycle.probes = []probeCall{readyProbe()}
	lifecycle.mu.Unlock()
	require.NoError(t, waker.Wake(context.Background(), wakeTarget))
}

func TestWakeParkingLotShedsBeforeResume(t *testing.T) {
	ownerReleased := make(chan struct{})
	lifecycle := &scriptedLifecycle{
		// owner detection, shed request detection, owner readiness poll.
		probes:     []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-1"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	// Owner's resume blocks until the shed assertion ran.
	lifecycle.resumeHook = func() {
		<-ownerReleased
	}
	waker, scripted := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 1, RetryInterval: time.Millisecond}, lifecycle)

	ownerErr := make(chan error, 1)
	go func() {
		ownerErr <- waker.Wake(context.Background(), wakeTarget)
	}()
	// Wait until the owner holds the only parking slot.
	time.Sleep(50 * time.Millisecond)

	shedErr := waker.Wake(context.Background(), wakeTarget)
	require.ErrorIs(t, shedErr, ErrParkingLotFull)
	resumeCalls, _ := scripted.snapshot()
	require.Equal(t, 1, resumeCalls) // only the owner's flight; the shed request never resumed

	close(ownerReleased)
	select {
	case err := <-ownerErr:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("owner wake did not finish")
	}
}

func TestWakeJoinerShedsWhenLotFull(t *testing.T) {
	ownerReleased := make(chan struct{})
	lifecycle := &scriptedLifecycle{
		// owner detection, joiner detection, owner readiness poll.
		probes:     []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-1"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	lifecycle.resumeHook = func() {
		<-ownerReleased
	}
	waker, _ := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 1, RetryInterval: time.Millisecond}, lifecycle)

	ownerErr := make(chan error, 1)
	go func() {
		ownerErr <- waker.Wake(context.Background(), wakeTarget)
	}()
	time.Sleep(50 * time.Millisecond)

	// A joiner of the same sandbox still needs a parking slot.
	require.ErrorIs(t, waker.Wake(context.Background(), wakeTarget), ErrParkingLotFull)

	close(ownerReleased)
	require.NoError(t, <-ownerErr)
}

func TestWakeConflictRestartsWithFreshCheckpoint(t *testing.T) {
	lifecycle := &scriptedLifecycle{
		probes: []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-2"), readyProbe()},
		// First resume hits the checkpoint fence; the retry is accepted.
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeConflict, sandbox.ResumeAccepted},
		resumeErrs: []error{nil, nil},
	}
	waker, scripted := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	require.NoError(t, waker.Wake(context.Background(), wakeTarget))
	resumeCalls, checkpoint := scripted.snapshot()
	require.Equal(t, 2, resumeCalls)
	require.Equal(t, "ckpt-2", checkpoint)
}

func TestWakeEmptyFenceAlreadyRunningReprobesInsteadOfJoining(t *testing.T) {
	// A PAUSING sandbox carries no checkpoint yet, so the flight resumes
	// with an empty fence. A FailedPrecondition then cannot distinguish
	// "someone resumed" from "pause still in progress" — the flight must
	// re-probe and retry with the fresh checkpoint instead of joining a
	// resume that does not exist (which would spin parked requests until
	// budget exhaustion).
	lifecycle := &scriptedLifecycle{
		// owner detection (empty checkpoint), ambiguous-join re-probe
		// (fresh checkpoint), readiness poll.
		probes:     []probeCall{pausedProbe(""), pausedProbe("ckpt-2"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAlreadyRunning, sandbox.ResumeAccepted},
		resumeErrs: []error{nil, nil},
	}
	waker, scripted := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	require.NoError(t, waker.Wake(context.Background(), wakeTarget))
	resumeCalls, checkpoint := scripted.snapshot()
	require.Equal(t, 2, resumeCalls)
	require.Equal(t, "ckpt-2", checkpoint)
}

func TestWakeEmptyFenceAlreadyRunningJoinsWhenReady(t *testing.T) {
	// Empty fence, but the re-probe shows the sandbox already Running: the
	// ambiguous join resolves as served.
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe(""), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAlreadyRunning},
		resumeErrs: []error{nil},
	}
	waker, scripted := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	require.NoError(t, waker.Wake(context.Background(), wakeTarget))
	resumeCalls, _ := scripted.snapshot()
	require.Equal(t, 1, resumeCalls)
}

func TestRequestIDsDifferAcrossReplicasAndSandboxes(t *testing.T) {
	wakerA, scriptedA := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	})
	wakerB, scriptedB := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	})

	require.NoError(t, wakerA.Wake(context.Background(), wakeTarget))
	require.NoError(t, wakerB.Wake(context.Background(), wakeTarget))
	// Two replicas on their first flight for the same sandbox must not mint
	// identical request ids.
	require.NotEqual(t, scriptedA.resumeIDs[0], scriptedB.resumeIDs[0])
	// The id carries the namespace so same-named sandboxes in different
	// namespaces cannot collide.
	require.Contains(t, scriptedA.resumeIDs[0], "tenant-a")
}

func TestWakeConflictWithTransientProbeRetriesInsteadOfFailing(t *testing.T) {
	lifecycle := &scriptedLifecycle{
		// owner detection, conflict re-probe (transient failure), conflict
		// re-probe (fresh checkpoint), readiness poll.
		probes: []probeCall{
			pausedProbe("ckpt-1"),
			{probe: sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseNotReady}, err: fmt.Errorf("%w: probe down", sandbox.ErrSandboxNotReady)},
			pausedProbe("ckpt-2"),
			readyProbe(),
		},
		// First resume hits the fence, the retry after the transient probe
		// conflicts again, the last one is accepted.
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeConflict, sandbox.ResumeConflict, sandbox.ResumeAccepted},
		resumeErrs: []error{nil, nil, nil},
	}
	waker, scripted := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	require.NoError(t, waker.Wake(context.Background(), wakeTarget))
	resumeCalls, checkpoint := scripted.snapshot()
	require.Equal(t, 3, resumeCalls)
	require.Equal(t, "ckpt-2", checkpoint)
	// Each checkpoint intent carries a distinct request_id so FastPath-side
	// dedup cannot replay a rejected fence.
	scripted.mu.Lock()
	require.NotEqual(t, scripted.resumeIDs[0], scripted.resumeIDs[2])
	scripted.mu.Unlock()
}

func TestWakeTreatsAlreadyRunningAsJoined(t *testing.T) {
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAlreadyRunning},
		resumeErrs: []error{nil},
	}
	waker, scripted := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	require.NoError(t, waker.Wake(context.Background(), wakeTarget))
	resumeCalls, _ := scripted.snapshot()
	require.Equal(t, 1, resumeCalls)
}

func TestWakeSurfacesResumeNotFound(t *testing.T) {
	// The lifecycle contract carries already-mapped provider errors.
	notFound := fmt.Errorf("%w: sandbox not found", sandbox.ErrSandboxNotFound)
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1")},
		resumeOut:  []sandbox.ResumeOutcome{0},
		resumeErrs: []error{notFound},
	}
	waker, _ := newTestWaker(t, Config{ParkBudget: time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	err := waker.Wake(context.Background(), wakeTarget)
	require.ErrorIs(t, err, sandbox.ErrSandboxNotFound)
}

func TestWakeEndsImmediatelyOnPermanentRejection(t *testing.T) {
	// PermissionDenied-class failures cannot heal within a park budget; the
	// flight must end at once instead of retrying until exhaustion.
	rejected := fmt.Errorf("%w: PermissionDenied", sandbox.ErrSandboxLifecycleRejected)
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1")},
		resumeOut:  []sandbox.ResumeOutcome{0},
		resumeErrs: []error{rejected},
	}
	waker, scripted := newTestWaker(t, Config{ParkBudget: 10 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	err := waker.Wake(context.Background(), wakeTarget)
	require.ErrorIs(t, err, sandbox.ErrSandboxLifecycleRejected)
	resumeCalls, _ := scripted.snapshot()
	require.Equal(t, 1, resumeCalls) // no retry churn
}

func TestWakeEndsImmediatelyOnReprobePermanentRejection(t *testing.T) {
	// Permanent rejections surfaced during a resume re-probe (after a fence
	// conflict or ambiguous empty-fence join) must also terminate the flight
	// immediately instead of burning the park budget and restore permit.
	cases := []struct {
		name       string
		checkpoint string
		outcome    sandbox.ResumeOutcome
	}{
		{
			name:       "resume conflict",
			checkpoint: "ckpt-1",
			outcome:    sandbox.ResumeConflict,
		},
		{
			name:       "ambiguous empty-fence already running",
			checkpoint: "",
			outcome:    sandbox.ResumeAlreadyRunning,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rejected := fmt.Errorf("%w: PermissionDenied", sandbox.ErrSandboxLifecycleRejected)
			lifecycle := &scriptedLifecycle{
				probes:     []probeCall{pausedProbe(tc.checkpoint), {err: rejected}},
				resumeOut:  []sandbox.ResumeOutcome{tc.outcome},
				resumeErrs: []error{nil},
			}
			waker, scripted := newTestWaker(t, Config{
				ParkBudget:        200 * time.Millisecond,
				MaxFlightLifetime: time.Second,
				ParkMax:           8,
				RestoreMax:        1,
				RetryInterval:     5 * time.Millisecond,
			}, lifecycle)

			err := waker.Wake(context.Background(), wakeTarget)
			require.ErrorIs(t, err, sandbox.ErrSandboxLifecycleRejected)

			resumeCalls, _ := scripted.snapshot()
			scripted.mu.Lock()
			probeCalls := scripted.probeCalls
			scripted.mu.Unlock()
			require.Equal(t, 1, resumeCalls)
			require.Equal(t, 2, probeCalls)
			require.Eventually(t, func() bool {
				return len(waker.permits) == 0
			}, 100*time.Millisecond, time.Millisecond)
		})
	}
}

func TestWakeJoinerSharesRemainingBudget(t *testing.T) {
	ownerStart := time.Now()
	ownerReleased := make(chan struct{})
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1")},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	lifecycle.resumeHook = func() {
		<-ownerReleased
	}
	waker, _ := newTestWaker(t, Config{ParkBudget: 400 * time.Millisecond, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	ownerErr := make(chan error, 1)
	go func() {
		ownerErr <- waker.Wake(context.Background(), wakeTarget)
	}()
	time.Sleep(200 * time.Millisecond) // joiner arrives mid-flight

	joinerErr := waker.Wake(context.Background(), wakeTarget)
	require.ErrorIs(t, joinerErr, ErrBudgetExhausted)
	// The joiner's wait is bounded by the OWNER's budget (~400ms from owner
	// start), not its own arrival plus the full budget.
	require.Less(t, time.Since(ownerStart), 600*time.Millisecond)

	close(ownerReleased)
	require.ErrorIs(t, <-ownerErr, ErrBudgetExhausted)
}

func TestWakeCancelsWhenClientLeaves(t *testing.T) {
	ownerReleased := make(chan struct{})
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1")},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	lifecycle.resumeHook = func() {
		<-ownerReleased
	}
	waker, _ := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	err := waker.Wake(ctx, wakeTarget)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrBudgetExhausted)

	close(ownerReleased)
}

func TestParkingLotReleaseIsIdempotent(t *testing.T) {
	lot := newParkingLot(1)
	require.True(t, lot.tryAcquire())
	require.False(t, lot.tryAcquire())
	lot.release()
	lot.release() // second release must not over-drain
	require.True(t, lot.tryAcquire())
	require.False(t, lot.tryAcquire())
}

func TestBackoffNeverOverflowsOrRegresses(t *testing.T) {
	b := newBackoff(Config{RetryInterval: 50 * time.Millisecond, RetryFactor: 1.3, RetryJitter: 0.1})
	for range 500 {
		next := b.next()
		require.GreaterOrEqual(t, next, 50*time.Millisecond)
		require.LessOrEqual(t, next, maxBackoffStep)
	}
}

func TestAcquireFlightJoinsWhileQueuedOnPermit(t *testing.T) {
	lifecycle := &scriptedLifecycle{probes: []probeCall{pausedProbe("ckpt-1")}}
	waker, _ := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RestoreMax: 1, RetryInterval: time.Millisecond}, lifecycle)

	// Saturate the permit pool directly: a starter for a sandbox with no
	// flight yet must queue on it.
	waker.permits <- struct{}{}

	acquired := make(chan struct{})
	var joined *flight
	var joinErr error
	go func() {
		defer close(acquired)
		joined, _, joinErr = waker.acquireFlight(context.Background(), wakeTarget, "ckpt-1", time.Now().Add(time.Second))
	}()
	time.Sleep(20 * time.Millisecond) // the starter is now queued on the permit

	// A flight for the same sandbox appears while it waits.
	live := &flight{
		key:      flightKey{namespace: wakeTarget.Namespace, sandboxID: wakeTarget.SandboxID},
		deadline: time.Now().Add(5 * time.Second),
		done:     make(chan struct{}),
	}
	close(live.done)
	waker.flights.mu.Lock()
	waker.flights.flights[live.key] = live
	waker.flights.mu.Unlock()

	<-acquired
	require.NoError(t, joinErr)
	require.Same(t, live, joined)
	// Joined without consuming a permit: the pool is untouched.
	require.Equal(t, 1, len(waker.permits))
}

func TestRestoreGaugeIsPairedPerFlight(t *testing.T) {
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	waker, _ := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle)

	require.NoError(t, waker.Wake(context.Background(), wakeTarget))
	require.Eventually(t, func() bool { return len(waker.permits) == 0 }, 2*time.Second, 5*time.Millisecond)
}

func TestFlightLifetimeCapsPollingAndFreesPermit(t *testing.T) {
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1")},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	waker, _ := newTestWaker(t, Config{ParkBudget: 10 * time.Millisecond, ParkMax: 8, MaxFlightLifetime: 50 * time.Millisecond, RetryInterval: 10 * time.Millisecond}, lifecycle)

	_, _, err := waker.acquireFlight(context.Background(), wakeTarget, "ckpt-1", time.Now().Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, 1, len(waker.permits))

	// The lifetime expires, the flight finishes, and the permit is freed
	// even though the sandbox never became Ready.
	require.Eventually(t, func() bool { return len(waker.permits) == 0 }, 2*time.Second, 5*time.Millisecond)
}

func TestBackoffScheduleGrowsAndJitters(t *testing.T) {
	b := newBackoff(Config{RetryInterval: 50 * time.Millisecond, RetryFactor: 1.3, RetryJitter: 0.1})
	previous := time.Duration(0)
	for attempt := range 5 {
		next := b.next()
		base := time.Duration(float64(50*time.Millisecond) * math.Pow(1.3, float64(attempt)))
		require.GreaterOrEqual(t, next, base)
		require.LessOrEqual(t, next, time.Duration(float64(base)*1.1)+time.Millisecond)
		require.Greater(t, next, previous)
		previous = next
	}
}

func TestNewWakerRejectsNonFiniteRetryParameters(t *testing.T) {
	for _, nonFinite := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		_, err := NewWaker(Config{RetryFactor: nonFinite}, &scriptedLifecycle{}, nil, nil)
		require.ErrorContains(t, err, "retry factor")
		_, err = NewWaker(Config{RetryJitter: nonFinite}, &scriptedLifecycle{}, nil, nil)
		require.ErrorContains(t, err, "retry jitter")
	}
}

func TestNewWakerValidatesLifecycle(t *testing.T) {
	_, err := NewWaker(Config{}, nil, nil, nil)
	require.ErrorContains(t, err, "lifecycle")
}

func TestNewWakerRejectsRestoreMaxAboveParkMax(t *testing.T) {
	_, err := NewWaker(Config{ParkBudget: time.Second, ParkMax: 4, RestoreMax: 8, RetryInterval: time.Millisecond}, &scriptedLifecycle{}, nil, nil)
	require.ErrorContains(t, err, "restore permits")
}

func TestNewWakerRejectsParkBudgetNotBelowFlightLifetime(t *testing.T) {
	// A waiter outliving its flight would get the flight's own context error,
	// which the proxy reads as a client disconnect instead of a 503.
	for _, budget := range []time.Duration{time.Minute, 2 * time.Minute} {
		_, err := NewWaker(Config{ParkBudget: budget, MaxFlightLifetime: time.Minute}, &scriptedLifecycle{}, nil, nil)
		require.ErrorContains(t, err, "max flight lifetime")
	}
}

func TestRestorePermitQueueShedsWithoutResume(t *testing.T) {
	// One permit; A's flight blocks inside ResumeSandbox holding it. B
	// queues FIFO and takes the permit once freed.
	firstResumeHeld := make(chan struct{})
	releaseFirst := make(chan struct{})
	bProbed := make(chan struct{})
	var probeCount atomic.Int64
	var hookOnce sync.Once
	lifecycle := &scriptedLifecycle{
		// call0: A probe; call1: B probe; call2+: polls.
		probes:     []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-1"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	lifecycle.resumeHook = func() {
		hookOnce.Do(func() {
			close(firstResumeHeld)
			<-releaseFirst
		})
	}
	lifecycle.probeHook = func() {
		if probeCount.Add(1) == 2 {
			close(bProbed) // B probed and is about to queue
		}
	}
	waker, scripted := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RestoreMax: 1, RetryInterval: time.Millisecond}, lifecycle)
	targetB := wakeTarget
	targetB.SandboxID = "sb-2"

	ownerErr := make(chan error, 1)
	go func() { ownerErr <- waker.Wake(context.Background(), wakeTarget) }()
	<-firstResumeHeld

	queuedErr := make(chan error, 1)
	go func() { queuedErr <- waker.Wake(context.Background(), targetB) }()
	<-bProbed
	require.Equal(t, 1, len(waker.permits))

	close(releaseFirst)
	require.NoError(t, <-ownerErr)
	require.NoError(t, <-queuedErr)
	resumeCalls, _ := scripted.snapshot()
	require.Equal(t, 2, resumeCalls)
}

func TestQueuedStarterWaitIsBoundedByItsOwnBudget(t *testing.T) {
	// B queues for the only permit until A's flight ends, then starts a flight
	// that never becomes ready. B's total wait stays within one budget instead
	// of a full queue wait plus a fresh flight budget.
	const budget = 400 * time.Millisecond
	firstResumeHeld := make(chan struct{})
	releaseFirst := make(chan struct{})
	bProbed := make(chan struct{})
	var probeCount atomic.Int64
	var hookOnce sync.Once
	lifecycle := &scriptedLifecycle{
		// call0: A probe; call1: B probe; call2: A poll (ready); call3+: B polls.
		probes:     []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-1"), readyProbe(), pausedProbe("ckpt-1")},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	lifecycle.resumeHook = func() {
		hookOnce.Do(func() {
			close(firstResumeHeld)
			<-releaseFirst
		})
	}
	lifecycle.probeHook = func() {
		if probeCount.Add(1) == 2 {
			close(bProbed)
		}
	}
	waker, _ := newTestWaker(t, Config{ParkBudget: budget, ParkMax: 8, RestoreMax: 1, RetryInterval: 10 * time.Millisecond}, lifecycle)
	targetB := wakeTarget
	targetB.SandboxID = "sb-2"

	ownerErr := make(chan error, 1)
	go func() { ownerErr <- waker.Wake(context.Background(), wakeTarget) }()
	<-firstResumeHeld

	start := time.Now()
	queuedErr := make(chan error, 1)
	go func() { queuedErr <- waker.Wake(context.Background(), targetB) }()
	<-bProbed
	time.Sleep(3 * budget / 4)
	close(releaseFirst)
	require.NoError(t, <-ownerErr)

	require.ErrorIs(t, <-queuedErr, ErrBudgetExhausted)
	require.Less(t, time.Since(start), budget+budget/2)
}

func TestRestorePermitShedsWhenBudgetElapsesQueued(t *testing.T) {
	// The queued starter's own deadline is shorter than the permit hold: it
	// sheds without any ResumeSandbox issued.
	firstResumeHeld := make(chan struct{})
	bProbed := make(chan struct{})
	var probeCount atomic.Int64
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-1"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	lifecycle.resumeHook = func() { <-firstResumeHeld }
	lifecycle.probeHook = func() {
		if probeCount.Add(1) == 2 {
			close(bProbed)
		}
	}
	waker, scripted := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RestoreMax: 1, RetryInterval: time.Millisecond}, lifecycle)
	targetB := wakeTarget
	targetB.SandboxID = "sb-2"

	ownerErr := make(chan error, 1)
	go func() { ownerErr <- waker.Wake(context.Background(), wakeTarget) }()
	// A's flight holds the only permit (acquired before ResumeSandbox).
	require.Eventually(t, func() bool { return len(waker.permits) == 1 }, 2*time.Second, 5*time.Millisecond)

	queued := make(chan error, 1)
	go func() {
		// A queued starter is bounded by its own request budget.
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		queued <- waker.Wake(ctx, targetB)
	}()
	<-bProbed
	require.ErrorIs(t, <-queued, context.DeadlineExceeded)
	resumeCalls, _ := scripted.snapshot()
	require.Equal(t, 1, resumeCalls)

	close(firstResumeHeld)
	require.NoError(t, <-ownerErr)
}

func TestFlightJoinersAcquireNoRestorePermit(t *testing.T) {
	ownerReleased := make(chan struct{})
	lifecycle := &scriptedLifecycle{
		// call0: owner probe; call1..3: joiner probes; call4+: poll.
		probes: []probeCall{
			pausedProbe("ckpt-1"), pausedProbe("ckpt-1"), pausedProbe("ckpt-1"),
			pausedProbe("ckpt-1"), readyProbe(),
		},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	lifecycle.resumeHook = func() { <-ownerReleased }
	waker, _ := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RestoreMax: 2, RetryInterval: time.Millisecond}, lifecycle)

	ownerErr := make(chan error, 1)
	go func() { ownerErr <- waker.Wake(context.Background(), wakeTarget) }()
	require.Eventually(t, func() bool { return len(waker.permits) == 1 }, 2*time.Second, 5*time.Millisecond)

	joiners := make(chan error, 3)
	for range 3 {
		go func() { joiners <- waker.Wake(context.Background(), wakeTarget) }()
	}
	// Joiners park but send their outcome only when the flight resolves.
	require.Eventually(t, func() bool { return len(waker.lot.slots) == 4 }, 2*time.Second, 5*time.Millisecond)
	// The flight holds the single permit; joiners take none.
	require.Equal(t, 1, len(waker.permits))

	close(ownerReleased)
	require.NoError(t, <-ownerErr)
	require.NoError(t, <-joiners)
	require.NoError(t, <-joiners)
	require.NoError(t, <-joiners)
}

func TestPermitHeldAcrossClientDisconnect(t *testing.T) {
	ownerReleased := make(chan struct{})
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	lifecycle.resumeHook = func() { <-ownerReleased }
	waker, _ := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RestoreMax: 2, RetryInterval: time.Millisecond}, lifecycle)

	ctx, cancel := context.WithCancel(context.Background())
	wakeErr := make(chan error, 1)
	go func() { wakeErr <- waker.Wake(ctx, wakeTarget) }()
	require.Eventually(t, func() bool { return len(waker.permits) == 1 }, 2*time.Second, 5*time.Millisecond)

	cancel()
	require.ErrorIs(t, <-wakeErr, context.Canceled)
	// The client is gone; the permit is not.
	require.Equal(t, 1, len(waker.permits))

	close(ownerReleased)
	require.Eventually(t, func() bool { return len(waker.permits) == 0 }, 2*time.Second, 5*time.Millisecond)
}

func TestFlightOutcome(t *testing.T) {
	for _, tc := range []struct {
		err     error
		outcome string
	}{
		{nil, "ready"},
		{context.DeadlineExceeded, "timeout"},
		{ErrBudgetExhausted, "timeout"},
		{context.Canceled, "canceled"},
		{sandbox.ErrSandboxNotFound, "not_found"},
		{sandbox.ErrSandboxLifecycleRejected, "error"},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			require.Equal(t, tc.outcome, flightOutcome(tc.err))
			if tc.err != nil {
				require.Equal(t, tc.outcome, flightOutcome(fmt.Errorf("wrapped: %w", tc.err)))
			}
		})
	}
}

func TestWakeMetrics(t *testing.T) {
	collect := collectWakeMetrics
	t.Run("permit queue and flight wait", func(t *testing.T) {
		before := collect(t)
		releaseResume := make(chan struct{})
		resumeStarted := make(chan struct{})
		lifecycle := &scriptedLifecycle{
			probes:     []probeCall{pausedProbe("ckpt-1"), readyProbe()},
			resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
			resumeErrs: []error{nil},
			resumeHook: func() { close(resumeStarted); <-releaseResume },
		}
		waker, _ := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 2, RestoreMax: 1}, lifecycle)
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseResume) }) }
		t.Cleanup(release)
		waker.permits <- struct{}{}
		result := make(chan error, 1)
		go func() { result <- waker.Wake(context.Background(), wakeTarget) }()
		require.Eventually(t, func() bool { return collect(t).active() == 1 }, time.Second, time.Millisecond)
		queueObserved := time.Now()
		<-time.After(20 * time.Millisecond)
		queueWait := time.Since(queueObserved)
		require.Zero(t, collect(t).count("ingress.wake.duration", "ready")-before.count("ingress.wake.duration", "ready"))
		waker.releasePermit()
		select {
		case <-resumeStarted:
		case <-time.After(time.Second):
			t.Fatal("resume did not start after permit release")
		}
		flightObserved := time.Now()
		<-time.After(20 * time.Millisecond)
		flightWait := time.Since(flightObserved)
		release()
		require.NoError(t, <-result)
		require.Eventually(t, func() bool { return len(waker.permits) == 0 }, time.Second, time.Millisecond)
		after := collect(t)
		require.Zero(t, after.active())
		require.Empty(t, waker.lot.slots)
		require.Equal(t, uint64(1), after.count("ingress.park.wait.duration", "served")-before.count("ingress.park.wait.duration", "served"))
		require.GreaterOrEqual(t, after.sum("ingress.park.wait.duration", "served")-before.sum("ingress.park.wait.duration", "served"), (queueWait + flightWait).Seconds())
	})

	for _, tc := range []struct {
		name    string
		budget  time.Duration
		cancel  bool
		wantErr error
		outcome string
	}{
		{"queue budget timeout", 100 * time.Millisecond, false, ErrBudgetExhausted, "budget_exhausted"},
		{"queue cancellation", 5 * time.Second, true, context.Canceled, "canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := collect(t)
			waker, lifecycle := newTestWaker(t, Config{ParkBudget: tc.budget, ParkMax: 2, RestoreMax: 1}, &scriptedLifecycle{probes: []probeCall{pausedProbe("ckpt-1")}})
			waker.permits <- struct{}{}
			defer waker.releasePermit()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- waker.Wake(ctx, wakeTarget) }()
			require.Eventually(t, func() bool { return collect(t).active() == 1 }, time.Second, time.Millisecond)
			minimumWait := tc.budget
			if tc.cancel {
				minimumWait = 20 * time.Millisecond
				<-time.After(minimumWait)
				cancel()
			}
			require.ErrorIs(t, <-result, tc.wantErr)
			after := collect(t)
			require.Zero(t, after.active())
			require.Empty(t, waker.lot.slots)
			require.Len(t, waker.permits, 1)
			calls, _ := lifecycle.snapshot()
			require.Zero(t, calls)
			require.Equal(t, uint64(1), after.count("ingress.park.wait.duration", tc.outcome)-before.count("ingress.park.wait.duration", tc.outcome))
			duration := after.sum("ingress.park.wait.duration", tc.outcome) - before.sum("ingress.park.wait.duration", tc.outcome)
			require.GreaterOrEqual(t, duration, minimumWait.Seconds())
			require.Equal(t, before.count("ingress.wake.duration", "ready"), after.count("ingress.wake.duration", "ready"))
		})
	}

	t.Run("joiners share one terminal sample", func(t *testing.T) {
		before := collect(t)
		releaseResume := make(chan struct{})
		lifecycle := &scriptedLifecycle{
			probes:     []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-1"), readyProbe()},
			resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
			resumeErrs: []error{nil},
			resumeHook: func() { <-releaseResume },
		}
		waker, _ := newTestWaker(t, Config{ParkBudget: 5 * time.Second, ParkMax: 2, RestoreMax: 1}, lifecycle)
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseResume) }) }
		t.Cleanup(release)
		results := make(chan error, 2)
		go func() { results <- waker.Wake(context.Background(), wakeTarget) }()
		require.Eventually(t, func() bool { return len(waker.permits) == 1 }, time.Second, time.Millisecond)
		go func() { results <- waker.Wake(context.Background(), wakeTarget) }()
		require.Eventually(t, func() bool { return collect(t).active() == 2 }, time.Second, time.Millisecond)
		require.Equal(t, before.count("ingress.wake.duration", "ready"), collect(t).count("ingress.wake.duration", "ready"))
		release()
		require.NoError(t, <-results)
		require.NoError(t, <-results)
		require.Eventually(t, func() bool { return len(waker.permits) == 0 }, time.Second, time.Millisecond)
		after := collect(t)
		require.Zero(t, after.active())
		require.Empty(t, waker.lot.slots)
		require.Equal(t, uint64(2), after.count("ingress.park.wait.duration", "served")-before.count("ingress.park.wait.duration", "served"))
		require.Equal(t, uint64(1), after.count("ingress.wake.duration", "ready")-before.count("ingress.wake.duration", "ready"))
		calls, _ := lifecycle.snapshot()
		require.Equal(t, 1, calls)
	})

	for _, terminal := range []string{"ready", "timeout", "not_found", "error"} {
		t.Run("background flight ends with "+terminal, func(t *testing.T) {
			before := collect(t)
			releaseResume := make(chan struct{})
			lifecycle := &scriptedLifecycle{
				probes:     []probeCall{pausedProbe("ckpt-1"), readyProbe()},
				resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
				resumeErrs: []error{nil},
				resumeHook: func() { <-releaseResume },
			}
			switch terminal {
			case "timeout":
				lifecycle.probes = []probeCall{pausedProbe("ckpt-1")}
			case "not_found":
				lifecycle.resumeErrs = []error{sandbox.ErrSandboxNotFound}
			case "error":
				lifecycle.resumeErrs = []error{sandbox.ErrSandboxLifecycleRejected}
			}
			waker, _ := newTestWaker(t, Config{ParkBudget: 30 * time.Millisecond, ParkMax: 2, RestoreMax: 1, MaxFlightLifetime: 150 * time.Millisecond, RetryInterval: time.Millisecond}, lifecycle)
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseResume) }) }
			t.Cleanup(release)
			require.ErrorIs(t, waker.Wake(context.Background(), wakeTarget), ErrBudgetExhausted)
			afterRequest := collect(t)
			require.Zero(t, afterRequest.active())
			require.Empty(t, waker.lot.slots)
			require.Len(t, waker.permits, 1)
			require.Equal(t, uint64(1), afterRequest.count("ingress.park.wait.duration", "budget_exhausted")-before.count("ingress.park.wait.duration", "budget_exhausted"))
			require.Equal(t, before.count("ingress.wake.duration", terminal), afterRequest.count("ingress.wake.duration", terminal))
			waker.flights.mu.Lock()
			f := waker.flights.flights[flightKey{namespace: wakeTarget.Namespace, sandboxID: wakeTarget.SandboxID}]
			waker.flights.mu.Unlock()
			elapsed := time.Since(f.started)
			release()
			require.Eventually(t, func() bool { return len(waker.permits) == 0 }, time.Second, time.Millisecond)
			afterFlight := collect(t)
			require.Equal(t, uint64(1), afterFlight.count("ingress.wake.duration", terminal)-before.count("ingress.wake.duration", terminal))
			require.GreaterOrEqual(t, afterFlight.sum("ingress.wake.duration", terminal)-before.sum("ingress.wake.duration", terminal), elapsed.Seconds())
		})
	}
}

type wakeMetrics map[string]*metrics.Metric

func (m wakeMetrics) active() int64 {
	var active int64
	for _, point := range m["ingress.park.active"].GetSum().GetDataPoints() {
		active += point.GetAsInt()
	}
	return active
}

func (m wakeMetrics) histogram(name, outcome string) *metrics.HistogramDataPoint {
	for _, point := range m[name].GetHistogram().GetDataPoints() {
		if len(point.Attributes) == 1 && point.Attributes[0].Key == "outcome" && point.Attributes[0].Value.GetStringValue() == outcome {
			return point
		}
	}
	return &metrics.HistogramDataPoint{}
}

func (m wakeMetrics) count(name, outcome string) uint64 {
	return m.histogram(name, outcome).GetCount()
}

func (m wakeMetrics) sum(name, outcome string) float64 {
	return m.histogram(name, outcome).GetSum()
}

var collectWakeMetrics func(*testing.T) wakeMetrics

func TestMain(m *testing.M) {
	var mu sync.Mutex
	latest := make(wakeMetrics)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var request collectormetrics.ExportMetricsServiceRequest
		if err != nil || proto.Unmarshal(body, &request) != nil {
			http.Error(w, "invalid metrics", http.StatusBadRequest)
			return
		}
		mu.Lock()
		for _, resource := range request.ResourceMetrics {
			for _, scope := range resource.ScopeMetrics {
				for _, metric := range scope.Metrics {
					latest[metric.Name] = metric
				}
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	for key, value := range map[string]string{
		"OTEL_SDK_DISABLED": "false", "OTEL_METRICS_EXPORTER": "otlp",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT":               server.URL,
		"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL":               "http/protobuf",
		"OTEL_EXPORTER_OTLP_METRICS_COMPRESSION":            "none",
		"OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE": "cumulative",
		"OTEL_METRIC_EXPORT_INTERVAL":                       "3600000",
	} {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}
	shutdown, err := telemetry.Init(context.Background())
	if err != nil {
		panic(err)
	}
	provider := otel.GetMeterProvider().(*sdkmetric.MeterProvider)
	collectWakeMetrics = func(t *testing.T) wakeMetrics {
		t.Helper()
		require.NoError(t, provider.ForceFlush(context.Background()))
		mu.Lock()
		defer mu.Unlock()
		snapshot := make(wakeMetrics, len(latest))
		for name, metric := range latest {
			snapshot[name] = metric
		}
		return snapshot
	}
	code := m.Run()
	if err := shutdown(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	server.Close()
	os.Exit(code)
}

func TestWakeActivityWrittenWhenFlightObservesReady(t *testing.T) {
	var recorded []string
	var mu sync.Mutex
	recorder := recorderFunc(func(namespace, sandboxID string) {
		mu.Lock()
		defer mu.Unlock()
		recorded = append(recorded, namespace+"/"+sandboxID)
	})
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	waker, err := NewWaker(Config{ParkBudget: 5 * time.Second, ParkMax: 8, RestoreMax: 8, RetryInterval: time.Millisecond}, lifecycle, recorder, AllowAll())
	require.NoError(t, err)

	require.NoError(t, waker.Wake(context.Background(), wakeTarget))
	require.Eventually(t, func() bool { return len(waker.permits) == 0 }, time.Second, time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"tenant-a/sb-1"}, recorded)
}

func TestWakeReprobeActivityAfterClientDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name       string
		checkpoint string
		outcome    sandbox.ResumeOutcome
		reprobe    probeCall
		wantWrites int32
	}{
		{"checkpoint conflict", "ckpt-1", sandbox.ResumeConflict, readyProbe(), 1},
		{"already running with empty checkpoint", "", sandbox.ResumeAlreadyRunning, readyProbe(), 1},
		{"sandbox gone", "ckpt-1", sandbox.ResumeConflict, probeCall{err: sandbox.ErrSandboxNotFound}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			release := make(chan struct{})
			lifecycle := &scriptedLifecycle{
				probes:     []probeCall{pausedProbe(tc.checkpoint), tc.reprobe},
				resumeOut:  []sandbox.ResumeOutcome{tc.outcome},
				resumeErrs: []error{nil},
				resumeHook: func() {
					cancel()
					<-release
				},
			}
			var writes atomic.Int32
			recorder := recorderFunc(func(string, string) { writes.Add(1) })
			waker, err := NewWaker(Config{}, lifecycle, recorder, AllowAll())
			require.NoError(t, err)

			// Let the flight re-probe only after the caller has left.
			err = waker.Wake(ctx, wakeTarget)
			close(release)
			require.ErrorIs(t, err, context.Canceled)
			require.Eventually(t, func() bool { return len(waker.permits) == 0 }, time.Second, time.Millisecond)
			require.Equal(t, tc.wantWrites, writes.Load())
		})
	}
}

func TestWakeConvergingRunningSandboxAndTimeout(t *testing.T) {
	converging := func(dp fastpathv2.DataPlaneState) probeCall {
		return probeCall{probe: sandbox.SandboxProbe{
			Phase:          sandbox.SandboxPhaseConverging,
			RuntimeState:   fastpathv2.RuntimeState_RUNTIME_STATE_READY,
			DataPlaneState: dp,
		}}
	}
	policy := &countingPolicy{allowed: map[string]bool{}}
	lifecycle := &scriptedLifecycle{probes: []probeCall{
		converging(fastpathv2.DataPlaneState_DATA_PLANE_STATE_PUBLISHING),
		readyProbe(),
	}}
	waker, scripted := newTestWakerWithPolicy(t, Config{ParkBudget: time.Second, ParkMax: 8, RetryInterval: 2 * time.Millisecond}, lifecycle, policy)
	require.NoError(t, waker.Wake(context.Background(), wakeTarget))
	resumes, _ := scripted.snapshot()
	require.Zero(t, resumes)
	require.Zero(t, policy.lookupCount())

	timeoutLifecycle := &scriptedLifecycle{probes: []probeCall{
		converging(fastpathv2.DataPlaneState_DATA_PLANE_STATE_UNAVAILABLE),
	}}
	timeoutWaker, _ := newTestWaker(t, Config{ParkBudget: 60 * time.Millisecond, ParkMax: 2, RetryInterval: 15 * time.Millisecond}, timeoutLifecycle)
	var wg sync.WaitGroup
	var shed, timedOut atomic.Int32
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wErr := timeoutWaker.Wake(context.Background(), wakeTarget)
			require.ErrorIs(t, wErr, ErrSandboxNotWakeable)
			if errors.Is(wErr, ErrParkingLotFull) {
				shed.Add(1)
				return
			}
			timedOut.Add(1)
			require.ErrorIs(t, wErr, sandbox.ErrSandboxNotReady)
			require.NotErrorIs(t, wErr, ErrBudgetExhausted)
			require.Contains(t, wErr.Error(), "RUNTIME_STATE_READY")
			require.Contains(t, wErr.Error(), "DATA_PLANE_STATE_UNAVAILABLE")
		}()
	}
	wg.Wait()
	require.Positive(t, shed.Load())
	require.LessOrEqual(t, timedOut.Load(), int32(2))
	timeoutLifecycle.mu.Lock()
	require.LessOrEqual(t, timeoutLifecycle.probeCalls, 16)
	timeoutLifecycle.mu.Unlock()

	cancelLifecycle := &scriptedLifecycle{probes: []probeCall{converging(fastpathv2.DataPlaneState_DATA_PLANE_STATE_PUBLISHING)}}
	cancelWaker, _ := newTestWaker(t, Config{ParkBudget: time.Second, ParkMax: 4, RetryInterval: 50 * time.Millisecond}, cancelLifecycle)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	require.ErrorIs(t, cancelWaker.Wake(ctx, wakeTarget), context.Canceled)

	notFoundLifecycle := &scriptedLifecycle{probes: []probeCall{
		converging(fastpathv2.DataPlaneState_DATA_PLANE_STATE_PUBLISHING),
		{err: sandbox.ErrSandboxNotFound},
	}}
	notFoundWaker, _ := newTestWaker(t, Config{ParkBudget: time.Second, ParkMax: 4, RetryInterval: 2 * time.Millisecond}, notFoundLifecycle)
	require.ErrorIs(t, notFoundWaker.Wake(context.Background(), wakeTarget), sandbox.ErrSandboxNotFound)

	handoffLifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1"), converging(fastpathv2.DataPlaneState_DATA_PLANE_STATE_PUBLISHING), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeConflict},
		resumeErrs: []error{nil},
	}
	handoffWaker, _ := newTestWaker(t, Config{ParkBudget: time.Second, ParkMax: 4, RetryInterval: 2 * time.Millisecond}, handoffLifecycle)
	require.NoError(t, handoffWaker.Wake(context.Background(), wakeTarget))

	failedReprobeLifecycle := &scriptedLifecycle{
		probes: []probeCall{
			pausedProbe("ckpt-1"),
			{probe: sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseNotReady, RuntimeState: fastpathv2.RuntimeState_RUNTIME_STATE_FAILED}},
		},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeConflict},
		resumeErrs: []error{nil},
	}
	failedReprobeWaker, _ := newTestWaker(t, Config{ParkBudget: time.Second, ParkMax: 4, RetryInterval: 2 * time.Millisecond}, failedReprobeLifecycle)
	require.ErrorIs(t, failedReprobeWaker.Wake(context.Background(), wakeTarget), sandbox.ErrSandboxNotReady)

	probeUnavailableWaker, _ := newTestWaker(t, Config{ParkBudget: time.Second, ParkMax: 4, RetryInterval: 2 * time.Millisecond}, &scriptedLifecycle{
		probes: []probeCall{{err: fmt.Errorf("%w: FastPath lifecycle temporarily unavailable", sandbox.ErrSandboxNotReady)}},
	})
	probeErr := probeUnavailableWaker.Wake(context.Background(), wakeTarget)
	require.ErrorIs(t, probeErr, sandbox.ErrSandboxNotReady)
	require.ErrorIs(t, probeErr, ErrSandboxNotWakeable)
}

func TestWakeRestartsResumeWhenPollObservesNewCheckpoint(t *testing.T) {
	t.Run("after accepted resume", func(t *testing.T) {
		lifecycle := &scriptedLifecycle{
			probes:     []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-2")},
			resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted, sandbox.ResumeAccepted},
			resumeErrs: []error{nil, nil},
		}
		lifecycle.probeHook = func() {
			lifecycle.mu.Lock()
			resumedSecond := lifecycle.resumeCalls >= 2
			if resumedSecond {
				lifecycle.probes = []probeCall{readyProbe()}
			}
			lifecycle.mu.Unlock()
		}
		waker, scripted := newTestWaker(t, Config{
			ParkBudget:        200 * time.Millisecond,
			MaxFlightLifetime: 2 * time.Second,
			ParkMax:           4,
			RetryInterval:     2 * time.Millisecond,
		}, lifecycle)

		require.NoError(t, waker.Wake(context.Background(), wakeTarget))

		scripted.mu.Lock()
		resumeIDs := append([]string(nil), scripted.resumeIDs...)
		resumeCkpts := append([]string(nil), scripted.resumeCkpts...)
		scripted.mu.Unlock()

		require.Equal(t, []string{"ckpt-1", "ckpt-2"}, resumeCkpts)
		require.Len(t, resumeIDs, 2)
		require.NotEqual(t, resumeIDs[0], resumeIDs[1])
	})

	t.Run("after joining converging sandbox", func(t *testing.T) {
		lifecycle := &scriptedLifecycle{
			probes: []probeCall{
				pausedProbe("ckpt-1"),
				{probe: sandbox.SandboxProbe{
					Phase:          sandbox.SandboxPhaseConverging,
					RuntimeState:   fastpathv2.RuntimeState_RUNTIME_STATE_READY,
					DataPlaneState: fastpathv2.DataPlaneState_DATA_PLANE_STATE_PUBLISHING,
				}},
				pausedProbe("ckpt-2"),
			},
			resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeConflict, sandbox.ResumeAccepted},
			resumeErrs: []error{nil, nil},
		}
		lifecycle.probeHook = func() {
			lifecycle.mu.Lock()
			resumedSecond := lifecycle.resumeCalls >= 2
			if resumedSecond {
				lifecycle.probes = []probeCall{readyProbe()}
			}
			lifecycle.mu.Unlock()
		}
		waker, scripted := newTestWaker(t, Config{
			ParkBudget:        200 * time.Millisecond,
			MaxFlightLifetime: 2 * time.Second,
			ParkMax:           4,
			RetryInterval:     2 * time.Millisecond,
		}, lifecycle)

		require.NoError(t, waker.Wake(context.Background(), wakeTarget))

		scripted.mu.Lock()
		resumeIDs := append([]string(nil), scripted.resumeIDs...)
		resumeCkpts := append([]string(nil), scripted.resumeCkpts...)
		scripted.mu.Unlock()

		require.Equal(t, []string{"ckpt-1", "ckpt-2"}, resumeCkpts)
		require.Len(t, resumeIDs, 2)
		require.NotEqual(t, resumeIDs[0], resumeIDs[1])
	})

	t.Run("deadline passes during checkpoint backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			lifecycle := &scriptedLifecycle{
				probes:     []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-2"), readyProbe()},
				resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
				resumeErrs: []error{nil},
			}
			waker, scripted := newTestWaker(t, Config{
				ParkBudget:        10 * time.Millisecond,
				RetryInterval:     20 * time.Millisecond,
				MaxFlightLifetime: time.Second,
				ParkMax:           1,
			}, lifecycle)

			require.ErrorIs(t, waker.Wake(context.Background(), wakeTarget), ErrBudgetExhausted)
			// Let the background flight finish its backoff before counting requests.
			time.Sleep(waker.cfg.RetryInterval)
			synctest.Wait()
			calls, checkpoint := scripted.snapshot()
			require.Equal(t, 1, calls)
			require.Equal(t, "ckpt-1", checkpoint)
			require.Empty(t, waker.permits)
		})
	})

	t.Run("stops and releases permit on new checkpoint after park budget expires", func(t *testing.T) {
		var budgetExpired atomic.Bool
		lifecycle := &scriptedLifecycle{
			probes:     []probeCall{pausedProbe("ckpt-1")},
			resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
			resumeErrs: []error{nil},
		}
		lifecycle.probeHook = func() {
			if budgetExpired.Load() {
				lifecycle.mu.Lock()
				lifecycle.probes = []probeCall{pausedProbe("ckpt-2")}
				lifecycle.mu.Unlock()
			}
		}
		waker, scripted := newTestWaker(t, Config{
			ParkBudget:        40 * time.Millisecond,
			MaxFlightLifetime: 2 * time.Second,
			ParkMax:           4,
			RestoreMax:        1,
			RetryInterval:     5 * time.Millisecond,
		}, lifecycle)

		err := waker.Wake(context.Background(), wakeTarget)
		require.ErrorIs(t, err, ErrBudgetExhausted)
		budgetExpired.Store(true)

		require.Eventually(t, func() bool { return len(waker.permits) == 0 }, time.Second, 5*time.Millisecond)
		resumeCalls, lastCkpt := scripted.snapshot()
		require.Equal(t, 1, resumeCalls)
		require.Equal(t, "ckpt-1", lastCkpt)
	})

	t.Run("does not re-resume when already resuming a newly visible checkpoint", func(t *testing.T) {
		lifecycle := &scriptedLifecycle{
			probes: []probeCall{
				{probe: sandbox.SandboxProbe{
					Phase:        sandbox.SandboxPhaseWakeable,
					RuntimeState: fastpathv2.RuntimeState_RUNTIME_STATE_PAUSING,
				}},
				{probe: sandbox.SandboxProbe{
					Phase:        sandbox.SandboxPhaseWakeable,
					RuntimeState: fastpathv2.RuntimeState_RUNTIME_STATE_RESUMING,
					CheckpointID: "ckpt-1",
				}},
				readyProbe(),
			},
			resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
			resumeErrs: []error{nil},
		}
		waker, scripted := newTestWaker(t, Config{
			ParkBudget:        200 * time.Millisecond,
			MaxFlightLifetime: 2 * time.Second,
			ParkMax:           4,
			RetryInterval:     2 * time.Millisecond,
		}, lifecycle)

		require.NoError(t, waker.Wake(context.Background(), wakeTarget))
		resumeCalls, lastCkpt := scripted.snapshot()
		require.Equal(t, 1, resumeCalls)
		require.Equal(t, "", lastCkpt)
	})
}

type recorderFunc func(namespace, sandboxID string)

func (f recorderFunc) Record(namespace, sandboxID string) { f(namespace, sandboxID) }

func TestWakeReprobeAfterCheckpointRace(t *testing.T) {
	for _, tc := range []struct {
		name     string
		budget   time.Duration
		resuming bool
		wantErr  error
		want     int
	}{
		{"within budget", time.Second, false, nil, 3},
		{"deadline during second backoff", 10 * time.Millisecond, false, ErrBudgetExhausted, 2},
		{"already resuming", time.Second, true, nil, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fresh := pausedProbe("ckpt-3")
				if tc.resuming {
					fresh.probe.RuntimeState = fastpathv2.RuntimeState_RUNTIME_STATE_RESUMING
				}
				lifecycle := &scriptedLifecycle{
					probes: []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-2"), fresh, readyProbe()},
					resumeOut: []sandbox.ResumeOutcome{
						sandbox.ResumeAccepted, sandbox.ResumeConflict, sandbox.ResumeAccepted,
					},
					resumeErrs: []error{nil, nil, nil},
				}
				waker, scripted := newTestWaker(t, Config{
					ParkBudget:        tc.budget,
					RetryInterval:     6 * time.Millisecond,
					RetryFactor:       1,
					MaxFlightLifetime: 2 * time.Second,
					ParkMax:           1,
				}, lifecycle)

				require.ErrorIs(t, waker.Wake(context.Background(), wakeTarget), tc.wantErr)
				time.Sleep(50 * time.Millisecond)
				synctest.Wait()
				calls, checkpoint := scripted.snapshot()
				require.Equal(t, tc.want, calls)
				require.Equal(t, fmt.Sprintf("ckpt-%d", tc.want), checkpoint)
				require.Empty(t, waker.permits)
			})
		})
	}
}

func TestWakeReprobeAfterDeadlineDrainsExistingResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fresh := pausedProbe("ckpt-3")
		fresh.probe.RuntimeState = fastpathv2.RuntimeState_RUNTIME_STATE_RESUMING
		lifecycle := &scriptedLifecycle{
			probes:     []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-2"), fresh, readyProbe()},
			resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted, sandbox.ResumeConflict, sandbox.ResumeAccepted},
			resumeErrs: []error{nil, nil, nil},
		}
		polling := make(chan struct{})
		ready := make(chan struct{})
		lifecycle.probeHook = func() {
			lifecycle.mu.Lock()
			call := lifecycle.probeCalls
			lifecycle.mu.Unlock()
			switch call {
			case 3:
				time.Sleep(20 * time.Millisecond) // Re-probe outlives the waiter.
			case 4:
				close(polling)
				<-ready
			}
		}
		waker, scripted := newTestWaker(t, Config{
			ParkBudget:        10 * time.Millisecond,
			RetryInterval:     6 * time.Millisecond,
			RetryFactor:       1,
			MaxFlightLifetime: time.Second,
			ParkMax:           1,
		}, lifecycle)

		err := waker.Wake(context.Background(), wakeTarget)
		time.Sleep(30 * time.Millisecond)
		synctest.Wait()
		select {
		case <-polling:
		default:
			t.Error("the flight stopped before polling the existing resume")
		}
		held := len(waker.permits)
		close(ready)
		synctest.Wait()
		require.ErrorIs(t, err, ErrBudgetExhausted)
		require.Equal(t, 1, held)
		require.Empty(t, waker.permits)
		calls, checkpoint := scripted.snapshot()
		require.Equal(t, 2, calls)
		require.Equal(t, "ckpt-2", checkpoint)
	})
}

func TestWakeReprobeRechecksPolicy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		policy := &countingPolicy{allowed: map[string]bool{"tenant-a/sb-1": true}}
		lifecycle := &scriptedLifecycle{
			probes:     []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-2"), pausedProbe("ckpt-3"), readyProbe()},
			resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted, sandbox.ResumeConflict, sandbox.ResumeAccepted},
			resumeErrs: []error{nil, nil, nil},
		}
		lifecycle.probeHook = func() {
			lifecycle.mu.Lock()
			reprobed := lifecycle.probeCalls == 3
			lifecycle.mu.Unlock()
			if reprobed {
				policy.mu.Lock()
				delete(policy.allowed, "tenant-a/sb-1")
				policy.mu.Unlock()
			}
		}
		waker, scripted := newTestWakerWithPolicy(t, Config{
			ParkBudget:    time.Second,
			RetryInterval: time.Millisecond,
			ParkMax:       1,
		}, lifecycle, policy)

		err := waker.Wake(context.Background(), wakeTarget)
		synctest.Wait()
		require.ErrorIs(t, err, sandbox.ErrSandboxNotReady)
		calls, checkpoint := scripted.snapshot()
		require.Equal(t, 2, calls)
		require.Equal(t, "ckpt-2", checkpoint)
		require.Empty(t, waker.permits)
	})
}
