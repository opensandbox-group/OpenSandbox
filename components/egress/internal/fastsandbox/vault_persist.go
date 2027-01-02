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

// Egress-held vault persistence (OSEP-0022 stage 2, OSEP-0040 at-rest sealing):
// one file per subject under <egress-volume>/vault/, so an egress restart
// recovers locally — no server re-push exists or is needed. When a vault
// keyring is configured, files are AEAD-sealed in memory under scope "local"
// before hitting disk. Ordering is persist → apply → ack (acked ⇒ durable and
// applied), reusing the policy-persistence machinery's three-state
// classification, snapshot restore, and recovery latch.
package fastsandbox

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/internal/safego"
)

// vaultRecoveryState is the recovery latch payload.
type vaultRecoveryState struct {
	reason string
}

// vaultPersistence owns the per-subject vault files: <dir>/<sandboxUid>.json.
type vaultPersistence struct {
	subjectStateDir

	keyIDMu   sync.RWMutex
	diskKeyID map[string]string
}

// newVaultPersistence prepares the vault directory (0700), sweeps staged
// leftovers, and seeds the on-disk key ID index once at startup.
func newVaultPersistence(dir string) (*vaultPersistence, error) {
	p := &vaultPersistence{
		diskKeyID: make(map[string]string),
	}
	if err := p.init(dir, "vault"); err != nil {
		return nil, err
	}
	p.scanDiskKeyIDs()
	return p, nil
}

// scanDiskKeyIDs seeds diskKeyID once at startup from existing <uid>.json files
// so status polls report on-disk key IDs even before Fastlet replays
// SET_BINDING after an egress restart, without adding per-poll disk I/O.
func (p *vaultPersistence) scanDiskKeyIDs() {
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		log.Warnf("vault persistence startup key scan skipped for %s: %v", p.dir, err)
		return
	}
	scanned := make(map[string]string)
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		uid := strings.TrimSuffix(name, ".json")
		if !validVaultSubjectID(uid) {
			continue
		}
		data, readErr := readBoundedBundle(filepath.Join(p.dir, name), maxVaultSnapshotBytes, errVaultSnapshotTooLarge)
		if readErr != nil {
			log.Warnf("vault persistence startup key scan skipped unreadable file %s: %v", name, readErr)
			continue
		}
		if kid := credentialvault.InspectVaultFileKeyID(data); kid != "" {
			scanned[uid] = kid
		}
	}
	p.keyIDMu.Lock()
	p.diskKeyID = scanned
	p.keyIDMu.Unlock()
}

func (p *vaultPersistence) setDiskKeyID(subj subject.Subject, kid string) {
	if p == nil {
		return
	}
	uid := vaultFileUID(subj)
	p.keyIDMu.Lock()
	defer p.keyIDMu.Unlock()
	if kid == "" {
		delete(p.diskKeyID, uid)
		return
	}
	if p.diskKeyID == nil {
		p.diskKeyID = make(map[string]string)
	}
	p.diskKeyID[uid] = kid
}

func (p *vaultPersistence) clearDiskKeyID(subj subject.Subject) {
	if p == nil {
		return
	}
	uid := vaultFileUID(subj)
	p.keyIDMu.Lock()
	delete(p.diskKeyID, uid)
	p.keyIDMu.Unlock()
}

func (p *vaultPersistence) syncDiskKeyIDFromSnapshot(subj subject.Subject, snap *policy.PolicyFileSnapshot) {
	if p == nil {
		return
	}
	if snap == nil || !snap.Exists() {
		p.clearDiskKeyID(subj)
		return
	}
	p.setDiskKeyID(subj, credentialvault.InspectVaultFileKeyID(snap.Data()))
}

func (p *vaultPersistence) collectDiskKeyIDs(dst map[string]struct{}) {
	if p == nil {
		return
	}
	p.keyIDMu.RLock()
	for _, kid := range p.diskKeyID {
		if kid != "" {
			dst[kid] = struct{}{}
		}
	}
	p.keyIDMu.RUnlock()
}

// purge removes the subject's file without a directory-fsync barrier and evicts
// the cached store.
func (p *vaultPersistence) purge(subj subject.Subject) error {
	err := p.purgeWithMode(subj, false)
	if err == nil {
		p.clearDiskKeyID(subj)
	}
	return err
}

type lazyVaultDiskProbe struct {
	checked             bool
	sealed              bool
	degraded            string
	vaultStateUnknown   bool
	allowLifecyclePurge bool
	localKeyID          string
}

func probeLazyVaultDiskState(vp *vaultPersistence, kw *credentialvault.KeyringWatcher, subj subject.Subject) lazyVaultDiskProbe {
	if vp == nil {
		return lazyVaultDiskProbe{}
	}
	out := lazyVaultDiskProbe{
		checked: true,
		sealed:  vp.isSealed(subj),
	}
	fileStore, err := vp.storeFor(subj)
	if err != nil {
		out.degraded = fmt.Sprintf("vault file store unavailable: %v", err)
		out.vaultStateUnknown = true
		return out
	}
	snapshot, err := fileStore.Snapshot()
	if err != nil {
		out.degraded = fmt.Sprintf("vault file unreadable: %v", err)
		out.vaultStateUnknown = true
		return out
	}
	if !snapshot.Exists() {
		vp.clearDiskKeyID(subj)
		return out
	}
	vf, _, openMeta, decodeErr := openVaultDataWithWatcher(snapshot.Data(), kw, credentialvault.VaultScopeLocal, vaultFileUID(subj))
	if decodeErr == nil && vf.Version == credentialvault.VaultFileVersion {
		if openMeta.Sealed {
			out.localKeyID = openMeta.Kid
		} else {
			out.localKeyID = credentialvault.VaultLocalKeyIDPlaintext
		}
		vp.setDiskKeyID(subj, out.localKeyID)
		return out
	}
	out.vaultStateUnknown = true
	out.allowLifecyclePurge = isSealedVaultDecodeError(decodeErr)
	out.localKeyID = credentialvault.InspectVaultFileKeyID(snapshot.Data())
	vp.setDiskKeyID(subj, out.localKeyID)
	out.degraded = "unreadable or unsupported vault file schema"
	return out
}

func applyLazyVaultDiskProbe(entry *vaultEntry, probe lazyVaultDiskProbe) {
	if !probe.checked {
		return
	}
	if probe.sealed {
		entry.sealed = true
	}
	entry.degraded = probe.degraded
	entry.vaultStateUnknown = probe.vaultStateUnknown
	entry.allowLifecyclePurge = probe.allowLifecyclePurge
	entry.localKeyID = probe.localKeyID
}

// inspectLazyVaultStateLocked discovers only whether a lazy vault must stay
// unavailable to the v1 relay path. Removal bindings have no policy against
// which to reload legacy contents, so this deliberately does not import or
// quarantine v1 files. Callers hold s.mu.
func (s *fastSandboxPolicyServer) inspectLazyVaultStateLocked(subj subject.Subject, entry *vaultEntry) {
	if s.vaultFiles == nil {
		return
	}
	probe := probeLazyVaultDiskState(s.vaultFiles, s.vaultKeyringWatcher(), subj)
	probe.sealed = entry.sealed
	applyLazyVaultDiskProbe(entry, probe)
}

// SetVaultFiles wires persistence under the relay handlers; nil (the default)
// keeps the vault memory-only.
func (s *fastSandboxPolicyServer) SetVaultFiles(vp *vaultPersistence) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vaultFiles = vp
}

// SetVaultKeyring wires the optional hot-reloading KEK keyring (OSEP-0040);
// nil preserves Plaintext v1 behavior. When activeKid rotates, live subjects'
// local vault files are asynchronously re-sealed under the new active key;
// when any keyring update adds or fixes keys, degraded sealed subjects attempt
// in-place self-healing without an egress restart.
func (s *fastSandboxPolicyServer) SetVaultKeyring(kw *credentialvault.KeyringWatcher) {
	if kw != nil {
		kw.SetOnKeyringChange(s.onVaultKeyringChanged)
	}
	s.vaultKeyring.Store(kw)
}

func (s *fastSandboxPolicyServer) onVaultKeyringChanged(kr *credentialvault.Keyring, activeKeyChanged bool) {
	if kr == nil {
		return
	}
	// Dispatch work asynchronously without acquiring s.mu or re-entering
	// KeyringWatcher.RefreshIfChanged on the caller's stack.
	if activeKeyChanged {
		s.scheduleLiveVaultReseal(kr)
	}
	s.scheduleHealDegradedVaults()
}

func (s *fastSandboxPolicyServer) hasHealableDegradedVaults() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, entry := range s.vaults {
		if entry.vaultStateUnknown && entry.allowLifecyclePurge {
			return true
		}
	}
	return false
}

func (s *fastSandboxPolicyServer) scheduleHealDegradedVaults() {
	if s.vaultKeyringWatcher() == nil {
		return
	}
	safego.Go(func() {
		if s.hasHealableDegradedVaults() {
			s.healDegradedVaults()
		}
	})
}

// healDegradedVaults re-attempts rehydrateVaultReload for subjects degraded by
// sealed-envelope decode failures (e.g., ErrUnknownVaultKeyID or wrong key
// material) after a live keyring hot-reload restores the missing/corrected key.
func (s *fastSandboxPolicyServer) healDegradedVaults() {
	if s.vaultRecoveryActive() || s.currentVaultKeyring() == nil {
		return
	}
	s.vaultResealMu.Lock()
	defer s.vaultResealMu.Unlock()

	s.mu.RLock()
	if s.vaultFiles == nil {
		s.mu.RUnlock()
		return
	}
	subjects := make([]subject.Subject, 0)
	for subj, entry := range s.vaults {
		if entry.vaultStateUnknown && entry.allowLifecyclePurge {
			subjects = append(subjects, subj)
		}
	}
	s.mu.RUnlock()

	for _, subj := range subjects {
		if s.ctx != nil && s.ctx.Err() != nil {
			return
		}
		if s.vaultRecoveryActive() || s.currentVaultKeyring() == nil {
			return
		}
		s.healDegradedVaultSubject(subj)
	}
}

func (s *fastSandboxPolicyServer) healDegradedVaultSubject(subj subject.Subject) {
	if s.subjectRebinding(subj) {
		return
	}
	unlockCommit := s.lockSubjectCommit(subj)
	defer unlockCommit()

	fence, registered := s.reg.Fence(subj)
	if !registered {
		return
	}
	pol := s.vaultValidationPolicy(subj)
	s.mu.RLock()
	if s.subjectRebindingLocked(subj) || !s.fenceMatchesLocked(subj, fence) {
		s.mu.RUnlock()
		return
	}
	entry, ok := s.vaults[subj]
	// A reload may delete the file, so it waits for a pending checkpoint abort.
	if !ok || entry.fence != fence || !entry.vaultStateUnknown || !entry.allowLifecyclePurge || s.checkpointFences[subj].vault != nil {
		s.mu.RUnlock()
		return
	}
	pEntry := s.policies[subj]
	policyDegraded := pEntry != nil && pEntry.degraded != ""
	s.mu.RUnlock()

	s.rehydrateVaultReload(subj, fence, pol, policyDegraded)

	s.mu.Lock()
	if cur, live := s.vaults[subj]; live && cur.fence == fence && !cur.vaultStateUnknown && cur.degraded == "" {
		s.recordSubjectSnapshotLocked(subj, fence)
		log.Infof("subject %s: degraded vault self-healed after keyring hot-reload", subj)
	}
	s.mu.Unlock()
}

func (s *fastSandboxPolicyServer) vaultKeyringWatcher() *credentialvault.KeyringWatcher {
	return s.vaultKeyring.Load()
}

func (s *fastSandboxPolicyServer) currentVaultKeyring() *credentialvault.Keyring {
	kw := s.vaultKeyringWatcher()
	if kw == nil {
		return nil
	}
	return kw.Current()
}

func (s *fastSandboxPolicyServer) vaultKeyringCachedReloadError() string {
	kw := s.vaultKeyringWatcher()
	if kw == nil {
		return ""
	}
	return kw.CachedReloadError()
}

func (s *fastSandboxPolicyServer) scheduleLiveVaultReseal(_ *credentialvault.Keyring) {
	if s.vaultKeyringWatcher() == nil {
		return
	}
	safego.Go(func() {
		s.resealLiveVaults()
	})
}

func (s *fastSandboxPolicyServer) scheduleSubjectVaultReseal(subj subject.Subject) {
	if s.vaultKeyringWatcher() == nil {
		return
	}
	safego.Go(func() {
		s.resealSingleVault(subj)
	})
}

// resealLiveVaults re-seals all healthy, unsealed live subjects' local vault
// files under the latest activeKid so long-lived sandboxes migrate off
// retiring keys before Step 3 key retirement.
func (s *fastSandboxPolicyServer) resealLiveVaults() {
	if s.vaultRecoveryActive() {
		return
	}
	s.vaultResealMu.Lock()
	defer s.vaultResealMu.Unlock()

	if s.currentVaultKeyring() == nil {
		return
	}
	s.mu.RLock()
	vp := s.vaultFiles
	if vp == nil {
		s.mu.RUnlock()
		return
	}
	subjects := make([]subject.Subject, 0, len(s.vaults))
	for subj, entry := range s.vaults {
		if entry.store != nil && entry.degraded == "" && !entry.vaultStateUnknown && !entry.sealed && s.vaultExportsInFlight[subj] == 0 {
			subjects = append(subjects, subj)
		}
	}
	s.mu.RUnlock()

	for _, subj := range subjects {
		if s.ctx != nil && s.ctx.Err() != nil {
			return
		}
		if s.vaultRecoveryActive() {
			return
		}
		s.resealSubjectVault(vp, subj)
	}
}

func (s *fastSandboxPolicyServer) resealSingleVault(subj subject.Subject) {
	if s.vaultRecoveryActive() {
		return
	}
	s.vaultResealMu.Lock()
	defer s.vaultResealMu.Unlock()

	if s.ctx != nil && s.ctx.Err() != nil {
		return
	}
	if s.vaultRecoveryActive() || s.currentVaultKeyring() == nil {
		return
	}
	s.mu.RLock()
	vp := s.vaultFiles
	s.mu.RUnlock()
	if vp == nil {
		return
	}
	s.resealSubjectVault(vp, subj)
}

func (s *fastSandboxPolicyServer) resealSubjectVault(vp *vaultPersistence, subj subject.Subject) {
	if s.subjectRebinding(subj) {
		return
	}
	unlockCommit := s.lockSubjectCommit(subj)
	defer unlockCommit()

	// Re-read the active keyring inside the per-subject commit lock so a
	// lagging rotation goroutine can never downgrade a file back to an older
	// activeKid after a subsequent rotation has already occurred.
	kr := s.currentVaultKeyring()
	if kr == nil || s.vaultRecoveryActive() {
		return
	}
	activeKid := kr.ActiveKid()

	fence, registered := s.reg.Fence(subj)
	if !registered {
		return
	}
	s.mu.RLock()
	if s.subjectRebindingLocked(subj) || !s.fenceMatchesLocked(subj, fence) || s.vaultExportsInFlight[subj] > 0 {
		s.mu.RUnlock()
		return
	}
	entry, ok := s.vaults[subj]
	if !ok || entry.fence != fence || entry.store == nil || entry.degraded != "" || entry.vaultStateUnknown || s.vaultSealedLocked(subj) {
		s.mu.RUnlock()
		return
	}
	full, fullErr := entry.store.Full()
	s.mu.RUnlock()
	if fullErr != nil || vp.isSealed(subj) {
		return
	}

	fs, err := vp.storeFor(subj)
	if err != nil {
		log.Warnf("subject %s: live vault re-seal skipped (store unavailable): %v", subj, err)
		return
	}
	snap, err := fs.Snapshot()
	if err != nil {
		return
	}
	if !snap.Exists() {
		vp.clearDiskKeyID(subj)
		return
	}
	if credentialvault.IsSealedWith(snap.Data(), activeKid, credentialvault.VaultScopeLocal) {
		vp.setDiskKeyID(subj, activeKid)
		s.mu.Lock()
		s.setVaultLocalKeyIDLocked(subj, fence, activeKid)
		s.mu.Unlock()
		return
	}
	payload, err := credentialvault.SealVaultFile(fence.RuntimeInstanceID, fence.AttachmentID, full.Revision, credentialvault.VaultFileBody{
		Credentials: full.Credentials,
		Bindings:    full.Bindings,
	}, kr, credentialvault.VaultScopeLocal, vaultFileUID(subj))
	if err != nil {
		log.Warnf("subject %s: live vault re-seal encode failed: %v", subj, err)
		return
	}
	if err := s.persistVaultCandidate(
		vp,
		subj,
		func(store vaultFileStore) (policy.FileMutationState, error) {
			return store.SaveRaw(payload)
		},
		func() error {
			s.mu.Lock()
			s.setVaultLocalKeyIDLocked(subj, fence, activeKid)
			s.mu.Unlock()
			return nil
		},
	); err != nil {
		log.Warnf("subject %s: live vault re-seal persist failed: %v", subj, err)
		return
	}
	log.Infof("subject %s: local vault file re-sealed under activeKid=%s (revision %d)", subj, activeKid, full.Revision)
}

func (s *fastSandboxPolicyServer) encodeLocalVaultPayload(subj subject.Subject, fence subject.Fencing, revision int64, body credentialvault.VaultFileBody) ([]byte, string, error) {
	plain, err := credentialvault.EncodeVaultFile(fence.RuntimeInstanceID, fence.AttachmentID, revision, body)
	if err != nil {
		return nil, "", err
	}
	if kr := s.currentVaultKeyring(); kr != nil {
		sealed, sealErr := credentialvault.SealVaultBytes(plain, kr, credentialvault.VaultScopeLocal, vaultFileUID(subj))
		if sealErr != nil {
			return nil, "", sealErr
		}
		return sealed, kr.ActiveKid(), nil
	}
	return plain, credentialvault.VaultLocalKeyIDPlaintext, nil
}

func (s *fastSandboxPolicyServer) setVaultLocalKeyIDLocked(subj subject.Subject, fence subject.Fencing, localKeyID string) {
	if e, ok := s.vaults[subj]; ok && e.fence == fence {
		e.localKeyID = localKeyID
		s.setSubjectVaultEntryLocked(subj, e)
	}
}

func (s *fastSandboxPolicyServer) vaultLocalKeyIDs() []string {
	s.mu.RLock()
	vp := s.vaultFiles
	seen := make(map[string]struct{}, len(s.vaults))
	for _, e := range s.vaults {
		if e.localKeyID != "" {
			seen[e.localKeyID] = struct{}{}
		}
	}
	s.mu.RUnlock()
	if vp != nil {
		vp.collectDiskKeyIDs(seen)
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for kid := range seen {
		out = append(out, kid)
	}
	sort.Strings(out)
	return out
}

func (s *fastSandboxPolicyServer) openVaultData(data []byte, expectedScope, sandboxUID string) (credentialvault.VaultFile, credentialvault.VaultFileBody, credentialvault.OpenVaultMeta, error) {
	vf, body, meta, _, err := openVaultDataWithWatcherTracked(data, s.vaultKeyringWatcher(), expectedScope, sandboxUID)
	return vf, body, meta, err
}

func openVaultDataWithWatcher(data []byte, kw *credentialvault.KeyringWatcher, expectedScope, sandboxUID string) (credentialvault.VaultFile, credentialvault.VaultFileBody, credentialvault.OpenVaultMeta, error) {
	vf, body, meta, _, err := openVaultDataWithWatcherTracked(data, kw, expectedScope, sandboxUID)
	return vf, body, meta, err
}

func openVaultDataWithWatcherTracked(data []byte, kw *credentialvault.KeyringWatcher, expectedScope, sandboxUID string) (credentialvault.VaultFile, credentialvault.VaultFileBody, credentialvault.OpenVaultMeta, *credentialvault.Keyring, error) {
	var kr *credentialvault.Keyring
	if kw != nil {
		kr = kw.Current()
	}
	vf, body, meta, err := credentialvault.OpenVaultFile(data, kr, expectedScope, sandboxUID)
	if err != nil && kw != nil && (errors.Is(err, credentialvault.ErrUnknownVaultKeyID) || errors.Is(err, credentialvault.ErrVaultDecryptFailed)) {
		// Force an immediate re-read in case kubelet just swapped the Secret
		// volume symlink (adding a key or correcting key material) before the
		// background ticker ran.
		if refreshed, reloadErr := kw.ReloadNow(); reloadErr == nil && refreshed != nil && refreshed != kr {
			vf, body, meta, err = credentialvault.OpenVaultFile(data, refreshed, expectedScope, sandboxUID)
			return vf, body, meta, refreshed, err
		}
	}
	return vf, body, meta, kr, err
}

// isSealedVaultDecodeError reports errors opening a recognized sealed vault
// envelope whose key, authentication tag, AAD scope/UID, or encrypted fields
// cannot be decoded by this egress instance.
func isSealedVaultDecodeError(err error) bool {
	return errors.Is(err, credentialvault.ErrUnknownVaultKeyID) ||
		errors.Is(err, credentialvault.ErrVaultDecryptFailed) ||
		errors.Is(err, credentialvault.ErrVaultScopeMismatch) ||
		errors.Is(err, credentialvault.ErrMalformedSealedVault)
}

// isUnrecognizedVaultSchemaError reports local vault file errors where the
// writer's schema/format is newer than this egress binary or encryption is
// unconfigured — files that even lifecycle cleanup or pre-registration import
// must preserve rather than unlink or overwrite.
func isUnrecognizedVaultSchemaError(err error) bool {
	return errors.Is(err, credentialvault.ErrUnsupportedFileVersion) ||
		errors.Is(err, credentialvault.ErrUnsupportedVaultFormat) ||
		errors.Is(err, credentialvault.ErrVaultKeyringUnconfigured)
}

// isPreservedVaultFileError reports errors where an unreadable local vault
// file must be preserved on disk rather than quarantined or overwritten.
func isPreservedVaultFileError(err error) bool {
	return isUnrecognizedVaultSchemaError(err) || isSealedVaultDecodeError(err)
}

// purgeVaultFile removes the subject's persisted slice (rebind or terminal
// cleanup). Best effort: a failed purge leaves a file that its recorded fence
// keeps out of every later registration.
func (s *fastSandboxPolicyServer) purgeVaultFile(subj subject.Subject) error {
	s.mu.RLock()
	vp := s.vaultFiles
	s.mu.RUnlock()
	if vp == nil {
		return nil
	}
	err := vp.purge(subj)
	if err != nil {
		log.Errorf("subject %s: vault file purge failed (leftover stays fenced out): %v", subj, err)
	}
	return err
}

// vaultPurgeMemoryStatusLocked checks in-memory vault entry protection under s.mu.
func (s *fastSandboxPolicyServer) vaultPurgeMemoryStatusLocked(subj subject.Subject) (int, error) {
	if entry, ok := s.vaults[subj]; ok && entry.vaultStateUnknown && !entry.allowLifecyclePurge {
		return http.StatusServiceUnavailable, errors.New("vault state is unknown; refusing lifecycle purge")
	}
	return 0, nil
}

// vaultPurgeStatus checks whether lifecycle cleanup may unlink the subject's
// vault file, running disk inspection outside s.mu. Callers serialize lifecycle
// and commit operations on the subject before invoking it.
func (s *fastSandboxPolicyServer) vaultPurgeStatus(subj subject.Subject) (int, error) {
	s.mu.RLock()
	status, err := s.vaultPurgeMemoryStatusLocked(subj)
	vp := s.vaultFiles
	s.mu.RUnlock()
	if err != nil || vp == nil {
		return status, err
	}
	fileStore, err := vp.storeFor(subj)
	if err != nil {
		return http.StatusServiceUnavailable, fmt.Errorf("vault purge state unavailable: %w", err)
	}
	snapshot, err := fileStore.Snapshot()
	if err != nil {
		return http.StatusServiceUnavailable, fmt.Errorf("vault purge snapshot unavailable: %w", err)
	}
	if !snapshot.Exists() {
		return 0, nil
	}
	_, _, _, decodeErr := s.openVaultData(snapshot.Data(), credentialvault.VaultScopeLocal, vaultFileUID(subj))
	if isUnrecognizedVaultSchemaError(decodeErr) {
		return http.StatusServiceUnavailable, errors.New("vault file schema is unknown or sealed without keyring; refusing lifecycle purge")
	}
	// Corrupt v1 files retain the pre-existing terminal cleanup behavior.
	// Unknown/higher schema versions (including reserved v2) and sealed files
	// without a configured keyring are preserved.
	return 0, nil
}

func normalizePurgeFailureStatus(status int) int {
	if status < 100 || status > 599 {
		return http.StatusInternalServerError
	}
	return status
}

type trackedVaultFileStore struct {
	vaultFileStore
	wroteData bool
	data      []byte
	deleted   bool
}

func (t *trackedVaultFileStore) SaveRaw(data []byte) (policy.FileMutationState, error) {
	state, err := t.vaultFileStore.SaveRaw(data)
	if err == nil && state == policy.FileCommitted {
		t.wroteData = true
		t.data = data
		t.deleted = false
	}
	return state, err
}

func (t *trackedVaultFileStore) SaveRawNonDurable(data []byte) (policy.FileMutationState, error) {
	state, err := t.vaultFileStore.SaveRawNonDurable(data)
	if err == nil && state == policy.FileCommitted {
		t.wroteData = true
		t.data = data
		t.deleted = false
	}
	return state, err
}

func (t *trackedVaultFileStore) Delete() (policy.FileMutationState, error) {
	state, err := t.vaultFileStore.Delete()
	if err == nil && (state == policy.FileCommitted || state == policy.FileUnchanged) {
		t.wroteData = false
		t.data = nil
		t.deleted = true
	}
	return state, err
}

// persistVaultCandidate runs the durable persist → apply → rollback protocol
// without requiring s.mu; callers hold the subject commit lock and acquire
// s.mu inside apply for in-memory state publication.
func (s *fastSandboxPolicyServer) persistVaultCandidate(
	vf *vaultPersistence,
	subj subject.Subject,
	persist func(vaultFileStore) (policy.FileMutationState, error),
	apply func() error,
) error {
	fs, err := vf.storeFor(subj)
	if err != nil {
		return fmt.Errorf("vault file store unavailable: %w", err)
	}
	before, err := fs.Snapshot()
	if err != nil {
		return fmt.Errorf("vault file snapshot: %w", err)
	}
	tracked := &trackedVaultFileStore{vaultFileStore: wrapSnapshotReuse(fs, before)}
	state, err := persist(tracked)
	switch {
	case err == nil && state == policy.FileCommitted:
		// Rename + parent-dir fsync done.
	case err == nil && state == policy.FileUnchanged:
		// Delete of an already-absent file (SaveRaw never returns this pair).
	case err == nil:
		// A success that did not confirm an effect is uncertain.
		state = policy.FileUnknown
		err = errors.New("vault file persist did not confirm durable completion")
	}
	if err != nil && state == policy.FileUnchanged {
		// Pre-rename failure: last-good intact — NACK without restore or latch.
		return err
	}
	if err != nil {
		// Publication attempted, durability unconfirmed: latch first (only a
		// restart reconciles), then restore so disk agrees with the untouched
		// live state.
		s.requireVaultRecoveryLocked("vault file persist outcome uncertain")
		if restoreErr := restoreVaultFile(fs, before); restoreErr != nil {
			log.Errorf("subject %s: vault file restore after uncertain persist: %v", subj, restoreErr)
			return fmt.Errorf("%w (restore also failed: %v)", err, restoreErr)
		}
		vf.syncDiskKeyIDFromSnapshot(subj, before)
		return err
	}
	if tracked.wroteData {
		vf.setDiskKeyID(subj, credentialvault.InspectVaultFileKeyID(tracked.data))
	} else if tracked.deleted {
		vf.clearDiskKeyID(subj)
	}
	// Durable. A failed apply rolls the file back — no latch while the
	// restore is confirmed.
	if applyErr := apply(); applyErr != nil {
		if restoreErr := restoreVaultFile(fs, before); restoreErr != nil {
			s.requireVaultRecoveryLocked("vault file restore after failed apply was inconclusive")
			log.Errorf("subject %s: vault file restore after failed apply: %v", subj, restoreErr)
			return fmt.Errorf("vault apply failed (%v) and restore failed (%v)", applyErr, restoreErr)
		}
		vf.syncDiskKeyIDFromSnapshot(subj, before)
		return fmt.Errorf("vault apply: %w", applyErr)
	}
	return nil
}

// restoreVaultFile reinstates the previous image and requires the machinery
// to confirm durable completion.
func restoreVaultFile(fs vaultFileStore, before *policy.PolicyFileSnapshot) error {
	state, err := fs.Restore(before)
	if err == nil && state != policy.FileCommitted {
		err = errors.New("vault file restore did not confirm durable completion")
	}
	return err
}

// requireVaultRecoveryLocked latches recovery (first reason wins): vault
// writes freeze until the process restarts and reconciles from the committed
// files. The latch is an atomic so the healthz probe reads it lock-free.
func (s *fastSandboxPolicyServer) requireVaultRecoveryLocked(reason string) {
	if s.vaultRecovery.Load() == nil {
		s.vaultRecovery.CompareAndSwap(nil, &vaultRecoveryState{reason: reason})
		log.Errorf("vault persistence recovery latched (writes frozen until restart): %s", reason)
	}
}

// vaultRecoveryActive reports whether the recovery latch freezes writes.
func (s *fastSandboxPolicyServer) vaultRecoveryActive() bool {
	return s.vaultRecovery.Load() != nil
}

// clearVaultDegradedLocked clears the subject's degraded mark after a
// successful relay write — a corrupt-file or retired-key subject recovers
// without recreation.
func (s *fastSandboxPolicyServer) clearVaultDegradedLocked(subj subject.Subject) {
	if e, ok := s.vaults[subj]; ok {
		e.degraded = ""
		e.vaultStateUnknown = false
		e.allowLifecyclePurge = false
		s.setSubjectVaultEntryLocked(subj, e)
	}
}

// degradedVaultUIDs lists the subjects with a degraded vault, as raw sandbox
// UIDs, sorted for stable surfacing.
func (s *fastSandboxPolicyServer) degradedVaultUIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.degradedVaultUIDsLocked()
}

// vaultHealthIssue is non-empty only for the process-level failure — the
// recovery latch. A per-subject degraded vault surfaces via the status
// payload's degradedVaults instead (see rehydrateVaultReload).
func (s *fastSandboxPolicyServer) vaultHealthIssue() string {
	if state := s.vaultRecovery.Load(); state != nil {
		return "vault persistence recovery required: " + state.reason
	}
	return ""
}

// degradedVaultUIDsLocked implements degradedVaultUIDs; callers hold s.mu.
func (s *fastSandboxPolicyServer) degradedVaultUIDsLocked() []string {
	var out []string
	for subj, e := range s.vaults {
		if e.degraded != "" {
			out = append(out, vaultFileUID(subj))
		}
	}
	sort.Strings(out)
	return out
}

// rehydrateVaultReload is the egress-restart recovery path: at (re)registration
// of a subject with no live vault slice, load its committed file, fenced by
// the full runtime identity:
//
//   - fence match → reload at the exact file revision
//   - mismatch → stale, purged (a reset — or an attachment-only rebind whose
//     purge outcome was uncertain — never inherits the predecessor's vault)
//   - corrupt/unreadable, or content the binding policy rejects → the
//     subject's vault is degraded (interception fails closed, policy
//     unaffected) and the file is quarantined so a restart cannot re-degrade
//     on it — except an unknown version, preserved for the newer writer. A
//     successful relay write clears the mark
//
// Removal SET_BINDINGS skip the reload: with no policy to revalidate against,
// the file stays fenced on disk until the next registration or terminal purge.
// An existing slice for this exact fence wins (duplicate SET_BINDING), unless
// it is the empty one a read or an export materializes after such a removal;
// one left under a different fence goes through the same file rules as a
// fresh registration.
// policyDegraded reports that the recorded policy itself degraded at this
// restart: the vault then degrades WITHOUT validation and WITHOUT
// quarantine (a deny-seeded validation would quarantine a HEALTHY vault
// whose binding hosts the tightened/unknown policy no longer covers —
// silently destroying persisted credentials on every restart until a
// policy/vault relay write heals it).
func (s *fastSandboxPolicyServer) rehydrateVaultReload(subj subject.Subject, fence subject.Fencing, pol *policy.NetworkPolicy, policyDegraded bool) {
	loadedLocked := func() bool {
		e, live := s.vaults[subj]
		if !live || e.fence != fence || e.vaultStateUnknown {
			return false
		}
		if e.lazyVaultProbe {
			_, err := e.store.Sanitized()
			return err == nil
		}
		return true
	}
	s.mu.RLock()
	vp := s.vaultFiles
	loaded := loadedLocked()
	s.mu.RUnlock()
	if loaded {
		return
	}
	if vp == nil {
		return
	}

	entry := vaultEntry{store: credentialvault.NewSubjectStore(), fence: fence}
	fs, err := vp.storeFor(subj)
	if err != nil {
		entry.degraded = fmt.Sprintf("vault file store unavailable: %v", err)
		entry.vaultStateUnknown = true
		log.Warnf("subject %s: %s", subj, entry.degraded)
		s.mu.Lock()
		if !loadedLocked() {
			s.setSubjectVaultEntryLocked(subj, entry)
		}
		s.mu.Unlock()
		return
	}
	reloadedOK := false
	var reloadedMeta credentialvault.OpenVaultMeta
	var openKeyring *credentialvault.Keyring
	snap, err := fs.Snapshot()
	switch {
	case err != nil:
		entry.degraded = fmt.Sprintf("vault file unreadable: %v", err)
		entry.vaultStateUnknown = true
		log.Warnf("subject %s: %s", subj, entry.degraded)
	case !snap.Exists():
		// Fresh subject has nothing persisted to recover.
		vp.clearDiskKeyID(subj)
	default:
		var vf credentialvault.VaultFile
		var body credentialvault.VaultFileBody
		var openMeta credentialvault.OpenVaultMeta
		var decErr error
		vf, body, openMeta, openKeyring, decErr = openVaultDataWithWatcherTracked(snap.Data(), s.vaultKeyringWatcher(), credentialvault.VaultScopeLocal, vaultFileUID(subj))
		switch {
		case decErr != nil && isPreservedVaultFileError(decErr):
			// A newer/unsupported schema (including reserved version 2) or a
			// sealed file whose keyring, key, tag, or AAD does not match must
			// remain preserved on disk; never quarantine or expose it as absent.
			entry.degraded = fmt.Sprintf("vault file not readable by this egress: %v", decErr)
			entry.vaultStateUnknown = true
			entry.allowLifecyclePurge = isSealedVaultDecodeError(decErr)
			entry.localKeyID = credentialvault.InspectVaultFileKeyID(snap.Data())
			vp.setDiskKeyID(subj, entry.localKeyID)
			log.Warnf("subject %s: %s (file preserved)", subj, entry.degraded)
		case decErr != nil:
			// Structurally corrupt: quarantine so the degradation cannot
			// outlive this process via the file.
			entry.degraded = fmt.Sprintf("corrupt vault file: %v", decErr)
			s.quarantineVaultFile(vp, subj, fs)
			log.Warnf("subject %s: %s", subj, entry.degraded)
		case policyDegraded:
			// The recorded policy degraded at this restart: hold the vault
			// degraded WITHOUT validating it against the deny fallback (a
			// deny-seeded validation would quarantine a HEALTHY vault) and
			// WITHOUT quarantining the file — a policy/vault relay write
			// heals the slice.
			entry.degraded = "held degraded: the recorded policy is degraded at this restart"
			if openMeta.Sealed {
				entry.localKeyID = openMeta.Kid
			} else {
				entry.localKeyID = credentialvault.VaultLocalKeyIDPlaintext
			}
			vp.setDiskKeyID(subj, entry.localKeyID)
			log.Warnf("subject %s: %s (file kept)", subj, entry.degraded)
		case (subject.Fencing{RuntimeInstanceID: vf.Incarnation, AttachmentID: vf.AttachmentID}).Matches(fence):
			if err := entry.store.Reload(vf.Revision, credentialvault.CreateRequest(body), pol); err != nil {
				entry.degraded = fmt.Sprintf("vault file reload rejected: %v", err)
				if openMeta.Sealed {
					entry.localKeyID = openMeta.Kid
				} else {
					entry.localKeyID = credentialvault.VaultLocalKeyIDPlaintext
				}
				vp.setDiskKeyID(subj, entry.localKeyID)
				log.Warnf("subject %s: %s (file kept; a policy/vault relay write heals the slice)", subj, entry.degraded)
			} else {
				reloadedOK = true
				reloadedMeta = openMeta
				if openMeta.Sealed {
					entry.localKeyID = openMeta.Kid
					log.Infof("subject %s: vault reloaded from file (sealed, kid=%s, version %d, revision %d, incarnation %s)", subj, openMeta.Kid, vf.Version, vf.Revision, vf.Incarnation)
				} else {
					entry.localKeyID = credentialvault.VaultLocalKeyIDPlaintext
					log.Infof("subject %s: vault reloaded from file (version %d, revision %d, incarnation %s)", subj, vf.Version, vf.Revision, vf.Incarnation)
				}
				vp.setDiskKeyID(subj, entry.localKeyID)
			}
		default:
			if _, delErr := fs.Delete(); delErr != nil {
				log.Warnf("subject %s: stale vault file purge failed (stays fenced out): %v", subj, delErr)
			} else {
				vp.clearDiskKeyID(subj)
				log.Infof("subject %s: stale vault file discarded (fence %s/%s ≠ %s/%s)", subj, vf.Incarnation, vf.AttachmentID, fence.RuntimeInstanceID, fence.AttachmentID)
			}
		}
	}
	// A durable seal marker (export acked, teardown not yet delivered)
	// restores the sealed entry across a restart: vault ops stay 409 until
	// REMOVE_BINDING purges or an import unseals.
	if vp.isSealed(subj) {
		entry.sealed = true
		log.Infof("subject %s: seal restored from marker (exported bundle pending)", subj)
	}
	installed := false
	s.mu.Lock()
	if !loadedLocked() {
		s.setSubjectVaultEntryLocked(subj, entry)
		installed = true
	}
	s.mu.Unlock()

	// If a live (unsealed) subject was reloaded from an older/retiring kid
	// (e.g., pre-registration VAULT_IMPORT followed by key rotation, or restart
	// after rotation) or from legacy Plaintext v1 after encryption was enabled,
	// asynchronously re-seal its local file under the current activeKid.
	if installed && reloadedOK && !entry.sealed {
		if kr := s.currentVaultKeyring(); kr != nil && (!reloadedMeta.Sealed || reloadedMeta.Kid != kr.ActiveKid()) {
			s.scheduleSubjectVaultReseal(subj)
		}
	}
	// If a concurrent keyring update landed after openVaultData failed against
	// openKeyring and before the degraded entry was published into s.vaults,
	// schedule a catch-up heal so the subject does not stay stuck at 503.
	if installed && entry.vaultStateUnknown && entry.allowLifecyclePurge {
		if kr := s.currentVaultKeyring(); kr != nil && kr != openKeyring {
			s.scheduleHealDegradedVaults()
		}
	}
}

// quarantineVaultFile unlinks a file that can never load again. Best effort:
// on failure the file stays and the subject remains degraded.
func (s *fastSandboxPolicyServer) quarantineVaultFile(vp *vaultPersistence, subj subject.Subject, fs vaultFileStore) {
	if _, err := fs.Delete(); err != nil {
		log.Errorf("subject %s: vault file quarantine failed (file left in place): %v", subj, err)
		return
	}
	vp.clearDiskKeyID(subj)
}
