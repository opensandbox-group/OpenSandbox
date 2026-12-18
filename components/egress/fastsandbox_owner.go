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
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/alibaba/opensandbox/internal/safego"
)

const (
	defaultRetiredOwnerTTL    = 24 * time.Hour
	defaultRetiredOwnerMinAge = 5 * time.Minute
	defaultMaxRetiredOwners   = 16384
	retiredOwnerGCTick        = 10 * time.Minute
)

// Owner records outlive policy/Vault deletion until bounded retired-tombstone
// GC evicts them. A retired UID is not reusable in this strict slice; callers
// create a new UID instead of rebinding.
type strictOwnerRecord struct {
	Version       string               `json:"version"`
	Mode          string               `json:"mode"`
	Owner         actionhandler.Owner  `json:"owner"`
	Phase         string               `json:"phase"`
	VaultContract *strictVaultContract `json:"vaultContract,omitempty"`
}

// Disabling the opt-in must not turn an existing strict domain into a v1
// writer. Older binaries remain outside this deployment contract.
func validateOwnerDomain(dir, version string) error {
	if version == constants.ActionsAPIVersionV2 || strings.TrimSpace(dir) == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json.owner") {
			return fmt.Errorf("strict owner records exist; Actions v1 cannot open this domain")
		}
	}
	return nil
}

func (s *fastSandboxPolicyServer) ownerFile(subj subject.Subject) (vaultFileStore, error) {
	s.mu.RLock()
	p := s.policyFiles
	s.mu.RUnlock()
	if p == nil {
		return nil, fmt.Errorf("strict owner persistence is unavailable")
	}
	// Use the same trusted directory and atomic writer, but never the policy
	// filename: ordinary policy deletion must not erase the owner fence.
	return p.ownerStoreFor(subj)
}

// The caller holds the subject owner stripe across this read and its effects.
// It fails closed while the subject's owner image is unconfirmed: Snapshot does
// not sync the directory, so a visible record left by an uncertain write is not
// proof of durability. Only the exclusive Actions v2 handler may observe such a
// record, via loadOwnerRecord, and must re-persist it before acting on it.
func (s *fastSandboxPolicyServer) readOwnerRecord(subj subject.Subject) (*strictOwnerRecord, error) {
	if s.ownerDurabilityUnconfirmed(subj) {
		return nil, fmt.Errorf("strict owner persistence is unconfirmed")
	}
	return s.loadOwnerRecord(subj)
}

func (s *fastSandboxPolicyServer) loadOwnerRecord(subj subject.Subject) (*strictOwnerRecord, error) {
	record, _, _, err := s.loadOwnerRecordSnapshot(subj)
	return record, err
}

func (s *fastSandboxPolicyServer) loadOwnerRecordSnapshot(subj subject.Subject) (*strictOwnerRecord, vaultFileStore, *policy.PolicyFileSnapshot, error) {
	f, err := s.ownerFile(subj)
	if err != nil {
		return nil, nil, nil, err
	}
	snapshot, err := f.Snapshot()
	if err != nil || !snapshot.Exists() {
		return nil, f, snapshot, err
	}
	var record strictOwnerRecord
	decoder := json.NewDecoder(bytes.NewReader(snapshot.Data()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return nil, f, snapshot, fmt.Errorf("invalid strict owner record: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF || record.Version != constants.ActionsAPIVersionV2 ||
		record.Mode != "legacy" || !record.Owner.Valid() || subject.FromSandboxUID(record.Owner.SandboxUID) != subj ||
		(record.Phase != "active" && record.Phase != "retiring" && record.Phase != "retired") {
		return nil, f, snapshot, fmt.Errorf("unsupported or inconsistent strict owner record")
	}
	if record.VaultContract != nil && !record.VaultContract.valid() {
		return nil, f, snapshot, fmt.Errorf("unsupported Vault writer contract")
	}
	return &record, f, snapshot, nil
}

func (s *fastSandboxPolicyServer) writeOwnerRecord(subj subject.Subject, owner actionhandler.Owner, phase string) error {
	record, f, snap, err := s.loadOwnerRecordSnapshot(subj)
	if err != nil {
		return err
	}
	_, err = s.writeOwnerRecordWithSnapshot(subj, record, f, snap, owner, phase)
	return err
}

func (s *fastSandboxPolicyServer) evictOwnerStore(subj subject.Subject) {
	s.mu.RLock()
	pp := s.policyFiles
	s.mu.RUnlock()
	if pp != nil {
		pp.evictOwnerStore(subj)
	}
}

func (s *fastSandboxPolicyServer) writeOwnerRecordWithSnapshot(subj subject.Subject, existing *strictOwnerRecord, f vaultFileStore, snap *policy.PolicyFileSnapshot, owner actionhandler.Owner, phase string) (*strictOwnerRecord, error) {
	if existing != nil && !existing.Owner.Matches(owner) {
		return nil, fmt.Errorf("owner changed")
	}
	// A visible record is durable unless an owner write in this process ended
	// uncertain: a restarted process flushes earlier renames through its first
	// directory-sync preflight.
	if existing != nil && existing.Phase == phase && existing.Version == constants.ActionsAPIVersionV2 && existing.Mode == "legacy" && !s.ownerDurabilityUnconfirmed(subj) {
		if phase == "retired" {
			s.evictOwnerStore(subj)
			s.noteOwnerRetired(subj, time.Now())
		}
		return existing, nil
	}
	if f == nil {
		var err error
		f, err = s.ownerFile(subj)
		if err != nil {
			return nil, err
		}
	}
	var next strictOwnerRecord
	if existing != nil {
		next = *existing
	} else {
		next = strictOwnerRecord{Version: constants.ActionsAPIVersionV2, Mode: "legacy", Owner: owner}
	}
	next.Phase = phase
	data, err := json.Marshal(&next)
	if err != nil {
		return nil, err
	}
	target := f
	if snap != nil {
		target = wrapSnapshotReuse(f, snap)
	}
	state, err := target.SaveRaw(data)
	s.noteOwnerWrite(subj, state, err)
	if err != nil || state != policy.FileCommitted {
		return nil, fmt.Errorf("strict owner persistence not confirmed (state %v): %v", state, err)
	}
	if phase == "retired" {
		s.evictOwnerStore(subj)
		s.noteOwnerRetired(subj, time.Now())
	} else {
		s.clearOwnerRetired(subj)
	}
	return &next, nil
}

func (s *fastSandboxPolicyServer) ownerDurabilityUnconfirmed(subj subject.Subject) bool {
	_, unconfirmed := s.ownerUnconfirmed.Load(subj)
	return unconfirmed
}

// noteOwnerWrite records the outcome of every owner SaveRaw. FileUnchanged
// leaves the previous image (and its confirmation state) in place.
func (s *fastSandboxPolicyServer) noteOwnerWrite(subj subject.Subject, state policy.FileMutationState, err error) {
	switch {
	case err == nil && state == policy.FileCommitted:
		s.ownerUnconfirmed.Delete(subj)
	case state != policy.FileUnchanged:
		s.ownerUnconfirmed.Store(subj, struct{}{})
	}
}

func (s *fastSandboxPolicyServer) cleanOwnerSubject(subj subject.Subject) error {
	s.mu.RLock()
	residual := s.subjectHasLiveStateLocked(subj)
	s.mu.RUnlock()
	_, registered := s.reg.Fence(subj)
	if residual || registered {
		return fmt.Errorf("unclassified subject runtime state exists")
	}
	residual, err := s.subjectHasPersistentState(subj)
	if err != nil || residual {
		return fmt.Errorf("subject persistence is not confirmed empty")
	}
	return nil
}

func (s *fastSandboxPolicyServer) noteOwnerRetired(subj subject.Subject, at time.Time) {
	s.retiredOwnerMu.Lock()
	if s.retiredOwners == nil {
		s.retiredOwners = make(map[subject.Subject]time.Time)
	}
	if _, exists := s.retiredOwners[subj]; !exists {
		s.retiredOwners[subj] = at
	}
	overCap := s.maxRetiredOwners > 0 && len(s.retiredOwners) > s.maxRetiredOwners
	s.retiredOwnerMu.Unlock()
	if overCap && s.retiredOwnerWake != nil {
		select {
		case s.retiredOwnerWake <- struct{}{}:
		default:
		}
	}
}

func (s *fastSandboxPolicyServer) clearOwnerRetired(subj subject.Subject) {
	s.retiredOwnerMu.Lock()
	delete(s.retiredOwners, subj)
	s.retiredOwnerMu.Unlock()
}

type retiredOwnerCandidate struct {
	subj      subject.Subject
	retiredAt time.Time
}

func (s *fastSandboxPolicyServer) seedRetiredOwnersFromDisk(pp *policyPersistence) int {
	if pp == nil || strings.TrimSpace(pp.dir) == "" {
		return 0
	}
	s.retiredOwnerMu.Lock()
	alreadySeeded := s.retiredOwnerSeed
	s.retiredOwnerMu.Unlock()
	if alreadySeeded {
		return 0
	}
	entries, err := os.ReadDir(pp.dir)
	if err != nil {
		return 0
	}
	type discovered struct {
		subj    subject.Subject
		modTime time.Time
	}
	var found []discovered
	nonRetired := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json.owner") {
			continue
		}
		uid := strings.TrimSuffix(entry.Name(), ".json.owner")
		if !validVaultSubjectID(uid) {
			continue
		}
		subj := subject.FromSandboxUID(uid)
		lock := s.ownerLock(subj)
		lock.RLock()
		record, recErr := s.readOwnerRecord(subj)
		lock.RUnlock()
		if recErr != nil || record == nil {
			continue
		}
		if record.Phase != "retired" {
			nonRetired++
			continue
		}
		modTime := time.Now()
		if info, infoErr := entry.Info(); infoErr == nil {
			modTime = info.ModTime()
		}
		found = append(found, discovered{subj: subj, modTime: modTime})
	}
	s.retiredOwnerMu.Lock()
	if s.retiredOwners == nil {
		s.retiredOwners = make(map[subject.Subject]time.Time, len(found))
	}
	for _, item := range found {
		if _, exists := s.retiredOwners[item.subj]; !exists {
			s.retiredOwners[item.subj] = item.modTime
		}
	}
	s.retiredOwnerSeed = true
	s.retiredOwnerMu.Unlock()
	return nonRetired
}

// pruneRetiredOwnerRecords evicts retired .json.owner tombstones that have
// exceeded retiredOwnerTTL or maxRetiredOwners (oldest first), freeing file
// descriptors, inodes/tmpfs pages, and cached owner stores. Active, retiring,
// and unconfirmed owner records are never evicted, and at least one .json.owner
// record is retained when no active/retiring owners exist so validateOwnerDomain
// keeps blocking accidental Actions v1 downgrades across idle windows.
func (s *fastSandboxPolicyServer) pruneRetiredOwnerRecords(now time.Time) int {
	s.mu.RLock()
	pp := s.policyFiles
	activeOwners := len(s.actionOwners)
	v2 := s.actionsAPIVersion == constants.ActionsAPIVersionV2
	s.mu.RUnlock()
	if !v2 || pp == nil {
		return 0
	}
	diskNonRetired := s.seedRetiredOwnersFromDisk(pp)

	s.retiredOwnerMu.Lock()
	ttl := s.retiredOwnerTTL
	minAge := s.retiredOwnerMinAge
	maxCount := s.maxRetiredOwners
	candidates := make([]retiredOwnerCandidate, 0, len(s.retiredOwners))
	for subj, retiredAt := range s.retiredOwners {
		candidates = append(candidates, retiredOwnerCandidate{subj: subj, retiredAt: retiredAt})
	}
	s.retiredOwnerMu.Unlock()

	if len(candidates) == 0 {
		return 0
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].retiredAt.Equal(candidates[j].retiredAt) {
			return candidates[i].retiredAt.Before(candidates[j].retiredAt)
		}
		return candidates[i].subj < candidates[j].subj
	})

	minKeep := 0
	if activeOwners == 0 && diskNonRetired == 0 && maxCount > 0 {
		minKeep = 1
	}
	if len(candidates) <= minKeep {
		return 0
	}
	maxDeletable := len(candidates) - minKeep
	remaining := len(candidates)
	evicted := 0

	for _, cand := range candidates {
		if evicted >= maxDeletable {
			break
		}
		expired := ttl > 0 && !cand.retiredAt.IsZero() && !now.Before(cand.retiredAt.Add(ttl))
		pastMinAge := minAge <= 0 || cand.retiredAt.IsZero() || !now.Before(cand.retiredAt.Add(minAge))
		overCap := maxCount >= 0 && remaining > maxCount && pastMinAge
		if !overCap && !expired {
			continue
		}
		if s.tryEvictRetiredOwner(pp, cand.subj) {
			evicted++
			remaining--
		}
	}
	return evicted
}

func (s *fastSandboxPolicyServer) tryEvictRetiredOwner(pp *policyPersistence, subj subject.Subject) bool {
	lock := s.ownerLock(subj)
	lock.Lock()
	defer lock.Unlock()

	if s.ownerDurabilityUnconfirmed(subj) {
		return false
	}
	if _, registered := s.reg.Fence(subj); registered {
		s.clearOwnerRetired(subj)
		return false
	}
	s.mu.RLock()
	_, activeOwner := s.actionOwners[subj]
	liveState := s.subjectHasLiveStateLocked(subj)
	s.mu.RUnlock()
	if activeOwner || liveState {
		s.clearOwnerRetired(subj)
		return false
	}
	record, store, _, err := s.loadOwnerRecordSnapshot(subj)
	if err != nil {
		return false
	}
	if record == nil {
		pp.evictOwnerStore(subj)
		s.clearOwnerRetired(subj)
		return true
	}
	if record.Phase != "retired" {
		s.clearOwnerRetired(subj)
		return false
	}
	state, delErr := deleteFileNonDurable(store)
	if delErr != nil || (state != policy.FileCommitted && state != policy.FileUnchanged) {
		return false
	}
	pp.evictOwnerStore(subj)
	s.clearOwnerRetired(subj)
	return true
}

func (s *fastSandboxPolicyServer) startOwnerTombstoneGCJob() {
	s.mu.RLock()
	enabled := s.actionsAPIVersion == constants.ActionsAPIVersionV2 && s.policyFiles != nil
	s.mu.RUnlock()
	if !enabled {
		return
	}
	safego.Go(func() {
		s.pruneRetiredOwnerRecords(time.Now())
		ticker := time.NewTicker(retiredOwnerGCTick)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				s.pruneRetiredOwnerRecords(time.Now())
			case <-s.retiredOwnerWake:
				s.pruneRetiredOwnerRecords(time.Now())
			}
		}
	})
}
