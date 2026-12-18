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

// Relay-only vault surface (OSEP-0022): /vault/{sandboxUid} terminates the
// FastPath handler-relay (server → FastPath → Fastlet → this loopback
// listener); the Fastlet's relay hop is the only caller. Internal, versioned
// contract — specs/egress-api.yaml (sidecar) is unchanged.
//
// Sidecar-parity semantics: POST create-only (409 on exists), PUT full
// replace with optional expectedRevision (412 on mismatch, creates when
// absent), GET the full revision INCLUDING values (server-side PATCH merges
// against it), DELETE keeps the policy. Unregistered subject → 404, never
// cached; expectedIncarnation mismatch → 412; validation failure → 400 NACK
// keeping last-good. Shares the per-subject store with the mitm addon's
// active-vault socket.
//
// With persistence enabled (OSEP-0022 stage 2) every write runs the commit
// protocol — persist → apply → ack — so the ack means durable AND applied
// (see fastsandbox_vault_persist.go). Credential-bound mode also waits for the
// proxy to confirm installation before replying with success.
package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
)

const vaultProxyInstallationNotConfirmed = "Vault write: proxy installation not confirmed"

// validVaultSubjectID keeps the path-derived UID opaque: bounded, no
// separators, dot-segments, or control characters — it names the subject's
// vault file once persistence lands.
func validVaultSubjectID(uid string) bool {
	if uid == "" || len(uid) > 128 || uid == "." || uid == ".." {
		return false
	}
	for _, r := range uid {
		if r == '/' || r == '\\' || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// handleVaultRelay serves /vault/{sandboxUid} for all four relay verbs.
func (s *fastSandboxPolicyServer) handleVaultRelay(w http.ResponseWriter, r *http.Request) {
	var respond func()
	// In v2 compatibility mode release the owner stripe before waiting for IPC.
	defer func() {
		if respond != nil {
			respond()
		}
	}()
	prefix := constants.VaultRelayPathPrefix
	if s.actionsAPIVersion == constants.ActionsAPIVersionV2 {
		prefix = constants.ActionsV2VaultRelayPathPrefix
	}
	uid := strings.TrimPrefix(r.URL.Path, prefix)
	if !validVaultSubjectID(uid) {
		http.Error(w, "missing or invalid sandbox uid in path", http.StatusBadRequest)
		return
	}
	if s.actionsAPIVersion == constants.ActionsAPIVersionV2 {
		ownerLock := s.ownerLock(subject.FromSandboxUID(uid))
		ownerLock.RLock()
		defer ownerLock.RUnlock()
	}
	if !s.validateRelayOwner(w, r, uid) {
		return
	}
	subj := subject.FromSandboxUID(uid)
	if s.actionsAPIVersion == constants.ActionsAPIVersionV2 && r.Method != http.MethodGet {
		record, err := s.readOwnerRecord(subj)
		if err != nil || record != nil && record.VaultContract != nil {
			http.Error(w, "Vault writer requires the conditional state endpoint", http.StatusPreconditionRequired)
			return
		}
	}
	switch r.Method {
	case http.MethodGet:
		full, status, msg, err := s.readRelayVault(r, subj)
		if status != 0 {
			http.Error(w, msg, status)
			return
		}
		if err != nil {
			writeVaultRelayError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, full)
	case http.MethodPost, http.MethodPut, http.MethodDelete:
		respond = s.handleVaultRelayWrite(w, r, subj)
	default:
		w.Header().Set("Allow", "GET, POST, PUT, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleVaultRelayWrite serves POST (create-only), PUT (full replace) and
// DELETE.
//
// The body is parsed BEFORE the server lock: a stalled client must never be
// able to hold s.mu (healthz, addon dispatch, and all other subjects' traffic
// go through it) by dribbling bytes — the listener read timeouts are the
// second line of defense.
//
// The rest of the mutation holds s.mu, serializing per-subject writers and
// fencing rebind/terminal purges. Validation runs on a prepared candidate
// before any durable effect: a rejected request never touches memory or file
// (last-good kept, never half-open). With persistence enabled the protocol is
// persist → apply → ack, so acked ⇒ durable and applied. Persistence
// failures answer only the retryable classification (500, or 503 while
// latched); detailed I/O errors stay in the log — they carry host paths.
func (s *fastSandboxPolicyServer) handleVaultRelayWrite(w http.ResponseWriter, r *http.Request, subj subject.Subject) func() {
	var (
		createReq  credentialvault.CreateRequest
		replaceReq credentialvault.ReplaceRequest
	)
	switch r.Method {
	case http.MethodPost:
		if err := credentialvault.ReadJSON(r, &createReq); err != nil {
			http.Error(w, "invalid credential vault request: "+err.Error(), http.StatusBadRequest)
			return nil
		}
	case http.MethodPut:
		if err := credentialvault.ReadJSON(r, &replaceReq); err != nil {
			http.Error(w, "invalid credential vault replace request: "+err.Error(), http.StatusBadRequest)
			return nil
		}
	case http.MethodDelete:
		// No body.
	}
	// The body has been consumed; a late response must not try to read it.
	r.Body.Close()

	if s.subjectRebindingNow(subj) {
		http.Error(w, "subject rebind in progress", http.StatusServiceUnavailable)
		return nil
	}
	// Capture the request identity before either serialization lock. A queued
	// headerless write must not adopt a successor published while it waits.
	fence, registered := s.reg.Fence(subj)
	// Capture a response while committing; no network output holds s.mu.
	return func() func() {
		if s.subjectRebinding(subj) {
			return func() { http.Error(w, "subject rebind in progress", http.StatusServiceUnavailable) }
		}
		unlockCommit := s.lockSubjectCommit(subj)
		defer unlockCommit()
		effective := s.vaultValidationPolicy(subj)
		var lazyProbe lazyVaultDiskProbe
		s.mu.RLock()
		existing, hasEntry := s.vaults[subj]
		needLazyProbe := !hasEntry || existing.fence != fence || (existing.lazyVaultProbe && existing.vaultStateUnknown && !existing.vaultStateProtected)
		vp := s.vaultFiles
		s.mu.RUnlock()
		if needLazyProbe {
			lazyProbe = probeLazyVaultDiskState(vp, subj)
		}
		s.mu.Lock()
		if s.subjectRebindingLocked(subj) {
			s.mu.Unlock()
			return func() { http.Error(w, "subject rebind in progress", http.StatusServiceUnavailable) }
		}
		if !registered || !s.fenceMatchesLocked(subj, fence) {
			s.mu.Unlock()
			return func() { http.Error(w, "unknown subject", http.StatusNotFound) }
		}
		if inc := strings.TrimSpace(r.Header.Get(constants.EgressVaultIncarnationHeader)); inc != "" && inc != fence.RuntimeInstanceID {
			s.mu.Unlock()
			return func() { http.Error(w, "expectedIncarnation mismatch", http.StatusPreconditionFailed) }
		}
		if s.vaultSealedLocked(subj) {
			s.mu.Unlock()
			return func() {
				http.Error(w, "subject vault is sealed (paused); the bundle copy is already taken", http.StatusConflict)
			}
		}
		if recovery := s.vaultRecovery.Load(); recovery != nil {
			s.mu.Unlock()
			return func() {
				http.Error(w, "vault persistence recovery required: "+recovery.reason, http.StatusServiceUnavailable)
			}
		}
		if status, msg := s.vaultMitmWriteStatusLocked(); status != 0 {
			s.mu.Unlock()
			return func() { http.Error(w, msg, status) }
		}
		store := s.materializeVaultEntryWithProbeLocked(subj, fence, lazyProbe)
		if store == nil {
			s.mu.Unlock()
			return func() { http.Error(w, "unknown subject", http.StatusNotFound) }
		}
		if s.vaultSealedLocked(subj) {
			s.mu.Unlock()
			return func() {
				http.Error(w, "subject vault is sealed (paused); the bundle copy is already taken", http.StatusConflict)
			}
		}
		degraded := false
		if entry, ok := s.vaults[subj]; ok {
			if entry.vaultStateUnknown {
				s.mu.Unlock()
				return func() { http.Error(w, "vault state is unknown; refusing mutation", http.StatusServiceUnavailable) }
			}
			if entry.fileMeta.version >= credentialvault.VaultFileVersion2 {
				s.mu.Unlock()
				return func() {
					http.Error(w, "v2 vault state is read-only until lineage-aware writes are supported", http.StatusConflict)
				}
			}
			degraded = entry.degraded != ""
		}
		vaultFiles := s.vaultFiles
		s.mu.Unlock()
		pol := effective

		var (
			candidate *credentialvault.MutationCandidate
			created   bool
			err       error
		)
		switch r.Method {
		case http.MethodPost:
			candidate, err = store.PrepareCreate(createReq, pol)
		case http.MethodPut:
			candidate, err = store.PrepareReplace(replaceReq, pol)
			created = candidate.Created()
		case http.MethodDelete:
			candidate, err = store.PrepareDelete()
			if errors.Is(err, credentialvault.ErrNotFound) {
				if !degraded {
					s.mu.Lock()
					resp := s.vaultDeleteNotFoundResponseLocked(w, subj, fence)
					s.mu.Unlock()
					return resp
				}
				// A degraded v1 vault holds an empty in-memory store (and may
				// still retain a kept or unquarantined v1 file on disk). Allow
				// DELETE to durably unlink any remaining v1 file, clear the
				// degraded mark, and publish the authoritative empty snapshot.
				err = nil
			}
		}
		if err != nil {
			return func() { writeVaultRelayError(w, err) }
		}
		if candidate != nil {
			defer candidate.Discard()
		}

		// Rendering is required before commit; an unresolvable credential is a
		// NACK before anything durable happens.
		if candidate != nil && candidate.Exists() {
			if _, err = candidate.ActiveSnapshot(r.Context()); err != nil {
				return func() { http.Error(w, "credential vault candidate cannot be rendered", http.StatusBadRequest) }
			}
		}

		if vaultFiles == nil {
			// Memory-only (persistence disabled): direct commit under s.mu.
			s.mu.Lock()
			defer s.mu.Unlock()
			var state credentialvault.State
			if candidate != nil {
				var commitErr error
				state, commitErr = store.CommitCandidate(candidate)
				if commitErr != nil {
					return func() { writeVaultRelayError(w, commitErr) }
				}
			}
			s.clearVaultDegradedLocked(subj)
			logVaultCommitted(subj, vaultMutationAction(r.Method, created), state, 0)
			return s.vaultWriteResponseLocked(w, r, subj, fence, func() { writeVaultRelayWriteResponse(w, r, state, created) })
		}

		// Persistence enabled: encode the candidate — stamped with the owning
		// runtime fence — then run the commit protocol outside s.mu (the
		// subject commit stripe serializes all writers for this subject).
		var payload []byte
		if candidate != nil && candidate.Exists() {
			full, fullErr := candidate.Full()
			if fullErr != nil {
				log.Errorf("subject %s: vault candidate read failed: %v", subj, fullErr)
				return func() { http.Error(w, "vault persistence failure", http.StatusInternalServerError) }
			}
			payload, err = credentialvault.EncodeVaultFile(fence.RuntimeInstanceID, fence.AttachmentID, full.Revision, credentialvault.VaultFileBody{
				Credentials: full.Credentials,
				Bindings:    full.Bindings,
			})
			if err != nil {
				log.Errorf("subject %s: vault file encode failed: %v", subj, err)
				return func() { http.Error(w, "vault persistence failure", http.StatusInternalServerError) }
			}
		}
		var (
			state credentialvault.State
			resp  func()
		)
		err = s.persistVaultCandidate(
			vaultFiles,
			subj,
			func(fs vaultFileStore) (policy.FileMutationState, error) {
				if payload == nil {
					return fs.Delete()
				}
				return fs.SaveRaw(payload)
			},
			func() error {
				s.mu.Lock()
				defer s.mu.Unlock()
				if candidate != nil {
					var commitErr error
					state, commitErr = store.CommitCandidate(candidate)
					if commitErr != nil {
						return commitErr
					}
				}
				if r.Method == http.MethodDelete {
					s.resetV1VaultFileMetaLocked(subj)
				}
				s.clearVaultDegradedLocked(subj)
				if r.Method == http.MethodDelete {
					resp = s.vaultWriteResponseLocked(w, r, subj, fence, func() { w.WriteHeader(http.StatusNoContent) })
				} else {
					resp = s.vaultWriteResponseLocked(w, r, subj, fence, func() { writeVaultRelayWriteResponse(w, r, state, created) })
				}
				return nil
			},
		)
		if err != nil {
			// Uncertain persist latched → 503; every other failure kept last-good
			// on both sides → retryable 500. Details stay in the log.
			log.Errorf("subject %s: vault relay write failed: %v", subj, err)
			status := http.StatusInternalServerError
			if recovery := s.vaultRecovery.Load(); recovery != nil {
				status = http.StatusServiceUnavailable
			}
			return func() { http.Error(w, "vault persistence failure", status) }
		}
		if r.Method == http.MethodDelete {
			logVaultCommitted(subj, "delete", credentialvault.State{}, 0)
		} else {
			logVaultCommitted(subj, vaultMutationAction(r.Method, created), state, 0)
		}
		return resp
	}()
}

// snapshotWriteResponseLocked captures the exact install while the caller holds
// s.mu to publish a local mutation. Only the returned callback waits, after
// releasing the commit locks.
func (s *fastSandboxPolicyServer) snapshotWriteResponseLocked(
	w http.ResponseWriter,
	r *http.Request,
	subj subject.Subject,
	fence subject.Fencing,
	unconfirmedMsg string,
	success func(),
) func() {
	intent := s.recordSubjectSnapshotLocked(subj, fence)
	d := s.subjectDrain
	if d == nil || !d.tlsAdmission {
		return success
	}
	return func() {
		if s.awaitVaultWriteACK(r.Context(), intent) {
			success()
			return
		}
		http.Error(w, unconfirmedMsg, http.StatusServiceUnavailable)
	}
}

// Capture the exact install while publishing the local mutation. Only the
// response callback waits, after releasing the commit locks.
func (s *fastSandboxPolicyServer) vaultWriteResponseLocked(w http.ResponseWriter, r *http.Request, subj subject.Subject, fence subject.Fencing, success func()) func() {
	return s.snapshotWriteResponseLocked(w, r, subj, fence, vaultProxyInstallationNotConfirmed, success)
}

// A local tombstone is not proof of proxy cutover. Under the commit locks,
// require the ACK for this empty snapshot, not an older empty snapshot with
// the same digest: another install may have run in between.
func (s *fastSandboxPolicyServer) vaultDeleteNotFoundResponseLocked(w http.ResponseWriter, subj subject.Subject, fence subject.Fencing) func() {
	d := s.subjectDrain
	if d != nil && d.tlsAdmission && (!s.subjectSnapshotAcknowledgedLocked(subj, fence) || d.acked[subj].emptySnapshot != d.snapshots[subj]) {
		return func() { http.Error(w, vaultProxyInstallationNotConfirmed, http.StatusServiceUnavailable) }
	}
	return func() { http.Error(w, credentialvault.ErrNotFound.Error(), http.StatusNotFound) }
}

// writeVaultRelayWriteResponse maps the committed mutation onto the relay
// contract: POST → 201, PUT → 200 (201 when it created), DELETE → 204.
func writeVaultRelayWriteResponse(w http.ResponseWriter, r *http.Request, state credentialvault.State, created bool) {
	switch r.Method {
	case http.MethodPost:
		writeJSON(w, http.StatusCreated, state)
	case http.MethodPut:
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeJSON(w, status, state)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func vaultMutationAction(method string, created bool) string {
	switch method {
	case http.MethodPost:
		return "create"
	case http.MethodDelete:
		return "delete"
	default:
		if created {
			return "create"
		}
		return "replace"
	}
}

// logVaultCommitted emits a sanitized INFO audit log after a vault mutation
// commits. Only sanitized metadata (names, source types, hosts/paths, revisions)
// is logged; credential values never appear.
func logVaultCommitted(subj subject.Subject, action string, state credentialvault.State, stateRevision uint64) {
	if action == "delete" {
		if stateRevision > 0 {
			log.Infof("subject %s: vault committed (action=delete, stateRevision=%d)", subj, stateRevision)
		} else {
			log.Infof("subject %s: vault committed (action=delete)", subj)
		}
		return
	}
	creds := make([]string, 0, len(state.Credentials))
	for _, c := range state.Credentials {
		creds = append(creds, fmt.Sprintf("%s:%s", sanitizeAuditValue(c.Name), sanitizeAuditValue(c.SourceType)))
	}
	bindings := make([]string, 0, len(state.Bindings))
	for _, b := range state.Bindings {
		bindings = append(bindings, formatVaultBindingSummary(b))
	}
	if stateRevision > 0 {
		log.Infof("subject %s: vault committed (action=%s, revision=%d, stateRevision=%d, credentials=[%s], bindings=[%s])",
			subj, action, state.Revision, stateRevision, strings.Join(creds, ", "), strings.Join(bindings, ", "))
		return
	}
	log.Infof("subject %s: vault committed (action=%s, revision=%d, credentials=[%s], bindings=[%s])",
		subj, action, state.Revision, strings.Join(creds, ", "), strings.Join(bindings, ", "))
}

func formatVaultBindingSummary(b credentialvault.BindingMetadata) string {
	name := sanitizeAuditValue(b.Name)
	hosts := make([]string, len(b.Match.Hosts))
	for i, host := range b.Match.Hosts {
		hosts[i] = sanitizeAuditValue(host)
	}
	paths := make([]string, len(b.Match.Paths))
	for i, path := range b.Match.Paths {
		paths[i] = sanitizeAuditValue(path)
	}
	if len(hosts) == 1 && len(paths) == 1 {
		return fmt.Sprintf("%s(%s%s)", name, hosts[0], paths[0])
	}
	return fmt.Sprintf("%s(hosts=%s paths=%s)", name, strings.Join(hosts, ","), strings.Join(paths, ","))
}

func sanitizeAuditValue(value string) string {
	var b strings.Builder
	for i, r := range value {
		if r >= 0x20 && r != 0x7f && (r < 0x80 || r > 0x9f) && r != '\u2028' && r != '\u2029' {
			if b.Len() > 0 {
				b.WriteRune(r)
			}
			continue
		}
		if b.Len() == 0 {
			b.Grow(len(value) + 8)
			b.WriteString(value[:i])
		}
		switch r {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r <= 0xff {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				fmt.Fprintf(&b, `\u%04x`, r)
			}
		}
	}
	if b.Len() == 0 {
		return value
	}
	return b.String()
}

// readRelayVault captures an independent inline result under the subject lock;
// sending it afterwards cannot delay lifecycle state changes.
func (s *fastSandboxPolicyServer) readRelayVault(r *http.Request, subj subject.Subject) (credentialvault.FullRevision, int, string, error) {
	if s.subjectRebindingNow(subj) {
		return credentialvault.FullRevision{}, http.StatusServiceUnavailable, "subject rebind in progress", nil
	}
	fence, registered := s.reg.Fence(subj)
	s.mu.RLock()
	if s.subjectRebindingLocked(subj) {
		s.mu.RUnlock()
		return credentialvault.FullRevision{}, http.StatusServiceUnavailable, "subject rebind in progress", nil
	}
	if !registered || !s.fenceMatchesLocked(subj, fence) || fence == (subject.Fencing{}) {
		s.mu.RUnlock()
		return credentialvault.FullRevision{}, http.StatusNotFound, "unknown subject", nil
	}
	if inc := strings.TrimSpace(r.Header.Get(constants.EgressVaultIncarnationHeader)); inc != "" && inc != fence.RuntimeInstanceID {
		s.mu.RUnlock()
		return credentialvault.FullRevision{}, http.StatusPreconditionFailed, "expectedIncarnation mismatch", nil
	}
	if entry, ok := s.vaults[subj]; ok && entry.fence == fence && !(entry.lazyVaultProbe && entry.vaultStateUnknown && !entry.vaultStateProtected) {
		if entry.sealed {
			s.mu.RUnlock()
			return credentialvault.FullRevision{}, http.StatusConflict, "subject vault is sealed (paused); the bundle copy is already taken", nil
		}
		if entry.vaultStateUnknown {
			s.mu.RUnlock()
			return credentialvault.FullRevision{}, http.StatusServiceUnavailable, "vault state is unknown; refusing to treat it as absent", nil
		}
		full, err := entry.store.Full()
		s.mu.RUnlock()
		return full, 0, "", err
	}
	s.mu.RUnlock()

	unlockCommit := s.rlockSubjectCommit(subj)
	defer unlockCommit()
	fence, registered = s.reg.Fence(subj)
	if !registered || fence == (subject.Fencing{}) {
		return credentialvault.FullRevision{}, http.StatusNotFound, "unknown subject", nil
	}
	s.mu.RLock()
	vp := s.vaultFiles
	s.mu.RUnlock()
	probe := probeLazyVaultDiskState(vp, subj)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subjectRebindingLocked(subj) {
		return credentialvault.FullRevision{}, http.StatusServiceUnavailable, "subject rebind in progress", nil
	}
	if !s.fenceMatchesLocked(subj, fence) {
		return credentialvault.FullRevision{}, http.StatusNotFound, "unknown subject", nil
	}
	if inc := strings.TrimSpace(r.Header.Get(constants.EgressVaultIncarnationHeader)); inc != "" && inc != fence.RuntimeInstanceID {
		return credentialvault.FullRevision{}, http.StatusPreconditionFailed, "expectedIncarnation mismatch", nil
	}
	if s.vaultSealedLocked(subj) {
		return credentialvault.FullRevision{}, http.StatusConflict, "subject vault is sealed (paused); the bundle copy is already taken", nil
	}
	store := s.materializeVaultEntryWithProbeLocked(subj, fence, probe)
	if store == nil {
		return credentialvault.FullRevision{}, http.StatusNotFound, "unknown subject", nil
	}
	if s.vaultSealedLocked(subj) {
		return credentialvault.FullRevision{}, http.StatusConflict, "subject vault is sealed (paused); the bundle copy is already taken", nil
	}
	if entry := s.vaults[subj]; entry.vaultStateUnknown {
		return credentialvault.FullRevision{}, http.StatusServiceUnavailable, "vault state is unknown; refusing to treat it as absent", nil
	}
	full, err := store.Full()
	return full, 0, "", err
}

// vaultSealedLocked reports whether the subject's vault is sealed (paused);
// it never materializes an entry. Callers hold s.mu.
func (s *fastSandboxPolicyServer) vaultSealedLocked(subj subject.Subject) bool {
	e, ok := s.vaults[subj]
	return ok && e.sealed
}

// vaultValidationPolicy returns the policy a vault op validates against:
// the effective policy of an active subject, or the pending policy merged
// with the always overlay while denying (a barrier-held op must not depend
// on hook timing). Call BEFORE s.mu — it reads the registry.
func (s *fastSandboxPolicyServer) vaultValidationPolicy(subj subject.Subject) *policy.NetworkPolicy {
	effective := s.reg.EffectivePolicy(subj)
	if effective != nil {
		return effective
	}
	s.mu.RLock()
	pending := s.pendingPolicies[subj]
	s.mu.RUnlock()
	if pending != nil {
		return s.reg.EffectiveOf(pending)
	}
	return nil
}

// writeVaultRelayError maps store errors onto the relay contract: revision
// conflicts are 412 (sidecar PreconditionFailed parity), unlike the sidecar
// PATCH mapper which keeps 409.
func writeVaultRelayError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, credentialvault.ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, credentialvault.ErrExists):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, credentialvault.ErrRevisionConflict):
		http.Error(w, err.Error(), http.StatusPreconditionFailed)
	default:
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}
