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

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
)

const vaultWriterVersion = "sandbox.fast.io/vault-writer/v2"
const vaultInitializationPrefix = "/_fastlet/v2/vault-initialization/"
const vaultStatePrefix = "/_fastlet/v2/relay/vault-state/"

type strictVaultContract struct {
	Version          string `json:"version"`
	InitializationID string `json:"initializationId"`
	Lineage          string `json:"lineage"`
}

func (c strictVaultContract) valid() bool {
	return c.Version == vaultWriterVersion && validVaultSubjectID(c.InitializationID) && validVaultSubjectID(c.Lineage) && strings.TrimSpace(c.InitializationID) == c.InitializationID && strings.TrimSpace(c.Lineage) == c.Lineage
}

type vaultStateToken struct {
	Lineage  string `json:"lineage"`
	Sequence uint64 `json:"sequence"`
}
type vaultStateReply struct {
	HandlerInstanceID string                        `json:"handlerInstanceId"`
	Version           string                        `json:"version"`
	Owner             actionhandler.Owner           `json:"owner"`
	InitializationID  string                        `json:"initializationId"`
	State             credentialvault.FileState     `json:"state"`
	Token             vaultStateToken               `json:"token"`
	Vault             *credentialvault.FullRevision `json:"vault,omitempty"`
}

func decodeWriterFileBytes(data []byte, record *strictOwnerRecord) (credentialvault.VaultFile, credentialvault.VaultFileBody, error) {
	vf, body, err := credentialvault.DecodeVaultFile(data)
	c := record.VaultContract
	if err == nil && (vf.Version != 2 || vf.InitializationID != c.InitializationID || vf.StateLineage != c.Lineage || vf.Incarnation != record.Owner.RuntimeInstanceID || vf.AttachmentID != record.Owner.AttachmentID) {
		err = errors.New("Vault contract or owner mismatch")
	}
	return vf, body, err
}

func writerFileFromPersistence(vp *vaultPersistence, subj subject.Subject, record *strictOwnerRecord) (credentialvault.VaultFile, credentialvault.VaultFileBody, error) {
	if vp == nil || record == nil || record.VaultContract == nil {
		return credentialvault.VaultFile{}, credentialvault.VaultFileBody{}, errors.New("writer persistence unavailable")
	}
	f, err := vp.storeFor(subj)
	if err != nil {
		return credentialvault.VaultFile{}, credentialvault.VaultFileBody{}, err
	}
	snap, err := f.Snapshot()
	if err != nil {
		return credentialvault.VaultFile{}, credentialvault.VaultFileBody{}, err
	}
	if !snap.Exists() {
		return credentialvault.VaultFile{}, credentialvault.VaultFileBody{}, errors.New("initialized Vault file is missing")
	}
	return decodeWriterFileBytes(snap.Data(), record)
}

func (s *fastSandboxPolicyServer) writerFile(subj subject.Subject, record *strictOwnerRecord) (credentialvault.VaultFile, credentialvault.VaultFileBody, error) {
	s.mu.RLock()
	vp := s.vaultFiles
	s.mu.RUnlock()
	return writerFileFromPersistence(vp, subj, record)
}

// readWriterOwner validates request identity before consulting durable authority.
// The caller holds the owner stripe. Returning the record avoids a second read
// whose failure could otherwise bypass live-state invalidation.
func (s *fastSandboxPolicyServer) readWriterOwner(w http.ResponseWriter, r *http.Request, uid string, contract *strictVaultContract) *strictOwnerRecord {
	owner, err := ownerFromRequest(r)
	if err != nil || owner.SandboxUID != uid {
		http.Error(w, "relay owner must match the path Sandbox UID", 400)
		return nil
	}
	subj := subject.FromSandboxUID(uid)
	s.mu.RLock()
	current, found := s.actionOwners[subj]
	entry := s.vaults[subj]
	s.mu.RUnlock()
	if !found || !current.Matches(owner) {
		http.Error(w, "relay owner is not the current registered owner", 412)
		return nil
	}
	// A bad initialization request cannot invalidate a legitimate live Vault,
	// even when the durable owner record happens to be unavailable.
	if contract != nil && entry.fileMeta.version == 2 && (contract.InitializationID != entry.fileMeta.initializationID || contract.Lineage != entry.fileMeta.lineage) {
		http.Error(w, "initialization contract mismatch", 412)
		return nil
	}
	record, err := s.readOwnerRecord(subj)
	if err != nil || record == nil {
		unlockCommit := s.lockSubjectCommit(subj)
		s.mu.Lock()
		current, found = s.actionOwners[subj]
		entry, exists := s.vaults[subj]
		expected := subject.Fencing{RuntimeInstanceID: owner.RuntimeInstanceID, AttachmentID: owner.AttachmentID}
		if found && current.Matches(owner) && exists && entry.fence == expected && s.fenceMatchesLocked(subj, expected) && entry.v2Verified {
			entry.v2Verified = false
			entry.vaultStateUnknown = true
			entry.store = credentialvault.NewSubjectStore()
			s.setSubjectVaultEntryLocked(subj, entry)
			s.markSubjectVaultUnknownLocked(subj, expected)
		}
		s.mu.Unlock()
		unlockCommit()
		http.Error(w, "strict owner authority unavailable", 412)
		return nil
	}
	if record.Phase != "active" || !record.Owner.Matches(owner) {
		http.Error(w, "strict owner is not active", 412)
		return nil
	}
	return record
}

// Only the trusted manager may call this endpoint. Fresh is a transient CAS
// grant from the paired control plane, not a persisted replay permission.
// A pre-existing contract always refuses fresh, including after a crash between
// the owner and Vault writes. Only a confirmed in-request rollback permits retry.
func (s *fastSandboxPolicyServer) handleVaultInitialization(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", 405)
		return
	}
	uid := strings.TrimPrefix(r.URL.Path, vaultInitializationPrefix)
	if !validVaultSubjectID(uid) {
		http.Error(w, "invalid UID", 400)
		return
	}
	var req struct {
		Contract          strictVaultContract `json:"contract"`
		HandlerInstanceID string              `json:"handlerInstanceId"`
		Mode              string              `json:"mode"`
		Fresh             bool                `json:"fresh"`
	}
	if err := credentialvault.ReadJSON(r, &req); err != nil || !req.Contract.valid() || req.Mode != "legacy" {
		http.Error(w, "invalid initialization contract", 400)
		return
	}
	if req.HandlerInstanceID != s.instanceID {
		http.Error(w, "Handler incarnation changed", 412)
		return
	}
	subj := subject.FromSandboxUID(uid)
	gate := s.ownerLock(subj)
	gate.Lock()
	defer gate.Unlock()
	record := s.readWriterOwner(w, r, uid, &req.Contract)
	if record == nil {
		return
	}
	respond := func() func() {
		unlockCommit := s.lockSubjectCommit(subj)
		defer unlockCommit()
		pol := s.vaultValidationPolicy(subj)
		expected := subject.Fencing{RuntimeInstanceID: record.Owner.RuntimeInstanceID, AttachmentID: record.Owner.AttachmentID}

		s.mu.RLock()
		if status, msg := s.vaultMitmWriteStatusLocked(); status != 0 {
			s.mu.RUnlock()
			return func() { http.Error(w, msg, status) }
		}
		if s.vaultRecoveryActive() || s.vaultFiles == nil || s.subjectRebindingLocked(subj) || s.vaultSealedLocked(subj) {
			s.mu.RUnlock()
			return func() { http.Error(w, "Vault initialization unavailable", 503) }
		}
		if !s.fenceMatchesLocked(subj, expected) {
			s.mu.RUnlock()
			return func() { http.Error(w, "owner not registered", 412) }
		}
		vp := s.vaultFiles
		beforeEntry, hadEntry := s.vaults[subj]
		wasKnown := hadEntry && beforeEntry.fence == expected && !beforeEntry.vaultStateUnknown
		s.mu.RUnlock()

		markUnknownLocked := func() {
			if wasKnown && s.vaults[subj].vaultStateUnknown {
				s.markSubjectVaultUnknownLocked(subj, expected)
			}
		}

		if req.Fresh {
			if record.VaultContract != nil {
				return func() { http.Error(w, "initialization grant already consumed; verify instead", 409) }
			}
			fs, openErr := vp.storeFor(subj)
			if openErr != nil {
				return func() { http.Error(w, "Vault persistence unavailable", 503) }
			}
			snap, snapErr := fs.Snapshot()
			if snapErr != nil || snap.Exists() {
				return func() { http.Error(w, "fresh requires a confirmed empty source", 409) }
			}
			if hadEntry {
				_, fullErr := beforeEntry.store.Full()
				if !errors.Is(fullErr, credentialvault.ErrNotFound) || beforeEntry.vaultStateUnknown || beforeEntry.vaultStateProtected {
					return func() { http.Error(w, "fresh cannot replace existing state", 409) }
				}
			}
			// Capture the pre-contract image; disk absence alone cannot prove that
			// initialization never published credentials after a process crash.
			beforeOwner, marshalErr := json.Marshal(record)
			if marshalErr != nil {
				return func() { http.Error(w, "invalid owner record", 500) }
			}
			// Persist identity before publishing empty. Any gap remains unavailable.
			record.VaultContract = &req.Contract
			data, marshalErr := json.Marshal(record)
			if marshalErr != nil {
				return func() { http.Error(w, "invalid owner record", 500) }
			}
			ownerFile, ownerErr := s.ownerFile(subj)
			if ownerErr != nil {
				return func() { http.Error(w, "owner persistence unavailable", 503) }
			}
			state, saveErr := ownerFile.SaveRaw(data)
			s.noteOwnerWrite(subj, state, saveErr)
			if saveErr != nil || state != policy.FileCommitted {
				if state != policy.FileUnchanged {
					s.requireVaultRecoveryLocked("initialization owner persistence uncertain")
				}
				return func() { http.Error(w, "initialization owner persistence not confirmed", 503) }
			}
			s.mu.Lock()
			s.setSubjectVaultEntryLocked(subj, vaultEntry{store: credentialvault.NewSubjectStore(), fence: expected, vaultStateUnknown: true, vaultStateProtected: true})
			s.mu.Unlock()
			payload, encodeErr := credentialvault.EncodeVaultFileV2(credentialvault.VaultFile{Incarnation: expected.RuntimeInstanceID, AttachmentID: expected.AttachmentID, State: credentialvault.FileStateEmpty, StateLineage: req.Contract.Lineage, StateRevision: 1, InitializationID: req.Contract.InitializationID}, credentialvault.VaultFileBody{})
			if encodeErr != nil {
				s.mu.Lock()
				markUnknownLocked()
				s.mu.Unlock()
				return func() { http.Error(w, "invalid initial state", 500) }
			}
			state, saveErr = wrapSnapshotReuse(fs, snap).SaveRaw(payload)
			if saveErr != nil || state != policy.FileCommitted {
				if state == policy.FileUnchanged {
					rollbackState, rollbackErr := ownerFile.SaveRaw(beforeOwner)
					s.noteOwnerWrite(subj, rollbackState, rollbackErr)
					s.mu.Lock()
					switch {
					case rollbackErr == nil && rollbackState == policy.FileCommitted:
						if hadEntry {
							s.setSubjectVaultEntryLocked(subj, beforeEntry)
						} else {
							delete(s.vaults, subj)
						}
						// A transient unknown publication already queued suspend.
						// Confirmed rollback restores the previous authority too.
						s.recordSubjectSnapshotLocked(subj, expected)
					case rollbackState == policy.FileUnchanged:
						s.setSubjectVaultEntryLocked(subj, vaultEntry{store: credentialvault.NewSubjectStore(), fence: expected, vaultStateUnknown: true, vaultStateProtected: true, degraded: "initialization owner rollback not published; teardown required"})
					default:
						s.requireVaultRecoveryLocked("initialization owner rollback uncertain")
					}
					markUnknownLocked()
					s.mu.Unlock()
				} else {
					s.requireVaultRecoveryLocked("initial Vault persistence uncertain")
					s.mu.Lock()
					markUnknownLocked()
					s.mu.Unlock()
				}
				return func() { http.Error(w, "initial Vault persistence not confirmed", 503) }
			}
		} else if record.VaultContract == nil || *record.VaultContract != req.Contract {
			return func() { http.Error(w, "initialization contract mismatch", 412) }
		}
		s.mu.Lock()
		s.setSubjectVaultEntryLocked(subj, vaultEntry{store: credentialvault.NewSubjectStore(), fence: expected, vaultStateUnknown: true, vaultStateProtected: true})
		s.mu.Unlock()
		vf, body, err := writerFileFromPersistence(vp, subj, record)
		if err != nil {
			s.mu.Lock()
			markUnknownLocked()
			s.mu.Unlock()
			return func() { http.Error(w, "Vault verification requires recovery", 503) }
		}
		store := credentialvault.NewSubjectStore()
		if vf.State == credentialvault.FileStateActive {
			if err := store.Reload(vf.Revision, credentialvault.CreateRequest(body), pol); err != nil {
				s.mu.Lock()
				markUnknownLocked()
				s.mu.Unlock()
				return func() { http.Error(w, "Vault verification rejected", 503) }
			}
		}
		s.mu.Lock()
		s.setSubjectVaultEntryLocked(subj, vaultEntry{store: store, fence: expected, fileMeta: metadataForWriter(vf), vaultStateProtected: true, v2Verified: true})
		s.clearSubjectVaultUnknownLocked(subj)
		s.recordSubjectSnapshotLocked(subj, expected)
		s.mu.Unlock()
		reply := s.writerReply(record, vf, nil)
		return func() { writeJSON(w, 200, reply) }
	}()
	respond()
}

func metadataForWriter(v credentialvault.VaultFile) vaultFileMetadata {
	return vaultFileMetadata{version: v.Version, revision: v.Revision, state: v.State, lineage: v.StateLineage, stateRevision: v.StateRevision, initializationID: v.InitializationID}
}
func (s *fastSandboxPolicyServer) writerReply(record *strictOwnerRecord, vf credentialvault.VaultFile, full *credentialvault.FullRevision) vaultStateReply {
	return vaultStateReply{HandlerInstanceID: s.instanceID, Version: vaultWriterVersion, Owner: record.Owner, InitializationID: vf.InitializationID, State: vf.State, Token: vaultStateToken{vf.StateLineage, vf.StateRevision}, Vault: full}
}

// Internal state reads expose the token for empty/deleted as well as active.
// Mutations carry the token captured before the caller constructed the write.
func (s *fastSandboxPolicyServer) handleVaultState(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimPrefix(r.URL.Path, vaultStatePrefix)
	if !validVaultSubjectID(uid) {
		http.Error(w, "invalid UID", 400)
		return
	}
	var req struct {
		ExpectedState vaultStateToken                `json:"expectedState"`
		Vault         credentialvault.ReplaceRequest `json:"vault"`
	}
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost, http.MethodPut, http.MethodDelete:
		if err := credentialvault.ReadJSON(r, &req); err != nil {
			http.Error(w, "invalid conditional mutation", 400)
			return
		}
	default:
		http.Error(w, "method not allowed", 405)
		return
	}
	subj := subject.FromSandboxUID(uid)
	respond := func() func() {
		gate := s.ownerLock(subj)
		gate.RLock()
		defer gate.RUnlock()
		record := s.readWriterOwner(w, r, uid, nil)
		if record == nil {
			return nil // readWriterOwner already sent the error
		}
		if record.VaultContract == nil {
			return func() { http.Error(w, "Vault writer not selected", 404) }
		}
		unlockCommit := s.lockSubjectCommit(subj)
		defer unlockCommit()
		pol := s.vaultValidationPolicy(subj)
		s.mu.RLock()
		entry, ok := s.vaults[subj]
		if !ok || !entry.v2Verified || entry.vaultStateUnknown || entry.sealed || s.vaultRecoveryActive() || s.subjectRebindingLocked(subj) {
			s.mu.RUnlock()
			return func() { http.Error(w, "Vault verification required", 503) }
		}
		mitmStatus, mitmMsg := 0, ""
		if r.Method != http.MethodGet {
			mitmStatus, mitmMsg = s.vaultMitmWriteStatusLocked()
		}
		vp := s.vaultFiles
		s.mu.RUnlock()

		vf, _, err := writerFileFromPersistence(vp, subj, record)
		if err != nil || metadataForWriter(vf) != entry.fileMeta {
			s.mu.Lock()
			if cur, exists := s.vaults[subj]; exists && cur.fence == entry.fence {
				cur.v2Verified = false
				cur.vaultStateUnknown = true
				cur.store = credentialvault.NewSubjectStore()
				s.setSubjectVaultEntryLocked(subj, cur)
				s.markSubjectVaultUnknownLocked(subj, cur.fence)
			}
			s.mu.Unlock()
			return func() { http.Error(w, "Vault persistent state requires recovery", 503) }
		}
		if r.Method == http.MethodGet {
			var full *credentialvault.FullRevision
			if vf.State == credentialvault.FileStateActive {
				v, err := entry.store.Full()
				if err != nil {
					return vaultWriterErrorResponse(w, err)
				}
				full = &v
			}
			reply := s.writerReply(record, vf, full)
			return func() { writeJSON(w, 200, reply) }
		}
		if mitmStatus != 0 {
			return func() { http.Error(w, mitmMsg, mitmStatus) }
		}
		if req.ExpectedState != (vaultStateToken{vf.StateLineage, vf.StateRevision}) {
			return func() { http.Error(w, "private state precondition mismatch", 412) }
		}
		if r.Method == http.MethodDelete && vf.State != credentialvault.FileStateActive {
			s.mu.Lock()
			resp := s.vaultDeleteNotFoundResponseLocked(w, subj, entry.fence)
			s.mu.Unlock()
			return resp
		}
		if vf.StateRevision == math.MaxUint64 || r.Method == http.MethodPut && vf.Revision == math.MaxInt64 {
			return func() { http.Error(w, "Vault sequence exhausted", 409) }
		}
		var candidate *credentialvault.MutationCandidate
		switch r.Method {
		case http.MethodPost:
			candidate, err = entry.store.PrepareCreate(req.Vault.CreateRequest, pol)
		case http.MethodPut:
			candidate, err = entry.store.PrepareReplace(req.Vault, pol)
		case http.MethodDelete:
			candidate, err = entry.store.PrepareDelete()
		}
		if err != nil {
			return vaultWriterErrorResponse(w, err)
		}
		defer candidate.Discard()
		if candidate.Exists() {
			if _, err = candidate.ActiveSnapshot(r.Context()); err != nil {
				return func() { http.Error(w, "candidate cannot be rendered", 400) }
			}
		}
		vf.StateRevision++
		vf.State = credentialvault.FileStateDeleted
		vf.Revision = 0
		body := credentialvault.VaultFileBody{}
		if candidate.Exists() {
			full, err := candidate.Full()
			if err != nil {
				return vaultWriterErrorResponse(w, err)
			}
			vf.State = credentialvault.FileStateActive
			vf.Revision = full.Revision
			body = credentialvault.VaultFileBody{Credentials: full.Credentials, Bindings: full.Bindings}
		}
		payload, err := credentialvault.EncodeVaultFileV2(vf, body)
		if err != nil {
			return func() { http.Error(w, "invalid Vault state", 500) }
		}
		status := http.StatusNoContent
		if r.Method == http.MethodPost || r.Method == http.MethodPut && candidate.Created() {
			status = http.StatusCreated
		} else if r.Method == http.MethodPut {
			status = http.StatusOK
		}
		var (
			state credentialvault.State
			resp  func()
		)
		err = s.persistVaultCandidate(
			vp,
			subj,
			func(f vaultFileStore) (policy.FileMutationState, error) { return f.SaveRaw(payload) },
			func() error {
				s.mu.Lock()
				defer s.mu.Unlock()
				var commitErr error
				state, commitErr = entry.store.CommitCandidate(candidate)
				if commitErr == nil {
					entry.fileMeta = metadataForWriter(vf)
					entry.degraded = ""
					s.setSubjectVaultEntryLocked(subj, entry)
					resp = s.vaultWriteResponseLocked(w, r, subj, entry.fence, func() {
						if status == http.StatusNoContent {
							w.WriteHeader(status)
						} else {
							writeJSON(w, status, state)
						}
					})
				}
				return commitErr
			},
		)
		if err != nil {
			return func() { http.Error(w, "Vault persistence not confirmed", 503) }
		}
		logVaultCommitted(subj, vaultMutationAction(r.Method, candidate.Created()), state, vf.StateRevision)
		return resp
	}()
	if respond != nil {
		respond()
	}
}

// Called under the exclusive owner stripe after durable phase=retiring.
// Retain the owner record across retirement (until bounded tombstone GC), and
// remove credential bytes only after matching the contract. Missing bytes are
// acceptable for a retried removal.
func (s *fastSandboxPolicyServer) retireWriterVault(subj subject.Subject, record *strictOwnerRecord) error {
	unlockCommit := s.lockSubjectCommit(subj)
	defer unlockCommit()
	s.mu.RLock()
	vp := s.vaultFiles
	recovery := s.vaultRecoveryActive()
	s.mu.RUnlock()
	if vp == nil || recovery {
		return errors.New("Vault recovery required")
	}
	f, err := vp.storeFor(subj)
	if err != nil {
		return err
	}
	snap, err := f.Snapshot()
	if err != nil {
		return err
	}
	if snap.Exists() {
		if _, _, err := decodeWriterFileBytes(snap.Data(), record); err != nil {
			return err
		}
		state, err := f.Delete()
		if err != nil || state != policy.FileCommitted {
			if state != policy.FileUnchanged {
				s.requireVaultRecoveryLocked("Vault retirement persistence uncertain")
			}
			return fmt.Errorf("Vault removal not confirmed: %v", err)
		}
	}
	s.mu.Lock()
	delete(s.vaults, subj)
	s.clearSubjectVaultUnknownLocked(subj)
	s.mu.Unlock()
	return nil
}

// Capture only the error text and status while the commit locks are held.
func vaultWriterErrorResponse(w http.ResponseWriter, err error) func() {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, credentialvault.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, credentialvault.ErrExists):
		status = http.StatusConflict
	case errors.Is(err, credentialvault.ErrRevisionConflict):
		status = http.StatusPreconditionFailed
	}
	message := err.Error()
	return func() { http.Error(w, message, status) }
}
