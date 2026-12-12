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

	// ErrParkingLotFull means the replica's wake admission bound (ParkMax)
	// is reached; the request is shed before any FastPath lifecycle or
	// policy RPC is issued.
	ErrParkingLotFull = errors.New("wake parking lot full")
)

const (
	DefaultParkBudget     = 5 * time.Second
	DefaultParkMax        = 1024
	DefaultRestoreMax     = 256
	DefaultFlightLifetime = 5 * time.Minute
	DefaultRetryInterval  = 50 * time.Millisecond
	DefaultRetryFactor    = 1.3
	DefaultRetryJitter    = 0.1

	fieldEpoch = "epoch"
)

// Config bounds the wake path; it maps onto the --wake-* flags.
type Config struct {
	// ParkBudget is the per-request wait budget across permit queueing and
	// flight waiting; an active recovery flight outlives individual budgets.
	ParkBudget time.Duration
	// ParkMax bounds concurrent wake-path admissions per replica across
	// pre-park lifecycle probes, idle-policy gate reads, permit queueing,
	// and flight waiting.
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

type probeFlight struct {
	done       chan struct{}
	cancel     context.CancelFunc
	waiters    int
	doneClosed bool
	gen        uint64
	probe      sandbox.SandboxProbe
	err        error
}

// Waker is the per-replica wake orchestrator, safe for concurrent use.
type Waker struct {
	cfg       Config
	lifecycle Lifecycle
	activity  ActivityWriter
	policy    PolicySource
	lot       *parkingLot
	permits   chan struct{}
	flights   flightRegistry
	probesMu  sync.Mutex
	probes    map[flightKey]*probeFlight
	epoch     atomic.Uint64
	// processUnique keeps request_ids collision-free across replicas; the
	// epoch counter alone is process-local.
	processUnique string
	clock         wakeClock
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
	// Waiters must give up before a fresh flight's lifetime elapses.
	if cfg.ParkBudget >= cfg.MaxFlightLifetime {
		return nil, fmt.Errorf("wake: park budget (%v) must be shorter than the max flight lifetime (%v)", cfg.ParkBudget, cfg.MaxFlightLifetime)
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = DefaultRetryInterval
	}
	if cfg.RetryFactor <= 1 {
		cfg.RetryFactor = DefaultRetryFactor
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
		flights:       flightRegistry{flights: make(map[flightKey]*flight), waiters: make(map[flightKey]*flightWaiter)},
		probes:        make(map[flightKey]*probeFlight),
		processUnique: hex.EncodeToString(unique),
		clock:         realClock{},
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
	// Wake-lot admission bounds concurrent wake-path entries before active-flight
	// lookup, GetSandbox probing, or policy reads so a burst on a saturated
	// replica sheds cleanly without issuing control-plane RPCs. Non-parked
	// classifications (ready/terminal/not-ready/policy-denied) release their
	// admission slot on return without incrementing ingress.park.active.
	if !w.lot.tryAcquire() {
		telemetry.RecordParkShed()
		logFor(target).Debugf("wake shed: parking lot full")
		return ErrParkingLotFull
	}
	parked := false
	var start time.Time
	defer func() {
		w.lot.release()
		if parked {
			telemetry.RecordParkDelta(-1)
			telemetry.RecordParkWait(parkOutcome(err), w.clock.Now().Sub(start))
		}
	}()

	key := flightKey{namespace: target.Namespace, sandboxID: target.SandboxID}
	w.flights.pinKey(key)
	defer w.flights.unpinKey(key)
	if existing := w.flights.lookup(key); existing != nil {
		start = w.clock.Now()
		parked = true
		telemetry.RecordParkDelta(1)
		deadline := start.Add(w.cfg.ParkBudget)
		logFor(target).Debugf("wake flight joined")
		return w.waitOrSuccessor(ctx, target, existing, deadline)
	}

	probe, probeGen, err := w.probeSingleflight(ctx, target)
	if err != nil {
		return err
	}
	if nonWakeErr, done := classifyPreParkProbe(probe); done {
		return nonWakeErr
	}

	// Opt-in gate: no policy keeps today's permanent 503. Non-parked denials
	// release the admission slot on return without recording park metrics.
	if !w.policy.WakeAllowed(ctx, target.Namespace, target.SandboxID) {
		logFor(target).Debugf("wake denied: paused sandbox has no wake-on-access policy")
		return fmt.Errorf("%w: sandbox is paused without a wake-on-access policy", sandbox.ErrSandboxNotReady)
	}

	start = w.clock.Now()
	parked = true
	telemetry.RecordParkDelta(1)
	deadline := start.Add(w.cfg.ParkBudget)
	return w.parkAndAwait(ctx, target, probe, probeGen, deadline)
}

func classifyPreParkProbe(probe sandbox.SandboxProbe) (error, bool) {
	switch probe.Phase {
	case sandbox.SandboxPhaseReady:
		return nil, true
	case sandbox.SandboxPhaseTerminal:
		return fmt.Errorf("%w: sandbox is stopped or expired", sandbox.ErrSandboxNotFound), true
	case sandbox.SandboxPhaseNotReady:
		return fmt.Errorf("%w: sandbox runtime is %s", sandbox.ErrSandboxNotReady, probe.RuntimeState), true
	default:
		return nil, false
	}
}

func (w *Waker) parkAndAwait(ctx context.Context, target sandbox.EndpointTarget, probe sandbox.SandboxProbe, probeGen uint64, deadline time.Time) error {
	for {
		f, joined, stale, err := w.acquireFlightFenced(ctx, target, probe, &probeGen, deadline)
		if err != nil {
			return err
		}
		if stale {
			nextProbe, nextGen, done, probeErr := w.reprobeWithinPark(ctx, target, deadline, true)
			if probeErr != nil || done {
				return probeErr
			}
			probe, probeGen = nextProbe, nextGen
			continue
		}
		if joined {
			logFor(target).Debugf("wake flight joined")
		} else {
			logFor(target).With(
				slogger.Field{Key: "checkpoint_id", Value: probe.CheckpointID},
				slogger.Field{Key: fieldEpoch, Value: f.epoch},
			).Infof("wake flight started")
		}
		return w.waitOrSuccessor(ctx, target, f, deadline)
	}
}

// waitOrSuccessor waits on f up to deadline; if f reaches its own
// MaxFlightLifetime while this caller still has remaining ParkBudget, the
// caller re-probes and joins or starts the successor flight within deadline.
func (w *Waker) waitOrSuccessor(ctx context.Context, target sandbox.EndpointTarget, f *flight, deadline time.Time) error {
	err := f.wait(ctx, deadline)
	if !errors.Is(err, errFlightLifetimeExpired) {
		return err
	}
	probe, probeGen, done, probeErr := w.reprobeWithinPark(ctx, target, deadline, true)
	if probeErr != nil || done {
		return probeErr
	}
	return w.parkAndAwait(ctx, target, probe, probeGen, deadline)
}

func (w *Waker) reprobeWithinPark(ctx context.Context, target sandbox.EndpointTarget, deadline time.Time, checkPolicy bool) (sandbox.SandboxProbe, uint64, bool, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return sandbox.SandboxProbe{}, 0, false, ctxErr
	}
	remaining := deadline.Sub(w.clock.Now())
	if remaining <= 0 {
		return sandbox.SandboxProbe{}, 0, false, ErrBudgetExhausted
	}
	parkCtx, cancel := w.clock.WithTimeout(ctx, remaining)
	defer cancel()

	probe, probeGen, probeErr := w.probeSingleflight(parkCtx, target)
	if probeErr != nil {
		if ctx.Err() == nil && (errors.Is(probeErr, context.DeadlineExceeded) || parkCtx.Err() != nil) {
			return sandbox.SandboxProbe{}, 0, false, ErrBudgetExhausted
		}
		return sandbox.SandboxProbe{}, 0, false, probeErr
	}
	if nonWakeErr, done := classifyPreParkProbe(probe); done {
		return sandbox.SandboxProbe{}, 0, true, nonWakeErr
	}
	if checkPolicy {
		allowed, policyErr := w.wakeAllowedWithinPark(ctx, parkCtx, target)
		if policyErr != nil {
			return sandbox.SandboxProbe{}, 0, false, policyErr
		}
		if !allowed {
			return sandbox.SandboxProbe{}, 0, false, fmt.Errorf("%w: sandbox is paused without a wake-on-access policy", sandbox.ErrSandboxNotReady)
		}
	}
	return probe, probeGen, false, nil
}

// wakeAllowedWithinPark bounds the successor policy lookup by parkCtx even when
// PolicySource detaches caller cancellation (e.g. CRPolicySource's 2s
// context.WithoutCancel read), mapping park-deadline expiry to
// ErrBudgetExhausted so the gateway preserves the wake-expired retry marker.
func (w *Waker) wakeAllowedWithinPark(ctx, parkCtx context.Context, target sandbox.EndpointTarget) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if parkCtx.Err() != nil {
		return false, ErrBudgetExhausted
	}
	resCh := make(chan bool, 1)
	go func() {
		resCh <- w.policy.WakeAllowed(parkCtx, target.Namespace, target.SandboxID)
	}()
	select {
	case allowed := <-resCh:
		if !allowed {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if parkCtx.Err() != nil {
				return false, ErrBudgetExhausted
			}
		}
		return allowed, nil
	case <-parkCtx.Done():
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return false, ErrBudgetExhausted
	}
}

func (w *Waker) probeSingleflight(ctx context.Context, target sandbox.EndpointTarget) (sandbox.SandboxProbe, uint64, error) {
	if err := ctx.Err(); err != nil {
		return sandbox.SandboxProbe{}, 0, err
	}
	key := flightKey{namespace: target.Namespace, sandboxID: target.SandboxID}

	w.probesMu.Lock()
	pf := w.probes[key]
	if pf != nil {
		pf.waiters++
		w.probesMu.Unlock()
	} else {
		// Detach caller cancellation so one short-timeout caller does not abort
		// a shared GetSandbox probe while co-waiters remain; cancel explicitly
		// when all waiters leave.
		probeCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		pf = &probeFlight{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
			gen:     w.flights.pinKey(key),
		}
		w.probes[key] = pf
		w.probesMu.Unlock()
		go w.runProbeFlight(probeCtx, key, target, pf)
	}

	select {
	case <-pf.done:
		return pf.probe, pf.gen, pf.err
	case <-ctx.Done():
		var cancelProbe bool
		w.probesMu.Lock()
		pf.waiters--
		if pf.waiters == 0 && !pf.doneClosed {
			cancelProbe = true
			if w.probes[key] == pf {
				delete(w.probes, key)
			}
		}
		w.probesMu.Unlock()
		if cancelProbe {
			pf.cancel()
		}
		return sandbox.SandboxProbe{}, 0, ctx.Err()
	}
}

func (w *Waker) runProbeFlight(probeCtx context.Context, key flightKey, target sandbox.EndpointTarget, pf *probeFlight) {
	defer w.flights.unpinKey(key)
	defer pf.cancel()
	probe, err := w.lifecycle.ProbeSandbox(probeCtx, target)

	w.probesMu.Lock()
	if w.probes[key] == pf {
		delete(w.probes, key)
	}
	pf.probe = probe
	pf.err = err
	pf.doneClosed = true
	close(pf.done)
	w.probesMu.Unlock()
}

// acquireFlight returns the active flight, creating it under a restore
// permit when none is running; a queued starter is bounded by its own
// deadline, and joiners take no permit.
func (w *Waker) acquireFlight(ctx context.Context, target sandbox.EndpointTarget, probe sandbox.SandboxProbe, deadline time.Time) (*flight, bool, error) {
	f, joined, _, err := w.acquireFlightFenced(ctx, target, probe, nil, deadline)
	return f, joined, err
}

func (w *Waker) acquireFlightFenced(ctx context.Context, target sandbox.EndpointTarget, probe sandbox.SandboxProbe, probeGen *uint64, deadline time.Time) (*flight, bool, bool, error) {
	key := flightKey{namespace: target.Namespace, sandboxID: target.SandboxID}
	var waiter *flightWaiter
	defer func() {
		w.flights.unwatch(key, waiter)
	}()
	existing, nextWaiter, stale := w.flights.lookupOrWatch(key, probeGen)
	waiter = nextWaiter
	if existing != nil || stale {
		return existing, existing != nil, stale, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, false, err
	}
	remaining := deadline.Sub(w.clock.Now())
	if remaining <= 0 {
		return nil, false, false, ErrBudgetExhausted
	}
	deadlineCh, stopDeadline := w.clock.After(remaining)
	defer stopDeadline()

	for {
		recheckCh, stopRecheck := w.clock.After(w.cfg.RetryInterval)
		select {
		case w.permits <- struct{}{}:
			stopRecheck()
			f, joined, staleGen := w.flights.getOrCreateFenced(key, probeGen, func() *flight {
				return &flight{
					key:     key,
					target:  target,
					epoch:   w.epoch.Add(1),
					started: w.clock.Now(),
					done:    make(chan struct{}),
					waker:   w,
				}
			})
			if joined || staleGen {
				w.releasePermit()
				return f, joined, staleGen, nil
			}
			telemetry.RecordRestoreDelta(1)
			// Detach cancellation from the caller while inheriting its trace
			// context so budget exhaustion or disconnect never cancels the
			// resume, and FastPath ResumeSandbox/GetSandbox stay on one trace.
			traceCtx := oteltrace.ContextWithSpanContext(context.Background(), oteltrace.SpanContextFromContext(ctx))
			go f.run(traceCtx, probe)
			return f, false, false, nil
		case <-ctx.Done():
			stopRecheck()
			return nil, false, false, ctx.Err()
		case <-deadlineCh:
			stopRecheck()
			return nil, false, false, ErrBudgetExhausted
		case <-waiter.ch:
			stopRecheck()
			w.flights.unwatch(key, waiter)
			waiter = nil
			existing, waiter, stale = w.flights.lookupOrWatch(key, probeGen)
			if existing != nil || stale {
				return existing, existing != nil, stale, nil
			}
		case <-recheckCh:
			stopRecheck()
			if existing := w.flights.lookup(key); existing != nil {
				return existing, true, false, nil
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
