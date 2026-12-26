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
)

const (
	// staleness limits how long one native observation admits requests and keeps
	// them running.
	staleness = 2 * time.Second
	// minReadInterval stops the rereads shortly before an observation expires.
	minReadInterval = 25 * time.Millisecond
	// closeTimeout limits how long Close waits for active requests to end.
	closeTimeout = 5 * time.Second
)

// admission is one period of access to one sandbox. Each request and native read
// belongs to the admission that started it. A change to another sandbox therefore
// cannot affect it, and an outdated read cannot restore access.
//
// An admission ends once and keeps its map entry until its last request has
// ended. Close keeps the entry longer so that access stays denied.
type admission struct {
	ctx     context.Context // Canceled when the admission ends.
	cancel  context.CancelFunc
	ready   chan struct{} // Closed when route is first set.
	drained chan struct{} // Closed when the admission has ended with no active request.

	// Guarded by Handler.mu.
	route  *route
	active int
	denied error       // Set while new requests must be rejected.
	forget *time.Timer // Set by Close.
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
	if a.forget == nil && h.admissions[id] == a {
		delete(h.admissions, id)
	}
}

// closeLocked denies access until the next successful Open. The entry is dropped
// after the longest lifetime that the adapter can request for a sandbox.
func (h *Handler) closeLocked(id string, a *admission) {
	if a.forget == nil {
		a.forget = time.AfterFunc(h.retention, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.admissions[id] == a {
				delete(h.admissions, id)
			}
		})
	}
	h.endLocked(id, a, errNotFound)
	a.denied = errNotFound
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
	if err == nil && (a.route == nil || !time.Now().Before(a.route.expires)) {
		err = errUnavailable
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
		next, err := h.observe(a.ctx, id, limit)

		h.mu.Lock()
		switch now := time.Now(); {
		case a.ctx.Err() != nil:
		case err == nil && current != nil && !next.same(current):
			h.revokeLocked(id, a, errRouteChanged)
		case err == nil:
			if current == nil {
				close(a.ready)
			}
			current, a.route = next, next
			wait, limit = next.reread.Sub(now), next.expires
		case current != nil && !now.Before(current.deadline):
			h.revokeLocked(id, a, errNotFound)
		case current != nil && err == errUnavailable && now.Before(current.expires):
			wait = nextRead(now, current.expires).Sub(now)
		default:
			h.revokeLocked(id, a, err)
		}
		ended := a.ctx.Err() != nil
		h.mu.Unlock()
		if ended {
			return
		}
	}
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

func (h *Handler) revokeLocked(id string, a *admission, reason error) {
	h.logger.Info("sandbox admission ended", slog.String("sandbox_id", id),
		slog.String("reason", reason.Error()), slog.Int("active_requests", a.active))
	h.endLocked(id, a, reason)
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
		h.endLocked(id, old, errUnavailable)
	}
	a := h.addLocked(id)
	a.denied = errNotReady
	h.mu.Unlock()

	next, err := h.observe(ctx, id, time.Now().Add(staleness))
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
	a.denied, a.route = nil, next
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
