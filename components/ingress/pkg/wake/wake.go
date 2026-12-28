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

// Package wake coordinates bounded request parking and per-sandbox resume flights.
package wake

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	slogger "github.com/alibaba/opensandbox/internal/logger"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
	"github.com/alibaba/opensandbox/ingress/pkg/telemetry"
)

var (
	// ErrBudgetExhausted means the park budget elapsed before the restore
	// converged; the resume continues, only the wait ends.
	ErrBudgetExhausted = errors.New("wake park budget exhausted")

	// ErrParkingLotFull means the replica's park bound is reached; the
	// request is shed before any ResumeSandbox is issued.
	ErrParkingLotFull = errors.New("wake parking lot full")

	// ErrSandboxNotWakeable marks readiness errors on sandboxes that were never paused.
	ErrSandboxNotWakeable = errors.New("sandbox is not in a wakeable state")
)

const (
	DefaultParkBudget     = 5 * time.Second
	DefaultConvergeBudget = 2 * time.Second
	DefaultParkMax        = 1024
	DefaultRestoreMax     = 256
	DefaultFlightLifetime = 5 * time.Minute
	DefaultRetryInterval  = 50 * time.Millisecond
	DefaultRetryFactor    = 1.3
	DefaultRetryJitter    = 0.1
)

// Config bounds the wake path; it maps onto the --wake-* flags.
type Config struct {
	// ParkBudget is the per-flight wait budget; late joiners share what is
	// left of it.
	ParkBudget time.Duration
	// ParkMax bounds concurrently parked requests per replica.
	ParkMax int
	// RestoreMax bounds concurrent resume flights (permits are held to
	// flight terminal). Must not exceed ParkMax.
	RestoreMax int
	// MaxFlightLifetime bounds one flight's establish+poll phase; a stuck
	// restore releases its permit at expiry instead of holding it forever.
	MaxFlightLifetime time.Duration
	// RetryInterval is the first poll interval, grown by RetryFactor with
	// up to RetryJitter relative jitter.
	RetryInterval time.Duration
	RetryFactor   float64
	RetryJitter   float64
}

// Lifecycle is the fast-sandbox control surface the wake path needs,
// satisfied by sandbox.FastSandboxProvider.
type Lifecycle interface {
	ProbeSandbox(ctx context.Context, target sandbox.EndpointTarget) (sandbox.SandboxProbe, error)
	ResumeSandbox(ctx context.Context, target sandbox.EndpointTarget, expectedCheckpointID, requestID string) (sandbox.ResumeOutcome, error)
}

// ActivityWriter records a last-activity observation; flights write one on
// Ready so the post-resume idle window starts cleanly.
type ActivityWriter interface {
	Record(namespace, sandboxID string)
}

// PolicySource answers the per-sandbox wake gate; must fail safe — every
// error resolves to false.
type PolicySource interface {
	WakeAllowed(ctx context.Context, namespace, sandboxID string) bool
}

// AllowAll permits every sandbox; for tests and callers that gate elsewhere.
func AllowAll() PolicySource { return allowAllPolicy{} }

type allowAllPolicy struct{}

func (allowAllPolicy) WakeAllowed(context.Context, string, string) bool { return true }

// Logger defaults to stderr and is replaced by the process-wide
// "opensandbox.ingress" logger at startup.
var Logger = slogger.MustNew(slogger.Config{Level: "info"})

// Waker is the per-replica wake orchestrator, safe for concurrent use.
type Waker struct {
	cfg        Config
	lifecycle  Lifecycle
	activity   ActivityWriter
	policy     PolicySource
	lot        *parkingLot
	permits    chan struct{}
	flights    flightRegistry
	convergeMu sync.Mutex
	converging map[flightKey]*convergeCall
	epoch      atomic.Uint64
	// processUnique keeps request_ids collision-free across replicas; the
	// epoch counter alone is process-local.
	processUnique string
	now           func() time.Time
}

func logFor(target sandbox.EndpointTarget) slogger.Logger {
	return Logger.With(
		slogger.Field{Key: "namespace", Value: target.Namespace},
		slogger.Field{Key: "sandbox_id", Value: target.SandboxID},
	)
}

func NewWaker(cfg Config, lifecycle Lifecycle, activity ActivityWriter, policy PolicySource) (*Waker, error) {
	if lifecycle == nil {
		return nil, errors.New("wake: lifecycle client is required")
	}
	if policy == nil {
		// No policy source means no sandbox is opted in: deny everything.
		policy = denyAllPolicy{}
	}
	unique := make([]byte, 8)
	if _, err := cryptorand.Read(unique); err != nil {
		return nil, fmt.Errorf("wake: generate process-unique request id prefix: %w", err)
	}
	if cfg.ParkBudget <= 0 {
		cfg.ParkBudget = DefaultParkBudget
	}
	if cfg.ParkMax <= 0 {
		cfg.ParkMax = DefaultParkMax
	}
	if cfg.RestoreMax <= 0 {
		cfg.RestoreMax = DefaultRestoreMax
	}
	// An unset RestoreMax defers to an explicit smaller park bound instead
	// of failing startup; an explicitly conflicting pair is still an error.
	if cfg.RestoreMax == DefaultRestoreMax && cfg.RestoreMax > cfg.ParkMax {
		cfg.RestoreMax = cfg.ParkMax
	}
	if cfg.RestoreMax > cfg.ParkMax {
		return nil, fmt.Errorf("wake: restore permits (%d) cannot exceed the parking lot capacity (%d)", cfg.RestoreMax, cfg.ParkMax)
	}
	if cfg.MaxFlightLifetime <= 0 {
		cfg.MaxFlightLifetime = DefaultFlightLifetime
	}
	// Waiters must give up before their flight does: a flight that outlives
	// its own lifetime finishes with a context error, which the proxy cannot
	// tell apart from a client disconnect.
	if cfg.ParkBudget >= cfg.MaxFlightLifetime {
		return nil, fmt.Errorf("wake: park budget (%v) must be shorter than the max flight lifetime (%v)", cfg.ParkBudget, cfg.MaxFlightLifetime)
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = DefaultRetryInterval
	}
	if math.IsNaN(cfg.RetryFactor) || math.IsInf(cfg.RetryFactor, 0) {
		return nil, errors.New("wake: retry factor must be finite")
	}
	if cfg.RetryFactor <= 1 {
		cfg.RetryFactor = DefaultRetryFactor
	}
	if math.IsNaN(cfg.RetryJitter) || math.IsInf(cfg.RetryJitter, 0) {
		return nil, errors.New("wake: retry jitter must be finite")
	}
	if cfg.RetryJitter < 0 {
		cfg.RetryJitter = DefaultRetryJitter
	}
	return &Waker{
		cfg:           cfg,
		lifecycle:     lifecycle,
		activity:      activity,
		policy:        policy,
		lot:           newParkingLot(cfg.ParkMax),
		permits:       make(chan struct{}, cfg.RestoreMax),
		flights:       flightRegistry{flights: make(map[flightKey]*flight)},
		converging:    make(map[flightKey]*convergeCall),
		processUnique: hex.EncodeToString(unique),
		now:           time.Now,
	}, nil
}

// denyAllPolicy is the nil-PolicySource default.
type denyAllPolicy struct{}

func (denyAllPolicy) WakeAllowed(context.Context, string, string) bool { return false }

// Wake probes the target sandbox and, when paused, parks the caller until
// the restore converges or the budget elapses. A nil return means the
// sandbox is ready to serve: re-resolve the route and forward. Error
// mapping happens at the call site: ErrSandboxNotFound -> 404,
// ErrBudgetExhausted / ErrParkingLotFull -> 503 + Retry-After, else the
// usual not-ready handling.
func (w *Waker) Wake(ctx context.Context, target sandbox.EndpointTarget) (err error) {
	return w.WakeWithAuth(ctx, target, nil)
}

// WakeWithAuth probes the target sandbox, runs an optional authorization check
// on the probe before waiting or resuming, and parks the caller when paused.
func (w *Waker) WakeWithAuth(ctx context.Context, target sandbox.EndpointTarget, authorize func(sandbox.SandboxProbe) error) (err error) {
	probe, joined, err := w.joinConverging(ctx, target, authorize)
	if !joined {
		probe, err = w.lifecycle.ProbeSandbox(ctx, target)
	}
	if err != nil {
		if errors.Is(err, sandbox.ErrSandboxNotReady) {
			return &notWakeableError{err: err}
		}
		return err
	}
	if !joined && authorize != nil {
		if authErr := authorize(probe); authErr != nil {
			return authErr
		}
	}
	if !joined && probe.Phase == sandbox.SandboxPhaseConverging {
		probe, _, err = w.waitConverging(ctx, target, probe, false)
		if err != nil {
			if errors.Is(err, sandbox.ErrSandboxNotReady) {
				return &notWakeableError{err: err}
			}
			return err
		}
	}
	switch probe.Phase {
	case sandbox.SandboxPhaseReady:
		return nil
	case sandbox.SandboxPhaseTerminal:
		return fmt.Errorf("%w: sandbox is stopped or expired", sandbox.ErrSandboxNotFound)
	case sandbox.SandboxPhaseNotReady, sandbox.SandboxPhaseConverging:
		return &notWakeableError{err: probe.NotReadyError()}
	case sandbox.SandboxPhaseWakeable:
	}

	// Opt-in gate: no policy keeps today's permanent 503. Runs before
	// admission so denial consumes no slot and no permit.
	if !w.policy.WakeAllowed(ctx, target.Namespace, target.SandboxID) {
		logFor(target).Debugf("wake denied: paused sandbox has no wake-on-access policy")
		return fmt.Errorf("%w: sandbox is paused without a wake-on-access policy", sandbox.ErrSandboxNotReady)
	}

	// Admission precedes flight creation.
	if !w.lot.tryAcquire() {
		telemetry.RecordParkShed()
		logFor(target).Debugf("wake shed: parking lot full")
		return ErrParkingLotFull
	}
	start := w.now()
	telemetry.RecordParkDelta(1)
	defer func() {
		w.lot.release()
		telemetry.RecordParkDelta(-1)
		telemetry.RecordParkWait(parkOutcome(err), w.now().Sub(start))
	}()

	// The request's own budget bounds the permit queue and the wait together.
	deadline := start.Add(w.cfg.ParkBudget)
	flight, joined, err := w.acquireFlight(ctx, target, probe.CheckpointID, deadline)
	if err != nil {
		return err
	}
	if joined {
		logFor(target).Debugf("wake flight joined")
	} else {
		logFor(target).With(
			slogger.Field{Key: "checkpoint_id", Value: probe.CheckpointID},
			slogger.Field{Key: "epoch", Value: flight.epoch},
		).Infof("wake flight started")
	}

	return flight.wait(ctx, deadline)
}

// acquireFlight returns the active flight, creating it under a restore
// permit when none is running; a queued starter is bounded by its own
// deadline, and joiners take no permit.
func (w *Waker) acquireFlight(ctx context.Context, target sandbox.EndpointTarget, checkpointID string, deadline time.Time) (*flight, bool, error) {
	key := flightKey{namespace: target.Namespace, sandboxID: target.SandboxID}
	if existing := w.flights.lookup(key); existing != nil {
		return existing, true, nil
	}

	timer := time.NewTimer(deadline.Sub(w.now()))
	defer timer.Stop()
	// Re-check the registry while queued: with permits saturated (the very
	// case they exist for), a joinable flight may appear at any moment and
	// joining it beats queueing for a spare permit.
	recheck := time.NewTicker(w.cfg.RetryInterval)
	defer recheck.Stop()

	for {
		select {
		case w.permits <- struct{}{}:
			// Another starter may have won while we queued; join and hand back.
			w.flights.mu.Lock()
			if existing := w.flights.active(key); existing != nil {
				w.flights.mu.Unlock()
				w.releasePermit()
				return existing, true, nil
			}
			f := &flight{
				key:      key,
				target:   target,
				epoch:    w.epoch.Add(1),
				deadline: w.now().Add(w.cfg.ParkBudget),
				started:  w.now(),
				done:     make(chan struct{}),
				waker:    w,
			}
			w.flights.flights[key] = f
			w.flights.mu.Unlock()
			telemetry.RecordRestoreDelta(1)
			// Detach cancellation from the caller while inheriting its trace
			// context so budget exhaustion or disconnect never cancels the
			// resume, and FastPath ResumeSandbox/GetSandbox stay on one trace.
			traceCtx := oteltrace.ContextWithSpanContext(context.Background(), oteltrace.SpanContextFromContext(ctx))
			go f.run(traceCtx, checkpointID)
			return f, false, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-timer.C:
			return nil, false, ErrBudgetExhausted
		case <-recheck.C:
			if existing := w.flights.lookup(key); existing != nil {
				return existing, true, nil
			}
		}
	}
}

// releasePermit hands one permit back; a double release cannot over-credit.
func (w *Waker) releasePermit() {
	select {
	case <-w.permits:
	default:
	}
}

func parkOutcome(waitErr error) string {
	switch {
	case waitErr == nil:
		return "served"
	case errors.Is(waitErr, ErrBudgetExhausted):
		return "budget_exhausted"
	case errors.Is(waitErr, context.Canceled), errors.Is(waitErr, context.DeadlineExceeded):
		return "canceled"
	default:
		return "error"
	}
}

type notWakeableError struct{ err error }

func (e *notWakeableError) Error() string        { return e.err.Error() }
func (e *notWakeableError) Unwrap() error        { return e.err }
func (e *notWakeableError) Is(target error) bool { return target == ErrSandboxNotWakeable }

type convergeCall struct {
	done         chan struct{}
	cancel       context.CancelFunc
	waiters      int
	closed       bool
	initialProbe sandbox.SandboxProbe
	probe        sandbox.SandboxProbe
	err          error
}

func (w *Waker) joinConverging(ctx context.Context, target sandbox.EndpointTarget, authorize func(sandbox.SandboxProbe) error) (sandbox.SandboxProbe, bool, error) {
	key := flightKey{namespace: target.Namespace, sandboxID: target.SandboxID}
	w.convergeMu.Lock()
	call := w.converging[key]
	active := call != nil && !call.closed
	var initial sandbox.SandboxProbe
	if active {
		initial = call.initialProbe
	}
	w.convergeMu.Unlock()
	if !active {
		return sandbox.SandboxProbe{}, false, nil
	}
	// Authorize against the flight's initial probe before acquiring a parkingLot
	// slot so unauthenticated request floods cannot exhaust ParkMax.
	if authorize != nil {
		if authErr := authorize(initial); authErr != nil {
			return sandbox.SandboxProbe{}, true, authErr
		}
	}
	return w.waitConverging(ctx, target, sandbox.SandboxProbe{}, true)
}

func (w *Waker) waitConverging(ctx context.Context, target sandbox.EndpointTarget, initial sandbox.SandboxProbe, joinOnly bool) (sandbox.SandboxProbe, bool, error) {
	if !w.lot.tryAcquire() {
		telemetry.RecordParkShed()
		return initial, true, &notWakeableError{err: ErrParkingLotFull}
	}
	telemetry.RecordParkDelta(1)
	defer func() {
		w.lot.release()
		telemetry.RecordParkDelta(-1)
	}()

	key := flightKey{namespace: target.Namespace, sandboxID: target.SandboxID}
	w.convergeMu.Lock()
	call := w.converging[key]
	if call != nil && !call.closed {
		call.waiters++
		w.convergeMu.Unlock()
	} else if joinOnly {
		w.convergeMu.Unlock()
		return sandbox.SandboxProbe{}, false, nil
	} else {
		traceCtx := oteltrace.ContextWithSpanContext(context.Background(), oteltrace.SpanContextFromContext(ctx))
		pollCtx, cancel := context.WithTimeout(traceCtx, min(w.cfg.ParkBudget, DefaultConvergeBudget))
		call = &convergeCall{done: make(chan struct{}), cancel: cancel, waiters: 1, initialProbe: initial, probe: initial}
		w.converging[key] = call
		w.convergeMu.Unlock()
		go w.pollConverging(pollCtx, key, target, call)
	}

	select {
	case <-call.done:
		return call.probe, true, call.err
	case <-ctx.Done():
		var stop bool
		w.convergeMu.Lock()
		call.waiters--
		if call.waiters == 0 && !call.closed {
			stop = true
			if w.converging[key] == call {
				delete(w.converging, key)
			}
		}
		w.convergeMu.Unlock()
		if stop {
			call.cancel()
		}
		return initial, true, ctx.Err()
	}
}

func (w *Waker) pollConverging(waitCtx context.Context, key flightKey, target sandbox.EndpointTarget, call *convergeCall) {
	defer call.cancel()
	probe := call.probe
	var callErr error
	defer func() {
		w.convergeMu.Lock()
		call.probe = probe
		call.err = callErr
		call.closed = true
		if w.converging[key] == call {
			delete(w.converging, key)
		}
		w.convergeMu.Unlock()
		close(call.done)
	}()
	backoff := newBackoff(w.cfg)
	for probe.Phase == sandbox.SandboxPhaseConverging {
		if !sleepBackoff(waitCtx, backoff) {
			callErr = &notWakeableError{err: probe.NotReadyError()}
			return
		}
		next, err := w.lifecycle.ProbeSandbox(waitCtx, target)
		if err == nil {
			probe = next
		} else if errors.Is(err, sandbox.ErrSandboxNotFound) || errors.Is(err, sandbox.ErrSandboxLifecycleRejected) {
			callErr = err
			return
		}
	}
}
