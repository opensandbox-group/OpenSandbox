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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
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

func TestWakeJoinerUsesIndependentParkBudgetOnSharedFlight(t *testing.T) {
	ownerReleased := make(chan struct{})
	lifecycle := &scriptedLifecycle{
		probes:     []probeCall{pausedProbe("ckpt-1"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	lifecycle.resumeHook = func() {
		<-ownerReleased
	}
	waker, scripted := newTestWaker(t, Config{ParkBudget: 150 * time.Millisecond, ParkMax: 8, RestoreMax: 2, RetryInterval: time.Millisecond}, lifecycle)

	// Owner starts the flight and exhausts its own 150ms ParkBudget while the
	// background restore remains in flight.
	require.ErrorIs(t, waker.Wake(context.Background(), wakeTarget), ErrBudgetExhausted)
	require.Len(t, waker.permits, 1)

	// A subsequent arrival after the owner's budget elapsed joins the same
	// in-flight restore with its own independent 150ms ParkBudget instead of
	// acquiring a second permit or issuing a duplicate ResumeSandbox RPC.
	joinerStart := time.Now()
	joinerErr := waker.Wake(context.Background(), wakeTarget)
	require.ErrorIs(t, joinerErr, ErrBudgetExhausted)
	require.GreaterOrEqual(t, time.Since(joinerStart), 120*time.Millisecond)
	require.Len(t, waker.permits, 1)
	resumeCalls, _ := scripted.snapshot()
	require.Equal(t, 1, resumeCalls)

	close(ownerReleased)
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
		joined, _, joinErr = waker.acquireFlight(context.Background(), wakeTarget, pausedProbe("ckpt-1").probe, time.Now().Add(time.Second))
	}()
	time.Sleep(20 * time.Millisecond) // the starter is now queued on the permit

	// A flight for the same sandbox appears while it waits.
	live := &flight{
		key:  flightKey{namespace: wakeTarget.Namespace, sandboxID: wakeTarget.SandboxID},
		done: make(chan struct{}),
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

	_, _, err := waker.acquireFlight(context.Background(), wakeTarget, pausedProbe("ckpt-1").probe, time.Now().Add(time.Second))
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
		base := time.Duration(float64(50*time.Millisecond) * pow(1.3, float64(attempt)))
		require.GreaterOrEqual(t, next, base)
		require.LessOrEqual(t, next, time.Duration(float64(base)*1.1)+time.Millisecond)
		require.Greater(t, next, previous)
		previous = next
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

type recorderFunc func(namespace, sandboxID string)

func (f recorderFunc) Record(namespace, sandboxID string) { f(namespace, sandboxID) }

func TestWakePollInformerLagAndUnobservedRePause(t *testing.T) {
	resuming := probeCall{probe: sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseWakeable, RuntimeState: fastpathv2.RuntimeState_RUNTIME_STATE_RESUMING, CheckpointID: "ckpt-1"}}
	pausing := probeCall{probe: sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseWakeable, RuntimeState: fastpathv2.RuntimeState_RUNTIME_STATE_PAUSING, CheckpointID: "ckpt-1"}}
	publishing := probeCall{probe: sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseNotReady, RuntimeState: fastpathv2.RuntimeState_RUNTIME_STATE_READY, DataPlaneState: fastpathv2.DataPlaneState_DATA_PLANE_STATE_PUBLISHING}}

	// Normal informer lag on the same checkpoint must not emit a duplicate ResumeSandbox.
	w1, s1 := newTestWaker(t, Config{ParkBudget: 2 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, &scriptedLifecycle{
		probes: []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-1"), pausedProbe("ckpt-1"), resuming, publishing, readyProbe()}, resumeOut: []sandbox.ResumeOutcome{sandbox.ResumeAccepted}, resumeErrs: []error{nil},
	})
	require.NoError(t, w1.Wake(context.Background(), wakeTarget))
	rc, ckpt := s1.snapshot()
	require.Equal(t, 1, rc)
	require.Equal(t, "ckpt-1", ckpt)

	// Unobserved Ready -> re-pause to fresh checkpoint ckpt-2 re-resumes with a new request_id and serves co-waiters.
	releaseFirstPoll, enteredFirstPoll := make(chan struct{}), make(chan struct{})
	var pollGateOnce sync.Once
	var probeCount atomic.Int32
	w2, s2 := newTestWaker(t, Config{ParkBudget: 2 * time.Second, ParkMax: 8, RestoreMax: 2, MaxFlightLifetime: 5 * time.Minute, RetryInterval: time.Millisecond}, &scriptedLifecycle{
		probes: []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-2"), pausedProbe("ckpt-2"), readyProbe()}, resumeOut: []sandbox.ResumeOutcome{sandbox.ResumeAccepted, sandbox.ResumeAccepted}, resumeErrs: []error{nil, nil},
		probeHook: func() {
			if probeCount.Add(1) == 2 {
				pollGateOnce.Do(func() { close(enteredFirstPoll); <-releaseFirstPoll })
			}
		},
	})
	starterErr, joinerErr := make(chan error, 1), make(chan error, 1)
	go func() { starterErr <- w2.Wake(context.Background(), wakeTarget) }()
	<-enteredFirstPoll
	go func() { joinerErr <- w2.Wake(context.Background(), wakeTarget) }()
	require.Eventually(t, func() bool { return len(w2.lot.slots) == 2 }, time.Second, time.Millisecond)
	close(releaseFirstPoll)
	require.NoError(t, <-starterErr)
	require.NoError(t, <-joinerErr)
	rc, ckpt = s2.snapshot()
	require.Equal(t, 2, rc)
	require.Equal(t, "ckpt-2", ckpt)
	s2.mu.Lock()
	require.NotEqual(t, s2.resumeIDs[0], s2.resumeIDs[1])
	s2.mu.Unlock()

	w3, s3 := newTestWaker(t, Config{ParkBudget: 2 * time.Second, ParkMax: 8, MaxFlightLifetime: 5 * time.Minute, RetryInterval: time.Millisecond}, &scriptedLifecycle{probes: []probeCall{pausedProbe("ckpt-1"), resuming, pausing, pausing, readyProbe()}, resumeOut: []sandbox.ResumeOutcome{sandbox.ResumeAccepted, sandbox.ResumeAccepted}, resumeErrs: []error{nil, nil}})
	require.NoError(t, w3.Wake(context.Background(), wakeTarget))
	rc, ckpt = s3.snapshot()
	require.Equal(t, 2, rc)
	require.Equal(t, "", ckpt)
}

type scriptedPolicySource struct {
	calls atomic.Int32
	fn    func(ctx context.Context, call int32) bool
}

func (p *scriptedPolicySource) WakeAllowed(ctx context.Context, _, _ string) bool {
	return p.fn(ctx, p.calls.Add(1))
}

func TestWakeStaleProbeRechecksDisabledPolicy(t *testing.T) {
	firstPolicyRead := make(chan struct{})
	releaseFirstRead := make(chan struct{})
	var wakeOnAccess atomic.Bool
	wakeOnAccess.Store(true)
	policy := &scriptedPolicySource{fn: func(ctx context.Context, call int32) bool {
		allowed := wakeOnAccess.Load()
		if call == 1 {
			close(firstPolicyRead)
			select {
			case <-releaseFirstRead:
			case <-ctx.Done():
			}
		}
		return allowed
	}}
	lifecycle := &scriptedLifecycle{
		// Two initial probes, the first flight's readiness poll, then a new pause.
		probes:     []probeCall{pausedProbe("ckpt-1"), pausedProbe("ckpt-1"), readyProbe(), pausedProbe("ckpt-2"), readyProbe()},
		resumeOut:  []sandbox.ResumeOutcome{sandbox.ResumeAccepted},
		resumeErrs: []error{nil},
	}
	waker, scripted := newTestWakerWithPolicy(t, Config{ParkBudget: 5 * time.Second, ParkMax: 8, RetryInterval: time.Millisecond}, lifecycle, policy)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Hold the first caller's allowed decision until a second caller completes a flight.
	firstErr := make(chan error, 1)
	go func() { firstErr <- waker.Wake(ctx, wakeTarget) }()
	select {
	case <-firstPolicyRead:
	case <-ctx.Done():
		t.Fatal("first caller did not reach the policy gate")
	}
	require.NoError(t, waker.Wake(ctx, wakeTarget))
	wakeOnAccess.Store(false)
	close(releaseFirstRead)

	err := <-firstErr
	resumeCalls, _ := scripted.snapshot()
	require.Equal(t, 1, resumeCalls)
	require.ErrorIs(t, err, sandbox.ErrSandboxNotReady)
	require.ErrorContains(t, err, "without a wake-on-access policy")
}

func TestWakeSuccessorPolicyCheckBoundedByParkDeadline(t *testing.T) {
	for _, ignoreCancel := range []bool{true, false} {
		releaseSlowPolicy := make(chan struct{})
		t.Cleanup(func() { close(releaseSlowPolicy) })
		policy := &scriptedPolicySource{fn: func(ctx context.Context, call int32) bool {
			if call == 1 {
				return true
			}
			if ignoreCancel {
				<-releaseSlowPolicy
				return true
			}
			<-ctx.Done()
			return false
		}}
		lc := &scriptedLifecycle{probes: []probeCall{pausedProbe("ckpt-1")}, resumeOut: []sandbox.ResumeOutcome{sandbox.ResumeAccepted}, resumeErrs: []error{nil}}
		waker, _ := newTestWakerWithPolicy(t, Config{ParkBudget: 120 * time.Millisecond, ParkMax: 8, RestoreMax: 2, MaxFlightLifetime: 180 * time.Millisecond, RetryInterval: 10 * time.Millisecond}, lc, policy)
		starterDone := make(chan error, 1)
		go func() { starterDone <- waker.Wake(context.Background(), wakeTarget) }()
		require.Eventually(t, func() bool { return len(waker.permits) == 1 }, time.Second, time.Millisecond)
		time.Sleep(100 * time.Millisecond)
		t0 := time.Now()
		require.ErrorIs(t, waker.Wake(context.Background(), wakeTarget), ErrBudgetExhausted)
		require.ErrorIs(t, <-starterDone, ErrBudgetExhausted)
		require.Less(t, time.Since(t0), 350*time.Millisecond)
		require.GreaterOrEqual(t, policy.calls.Load(), int32(2))
	}
}

func TestAcquireFlightPerKeyNotifyAvoidsCrossSandboxWakeups(t *testing.T) {
	holdResume := make(chan struct{})
	defer close(holdResume)
	lc := &scriptedLifecycle{probes: []probeCall{pausedProbe("ckpt-1")}, resumeOut: []sandbox.ResumeOutcome{sandbox.ResumeAccepted}, resumeErrs: []error{nil}, resumeHook: func() { <-holdResume }}
	waker, _ := newTestWaker(t, Config{ParkBudget: 10 * time.Second, ParkMax: 32, RestoreMax: 1, MaxFlightLifetime: time.Minute, RetryInterval: time.Hour}, lc)
	waker.permits <- struct{}{}

	const otherCount = 8
	otherCtx, cancelOthers := context.WithCancel(context.Background())
	defer cancelOthers()
	otherDone := make(chan struct{})
	go func() {
		defer close(otherDone)
		spawnN(otherCount, func(i int) {
			_, _, _ = waker.acquireFlight(otherCtx, simTarget(fmt.Sprintf("sb-queued-%d", i)), pausedProbe("ckpt-1").probe, time.Now().Add(10*time.Second))
		})
	}()
	targetJoinCh := make(chan *flight, 2)
	for range 2 {
		go func() {
			f, joined, err := waker.acquireFlight(context.Background(), wakeTarget, pausedProbe("ckpt-1").probe, time.Now().Add(10*time.Second))
			require.NoError(t, err)
			require.True(t, joined)
			targetJoinCh <- f
		}()
	}
	targetKey := flightKey{namespace: wakeTarget.Namespace, sandboxID: wakeTarget.SandboxID}
	require.Eventually(t, func() bool {
		waker.flights.mu.Lock()
		defer waker.flights.mu.Unlock()
		tw := waker.flights.waiters[targetKey]
		return len(waker.flights.waiters) == otherCount+1 && tw != nil && tw.refs == 2
	}, time.Second, time.Millisecond)

	otherCh := make([]chan struct{}, otherCount)
	waker.flights.mu.Lock()
	for i := range otherCount {
		otherCh[i] = waker.flights.waiters[flightKey{namespace: "tenant-a", sandboxID: fmt.Sprintf("sb-queued-%d", i)}].ch
	}
	waker.flights.mu.Unlock()

	created, joined := waker.flights.getOrCreate(targetKey, func() *flight { return &flight{key: targetKey, done: make(chan struct{}), waker: waker} })
	require.False(t, joined)
	require.Same(t, created, <-targetJoinCh)
	require.Same(t, created, <-targetJoinCh)

	waker.flights.mu.Lock()
	for i := range otherCount {
		require.Equal(t, otherCh[i], waker.flights.waiters[flightKey{namespace: "tenant-a", sandboxID: fmt.Sprintf("sb-queued-%d", i)}].ch)
		select {
		case <-otherCh[i]:
			t.Fatalf("unrelated waiter %d closed", i)
		default:
		}
	}
	waker.flights.mu.Unlock()
	cancelOthers()
	<-otherDone
	waker.flights.mu.Lock()
	rem := len(waker.flights.waiters)
	delete(waker.flights.flights, targetKey)
	waker.flights.mu.Unlock()
	waker.releasePermit()
	require.Zero(t, rem)
}

type simTimer struct {
	deadline time.Time
	ch       chan time.Time
	onFire   func()
	stopped  bool
}
type simClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*simTimer
}

func newSimClock(start time.Time) *simClock { return &simClock{now: start} }
func (c *simClock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *simClock) activeTimers() (n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.timers {
		if !t.stopped {
			n++
		}
	}
	return n
}
func (c *simClock) addTimer(d time.Duration, ch chan time.Time, onFire func()) *simTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &simTimer{deadline: c.now.Add(d), ch: ch, onFire: onFire}
	c.timers = append(c.timers, t)
	return t
}
func (c *simClock) stopTimer(t *simTimer) { c.mu.Lock(); t.stopped = true; c.mu.Unlock() }
func (c *simClock) After(d time.Duration) (<-chan time.Time, func()) {
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.Now()
		return ch, func() {}
	}
	t := c.addTimer(d, ch, nil)
	return ch, func() { c.stopTimer(t) }
}
func (c *simClock) WithTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	if d <= 0 {
		cancel()
		return ctx, cancel
	}
	t := c.addTimer(d, nil, cancel)
	return ctx, func() { c.stopTimer(t); cancel() }
}
func (c *simClock) Advance(step, total time.Duration) {
	for adv := time.Duration(0); adv < total; adv += min(step, total-adv) {
		delta := min(step, total-adv)
		c.mu.Lock()
		c.now = c.now.Add(delta)
		now, rem, fire := c.now, c.timers[:0], ([]*simTimer)(nil)
		for _, t := range c.timers {
			if !t.stopped && !now.Before(t.deadline) {
				fire = append(fire, t)
			} else if !t.stopped {
				rem = append(rem, t)
			}
		}
		c.timers = rem
		c.mu.Unlock()
		for _, t := range fire {
			if t.ch != nil {
				t.ch <- now
			} else if t.onFire != nil {
				t.onFire()
			}
		}
		for range 8 {
			runtime.Gosched()
		}
	}
}
func simTarget(id string) sandbox.EndpointTarget {
	return sandbox.EndpointTarget{RouteKind: sandbox.RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: id, Port: 8080}
}
func spawnN(n int, fn func(int)) {
	var wg sync.WaitGroup
	wg.Add(n)
	for i := range n {
		go func(idx int) {
			defer wg.Done()
			fn(idx)
		}(i)
	}
	wg.Wait()
}

type boundaryLifecycle struct {
	inResume   atomic.Bool
	onProbe    func(inFlight bool) (sandbox.SandboxProbe, error)
	onProbeCtx func(ctx context.Context) (sandbox.SandboxProbe, error)
	onTarget   func(target sandbox.EndpointTarget, resume bool) (sandbox.SandboxProbe, sandbox.ResumeOutcome)
	onResume   func() (sandbox.ResumeOutcome, error)
}

func (b *boundaryLifecycle) ProbeSandbox(ctx context.Context, target sandbox.EndpointTarget) (sandbox.SandboxProbe, error) {
	if b.onTarget != nil {
		p, _ := b.onTarget(target, false)
		return p, nil
	}
	if b.onProbeCtx != nil {
		return b.onProbeCtx(ctx)
	}
	return b.onProbe(b.inResume.Load())
}

func (b *boundaryLifecycle) ResumeSandbox(_ context.Context, target sandbox.EndpointTarget, _, _ string) (sandbox.ResumeOutcome, error) {
	if b.onTarget != nil {
		_, out := b.onTarget(target, true)
		return out, nil
	}
	b.inResume.Store(true)
	return b.onResume()
}

func counterTotal(m *metrics.Metric) (total int64) {
	for _, point := range m.GetSum().GetDataPoints() {
		total += point.GetAsInt()
	}
	return total
}

func TestSimulationSlowRestoreAndSuccessorHandoff(t *testing.T) {
	clk := newSimClock(time.Unix(2_000_000_000, 0))
	var mu sync.Mutex
	startedAt, resumesMap := map[string]time.Time{}, map[string]int{}
	lc := &boundaryLifecycle{onTarget: func(target sandbox.EndpointTarget, resume bool) (sandbox.SandboxProbe, sandbox.ResumeOutcome) {
		now := clk.Now()
		mu.Lock()
		defer mu.Unlock()
		if resume {
			resumesMap[target.SandboxID]++
			if _, ok := startedAt[target.SandboxID]; !ok {
				startedAt[target.SandboxID] = now
				return sandbox.SandboxProbe{}, sandbox.ResumeAccepted
			}
			return sandbox.SandboxProbe{}, sandbox.ResumeAlreadyRunning
		}
		wait := 200 * time.Millisecond
		if target.SandboxID == "sb-slow" {
			wait = 30 * time.Second
		}
		if t0, ok := startedAt[target.SandboxID]; ok && !now.Before(t0.Add(wait)) {
			return readyProbe().probe, 0
		}
		return pausedProbe("ckpt-" + target.SandboxID).probe, 0
	}}
	waker, err := NewWaker(Config{ParkBudget: 5 * time.Second, ParkMax: 64, RestoreMax: 2, MaxFlightLifetime: 5 * time.Minute, RetryInterval: 500 * time.Millisecond, RetryFactor: 1.2}, lc, nil, AllowAll())
	require.NoError(t, err)
	waker.clock = clk

	type waveRes struct {
		sec int
		err error
	}
	resultsCh := make(chan waveRes, 64)
	var wg sync.WaitGroup
	t.Cleanup(func() { clk.Advance(time.Second, 10*time.Minute); wg.Wait() })

	for sec := range 30 {
		if sec >= 5 {
			want := (sec - 4) * 2
			require.Eventually(t, func() bool { return len(resultsCh) == want && len(waker.lot.slots) == 8 }, time.Second, 100*time.Microsecond)
		}
		parked := min((sec+1)*2, 10)
		for range 2 {
			wg.Add(1)
			s := sec
			go func() {
				defer wg.Done()
				resultsCh <- waveRes{s, waker.Wake(context.Background(), simTarget("sb-slow"))}
			}()
		}
		require.Eventually(t, func() bool {
			return len(waker.lot.slots) == parked && len(waker.permits) == 1 && clk.activeTimers() == parked+2
		}, time.Second, 100*time.Microsecond)

		if peerID := map[int]string{12: "sb-peer-1", 20: "sb-peer-2"}[sec]; peerID != "" {
			peerErr := make(chan error, 1)
			go func() { peerErr <- waker.Wake(context.Background(), simTarget(peerID)) }()
			require.Eventually(t, func() bool {
				mu.Lock()
				_, ok := startedAt[peerID]
				mu.Unlock()
				return ok && clk.activeTimers() >= parked+3
			}, time.Second, 100*time.Microsecond)
			clk.Advance(100*time.Millisecond, time.Second)
			require.NoError(t, <-peerErr)
			require.Eventually(t, func() bool { return len(waker.permits) == 1 }, time.Second, 100*time.Microsecond)
			continue
		}
		require.Equal(t, uint64(1), waker.flights.lookup(flightKey{namespace: "tenant-a", sandboxID: "sb-slow"}).epoch)
		clk.Advance(100*time.Millisecond, time.Second)
	}
	clk.Advance(100*time.Millisecond, 3*time.Second)
	wg.Wait()
	close(resultsCh)
	require.Eventually(t, func() bool { return len(waker.permits) == 0 && len(waker.lot.slots) == 0 }, time.Second, time.Millisecond)
	mu.Lock()
	require.Equal(t, 1, resumesMap["sb-slow"])
	mu.Unlock()
	expired, served := 0, 0
	for res := range resultsCh {
		if res.sec <= 24 {
			require.ErrorIs(t, res.err, ErrBudgetExhausted)
			expired++
		} else if res.sec >= 28 || res.err == nil {
			require.NoError(t, res.err)
			served++
		} else {
			require.ErrorIs(t, res.err, ErrBudgetExhausted)
		}
	}
	require.Equal(t, 50, expired)
	require.GreaterOrEqual(t, served, 4)
	clk2 := newSimClock(time.Unix(2_000_000_000, 0))
	readyAt := clk2.Now().Add(21 * time.Second)
	var resumes atomic.Int32
	waker2, err := NewWaker(Config{ParkBudget: 5 * time.Second, ParkMax: 16, RestoreMax: 2, MaxFlightLifetime: 20 * time.Second, RetryInterval: 500 * time.Millisecond, RetryFactor: 1.2}, &boundaryLifecycle{
		onResume: func() (sandbox.ResumeOutcome, error) { return sandbox.ResumeAccepted, inc(&resumes) },
		onProbe:  func(bool) (sandbox.SandboxProbe, error) { return probeReadyAfter(clk2.Now(), readyAt), nil },
	}, nil, AllowAll())
	require.NoError(t, err)
	waker2.clock = clk2
	starterErr := make(chan error, 1)
	go func() { starterErr <- waker2.Wake(context.Background(), wakeTarget) }()
	require.Eventually(t, func() bool { return resumes.Load() == 1 && clk2.activeTimers() >= 3 }, time.Second, 100*time.Microsecond)
	clk2.Advance(500*time.Millisecond, 18*time.Second)
	require.ErrorIs(t, <-starterErr, ErrBudgetExhausted)
	lateErr := make(chan error, 1)
	go func() { lateErr <- waker2.Wake(context.Background(), wakeTarget) }()
	require.Eventually(t, func() bool { return len(waker2.lot.slots) == 1 && clk2.activeTimers() >= 3 }, time.Second, 100*time.Microsecond)
	clk2.Advance(250*time.Millisecond, 2250*time.Millisecond)
	require.Eventually(t, func() bool { return resumes.Load() == 2 && clk2.activeTimers() >= 3 }, time.Second, 100*time.Microsecond)
	clk2.Advance(250*time.Millisecond, 2*time.Second)
	require.NoError(t, <-lateErr)
	require.Eventually(t, func() bool { return len(waker2.permits) == 0 }, time.Second, time.Millisecond)
}

func inc(v *atomic.Int32) error { v.Add(1); return nil }

func probeReadyAfter(now, readyAt time.Time) sandbox.SandboxProbe {
	if !now.Before(readyAt) {
		return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseReady}
	}
	return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseWakeable, RuntimeState: 10, CheckpointID: "ckpt-life"}
}

func probeWaiters(w *Waker, key flightKey) int {
	w.probesMu.Lock()
	defer w.probesMu.Unlock()
	if pf := w.probes[key]; pf != nil {
		return pf.waiters
	}
	return 0
}

func TestSimulationContentionSheddingAndPreParkCoalescing(t *testing.T) {
	for iter := range 10 {
		failTerminal := iter%2 == 1
		enteredPoll, releaseFinish := make(chan struct{}), make(chan struct{})
		var once sync.Once
		var finished atomic.Bool
		var resumes atomic.Int32
		waker, err := NewWaker(Config{ParkBudget: 2 * time.Second, ParkMax: 64, RestoreMax: 8, MaxFlightLifetime: 10 * time.Second, RetryInterval: time.Millisecond}, &boundaryLifecycle{
			onResume: func() (sandbox.ResumeOutcome, error) { return sandbox.ResumeAccepted, inc(&resumes) },
			onProbe: func(inFlight bool) (sandbox.SandboxProbe, error) {
				if inFlight {
					once.Do(func() { close(enteredPoll) })
					<-releaseFinish
					finished.Store(true)
				}
				if !finished.Load() {
					return pausedProbe("ckpt-1").probe, nil
				}
				if failTerminal {
					return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseTerminal}, nil
				}
				return readyProbe().probe, nil
			},
		}, nil, AllowAll())
		require.NoError(t, err)
		ownerErr := make(chan error, 1)
		go func() { ownerErr <- waker.Wake(context.Background(), wakeTarget) }()
		<-enteredPoll
		errs := make([]error, 16)
		close(releaseFinish)
		spawnN(len(errs), func(idx int) { errs[idx] = waker.Wake(context.Background(), wakeTarget) })
		for _, e := range append(errs, <-ownerErr) {
			if failTerminal {
				require.ErrorIs(t, e, sandbox.ErrSandboxNotFound)
			} else {
				require.NoError(t, e)
			}
		}
		require.Equal(t, int32(1), resumes.Load())
		require.Eventually(t, func() bool { return len(waker.permits) == 0 }, time.Second, time.Millisecond)
	}
	const parkMax, burst = 8, 200
	before := counterTotal(collectWakeMetrics(t)["ingress.park.shed"])
	holdOwners := make(chan struct{})
	var probes, resumes atomic.Int32
	var shuttingDown atomic.Bool
	waker, err := NewWaker(Config{ParkBudget: 10 * time.Second, ParkMax: parkMax, RestoreMax: parkMax, MaxFlightLifetime: time.Minute, RetryInterval: 10 * time.Millisecond}, &boundaryLifecycle{
		onProbe: func(bool) (sandbox.SandboxProbe, error) {
			if shuttingDown.Load() {
				return readyProbe().probe, nil
			}
			return pausedProbe("ckpt-1").probe, inc(&probes)
		},
		onResume: func() (sandbox.ResumeOutcome, error) {
			_ = inc(&resumes)
			<-holdOwners
			return sandbox.ResumeAccepted, nil
		},
	}, nil, AllowAll())
	require.NoError(t, err)
	ownerCtx, cancelOwners := context.WithCancel(context.Background())
	var ownerWG sync.WaitGroup
	ownerWG.Add(1)
	go func() {
		defer ownerWG.Done()
		spawnN(parkMax, func(idx int) { _ = waker.Wake(ownerCtx, simTarget(fmt.Sprintf("owner-%d", idx))) })
	}()
	require.Eventually(t, func() bool { return len(waker.lot.slots) == parkMax && resumes.Load() == parkMax }, 2*time.Second, time.Millisecond)
	p0, r0 := probes.Load(), resumes.Load()
	spawnN(burst, func(idx int) {
		require.ErrorIs(t, waker.Wake(context.Background(), simTarget(fmt.Sprintf("owner-%d", idx%parkMax))), ErrParkingLotFull)
	})
	require.Equal(t, p0, probes.Load())
	require.Equal(t, r0, resumes.Load())
	require.Equal(t, int64(burst), counterTotal(collectWakeMetrics(t)["ingress.park.shed"])-before)
	shuttingDown.Store(true)
	cancelOwners()
	close(holdOwners)
	ownerWG.Wait()

	const callers = 64
	probeEntered, releaseProbe := make(chan struct{}), make(chan struct{})
	var preParkProbes, sfResumes atomic.Int32
	var probeCtxCanceled atomic.Bool
	sfWaker, err := NewWaker(Config{ParkBudget: 5 * time.Second, ParkMax: 128, RestoreMax: 16, MaxFlightLifetime: time.Minute, RetryInterval: time.Millisecond}, &boundaryLifecycle{
		onProbeCtx: func(ctx context.Context) (sandbox.SandboxProbe, error) {
			if sfResumes.Load() > 0 {
				return readyProbe().probe, nil
			}
			if preParkProbes.Add(1) == 1 {
				close(probeEntered)
				<-releaseProbe
				probeCtxCanceled.Store(ctx.Err() != nil)
			}
			return pausedProbe("ckpt-sf").probe, ctx.Err()
		},
		onResume: func() (sandbox.ResumeOutcome, error) { return sandbox.ResumeAccepted, inc(&sfResumes) },
	}, nil, AllowAll())
	require.NoError(t, err)
	key := flightKey{namespace: wakeTarget.Namespace, sandboxID: wakeTarget.SandboxID}
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() { firstErr <- sfWaker.Wake(firstCtx, wakeTarget) }()
	<-probeEntered
	coDone := make(chan struct{})
	go func() {
		defer close(coDone)
		spawnN(callers-1, func(int) { require.NoError(t, sfWaker.Wake(context.Background(), wakeTarget)) })
	}()
	require.Eventually(t, func() bool { return probeWaiters(sfWaker, key) == callers }, 2*time.Second, 100*time.Microsecond)
	cancelFirst()
	require.ErrorIs(t, <-firstErr, context.Canceled)
	close(releaseProbe)
	<-coDone
	require.False(t, probeCtxCanceled.Load())
	require.Equal(t, int32(1), preParkProbes.Load())
	require.Equal(t, int32(1), sfResumes.Load())

	entered2, aborted2 := make(chan struct{}), make(chan struct{})
	waker3, err := NewWaker(Config{ParkBudget: 5 * time.Second, ParkMax: 16, RestoreMax: 4, MaxFlightLifetime: time.Minute, RetryInterval: time.Millisecond}, &boundaryLifecycle{
		onProbeCtx: func(ctx context.Context) (sandbox.SandboxProbe, error) {
			close(entered2)
			<-ctx.Done()
			close(aborted2)
			return sandbox.SandboxProbe{}, ctx.Err()
		},
	}, nil, AllowAll())
	require.NoError(t, err)
	c1, cancel1 := context.WithCancel(context.Background())
	c2, cancel2 := context.WithCancel(context.Background())
	go func() { _ = waker3.Wake(c1, wakeTarget) }()
	<-entered2
	go func() { _ = waker3.Wake(c2, wakeTarget) }()
	require.Eventually(t, func() bool { return probeWaiters(waker3, key) == 2 }, time.Second, 100*time.Microsecond)
	cancel1()
	cancel2()
	<-aborted2
	require.Eventually(t, func() bool { return len(waker3.lot.slots) == 0 }, time.Second, time.Millisecond)
}

func TestReResumeRevalidatesWakePolicyAndPerKeyCompletionGenerations(t *testing.T) {
	var allow atomic.Bool
	allow.Store(true)
	var resumes, polls atomic.Int32
	repauseReady := make(chan struct{})
	resuming := sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseWakeable, RuntimeState: fastpathv2.RuntimeState_RUNTIME_STATE_RESUMING, CheckpointID: "ckpt-1"}
	policy := &scriptedPolicySource{fn: func(context.Context, int32) bool { return allow.Load() }}
	waker, err := NewWaker(Config{ParkBudget: 20 * time.Millisecond, ParkMax: 16, RestoreMax: 2, MaxFlightLifetime: 5 * time.Second, RetryInterval: 2 * time.Millisecond}, &boundaryLifecycle{
		onResume: func() (sandbox.ResumeOutcome, error) { return sandbox.ResumeAccepted, inc(&resumes) },
		onProbe: func(inFlight bool) (sandbox.SandboxProbe, error) {
			if !inFlight {
				return pausedProbe("ckpt-1").probe, nil
			}
			select {
			case <-repauseReady:
				polls.Add(1)
				return pausedProbe("ckpt-2").probe, nil
			default:
				return resuming, nil
			}
		},
	}, nil, policy)
	require.NoError(t, err)
	require.ErrorIs(t, waker.Wake(context.Background(), wakeTarget), ErrBudgetExhausted)
	require.Equal(t, int32(1), resumes.Load())
	allow.Store(false)
	close(repauseReady)
	require.Eventually(t, func() bool {
		waker.flights.mu.Lock()
		defer waker.flights.mu.Unlock()
		return len(waker.permits) == 0 && len(waker.flights.gens) == 0
	}, time.Second, time.Millisecond)
	require.GreaterOrEqual(t, polls.Load(), int32(1))
	require.Equal(t, int32(1), resumes.Load())
	require.GreaterOrEqual(t, policy.calls.Load(), int32(2))

	waker2, err := NewWaker(Config{ParkBudget: 5 * time.Second, ParkMax: 512, RestoreMax: 32, MaxFlightLifetime: 10 * time.Second, RetryInterval: time.Millisecond}, &scriptedLifecycle{probes: []probeCall{readyProbe()}}, nil, AllowAll())
	require.NoError(t, err)
	pinnedKey := flightKey{namespace: "tenant-a", sandboxID: "sb-pinned"}
	pinnedGen := waker2.flights.pinKey(pinnedKey)
	buildStub := func(k flightKey, id string) func() *flight {
		return func() *flight {
			return &flight{key: k, target: simTarget(id), done: make(chan struct{}), waker: waker2}
		}
	}
	spawnN(300, func(idx int) {
		id := fmt.Sprintf("sb-other-%d", idx)
		f, _ := waker2.flights.getOrCreate(flightKey{namespace: "tenant-a", sandboxID: id}, buildStub(flightKey{namespace: "tenant-a", sandboxID: id}, id))
		f.finish(nil)
	})
	existing, waiter, stale := waker2.flights.lookupOrWatch(pinnedKey, &pinnedGen)
	require.False(t, existing != nil || stale)
	waker2.flights.unwatch(pinnedKey, waiter)
	fSame, _ := waker2.flights.getOrCreate(pinnedKey, buildStub(pinnedKey, "sb-pinned"))
	fSame.finish(nil)
	_, waiter2, stale2 := waker2.flights.lookupOrWatch(pinnedKey, &pinnedGen)
	require.True(t, stale2)
	waker2.flights.unwatch(pinnedKey, waiter2)
	waker2.flights.unpinKey(pinnedKey)
	require.Empty(t, waker2.flights.gens)
}
