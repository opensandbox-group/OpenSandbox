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

// Package binding holds the RuntimeBinding applied by POST /internal/init: the
// sandbox-scoped parameters (sandbox ID, API token hash, user envs, telemetry
// attributes) that are only known when a sandbox is created, resumed, or
// re-assigned from a resource pool. The binding is swapped atomically so
// every reader (auth middleware, env resolution, telemetry attribution)
// observes one consistent generation.
package binding

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
)

// AccessTokenHashPrefix marks a SHA-256 hex digest in runtime-init payloads.
const AccessTokenHashPrefix = "sha256:"

// RuntimeBinding is the sandbox-scoped runtime state applied by
// /internal/init. AccessTokenHash stores SHA-256(raw token); the raw token
// never reaches execd.
type RuntimeBinding struct {
	SandboxID  string
	Generation uint64

	AccessTokenHash [32]byte
	HasAccessToken  bool

	// Envs are the sandbox-level user envs with execd config/credential
	// names already filtered out by the caller.
	Envs map[string]string

	// TelemetryAttrs are extra observability attributes (tenant, plan, ...)
	// attached to metrics alongside sandbox_id/generation.
	TelemetryAttrs map[string]string

	// CABundlePath points to the combined system+custom CA bundle published by
	// /internal/init (empty when no custom CAs are active).
	CABundlePath string
	// CAExtraPath points to the custom-only CA bundle (used for NODE_EXTRA_CA_CERTS).
	CAExtraPath string
	// CAFingerprints holds lowercase SHA-256 hex fingerprints of active custom CAs.
	CAFingerprints []string
}

// Snapshot identifies one publication of a runtime binding, including a
// rollback that restores a previously used binding.
type Snapshot struct {
	binding           *RuntimeBinding
	allocation        *allocation
	telemetryRevision uint64
}

// Distinct allocations need distinct addresses, including when their bindings match.
type allocation struct{ _ byte }

var current atomic.Pointer[Snapshot]

var (
	changedMu sync.Mutex
	// changed is made by the first caller of Changed and closed by the next
	// apply, so applying a binding that nobody waits for makes no channel.
	changed chan struct{}
)

// CurrentSnapshot returns the binding and both identities from one load.
func CurrentSnapshot() *Snapshot {
	return current.Load()
}

// Binding returns the runtime binding for this snapshot, if any.
func (s *Snapshot) Binding() *RuntimeBinding {
	if s == nil {
		return nil
	}
	return s.binding
}

// SameAllocation reports whether both snapshots describe the same allocation.
func (s *Snapshot) SameAllocation(other *Snapshot) bool {
	if s == nil || other == nil {
		return s == other
	}
	return s.allocation == other.allocation
}

// TelemetryRevision identifies an uninterrupted period of telemetry attribution.
func (s *Snapshot) TelemetryRevision() uint64 {
	if s == nil {
		return 0
	}
	return s.telemetryRevision
}

// SameAccess reports whether a request admitted under s may go on under other:
// other is s, or a renewal of the same allocation with the same access token.
func (s *Snapshot) SameAccess(other *Snapshot) bool {
	if s == other {
		return true
	}
	if !s.SameAllocation(other) {
		return false
	}
	initial, current := s.Binding(), other.Binding()
	return initial != nil && current != nil &&
		initial.HasAccessToken == current.HasAccessToken && initial.AccessTokenHash == current.AccessTokenHash
}

// Changed returns a channel that is closed when the next binding is applied.
// Take it before reading the binding, so that no change is missed.
func Changed() <-chan struct{} {
	changedMu.Lock()
	defer changedMu.Unlock()
	if changed == nil {
		changed = make(chan struct{})
	}
	return changed
}

// Current returns the active binding, or nil before the first /internal/init.
func Current() *RuntimeBinding {
	return CurrentSnapshot().Binding()
}

// Apply atomically replaces the active binding and returns the previous one
// (nil on first apply).
func Apply(b *RuntimeBinding) *RuntimeBinding {
	return apply(b, false)
}

// ApplyPreservingRuntime replaces the binding, keeping the allocation for the
// same sandbox and the telemetry revision if its attribution also stays the same.
func ApplyPreservingRuntime(b *RuntimeBinding) {
	apply(b, true)
}

func apply(b *RuntimeBinding, preserveRuntime bool) *RuntimeBinding {
	newAllocation := new(allocation)
	next := &Snapshot{binding: b}
	for {
		previous := current.Load()
		old := previous.Binding()
		next.allocation = newAllocation
		next.telemetryRevision = previous.TelemetryRevision() + 1
		if preserveRuntime && old != nil && b != nil && old.SandboxID == b.SandboxID {
			next.allocation = previous.allocation
			if old.Generation == b.Generation && maps.Equal(old.TelemetryAttrs, b.TelemetryAttrs) {
				next.telemetryRevision = previous.TelemetryRevision()
			}
		}
		if current.CompareAndSwap(previous, next) {
			changedMu.Lock()
			if changed != nil {
				close(changed)
				changed = nil
			}
			changedMu.Unlock()
			return old
		}
	}
}

// ParseAccessTokenHash decodes a "sha256:<hex>" digest into 32 bytes.
func ParseAccessTokenHash(raw string) ([32]byte, error) {
	var digest [32]byte
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, AccessTokenHashPrefix) {
		return digest, fmt.Errorf("access token hash must use %s<hex> format", AccessTokenHashPrefix)
	}
	decoded, err := hex.DecodeString(strings.TrimPrefix(trimmed, AccessTokenHashPrefix))
	if err != nil {
		return digest, fmt.Errorf("access token hash is not valid hex: %w", err)
	}
	if len(decoded) != len(digest) {
		return digest, fmt.Errorf("access token hash must be %d hex bytes, got %d", len(digest), len(decoded))
	}
	copy(digest[:], decoded)
	return digest, nil
}

// VerifyAccessToken reports whether the presented raw token matches the
// binding's token hash. Comparison is constant time.
func (b *RuntimeBinding) VerifyAccessToken(rawToken string) bool {
	if b == nil || !b.HasAccessToken {
		return false
	}
	digest := sha256.Sum256([]byte(rawToken))
	return hmac.Equal(digest[:], b.AccessTokenHash[:])
}

// HashAccessToken hashes a raw token into the "sha256:<hex>" form expected by
// /init callers (control-plane side helper and tests).
func HashAccessToken(rawToken string) string {
	digest := sha256.Sum256([]byte(rawToken))
	return AccessTokenHashPrefix + hex.EncodeToString(digest[:])
}
