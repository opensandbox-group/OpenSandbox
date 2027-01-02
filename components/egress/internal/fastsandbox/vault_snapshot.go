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

// Vault snapshot transfer across pause/resume (OSEP-0022 "Vault Lifecycle").
// VAULT_EXPORT copies the subject's vault file into the snapshot bundle
// strictly before the runtime teardown and seals the subject; VAULT_IMPORT
// lands the bundle file re-stamped with the restored fence — the only
// authorized incarnation transfer — through the same commit protocol as the
// relay writes. The invocation side (driver/Fastlet hooks, snapshot manifest)
// is platform work: until it lands this slice is unit-test only.
package fastsandbox

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

// maxVaultSnapshotBytes bounds a bundle read: covers both legacy Plaintext v1
// vault files and OSEP-0040 AEAD-sealed envelopes (base64 ciphertext expansion
// plus outer JSON framing), kept strictly <= 4 MiB.
const maxVaultSnapshotBytes = credentialvault.MaxSealedVaultBundleBytes

var errVaultSnapshotTooLarge = fmt.Errorf("vault bundle file exceeds %d bytes", maxVaultSnapshotBytes)

// applyVaultExport copies the subject's vault file into the bundle target and
// marks the subject sealed (SnapshotTransfer.Seal absent/true — the
// checkpoint flow); Seal=false is the seal-free template carry: the record
// is copied verbatim and the source keeps full relay CRUD. A subject
// without a vault file just seals (checkpoint) / exports nothing
// (template). Any
// failure leaves the subject unsealed and active; what the pause flow does
// with that is the caller's call — the fast-sandbox driver fails the pause
// checkpoint, so the teardown never runs without a bundle. A retried export
// re-copies idempotently (while sealed no vault op can change the source).
//
// Three phases: guards + a consistent source image under s.mu, the
// driver-owned copy without the lock (it may be slow; every action and vault
// op goes through s.mu), then a re-check under the lock — sealed only if the
// source is still the exact copied image, else 409. The recovery latch
// rejects the export in both guarded phases: with on-disk state unconfirmed,
// the copy plus the teardown purge would make uncertain bytes the only
// surviving vault content.
func (s *fastSandboxPolicyServer) applyVaultExport(env *actionhandler.Envelope) (int, error) {
	if s.vaultFiles == nil {
		return http.StatusInternalServerError, errors.New("vault export requires vault persistence (OPENSANDBOX_EGRESS_VAULT_DIR)")
	}
	subj := subject.FromSandboxUID(env.Sandbox.UID)
	fence := subject.FromRevision(env)
	target := strings.TrimSpace(env.Snapshot.Path)
	if s.reservesStatePath(target) {
		return http.StatusBadRequest, fmt.Errorf("vault bundle target %q must not live under a per-subject state directory", target)
	}
	// A subject that never registered (a sandbox created without an egress
	// binding, or after terminal cleanup) has no vault to carry: 200 so the
	// checkpoint proceeds — a 404 would fail every pause of a binding-less
	// sandbox. A registered subject under a stale fence still fails below.
	// Registry reads before the lock acquisitions (lock order: registry →
	// s.mu, see handleVaultRelayWrite).
	regFence, registered := s.reg.Fence(subj)
	if !registered {
		if env.Snapshot.Checkpoint != nil {
			return s.unregisteredExport(&s.vaultFiles.subjectStateDir, subj, env.Snapshot)
		}
		log.Infof("vault export: subject %s not registered; no vault to carry, checkpoint proceeds without it", subj)
		return http.StatusOK, nil
	}

	exportScope := env.Snapshot.EffectiveExportScope()

	// Track in-flight export so background key-rotation re-sealing never
	// mutates this subject's local file between Phase 1 and Phase 3.
	s.mu.Lock()
	if s.vaultExportsInFlight == nil {
		s.vaultExportsInFlight = make(map[subject.Subject]int)
	}
	s.vaultExportsInFlight[subj]++
	s.mu.Unlock()
	defer func() {
		checkLocalKeyID := ""
		s.mu.Lock()
		if n := s.vaultExportsInFlight[subj]; n <= 1 {
			delete(s.vaultExportsInFlight, subj)
			if entry, ok := s.vaults[subj]; ok && entry.store != nil && entry.degraded == "" && !entry.vaultStateUnknown && !entry.sealed {
				checkLocalKeyID = entry.localKeyID
			}
		} else {
			s.vaultExportsInFlight[subj] = n - 1
		}
		s.mu.Unlock()
		// Refresh keyring outside s.mu so reload notifications never run while
		// the global server mutex is held.
		if checkLocalKeyID != "" {
			if kr := s.currentVaultKeyring(); kr != nil && checkLocalKeyID != kr.ActiveKid() {
				s.scheduleSubjectVaultReseal(subj)
			}
		}
	}()

	// Phase 1: guards + consistent source image, serialized with vault commits.
	unlockCommit := s.lockSubjectCommit(subj)
	if err := s.checkExportSeal(&s.vaultFiles.subjectStateDir, subj, fence, env.Snapshot); err != nil {
		unlockCommit()
		return exportSealStatus(err), err
	}
	snap, bundlePayload, status, err := s.exportSourceImage(subj, fence, regFence, registered, exportScope, true)
	unlockCommit()
	if err != nil {
		return status, err
	}

	// Phase 2: no lock held across the driver-owned write or stale-target cleanup.
	if snap.Exists() {
		bundle, err := s.vaultFiles.openBundleForWrite(target)
		if err != nil {
			return http.StatusInternalServerError, fmt.Errorf("vault bundle target unavailable: %w", err)
		}
		state, err := bundle.SaveRaw(bundlePayload)
		if err != nil || state != policy.FileCommitted {
			return http.StatusInternalServerError, fmt.Errorf("vault bundle copy failed (state %v): %v", state, err)
		}
	} else {
		// Nothing to carry: a previous attempt may have left stale bytes at
		// the target — remove them without holding s.mu or running preflight
		// dir.Sync when target does not exist on disk.
		state, err := s.vaultFiles.removeBundleIfPresent(target)
		if err != nil || (state != policy.FileCommitted && state != policy.FileUnchanged) {
			return http.StatusInternalServerError, fmt.Errorf("vault bundle removal failed (state %v): %v", state, err)
		}
	}

	// Phase 3: re-check + seal; the fence is re-read fresh so a rebind
	// during the copy fails the export.
	regFence, registered = s.reg.Fence(subj)
	unlockCommit = s.lockSubjectCommit(subj)
	defer unlockCommit()
	if err := s.checkExportSeal(&s.vaultFiles.subjectStateDir, subj, fence, env.Snapshot); err != nil {
		return exportSealStatus(err), err
	}
	live, _, status, err := s.exportSourceImage(subj, fence, regFence, registered, exportScope, false)
	if err != nil {
		return status, err
	}
	if live.Exists() != snap.Exists() || (snap.Exists() && !bytes.Equal(live.Data(), snap.Data())) {
		return http.StatusConflict, fmt.Errorf("vault file changed during export for subject %s; bundle copy not sealed", subj)
	}
	// Seal-free template carry: the record was copied verbatim and the
	// source keeps full relay CRUD — no latch, bookkeeping untouched.
	if !env.Snapshot.Sealed() {
		if snap.Exists() {
			log.Infof("subject %s: vault exported to snapshot bundle, seal-free (template carry)", subj)
		} else {
			log.Infof("subject %s: no vault file to export, seal-free (template carry)", subj)
		}
		return http.StatusOK, nil
	}
	// Durable seal first (under lockSubjectCommit, outside s.mu): a restart
	// before REMOVE_BINDING must reload the entry sealed, or relay writes
	// would stale the taken bundle.
	if err := s.vaultFiles.writeCheckpointSeal(subj, fence, env.Snapshot.Checkpoint, !snap.Exists()); err != nil {
		return http.StatusInternalServerError, fmt.Errorf("vault seal marker: %w", err)
	}
	var lazyProbe lazyVaultDiskProbe
	s.mu.RLock()
	existing, hasEntry := s.vaults[subj]
	needLazyProbe := !hasEntry || existing.fence != fence || (existing.lazyVaultProbe && existing.vaultStateUnknown)
	vp := s.vaultFiles
	s.mu.RUnlock()
	if needLazyProbe {
		lazyProbe = probeLazyVaultDiskState(vp, s.vaultKeyringWatcher(), subj)
	}
	s.mu.Lock()
	if !s.fenceMatchesLocked(subj, fence) {
		s.mu.Unlock()
		return http.StatusNotFound, fmt.Errorf("vault export for unknown subject %s", subj)
	}
	s.materializeVaultEntryWithProbeLocked(subj, fence, lazyProbe)
	e := s.vaults[subj]
	e.sealed = true
	s.setSubjectVaultEntryLocked(subj, e)
	s.mu.Unlock()
	if snap.Exists() {
		log.Infof("subject %s: vault exported to snapshot bundle, subject sealed", subj)
	} else {
		log.Infof("subject %s: no vault file to export, subject sealed", subj)
	}
	return http.StatusOK, nil
}

// exportSourceImage runs the export guards under s.mu.RLock and reads the
// subject's vault file outside s.mu while the caller holds lockSubjectCommit.
// When buildBundle is true and a vault keyring is configured, the decoded
// VaultFile is AEAD-sealed in memory under exportScope before returning.
func (s *fastSandboxPolicyServer) exportSourceImage(subj subject.Subject, fence subject.Fencing, regFence subject.Fencing, registered bool, exportScope string, buildBundle bool) (*policy.PolicyFileSnapshot, []byte, int, error) {
	s.mu.RLock()
	if s.subjectRebindingLocked(subj) {
		s.mu.RUnlock()
		return nil, nil, http.StatusServiceUnavailable, fmt.Errorf("subject rebind in progress")
	}
	if !registered {
		s.mu.RUnlock()
		return nil, nil, http.StatusNotFound, fmt.Errorf("vault export for unknown subject %s", subj)
	}
	if !regFence.Matches(fence) {
		s.mu.RUnlock()
		return nil, nil, http.StatusConflict, fmt.Errorf("stale vault export (fence mismatch) for subject %s", subj)
	}
	if !s.fenceMatchesLocked(subj, fence) {
		s.mu.RUnlock()
		return nil, nil, http.StatusNotFound, fmt.Errorf("vault export for unknown subject %s", subj)
	}
	if recovery := s.vaultRecovery.Load(); recovery != nil {
		s.mu.RUnlock()
		return nil, nil, http.StatusServiceUnavailable, fmt.Errorf("vault persistence recovery required: %s", recovery.reason)
	}
	if entry, ok := s.vaults[subj]; ok && entry.vaultStateUnknown {
		s.mu.RUnlock()
		return nil, nil, http.StatusServiceUnavailable, errors.New("vault state is unknown; refusing snapshot export")
	}
	vp := s.vaultFiles
	s.mu.RUnlock()

	fs, err := vp.storeFor(subj)
	if err != nil {
		return nil, nil, http.StatusInternalServerError, fmt.Errorf("vault file store unavailable: %w", err)
	}
	snap, err := fs.Snapshot()
	if err != nil {
		return nil, nil, http.StatusInternalServerError, fmt.Errorf("vault file snapshot: %w", err)
	}
	if !snap.Exists() {
		return snap, nil, 0, nil
	}
	uid := vaultFileUID(subj)
	vf, body, _, decErr := s.openVaultData(snap.Data(), credentialvault.VaultScopeLocal, uid)
	if decErr != nil && errors.Is(decErr, credentialvault.ErrUnknownVaultKeyID) {
		// If a long-lived sandbox's local file is still encrypted under a
		// retired kid while its live in-memory Store is healthy for this exact
		// fence, export from memory and seal under the active key.
		if full, ok := s.liveVaultFullForExport(subj, fence); ok {
			vf = credentialvault.VaultFile{
				Version:      credentialvault.VaultFileVersion,
				Incarnation:  fence.RuntimeInstanceID,
				AttachmentID: fence.AttachmentID,
				Revision:     full.Revision,
			}
			body = credentialvault.VaultFileBody{
				Credentials: full.Credentials,
				Bindings:    full.Bindings,
			}
			decErr = nil
		}
	}
	if decErr != nil && isPreservedVaultFileError(decErr) {
		return nil, nil, http.StatusConflict, fmt.Errorf("vault file cannot be exported: %v", decErr)
	}
	// Carry only bytes attributable to the registered fence: a leftover
	// from a previous incarnation (purge failed) or a corrupt v1 file is
	// treated as absent, preserving the legacy behavior.
	if decErr != nil || vf.Incarnation != regFence.RuntimeInstanceID || vf.AttachmentID != regFence.AttachmentID {
		what := "unattributable fence"
		if decErr != nil {
			what = "unreadable"
		}
		log.Infof("subject %s: vault file not carried (%s)", subj, what)
		return policy.NewFileSnapshot("", nil, false), nil, 0, nil
	}
	if !buildBundle {
		return snap, nil, 0, nil
	}
	if kr := s.currentVaultKeyring(); kr != nil {
		sealed, sealErr := credentialvault.SealVaultFile(vf.Incarnation, vf.AttachmentID, vf.Revision, body, kr, exportScope, uid)
		if sealErr != nil {
			return nil, nil, http.StatusInternalServerError, fmt.Errorf("seal vault bundle: %w", sealErr)
		}
		return snap, sealed, 0, nil
	}
	return snap, snap.Data(), 0, nil
}

// applyVaultImport lands the bundle file as the subject's vault file,
// re-stamped with the restored fence from the envelope (restore may land on
// any Pod, so the recorded incarnation is replaced, not compared). The file
// goes through the commit protocol; the vault activates at the same
// data-plane-ready barrier as policy.
//
// The bundle is read and decoded before the lock. Delivery is at-least-once:
// a local revision newer than the bundle acks idempotently — relay writes
// after the first import are never rolled back. Unregistered (before
// SET_BINDING), only the file lands and the registration-time reload
// validates it; registered under the envelope fence, the content is
// validated on a scratch store before anything durable happens, and a
// rejected bundle is a 400 with last-good kept.
func (s *fastSandboxPolicyServer) applyVaultImport(env *actionhandler.Envelope) (int, error) {
	if s.vaultFiles == nil {
		return http.StatusInternalServerError, errors.New("vault import requires vault persistence (OPENSANDBOX_EGRESS_VAULT_DIR)")
	}
	subj := subject.FromSandboxUID(env.Sandbox.UID)
	fence := subject.FromRevision(env)
	source := strings.TrimSpace(env.Snapshot.Path)
	if s.reservesStatePath(source) {
		return http.StatusBadRequest, fmt.Errorf("vault bundle source %q must not live under a per-subject state directory", source)
	}

	// Read before locking; a missing/oversized/unreadable source is
	// permanent — the fastlet retry cannot repair it.
	data, err := readVaultBundle(source)
	if errors.Is(err, fs.ErrNotExist) {
		return http.StatusNotFound, fmt.Errorf("vault bundle file %q does not exist", source)
	}
	if errors.Is(err, errVaultSnapshotTooLarge) {
		return http.StatusBadRequest, err
	}
	if err != nil {
		return http.StatusInternalServerError, fmt.Errorf("vault bundle read failed: %w", err)
	}
	vf, body, openMeta, err := s.openVaultData(data, env.Snapshot.Scope, env.Sandbox.UID)
	if err != nil {
		if errors.Is(err, credentialvault.ErrVaultKeyringUnconfigured) || errors.Is(err, credentialvault.ErrUnknownVaultKeyID) {
			return http.StatusConflict, fmt.Errorf("vault bundle decryption unavailable: %v", err)
		}
		return http.StatusBadRequest, fmt.Errorf("invalid vault bundle file: %v", err)
	}

	// The whole import holds policyCommitMu (vault-write parity with
	// handleVaultRelayWrite): the validation policy and the registration
	// fence cannot change between the pre-reads and the commit. Lock
	// order: policyCommitMu → registry → s.mu.
	if s.subjectRebinding(subj) {
		return http.StatusServiceUnavailable, fmt.Errorf("subject rebind in progress")
	}
	unlockCommit := s.lockSubjectCommit(subj)
	defer unlockCommit()
	validation := s.vaultValidationPolicy(subj)
	s.mu.RLock()
	if s.subjectRebindingLocked(subj) {
		s.mu.RUnlock()
		return http.StatusServiceUnavailable, fmt.Errorf("subject rebind in progress")
	}
	// The latch freezes every vault file mutation; only a restart
	// reconciles (relay-write parity).
	if recovery := s.vaultRecovery.Load(); recovery != nil {
		s.mu.RUnlock()
		return http.StatusServiceUnavailable, fmt.Errorf("vault persistence recovery required: %s", recovery.reason)
	}
	if status, msg := s.vaultMitmWriteStatusLocked(); status != 0 {
		s.mu.RUnlock()
		return status, errors.New(msg)
	}
	if entry, ok := s.vaults[subj]; ok && entry.vaultStateUnknown {
		s.mu.RUnlock()
		return http.StatusServiceUnavailable, errors.New("vault state is unknown; refusing snapshot import")
	}
	registered := s.fenceMatchesLocked(subj, fence)
	_, known := s.subjFence[subj]
	vp := s.vaultFiles
	s.mu.RUnlock()
	if known && !registered {
		return http.StatusConflict, fmt.Errorf("stale vault import (fence mismatch) for subject %s", subj)
	}
	marker, status, err := s.checkImportSeal(&vp.subjectStateDir, subj, fence)
	if err != nil {
		return status, err
	}

	// At-least-once delivery: never roll a newer local revision back. The
	// guard requires the stored fence to match the envelope — a newer file
	// under an old incarnation is stale local state the import must
	// supersede, not ack.
	fileStore, fsErr := vp.storeFor(subj)
	if fsErr != nil {
		return http.StatusInternalServerError, fmt.Errorf("vault file store unavailable: %w", fsErr)
	}
	current, snapErr := fileStore.Snapshot()
	if snapErr != nil {
		return http.StatusInternalServerError, fmt.Errorf("vault file snapshot: %w", snapErr)
	}
	if current.Exists() {
		curVF, _, _, decErr := s.openVaultData(current.Data(), credentialvault.VaultScopeLocal, vaultFileUID(subj))
		if decErr != nil {
			// When registered (live subject), preserve any unreadable sealed or
			// newer-schema local file to avoid clobbering active state. Before
			// registration (!registered), align with vaultPurgeStatus: only
			// refuse overwrite for unknown schemas/formats or an unconfigured
			// keyring so a stale retired-key file left by a prior crashed pause
			// cannot wedge same-Pod ResumeSandbox.
			if (registered && isPreservedVaultFileError(decErr)) || (!registered && isUnrecognizedVaultSchemaError(decErr)) {
				return http.StatusConflict, fmt.Errorf("local vault file cannot be read (%v); refusing to overwrite it", decErr)
			}
		}
		if decErr == nil && curVF.Incarnation == fence.RuntimeInstanceID && curVF.AttachmentID == fence.AttachmentID && curVF.Revision > vf.Revision {
			log.Infof("subject %s: vault import superseded (local revision %d > bundle revision %d), idempotent ack", subj, curVF.Revision, vf.Revision)
			return http.StatusOK, nil
		}
	}
	if registered {
		// Validate before any durable effect — a permanently broken bundle
		// is a 400 with last-good kept, never half-open.
		if err := validateImportedVault(vf, body, validation); err != nil {
			return http.StatusBadRequest, fmt.Errorf("vault bundle rejected: %v", err)
		}
	}
	// Select the local sealing key inside lockSubjectCommit so a concurrent
	// activeKid rotation + resealLiveVaults pass cannot be overwritten by an
	// import that cached an older key before acquiring the commit lock.
	const maxUnregisteredResealAttempts = 3
	var (
		payload    []byte
		localKeyID string
	)
	for attempt := 0; ; attempt++ {
		payload, localKeyID, err = s.encodeLocalVaultPayload(subj, fence, vf.Revision, body)
		if err != nil {
			return http.StatusInternalServerError, fmt.Errorf("vault bundle re-stamp failed: %w", err)
		}
		err = s.persistVaultCandidate(
			vp,
			subj,
			func(fs vaultFileStore) (policy.FileMutationState, error) {
				return fs.SaveRaw(payload)
			},
			func() error {
				if !registered {
					// Before SET_BINDING: registration reloads and validates.
					return vp.unsealForImport(subj, marker, s.requireVaultRecoveryLocked)
				}
				return s.installImportedVault(subj, fence, vf, body, localKeyID, validation, vp, marker)
			},
		)
		if err != nil {
			log.Errorf("subject %s: vault import failed: %v", subj, err)
			status := http.StatusInternalServerError
			if recovery := s.vaultRecovery.Load(); recovery != nil {
				status = http.StatusServiceUnavailable
			}
			return status, errors.New("vault import persistence failure")
		}
		// The seal is released: a failed re-seal below must not restore it.
		marker = nil
		kr := s.currentVaultKeyring()
		if kr == nil || localKeyID == kr.ActiveKid() {
			break
		}
		if registered {
			s.scheduleSubjectVaultReseal(subj)
			break
		}
		// Unregistered (!registered) pre-registration import: activeKid rotated
		// while SaveRaw was in flight and no live s.vaults entry exists yet for
		// resealLiveVaults. Synchronously re-seal from the already-decoded body
		// under the new activeKid before acknowledging 200 OK.
		if attempt+1 >= maxUnregisteredResealAttempts {
			log.Warnf("subject %s: pre-registration vault import stayed on kid=%s after %d rotation catch-up attempts (activeKid=%s)", subj, localKeyID, maxUnregisteredResealAttempts, kr.ActiveKid())
			break
		}
	}
	if registered {
		if openMeta.Sealed {
			log.Infof("subject %s: vault imported from sealed snapshot bundle (kid=%s, scope=%s, revision %d, re-stamped to %s/%s)",
				subj, openMeta.Kid, openMeta.Scope, vf.Revision, fence.RuntimeInstanceID, fence.AttachmentID)
		} else {
			log.Infof("subject %s: vault imported from snapshot bundle (revision %d, re-stamped to %s/%s)",
				subj, vf.Revision, fence.RuntimeInstanceID, fence.AttachmentID)
		}
	} else {
		if openMeta.Sealed {
			log.Infof("subject %s: sealed vault bundle landed for the next registration (kid=%s, scope=%s, revision %d, re-stamped to %s/%s)",
				subj, openMeta.Kid, openMeta.Scope, vf.Revision, fence.RuntimeInstanceID, fence.AttachmentID)
		} else {
			log.Infof("subject %s: vault bundle landed for the next registration (revision %d, re-stamped to %s/%s)",
				subj, vf.Revision, fence.RuntimeInstanceID, fence.AttachmentID)
		}
	}
	return http.StatusOK, nil
}

// installImportedVault binds the imported revision into the live per-subject
// slice under the restored fence. A fresh Store is populated and unsealed
// outside s.mu and swapped atomically under s.mu.Lock so concurrent RLock
// readers never observe uncommitted credentials and a failed unseal leaves the
// live in-memory Store untouched when the file rolls back.
func (s *fastSandboxPolicyServer) installImportedVault(subj subject.Subject, fence subject.Fencing, vf credentialvault.VaultFile, body credentialvault.VaultFileBody, localKeyID string, validation *policy.NetworkPolicy, vp *vaultPersistence, marker []byte) error {
	store := credentialvault.NewSubjectStore()
	if err := store.Reload(vf.Revision, credentialvault.CreateRequest(body), validation); err != nil {
		return err
	}
	// Unseal only after the store accepted — a failed apply rolls the file
	// back and keeps both the seal and the previous in-memory Store intact.
	if err := vp.unsealForImport(subj, marker, s.requireVaultRecoveryLocked); err != nil {
		return err
	}
	s.mu.Lock()
	entry, ok := s.vaults[subj]
	if !ok || entry.fence != fence {
		entry = vaultEntry{store: store, fence: fence}
	} else {
		entry.store = store
	}
	entry.sealed = false
	entry.degraded = ""
	entry.vaultStateUnknown = false
	entry.allowLifecyclePurge = false
	entry.localKeyID = localKeyID
	s.setSubjectVaultEntryLocked(subj, entry)
	s.recordSubjectSnapshotLocked(subj, fence)
	s.mu.Unlock()
	return nil
}

// liveVaultFullForExport returns the authoritative live vault revision from
// memory when the subject has a healthy, non-degraded Store matching fence.
func (s *fastSandboxPolicyServer) liveVaultFullForExport(subj subject.Subject, fence subject.Fencing) (credentialvault.FullRevision, bool) {
	s.mu.RLock()
	entry, ok := s.vaults[subj]
	if !ok || entry.fence != fence || entry.store == nil || entry.degraded != "" || entry.vaultStateUnknown {
		s.mu.RUnlock()
		return credentialvault.FullRevision{}, false
	}
	full, err := entry.store.Full()
	s.mu.RUnlock()
	if err != nil {
		return credentialvault.FullRevision{}, false
	}
	return full, true
}

// validateImportedVault runs the imported revision through the exact Reload
// the live install will use, on a scratch store.
func validateImportedVault(vf credentialvault.VaultFile, body credentialvault.VaultFileBody, pol *policy.NetworkPolicy) error {
	scratch := credentialvault.NewSubjectStore()
	return scratch.Reload(vf.Revision, credentialvault.CreateRequest(body), pol)
}

// readVaultBundle reads the driver-staged bundle source with a hard size
// cap — a read-only lookup in the driver's trust domain, so plain bounded
// I/O suffices (writes keep the hardened atomic machinery).
func readVaultBundle(path string) ([]byte, error) {
	return readBoundedBundle(path, maxVaultSnapshotBytes, errVaultSnapshotTooLarge)
}
