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

package opensandbox

import (
	"context"
	"errors"
	"net/http"
)

// PooledSandboxDestroyReason identifies why the pool discarded an unclaimed sandbox.
type PooledSandboxDestroyReason string

const (
	DestroyReasonReconcileExpired PooledSandboxDestroyReason = "RECONCILE_EXPIRED"
	DestroyReasonReconcileExcess  PooledSandboxDestroyReason = "RECONCILE_EXCESS"
	DestroyReasonAcquireStale     PooledSandboxDestroyReason = "ACQUIRE_STALE"
	DestroyReasonAcquireUnhealthy PooledSandboxDestroyReason = "ACQUIRE_UNHEALTHY"
	DestroyReasonAcquireRollback  PooledSandboxDestroyReason = "ACQUIRE_ROLLBACK"
	DestroyReasonWarmupRollback   PooledSandboxDestroyReason = "WARMUP_ROLLBACK"
	DestroyReasonReleaseAllIdle   PooledSandboxDestroyReason = "RELEASE_ALL_IDLE"
	DestroyReasonPoolDestroy      PooledSandboxDestroyReason = "POOL_DESTROY"
)

// PooledSandboxKillOutcome reports what the pool learned from its delete request.
type PooledSandboxKillOutcome string

const (
	// KillOutcomeKilled means deletion was accepted. Runtime cleanup may still be in progress.
	KillOutcomeKilled PooledSandboxKillOutcome = "KILLED"
	// KillOutcomeNotFound means the server returned HTTP 404.
	KillOutcomeNotFound PooledSandboxKillOutcome = "NOT_FOUND"
	// KillOutcomeFailed means the sandbox may still be using its external resources.
	KillOutcomeFailed PooledSandboxKillOutcome = "FAILED"
)

// PooledSandboxDestroyContext describes a single discard by a pool or pool manager.
type PooledSandboxDestroyContext struct {
	PoolName    string
	OwnerID     string
	SandboxID   string
	Reason      PooledSandboxDestroyReason
	KillOutcome PooledSandboxKillOutcome
	// Sandbox is available only for local rollbacks. The handle may already be closed.
	Sandbox *Sandbox
}

// PooledSandboxDestroyer runs after a best-effort kill of an unclaimed sandbox.
// Calls run concurrently in detached goroutines with a background context.
// Set a deadline for external work and make cleanup idempotent. Errors and
// panics are logged without delaying pool operations or triggering retries.
type PooledSandboxDestroyer func(context.Context, PooledSandboxDestroyContext) error

func (destroy PooledSandboxDestroyer) dispatch(logger PoolLogger, event PooledSandboxDestroyContext, killErr error) {
	if destroy == nil {
		return
	}
	var apiErr *APIError
	switch {
	case killErr == nil:
		event.KillOutcome = KillOutcomeKilled
	case errors.As(killErr, &apiErr) && apiErr.StatusCode == http.StatusNotFound:
		event.KillOutcome = KillOutcomeNotFound
	default:
		event.KillOutcome = KillOutcomeFailed
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Warn("sandbox destroyer panicked", "pool_name", event.PoolName, "sandbox_id", event.SandboxID, "panic", r)
			}
		}()
		if err := destroy(context.Background(), event); err != nil {
			logger.Warn("sandbox destroyer failed", "pool_name", event.PoolName, "sandbox_id", event.SandboxID, "error", err)
		}
	}()
}

func (p *DefaultSandboxPool) notifyDiscard(id string, reason PooledSandboxDestroyReason, sb *Sandbox, killErr error) {
	p.config.SandboxDestroyer.dispatch(p.config.Logger, PooledSandboxDestroyContext{
		PoolName: p.config.PoolName, OwnerID: p.config.OwnerID,
		SandboxID: id, Reason: reason, Sandbox: sb,
	}, killErr)
}
