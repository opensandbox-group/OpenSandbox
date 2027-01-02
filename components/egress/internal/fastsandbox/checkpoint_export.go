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

package fastsandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

// The marker path already identifies the subject and the state kind. A
// checkpoint owns the seal even if the bundle contains no file of this kind.
type checkpointSeal struct {
	Fence      subject.Fencing                `json:"fence"`
	Checkpoint actionhandler.CheckpointExport `json:"checkpoint"`
	Fileless   bool                           `json:"fileless,omitempty"`
}

// If unlink succeeds but syncing the directory fails, the on-disk owner
// is gone. Retain that exact proof until the same operation confirms removal.
type checkpointFence struct {
	minEpoch      uint64
	vault, policy *checkpointSeal
}

var errSealConflict = errors.New("checkpoint seal belongs to another export")

// Keep the exact marker bytes for import rollback. A legacy marker has no
// checkpoint owner and may only be released by import or teardown.
func (p *subjectStateDir) readSeal(subj subject.Subject) (owner *checkpointSeal, marker []byte, err error) {
	path, err := p.markerFor(subj)
	if err != nil {
		return nil, nil, err
	}
	data, err := readBoundedBundle(path, constants.MaxPolicyBodyBytes, errors.New("checkpoint seal too large"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if string(data) == "sealed" {
		return nil, data, nil
	}
	var seal checkpointSeal
	if json.Unmarshal(data, &seal) != nil || seal.Checkpoint.UID == "" || seal.Checkpoint.Epoch == 0 ||
		seal.Checkpoint.HandlerInstanceID == "" || seal.Fence.RuntimeInstanceID == "" || seal.Fence.AttachmentID == "" {
		return nil, nil, errors.New("unrecognized checkpoint seal")
	}
	return &seal, data, nil
}

// A live binding removal purges Policy, so it must wait for cancellation
// just like a relay write. A new attachment can retire an empty export:
// Fastlet has no bundle file for that kind and will never send IMPORT.
// The subject commit lock spans this check and registration.
func (s *fastSandboxPolicyServer) checkBindingSeals(subj subject.Subject, fence subject.Fencing, removal bool) error {
	s.mu.RLock()
	pp, vp := s.policyFiles, s.vaultFiles
	guard := s.checkpointFences[subj]
	s.mu.RUnlock()
	if guard.policy != nil || guard.vault != nil {
		return errors.New("checkpoint abort is unconfirmed")
	}
	if pp != nil {
		if err := pp.checkBindingSeal(subj, fence, removal, s.requirePolicyRecoveryLocked); err != nil {
			return err
		}
	}
	if vp != nil {
		return vp.checkBindingSeal(subj, fence, false, s.requireVaultRecoveryLocked)
	}
	return nil
}

// checkBindingInput refuses input that no recorded policy supersedes while a
// pause of the same attachment holds the seal of an empty Policy export. The
// input has to wait for the cancellation. A seal of another attachment is
// released by its import instead. The caller holds the subject commit lock.
func (s *fastSandboxPolicyServer) checkBindingInput(subj subject.Subject, fence subject.Fencing) error {
	s.mu.RLock()
	pp, entry := s.policyFiles, s.policies[subj]
	held := pp != nil && entry != nil && entry.fence == fence && entry.sealsNothing()
	s.mu.RUnlock()
	if !held {
		return nil
	}
	owner, _, err := pp.readSeal(subj)
	if err != nil {
		return err
	}
	if owner != nil && owner.Fence == fence {
		return errSealConflict
	}
	return nil
}

func (p *subjectStateDir) checkBindingSeal(subj subject.Subject, fence subject.Fencing, purge bool, requireRecovery func(string)) error {
	owner, marker, err := p.readSeal(subj)
	if err != nil && !purge {
		// Nothing is released here, so registration keeps its own handling of
		// unreadable storage: enforcement installs and the state degrades.
		return nil
	}
	if err != nil || owner == nil {
		return err
	}
	if owner.Fileless && owner.Fence != fence {
		path, err := p.pathFor(subj)
		if err == nil {
			_, err = os.Lstat(path)
		}
		if errors.Is(err, os.ErrNotExist) {
			return p.unsealForImport(subj, marker, requireRecovery)
		}
	}
	if purge {
		return errSealConflict
	}
	return nil
}

// An import transfers an incarnation. A replay on the original live source
// must not release a later pause, even when the file revision is unchanged.
// Only a checkpoint-owned marker needs the durable import rollback path.
func (s *fastSandboxPolicyServer) checkImportSeal(p *subjectStateDir, subj subject.Subject, fence subject.Fencing) ([]byte, int, error) {
	s.mu.RLock()
	guard := s.checkpointFences[subj]
	s.mu.RUnlock()
	if guard.vault != nil || guard.policy != nil {
		return nil, http.StatusServiceUnavailable, errors.New("checkpoint abort is unconfirmed")
	}
	owner, marker, err := p.readSeal(subj)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if owner == nil {
		return nil, 0, nil
	}
	if owner.Fence == fence {
		return nil, http.StatusConflict, errSealConflict
	}
	return marker, 0, nil
}

// Removing a live binding leaves the subject registered. Only an
// unregistered subject with no local state can skip a negotiated export.
// A later registration will have a strictly newer minimum epoch.
func (s *fastSandboxPolicyServer) unregisteredExport(p *subjectStateDir, subj subject.Subject, t *actionhandler.SnapshotTransfer) (int, error) {
	c := t.Checkpoint
	unlock := s.lockSubjectCommit(subj)
	defer unlock()
	s.mu.RLock()
	_, registered := s.subjFence[subj]
	stale := registered || s.subjectRebindingLocked(subj) || c.HandlerInstanceID != s.instanceID || c.Epoch > s.checkpointEpoch
	s.mu.RUnlock()
	_, marker, err := p.readSeal(subj)
	if err != nil {
		return http.StatusServiceUnavailable, err
	}
	if stale || marker != nil {
		return http.StatusConflict, errSealConflict
	}
	path, err := p.pathFor(subj)
	if err != nil {
		return http.StatusBadRequest, err
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return http.StatusServiceUnavailable, errors.New("checkpoint export awaits subject registration")
	}
	if _, err := os.Lstat(t.Path); !errors.Is(err, os.ErrNotExist) {
		return http.StatusConflict, errors.New("unregistered export requires an empty staging path")
	}
	return http.StatusOK, nil
}

func exportSealStatus(err error) int {
	if errors.Is(err, errSealConflict) {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

// Called under the subject commit lock on both sides of the unlocked bundle
// copy. In particular, a timed-out export may still be copying when its abort
// arrives. It must not re-seal the source after the abort was acknowledged.
func (s *fastSandboxPolicyServer) checkExportSeal(p *subjectStateDir, subj subject.Subject, fence subject.Fencing, t *actionhandler.SnapshotTransfer) error {
	if !t.Sealed() {
		return nil
	}
	s.mu.RLock()
	guard := s.checkpointFences[subj]
	epoch := s.checkpointEpoch
	s.mu.RUnlock()
	if guard.vault != nil || guard.policy != nil {
		return errSealConflict
	}
	if c := t.Checkpoint; c != nil && (c.HandlerInstanceID != s.instanceID || c.Epoch < guard.minEpoch || c.Epoch > epoch) {
		return errSealConflict
	}
	owner, marker, err := p.readSeal(subj)
	if err != nil || marker == nil {
		return err
	}
	if owner == nil && t.Checkpoint == nil {
		return nil
	}
	if owner == nil || t.Checkpoint == nil || owner.Fence != fence || owner.Checkpoint != *t.Checkpoint {
		return errSealConflict
	}
	return nil
}

func (p *subjectStateDir) writeCheckpointSeal(subj subject.Subject, fence subject.Fencing, checkpoint *actionhandler.CheckpointExport, fileless bool) error {
	if checkpoint == nil {
		return p.seal(subj)
	}
	data, err := json.Marshal(checkpointSeal{Fence: fence, Checkpoint: *checkpoint, Fileless: fileless})
	if err != nil {
		return err
	}
	return p.persistCheckpointSeal(subj, data)
}

func (p *subjectStateDir) persistCheckpointSeal(subj subject.Subject, data []byte) error {
	path, err := p.markerFor(subj)
	if err != nil {
		return err
	}
	file, err := p.newFile(path)
	if err != nil {
		return err
	}
	if data == nil {
		if err := restoreVaultFile(file, policy.NewFileSnapshot(path, nil, false)); err != nil {
			return errors.New("checkpoint seal removal unconfirmed")
		}
		return nil
	}
	if state, err := file.SaveRaw(data); err != nil || state != policy.FileCommitted {
		return fmt.Errorf("checkpoint seal write unconfirmed (%v): %v", state, err)
	}
	return nil
}

// Import rolls back the state file on failure. Restore the matching marker
// too, even if unlink succeeded but its directory sync was inconclusive.
func (p *subjectStateDir) unsealForImport(subj subject.Subject, marker []byte, requireRecovery func(string)) error {
	if marker == nil {
		return p.unseal(subj)
	}
	if err := p.persistCheckpointSeal(subj, nil); err != nil {
		p.restoreImportSeal(subj, marker, requireRecovery)
		return err
	}
	return nil
}

func (p *subjectStateDir) restoreImportSeal(subj subject.Subject, marker []byte, requireRecovery func(string)) {
	var err error
	if marker == nil {
		err = p.seal(subj)
	} else {
		err = p.persistCheckpointSeal(subj, marker)
	}
	if err != nil {
		requireRecovery("seal restore after failed import was inconclusive")
	}
}

func (s *fastSandboxPolicyServer) abortCheckpointExport(env *actionhandler.Envelope) (int, error) {
	subj := subject.FromSandboxUID(env.Sandbox.UID)
	fence := subject.FromRevision(env)
	c := *env.Snapshot.Checkpoint
	unlock := s.lockSubjectCommit(subj)
	defer unlock()

	vault := env.Operation == actionhandler.OperationVaultAbortExport
	var dir *subjectStateDir
	var sealed bool
	s.mu.RLock()
	current, registered := s.subjFence[subj]
	guard := s.checkpointFences[subj]
	epoch := s.checkpointEpoch
	pending := &guard.policy
	rebinding := s.subjectRebindingLocked(subj)
	if vault && s.vaultFiles != nil {
		pending = &guard.vault
		dir = &s.vaultFiles.subjectStateDir
		sealed = s.vaultSealedLocked(subj)
	} else if !vault && s.policyFiles != nil {
		dir = &s.policyFiles.subjectStateDir
		sealed = s.policies[subj] != nil && s.policies[subj].sealed
	}
	s.mu.RUnlock()
	if dir == nil || rebinding || s.vaultRecoveryActive() || s.policyRecoveryActive() {
		return http.StatusServiceUnavailable, errors.New("checkpoint abort unavailable during recovery or without persistence")
	}
	if (registered && current != fence) || (c.HandlerInstanceID == s.instanceID && c.Epoch > epoch) {
		return http.StatusConflict, errSealConflict
	}

	owner, marker, err := dir.readSeal(subj)
	if err != nil {
		return http.StatusServiceUnavailable, err
	}
	if marker == nil && *pending != nil {
		owner = *pending
	}
	if (marker != nil || sealed || owner != nil) && (owner == nil || owner.Fence != fence || owner.Checkpoint != c) {
		return http.StatusConflict, errSealConflict
	}
	// Confirm absence even on retry after an uncertain unlink. No bundle
	// path, revision change or new policy publication participates in abort.
	if err := dir.persistCheckpointSeal(subj, nil); err != nil {
		// The marker proves that this subject had a seal, so an unknown UID
		// cannot grow the map. A restarted Handler has no registration yet.
		if owner != nil {
			*pending = owner
			s.mu.Lock()
			s.checkpointFences[subj] = guard
			s.mu.Unlock()
		}
		return http.StatusServiceUnavailable, err
	}

	var keyID string
	var heal bool
	s.mu.Lock()
	*pending = nil
	if registered && c.HandlerInstanceID == s.instanceID {
		guard.minEpoch = max(guard.minEpoch, c.Epoch+1)
		s.checkpointEpoch = max(s.checkpointEpoch, guard.minEpoch)
	}
	if registered || guard != (checkpointFence{}) {
		s.checkpointFences[subj] = guard
	} else {
		delete(s.checkpointFences, subj)
	}
	if vault {
		if entry, ok := s.vaults[subj]; ok {
			entry.sealed = false
			s.setSubjectVaultEntryLocked(subj, entry)
			keyID = entry.localKeyID
			heal = entry.vaultStateUnknown
		}
	} else if entry := s.policies[subj]; entry != nil {
		if entry.sealsNothing() {
			// Left behind, it would supersede the next binding input.
			delete(s.policies, subj)
			delete(s.pendingPolicies, subj)
		}
		entry.sealed = false
	}
	s.mu.Unlock()
	// Healing and key rotation skip a sealed Vault, so catch up now. The
	// keyring may notify on reload and must be read outside s.mu.
	if heal {
		s.scheduleHealDegradedVaults()
	} else if kr := s.currentVaultKeyring(); keyID != "" && kr != nil && keyID != kr.ActiveKid() {
		s.scheduleSubjectVaultReseal(subj)
	}
	return http.StatusOK, nil
}
