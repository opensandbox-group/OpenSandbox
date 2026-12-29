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

// Package subject implements the multi-sandbox egress Subject abstraction: one opaque
// identifier per sandbox owning an isolated slice of policy, credentials, and
// kernel rules, dispatched by platform-provided identity keys.
//
// The package owns the in-process state machine (absent -> denying -> active)
// and the dispatch hot path (identity key -> Subject). It does not touch
// kernel rules, DNS, or HTTP surfaces; those are wired by the caller through
// the lifecycle hooks. Subject lifecycle is driven by the fast-sandbox
// Sandbox Actions Handler protocol (pkg/actionhandler): the Fastlet delivers
// SET_BINDING / LIFECYCLE_HOOK / REMOVE_BINDING and the caller translates
// them into registry transitions.
package subject

import (
	"errors"
	"net/netip"

	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/actionhandler"
)

// Subject is the opaque unit of policy, credential, and rule ownership.
type Subject string

// FromSandboxUID derives the subject for a fast-sandbox sandbox UID.
func FromSandboxUID(sandboxUID string) Subject {
	return Subject("s-" + sandboxUID)
}

// Fencing is the identity fence from the action revision. A change in either
// field means the sandbox was rebound: all prior state for the subject must
// be discarded — a reset can never carry old policy into a new sandbox.
//
// SpecGeneration is deliberately NOT part of the fence: it bumps on every
// spec update (including policy updates), and a policy update must update the
// policy in place, never reset the subject to deny-first.
type Fencing struct {
	RuntimeInstanceID string
	AttachmentID      string
}

// Matches reports whether f and other describe the same sandbox instance.
func (f Fencing) Matches(other Fencing) bool {
	return f.RuntimeInstanceID == other.RuntimeInstanceID &&
		f.AttachmentID == other.AttachmentID
}

// FromRevision derives the identity fence from an action envelope revision.
func FromRevision(env *actionhandler.Envelope) Fencing {
	return Fencing{
		RuntimeInstanceID: env.Revision.RuntimeInstanceID,
		AttachmentID:      env.Revision.AttachmentID,
	}
}

// State is the subject lifecycle state.
type State int

const (
	// StateAbsent: no binding observed for this subject.
	StateAbsent State = iota
	// StateDenying: binding observed, deny-first rules installed, policy not
	// yet applied (or removed). Traffic is fully blocked.
	StateDenying
	// StateActive: policy landed (data-plane-ready), traffic flows per policy.
	StateActive
)

func (s State) String() string {
	switch s {
	case StateAbsent:
		return "absent"
	case StateDenying:
		return "denying"
	case StateActive:
		return "active"
	default:
		return "unknown"
	}
}

// SubjectKey is the platform-provided identity material used to dispatch a
// hot-path event (packet, DNS query) to a subject.
type SubjectKey struct {
	SourceIP netip.Addr // fast-sandbox: dispatch key (ip saddr)
}

// ErrUnknownSubject is returned when an operation targets a subject with no
// observed binding. Callers treat it as a failed operation (fail closed);
// there is no pending-cache retry.
var ErrUnknownSubject = errors.New("subject not registered")
