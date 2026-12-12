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
	"sync"
	"time"

	slogger "github.com/alibaba/opensandbox/internal/logger"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	oteltrace "go.opentelemetry.io/otel/trace"

	fastpathv2 "github.com/alibaba/opensandbox/ingress/pkg/fastpath/v2"
	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
	"github.com/alibaba/opensandbox/ingress/pkg/telemetry"
)

// errFlightLifetimeExpired marks a flight whose MaxFlightLifetime elapsed.
// Wrapping ErrBudgetExhausted keeps flightOutcome as "timeout" while allowing
// a late joiner with remaining ParkBudget to hand off to a successor flight.
var errFlightLifetimeExpired = fmt.Errorf("%w: max flight lifetime elapsed", ErrBudgetExhausted)

type flightKey struct {
	namespace string
	sandboxID string
}

type keyGen struct {
	gen  uint64
	refs int
}

// flight is the single per-sandbox recovery attempt on this replica. It stays
// joinable in the registry until it reaches a terminal outcome (Ready,
// non-wakeable failure, or MaxFlightLifetime), while each parked caller
// enforces its own independent ParkBudget.
type flight struct {
	key        flightKey
	target     sandbox.EndpointTarget
	epoch      uint64
	started    time.Time
	done       chan struct{}
	err        error
	finished   bool
	finishOnce sync.Once

	waker *Waker
}

func (f *flight) requestID(attempt int) string {
	// Namespace + process-unique prefix + attempt: request dedup on the
	// FastPath side must never replay one caller's outcome to another.
	return fmt.Sprintf("wake-%s-%s-%s-%d-%d",
		f.target.Namespace, f.target.SandboxID, f.waker.processUnique, f.epoch, attempt)
}

// wait blocks until the flight finishes, the caller's context is done, or the
// caller's own park deadline elapses. The flight keeps running in every case.
func (f *flight) wait(ctx context.Context, deadline time.Time) error {
	select {
	case <-f.done:
		return f.err
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	remaining := deadline.Sub(f.waker.clock.Now())
	if remaining <= 0 {
		return ErrBudgetExhausted
	}
	timerCh, stopTimer := f.waker.clock.After(remaining)
	defer stopTimer()
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		// The client is gone; distinct from budget exhaustion.
		return ctx.Err()
	case <-timerCh:
		select {
		case <-f.done:
			return f.err
		default:
			return ErrBudgetExhausted
		}
	}
}

// finish records the terminal outcome and atomically detaches the flight from
// the registry before waking waiters so later requests never join a finished
// flight.
func (f *flight) finish(err error) {
	f.finishOnce.Do(func() {
		r := &f.waker.flights
		r.mu.Lock()
		f.err = err
		f.finished = true
		if current, ok := r.flights[f.key]; ok && current == f {
			delete(r.flights, f.key)
		}
		if g := r.gens[f.key]; g != nil {
			if g.refs > 0 || r.waiters[f.key] != nil {
				g.gen++
			} else if r.active(f.key) == nil {
				delete(r.gens, f.key)
			}
		}
		close(f.done)
		r.mu.Unlock()
	})
}

// run executes the resume flight to a terminal outcome on a background
// context: never canceled by budget, disconnect, or slot release, so the
// permit it holds bounds actual restores. MaxFlightLifetime caps the whole
// phase so a stuck restore frees its permit instead of holding it forever.
func (f *flight) run(parentCtx context.Context, initialProbe sandbox.SandboxProbe) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, span := otel.Tracer(telemetry.TracerName).Start(
		parentCtx,
		"ingress.wake.flight",
		oteltrace.WithSpanKind(oteltrace.SpanKindInternal),
		oteltrace.WithAttributes(
			attribute.String("fast_sandbox.namespace", f.target.Namespace),
			attribute.String("fast_sandbox.sandbox_name", f.target.SandboxID),
			attribute.Int64("wake.epoch", int64(f.epoch)),
		),
	)
	defer func() {
		f.finish(errFlightLifetimeExpired)
		outcome := flightOutcome(f.err)
		span.SetAttributes(attribute.String("wake.outcome", outcome))
		if f.err != nil {
			span.RecordError(f.err)
			span.SetStatus(otelcodes.Error, f.err.Error())
		}
		span.End()
		elapsed := f.waker.clock.Now().Sub(f.started)
		telemetry.RecordWakeDuration(outcome, elapsed)
		logFor(f.target).With(
			slogger.Field{Key: fieldEpoch, Value: f.epoch},
			slogger.Field{Key: "outcome", Value: outcome},
			slogger.Field{Key: "waited_seconds", Value: elapsed.Seconds()},
		).Infof("wake flight finished")
		f.waker.releasePermit()
		telemetry.RecordRestoreDelta(-1)
	}()

	ctx, cancel := f.waker.clock.WithTimeout(ctx, f.waker.cfg.MaxFlightLifetime)
	defer cancel()
	w := f.waker
	backoff := newBackoff(w.cfg)
	pausing := initialProbe.RuntimeState == fastpathv2.RuntimeState_RUNTIME_STATE_PAUSING
	checkpointID := initialProbe.CheckpointID
	if pausing {
		checkpointID = ""
	}

	attempt := 0
	for {
		if ctx.Err() != nil {
			f.finish(errFlightLifetimeExpired)
			return
		}
		if !f.establishResume(ctx, backoff, &checkpointID, &pausing, &attempt) {
			return
		}
		backoff = newBackoff(w.cfg)
		if !f.pollUntilReady(ctx, backoff, &checkpointID, &pausing) {
			return
		}
		allowed, expired := f.wakeAllowed(ctx)
		if expired {
			f.finish(errFlightLifetimeExpired)
			return
		}
		if !allowed {
			logFor(f.target).With(
				slogger.Field{Key: fieldEpoch, Value: f.epoch},
				slogger.Field{Key: "checkpoint_id", Value: checkpointID},
			).Infof("wake denied before re-resume: paused sandbox has no wake-on-access policy")
			f.finish(fmt.Errorf("%w: sandbox is paused without a wake-on-access policy", sandbox.ErrSandboxNotReady))
			return
		}
		logFor(f.target).With(
			slogger.Field{Key: fieldEpoch, Value: f.epoch},
			slogger.Field{Key: "checkpoint_id", Value: checkpointID},
		).Infof("sandbox re-paused during wake poll, re-establishing resume")
		backoff = newBackoff(w.cfg)
	}
}

func (f *flight) wakeAllowed(ctx context.Context) (allowed, expired bool) {
	if ctx.Err() != nil {
		return false, true
	}
	resCh := make(chan bool, 1)
	go func() {
		resCh <- f.waker.policy.WakeAllowed(ctx, f.target.Namespace, f.target.SandboxID)
	}()
	select {
	case ok := <-resCh:
		return ok, !ok && ctx.Err() != nil
	case <-ctx.Done():
		return false, true
	}
}

func flightOutcome(err error) string {
	switch {
	case err == nil:
		return "ready"
	case errors.Is(err, ErrBudgetExhausted), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, sandbox.ErrSandboxNotFound):
		return "not_found"
	default:
		return "error"
	}
}

// establishResume submits the resume intent, restarting on the checkpoint
// fence until it is accepted, joined, or the flight ends. It reports false
// when the flight finished without reaching the poll phase.
func (f *flight) establishResume(ctx context.Context, backoff *backoff, checkpointID *string, pausing *bool, attempt *int) bool {
	w := f.waker
	for {
		*attempt++
		requestID := f.requestID(*attempt)
		outcome, err := w.lifecycle.ResumeSandbox(ctx, f.target, *checkpointID, requestID)

		// With an empty fence, "not paused" may also mean the pause is
		// still in progress — joining a resume that does not exist would
		// spin parked requests until the budget. Re-probe instead.
		needsReprobe := outcome == sandbox.ResumeConflict ||
			(outcome == sandbox.ResumeAlreadyRunning && *checkpointID == "")

		if err == nil && !needsReprobe {
			logFor(f.target).With(
				slogger.Field{Key: fieldEpoch, Value: f.epoch},
				slogger.Field{Key: "attempt", Value: *attempt},
				slogger.Field{Key: "request_id", Value: requestID},
			).Infof("ResumeSandbox accepted")
			return true
		}
		if needsReprobe {
			logFor(f.target).With(
				slogger.Field{Key: fieldEpoch, Value: f.epoch},
				slogger.Field{Key: "attempt", Value: *attempt},
			).Warnf("resume fence conflict or ambiguous join, re-probing")
		}
		if err != nil {
			switch {
			case errors.Is(err, sandbox.ErrSandboxNotFound),
				errors.Is(err, sandbox.ErrSandboxLifecycleRejected):
				// Nothing a retry within the budget can fix.
				f.finish(err)
				return false
			default:
				// Transient RPC failure: retry within the flight lifetime.
			}
		} else {
			// Fence conflict or ambiguous join: re-probe and restart with
			// the fresh checkpoint; a sandbox that is no longer wakeable
			// resolves the flight from its current phase.
			probe, probeErr := w.lifecycle.ProbeSandbox(ctx, f.target)
			switch {
			case probeErr == nil && probe.Phase != sandbox.SandboxPhaseWakeable:
				f.finish(phaseOutcome(probe.Phase))
				return false
			case probeErr == nil && probe.RuntimeState == fastpathv2.RuntimeState_RUNTIME_STATE_RESUMING:
				*checkpointID = probe.CheckpointID
				*pausing = false
				return true
			case probeErr == nil:
				*pausing = probe.RuntimeState == fastpathv2.RuntimeState_RUNTIME_STATE_PAUSING
				if *pausing {
					*checkpointID = ""
				} else {
					*checkpointID = probe.CheckpointID
				}
			case errors.Is(probeErr, sandbox.ErrSandboxNotFound),
				errors.Is(probeErr, sandbox.ErrSandboxLifecycleRejected):
				f.finish(probeErr)
				return false
			default:
				// Transient: retry the resume with the previous checkpoint;
				// the fence fires again and the re-probe repeats.
			}
		}
		if !sleepBackoff(ctx, w.clock, backoff) {
			f.finish(errFlightLifetimeExpired)
			return false
		}
	}
}

// pollUntilReady polls until Ready or terminal; the park budget bounds the
// waiters, never this loop. It reports true when an unobserved Ready -> pause
// transition is detected so run re-submits ResumeSandbox instead of polling a
// newly paused sandbox until MaxFlightLifetime.
func (f *flight) pollUntilReady(ctx context.Context, backoff *backoff, checkpointID *string, pausing *bool) bool {
	w := f.waker
	sawProgress := false
	for {
		probe, err := w.lifecycle.ProbeSandbox(ctx, f.target)
		switch {
		case err == nil:
			done, reResume := f.handlePollProbe(probe, checkpointID, pausing, &sawProgress)
			if done || reResume {
				return reResume
			}
		case errors.Is(err, sandbox.ErrSandboxNotFound), errors.Is(err, sandbox.ErrSandboxLifecycleRejected):
			f.finish(err)
			return false
		}
		if !sleepBackoff(ctx, w.clock, backoff) {
			f.finish(errFlightLifetimeExpired)
			return false
		}
	}
}

func (f *flight) handlePollProbe(probe sandbox.SandboxProbe, checkpointID *string, pausing, sawProgress *bool) (done, reResume bool) {
	switch probe.Phase {
	case sandbox.SandboxPhaseReady:
		if f.waker.activity != nil {
			f.waker.activity.Record(f.target.Namespace, f.target.SandboxID)
		}
		f.finish(nil)
		return true, false
	case sandbox.SandboxPhaseTerminal:
		f.finish(fmt.Errorf("%w: sandbox became terminal while resuming", sandbox.ErrSandboxNotFound))
		return true, false
	case sandbox.SandboxPhaseNotReady:
		if probe.RuntimeState == fastpathv2.RuntimeState_RUNTIME_STATE_READY {
			*sawProgress = true
		}
		return false, false
	case sandbox.SandboxPhaseWakeable:
		if probe.RuntimeState == fastpathv2.RuntimeState_RUNTIME_STATE_RESUMING {
			*sawProgress = true
			*pausing = false
			if probe.CheckpointID != "" {
				*checkpointID = probe.CheckpointID
			}
			return false, false
		}
		if !needsReResume(probe, *checkpointID, *pausing, *sawProgress) {
			return false, false
		}
		*pausing = probe.RuntimeState == fastpathv2.RuntimeState_RUNTIME_STATE_PAUSING
		if *pausing {
			*checkpointID = ""
		} else {
			*checkpointID = probe.CheckpointID
		}
		return false, true
	default:
		return false, false
	}
}

func needsReResume(probe sandbox.SandboxProbe, resumedCheckpointID string, resumedPausing, sawProgress bool) bool {
	if probe.RuntimeState == fastpathv2.RuntimeState_RUNTIME_STATE_RESUMING {
		return false
	}
	if probe.RuntimeState == fastpathv2.RuntimeState_RUNTIME_STATE_PAUSING {
		return !resumedPausing || sawProgress
	}
	if resumedPausing {
		return probe.RuntimeState == fastpathv2.RuntimeState_RUNTIME_STATE_PAUSED || probe.CheckpointID != ""
	}
	if probe.CheckpointID != "" && probe.CheckpointID != resumedCheckpointID {
		return true
	}
	return sawProgress && probe.RuntimeState == fastpathv2.RuntimeState_RUNTIME_STATE_PAUSED
}

func phaseOutcome(phase sandbox.SandboxPhase) error {
	switch phase {
	case sandbox.SandboxPhaseReady:
		return nil
	case sandbox.SandboxPhaseTerminal:
		return fmt.Errorf("%w: sandbox is stopped or expired", sandbox.ErrSandboxNotFound)
	default:
		return fmt.Errorf("%w: sandbox runtime is %s", sandbox.ErrSandboxNotReady, phase)
	}
}

type flightWaiter struct {
	ch   chan struct{}
	refs int
}

// flightRegistry is the per-replica singleflight registry keyed by
// (namespace, sandbox_id). Cross-replica duplicates are harmless:
// ResumeSandbox is an idempotent CAS patch, executed once by the controller.
type flightRegistry struct {
	mu      sync.Mutex
	flights map[flightKey]*flight
	waiters map[flightKey]*flightWaiter
	gens    map[flightKey]*keyGen
}

func (r *flightRegistry) pinKey(key flightKey) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gens == nil {
		r.gens = make(map[flightKey]*keyGen)
	}
	g := r.gens[key]
	if g == nil {
		g = &keyGen{}
		r.gens[key] = g
	}
	g.refs++
	return g.gen
}

func (r *flightRegistry) unpinKey(key flightKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g := r.gens[key]
	if g == nil {
		return
	}
	g.refs--
	if g.refs <= 0 && r.active(key) == nil && r.waiters[key] == nil {
		delete(r.gens, key)
	}
}

func (r *flightRegistry) currentGenLocked(key flightKey) uint64 {
	if g := r.gens[key]; g != nil {
		return g.gen
	}
	return 0
}

// lookup returns the active flight that may absorb a new arrival, or nil.
func (r *flightRegistry) lookup(key flightKey) *flight {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active(key)
}

func (r *flightRegistry) lookupOrWatch(key flightKey, probeGen *uint64) (*flight, *flightWaiter, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing := r.active(key); existing != nil {
		return existing, nil, false
	}
	if probeGen != nil && r.currentGenLocked(key) != *probeGen {
		return nil, nil, true
	}
	if r.waiters == nil {
		r.waiters = make(map[flightKey]*flightWaiter)
	}
	w := r.waiters[key]
	if w == nil {
		w = &flightWaiter{ch: make(chan struct{})}
		r.waiters[key] = w
	}
	w.refs++
	return nil, w, false
}

func (r *flightRegistry) unwatch(key flightKey, w *flightWaiter) {
	if w == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	w.refs--
	if w.refs <= 0 && r.waiters[key] == w {
		delete(r.waiters, key)
		if g := r.gens[key]; g != nil && g.refs <= 0 && r.active(key) == nil {
			delete(r.gens, key)
		}
	}
}

func (r *flightRegistry) getOrCreate(key flightKey, build func() *flight) (*flight, bool) {
	f, joined, _ := r.getOrCreateFenced(key, nil, build)
	return f, joined
}

func (r *flightRegistry) getOrCreateFenced(key flightKey, probeGen *uint64, build func() *flight) (*flight, bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing := r.active(key); existing != nil {
		return existing, true, false
	}
	if probeGen != nil && r.currentGenLocked(key) != *probeGen {
		return nil, false, true
	}
	f := build()
	r.flights[key] = f
	if w := r.waiters[key]; w != nil {
		delete(r.waiters, key)
		close(w.ch)
	}
	return f, false, false
}

// active returns the flight for key while it has not reached a terminal state.
// Callers must hold r.mu.
func (r *flightRegistry) active(key flightKey) *flight {
	if existing, ok := r.flights[key]; ok && !existing.finished {
		return existing
	}
	return nil
}
