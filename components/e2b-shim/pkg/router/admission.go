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

package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/alibaba/opensandbox/e2b-shim/pkg/adapter"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/native"
)

const (
	// staleness limits how long one native observation admits requests and keeps
	// them running. It is a Gate 1a freshness/load trade-off over /v1 polling.
	staleness = 2 * time.Second
	// minReadInterval stops the rereads shortly before an observation expires.
	minReadInterval = 25 * time.Millisecond
	// closeTimeout limits how long Close waits for active requests to end.
	closeTimeout = 5 * time.Second
	// closeConfirmTimeout bounds the native read before dropping a closed entry.
	closeConfirmTimeout = 5 * time.Second
	// maxCloseConfirms limits concurrent confirmation reads. Later ones wait, so
	// closing many sandboxes at once cannot flood the native API.
	maxCloseConfirms = 8
)

// admission is one period of access to one sandbox. Each request and native read
// belongs to the admission that started it. A change to another sandbox therefore
// cannot affect it, and an outdated read cannot restore access.
//
// An admission ends once and keeps its map entry until its last request has
// ended. Close keeps the entry until Open or confirmed native absence or
// termination so that a failed delete or a renewed lifetime cannot reopen it.
type admission struct {
	ctx     context.Context // Canceled when the admission ends.
	cancel  context.CancelFunc
	ready   chan struct{} // Closed when route is first set.
	drained chan struct{} // Closed when the admission has ended with no active request.

	// Guarded by Handler.mu.
	route     *route // Immutable after publication; replaced, never mutated.
	active    int
	denied    error       // Set while new requests must be rejected.
	closed    bool        // Set by Close; kept until Open or native death evidence.
	closeGen  uint64      // Incremented on each Close to fence in-flight confirmations.
	forgetGen uint64      // Identifies the active forget timer callback.
	forget    *time.Timer // Schedules native confirmation once closed and drained.
}

func (h *Handler) addLocked(id string) *admission {
	a := &admission{ready: make(chan struct{}), drained: make(chan struct{})}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	h.admissions[id] = a
	return a
}

func (h *Handler) endLocked(id string, a *admission, reason error) {
	if a.ctx.Err() != nil {
		return
	}
	a.denied = reason
	a.cancel()
	h.settleLocked(id, a)
}

func (h *Handler) settleLocked(id string, a *admission) {
	if a.active > 0 || a.ctx.Err() == nil {
		return
	}
	close(a.drained)
	if h.admissions[id] != a {
		return
	}
	if !a.closed {
		delete(h.admissions, id)
	} else if a.forget == nil {
		h.armForgetLocked(id, a)
	}
}

// closeLocked denies access until the next successful Open. Once drained, the
// entry is dropped only after a native read confirms absence or termination,
// because native renewal can extend lifetime beyond timeout_max_seconds.
func (h *Handler) closeLocked(id string, a *admission) {
	a.closed = true
	a.closeGen++
	h.endLocked(id, a, errNotFound)
	a.denied = errNotFound
	// Once armed, the timer only triggers native confirmation and never drops a
	// live sandbox; keeping its schedule prevents repeated Close calls from
	// postponing reclamation indefinitely.
	if a.active == 0 && a.forget == nil && h.admissions[id] == a {
		h.armForgetLocked(id, a)
	}
}

func (h *Handler) armForgetLocked(id string, a *admission) {
	if a.forget != nil {
		a.forget.Stop()
	}
	a.forgetGen++
	gen := a.forgetGen
	a.forget = time.AfterFunc(h.retention, func() { h.confirmClosed(id, a, gen) })
}

// confirmClosed drops a drained Close record only after native state confirms
// that the sandbox is absent (404) or Terminated. Any live, transitional, or
// ambiguous observation keeps the denial and rechecks later.
func (h *Handler) confirmClosed(id string, a *admission, forgetGen uint64) {
	h.confirms <- struct{}{}
	defer func() { <-h.confirms }()

	h.mu.Lock() // Check for an Open or Close only once the read can start.
	if h.admissions[id] != a || a.forgetGen != forgetGen {
		h.mu.Unlock()
		return
	}
	if a.active > 0 {
		a.forget = nil
		a.forgetGen++
		h.mu.Unlock()
		return
	}
	closeGen := a.closeGen
	h.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), closeConfirmTimeout)
	sbx, err := h.native.GetSandbox(ctx, id)
	cancel()
	gone := native.IsNotFound(err) ||
		(err == nil && sbx != nil && sbx.ID == id && sbx.Status.State == native.StateTerminated)

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.admissions[id] != a || a.forgetGen != forgetGen || a.active > 0 {
		return
	}
	if gone && a.closeGen == closeGen {
		delete(h.admissions, id)
		return
	}
	h.armForgetLocked(id, a)
}

// acquire registers a request before any native read, so Close also covers
// requests that are still waiting for one. The caller must release a.
func (h *Handler) acquire(ctx context.Context, id string) (*admission, *route, error) {
	h.mu.Lock()
	a := h.admissions[id]
	if a == nil {
		// The adapter returns a token only after envd is initialized, so a verified
		// token also admits sandboxes created before this process started.
		a = h.addLocked(id)
		go h.watch(id, a, nil)
	}
	if a.denied != nil {
		defer h.mu.Unlock()
		return nil, nil, a.denied
	}
	a.active++
	h.mu.Unlock()

	select {
	case <-a.ready:
	case <-a.ctx.Done():
	case <-ctx.Done():
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	err := a.denied
	if err == nil {
		now := time.Now()
		switch {
		case a.route == nil:
			err = errUnavailable
		case !now.Before(a.route.deadline):
			err = errNotFound
		case !now.Before(a.route.expires):
			err = errUnavailable
		}
	}
	if err != nil {
		h.releaseLocked(id, a)
		return nil, nil, err
	}
	return a, a.route, nil
}

func (h *Handler) release(id string, a *admission) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.releaseLocked(id, a)
}

func (h *Handler) releaseLocked(id string, a *admission) {
	a.active--
	h.settleLocked(id, a)
}

// watch rereads native state while a has active requests. One watch serves all
// requests to a sandbox. It ends a when the sandbox is no longer running, its
// route changes, or no read succeeds before the last observation expires.
func (h *Handler) watch(id string, a *admission, current *route) {
	wait, limit := time.Duration(0), time.Now().Add(staleness)
	if current != nil {
		wait, limit = time.Until(current.reread), current.expires
	}
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-time.After(wait):
		}
		if current != nil && h.endIdle(id, a) {
			return
		}
		next, err := h.observe(a.ctx, id, a, limit)

		var ended error
		var active int
		revoke := func(reason error) {
			if a.ctx.Err() == nil {
				ended, active = reason, a.active
				h.endLocked(id, a, reason)
			}
		}

		h.mu.Lock()
		if a.ctx.Err() == nil && a.route != nil {
			current = a.route
		}
		switch now := time.Now(); {
		case a.ctx.Err() != nil:
		case err == nil && current != nil && !now.Before(current.expires):
			// The read finished too late. It must not outrun the expiry timer.
			revoke(current.expiryReason())
		case err == nil && current != nil && !next.same(current):
			revoke(errRouteChanged)
		case err == nil:
			if current == nil {
				close(a.ready)
			}
			current = next
			h.publishLocked(id, a, next)
			wait, limit = next.reread.Sub(now), next.expires
		case current != nil && !now.Before(current.deadline):
			revoke(errNotFound)
		case current != nil && err == errUnavailable && now.Before(current.expires):
			wait, limit = nextRead(now, current.expires).Sub(now), current.expires
		default:
			revoke(err)
		}
		stop := a.ctx.Err() != nil
		h.mu.Unlock()
		if ended != nil {
			h.logEnded(id, ended, active)
		}
		if stop {
			return
		}
	}
}

// publishLocked makes next the current observation of a and ends a when next
// expires, unless a newer observation has replaced it by then. This does not
// depend on a native read in progress, which can ignore its context.
func (h *Handler) publishLocked(id string, a *admission, next *route) {
	a.route = next
	time.AfterFunc(time.Until(next.expires), func() { h.expire(id, a, next) })
}

func (h *Handler) expire(id string, a *admission, observed *route) {
	h.mu.Lock()
	if a.ctx.Err() != nil || a.route != observed {
		h.mu.Unlock()
		return
	}
	reason, active := observed.expiryReason(), a.active
	h.endLocked(id, a, reason)
	h.mu.Unlock()
	h.logEnded(id, reason, active)
}

func (h *Handler) logEnded(id string, reason error, active int) {
	h.logger.Info("sandbox admission ended", slog.String("sandbox_id", id),
		slog.String("reason", reason.Error()), slog.Int("active_requests", active))
}

// nextRead returns when to read native state again after a read at from: halfway
// to expires, so that the read has time to finish and a failed one can be
// repeated. It returns expires, when access ends, if too little time is left.
func nextRead(from, expires time.Time) time.Time {
	if half := expires.Sub(from) / 2; half >= minReadInterval {
		return from.Add(half)
	}
	return expires
}

func (h *Handler) endIdle(id string, a *admission) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if a.active == 0 {
		h.endLocked(id, a, errUnavailable)
	}
	return a.ctx.Err() != nil
}

func (h *Handler) capExpiration(id string, a *admission, expiresAt time.Time) {
	if a == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if a.ctx.Err() != nil || a.route == nil || !expiresAt.Before(a.route.deadline) {
		return
	}
	capped := *a.route
	capped.deadline = expiresAt
	if expiresAt.Before(capped.expires) {
		capped.expires = expiresAt
	}
	h.publishLocked(id, a, &capped)
}

// Open confirms with a new native read that an initialized sandbox is routable
// and lifts an earlier Close. A failed Open leaves access denied. Open fails while
// requests to the sandbox are active.
func (h *Handler) Open(ctx context.Context, rec adapter.AdmissionRecord) error {
	template, err := h.catalog.ResolveByRevision(rec.TemplateRevision)
	if err != nil || rec.SandboxID == "" || !rec.Initialized || rec.EnvdVersion != template.ExpectedEnvdVersion {
		return errors.New("router: invalid admission record")
	}
	id := rec.SandboxID
	h.mu.Lock()
	if old := h.admissions[id]; old != nil {
		if old.active > 0 {
			h.mu.Unlock()
			return errors.New("router: sandbox has active requests")
		}
		if old.forget != nil {
			old.forget.Stop()
			old.forget = nil
			old.forgetGen++
		}
		h.endLocked(id, old, errUnavailable)
	}
	a := h.addLocked(id)
	a.denied = errNotReady
	h.mu.Unlock()

	next, err := h.observe(ctx, id, nil, time.Now().Add(staleness))
	h.mu.Lock()
	defer h.mu.Unlock()
	if a.ctx.Err() != nil {
		return errors.New("router: admission changed during open")
	}
	if err == nil && next.revision != rec.TemplateRevision {
		err = errors.New("template revision does not match")
	}
	if err != nil {
		h.closeLocked(id, a)
		return fmt.Errorf("router: open: %w", err)
	}
	a.denied = nil
	h.publishLocked(id, a, next)
	close(a.ready)
	go h.watch(id, a, next)
	return nil
}

// Close denies new requests and interrupts active ones, then waits until none is
// left. After an error access stays denied and Close can be called again. Commands
// that envd already started can still be running.
func (h *Handler) Close(ctx context.Context, sandboxID string) error {
	h.mu.Lock()
	a := h.admissions[sandboxID]
	if a == nil {
		a = h.addLocked(sandboxID)
	}
	h.closeLocked(sandboxID, a)
	h.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, closeTimeout)
	defer cancel()
	select {
	case <-a.drained:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("router: sandbox has active requests: %w", ctx.Err())
	}
}
