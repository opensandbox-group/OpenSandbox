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
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
)

type blockingNftApplier struct {
	fakeNft
	onApplyPolicy func(ctx context.Context, s subject.Subject, pol *policy.NetworkPolicy) error
}

func (b *blockingNftApplier) ApplyPolicy(ctx context.Context, s subject.Subject, pol *policy.NetworkPolicy) error {
	if b.onApplyPolicy != nil {
		if err := b.onApplyPolicy(ctx, s, pol); err != nil {
			return err
		}
	}
	return b.fakeNft.ApplyPolicy(ctx, s, pol)
}

func TestFastSandboxShardedCommitLocksAllowConcurrentSubjectsAndReads(t *testing.T) {
	enteredA := make(chan struct{})
	enteredB := make(chan struct{})
	release := make(chan struct{})

	uidA := "conc-a"
	uidB := "conc-b"
	subjA := subject.FromSandboxUID(uidA)
	subjB := subject.FromSandboxUID(uidB)

	s, _, _ := fastSandboxTestServer(t)
	nft := &blockingNftApplier{}
	s.nft = nft
	// Ensure distinct commit stripes for the test subjects.
	require.NotEqual(t, s.subjectCommitStripe(subjA), s.subjectCommitStripe(subjB))

	require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uidA, "10.99.1.10", "rt-a", "att-a", 1, strPtr(policyAllow()))).Code)
	require.Equal(t, http.StatusOK, doAction(t, s, hookBody(t, uidA, "rt-a", "att-a", constants.HookDataPlaneReady)).Code)
	require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uidB, "10.99.1.11", "rt-b", "att-b", 1, strPtr(policyAllow()))).Code)
	require.Equal(t, http.StatusOK, doAction(t, s, hookBody(t, uidB, "rt-b", "att-b", constants.HookDataPlaneReady)).Code)

	nft.onApplyPolicy = func(_ context.Context, subj subject.Subject, _ *policy.NetworkPolicy) error {
		switch subj {
		case subjA:
			close(enteredA)
			<-release
		case subjB:
			close(enteredB)
		}
		return nil
	}

	var wg sync.WaitGroup
	wg.Add(1)
	var recACode int
	go func() {
		defer wg.Done()
		recACode = doPolicy(t, s, http.MethodPut, uidA, policyPutDoc(policyAllowAlt(), 0, false, false), "").Code
	}()

	select {
	case <-enteredA:
	case <-time.After(5 * time.Second):
		t.Fatal("subject A did not reach ApplyPolicy")
	}

	// While subject A is blocked inside nft.ApplyPolicy, subject B's write and
	// read-only GET must proceed concurrently without waiting on subject A.
	recGetB := doPolicy(t, s, http.MethodGet, uidB, "", "")
	require.Equal(t, http.StatusOK, recGetB.Code)

	recPutB := doPolicy(t, s, http.MethodPut, uidB, policyPutDoc(policyAllowAlt(), 0, false, false), "")
	require.Equal(t, http.StatusOK, recPutB.Code)

	select {
	case <-enteredB:
	default:
		t.Fatal("subject B ApplyPolicy should have completed while A was blocked")
	}

	// applyAlwaysOverlay holds policyCommitMu write lock, so it must wait until A finishes.
	overlayDone := make(chan error, 1)
	go func() {
		overlayDone <- s.applyAlwaysOverlay(nil, nil)
	}()
	select {
	case err := <-overlayDone:
		t.Fatalf("applyAlwaysOverlay completed while subject A commit was still in flight: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	close(release)
	wg.Wait()
	require.Equal(t, http.StatusOK, recACode)
	select {
	case err := <-overlayDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("applyAlwaysOverlay did not complete after A released")
	}
}

type blockingVaultFileStore struct {
	mu         sync.Mutex
	data       []byte
	exists     bool
	onSave     func()
	onSnapshot func()
	onDelete   func()
}

func (b *blockingVaultFileStore) Snapshot() (*policy.PolicyFileSnapshot, error) {
	if b.onSnapshot != nil {
		b.onSnapshot()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.exists {
		return policy.NewFileSnapshot("mem", nil, false), nil
	}
	cp := append([]byte(nil), b.data...)
	return policy.NewFileSnapshot("mem", cp, true), nil
}

func (b *blockingVaultFileStore) SaveRaw(data []byte) (policy.FileMutationState, error) {
	if b.onSave != nil {
		b.onSave()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append([]byte(nil), data...)
	b.exists = true
	return policy.FileCommitted, nil
}

func (b *blockingVaultFileStore) SaveRawNonDurable(data []byte) (policy.FileMutationState, error) {
	return b.SaveRaw(data)
}

func (b *blockingVaultFileStore) Restore(snap *policy.PolicyFileSnapshot) (policy.FileMutationState, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if snap == nil || !snap.Exists() {
		b.data = nil
		b.exists = false
		return policy.FileCommitted, nil
	}
	b.data = append([]byte(nil), snap.Data()...)
	b.exists = true
	return policy.FileCommitted, nil
}

func (b *blockingVaultFileStore) Delete() (policy.FileMutationState, error) {
	if b.onDelete != nil {
		b.onDelete()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = nil
	b.exists = false
	return policy.FileCommitted, nil
}

func TestFastSandboxVaultWriteReleasesServerMutexDuringPersist(t *testing.T) {
	s, _, _ := fastSandboxTestServer(t)
	uidA, uidB := "vault-io-a", "vault-io-b"
	subjA, subjB := subject.FromSandboxUID(uidA), subject.FromSandboxUID(uidB)
	require.NotEqual(t, s.subjectCommitStripe(subjA), s.subjectCommitStripe(subjB))

	persistEntered := make(chan struct{})
	releasePersist := make(chan struct{})

	vp := &vaultPersistence{
		dir: t.TempDir(),
		files: map[subject.Subject]vaultFileStore{
			subjA: &blockingVaultFileStore{
				onSave: func() {
					close(persistEntered)
					<-releasePersist
				},
			},
			subjB: &blockingVaultFileStore{},
		},
		newFile: func(string) (vaultFileStore, error) { return &blockingVaultFileStore{}, nil },
	}
	s.SetVaultFiles(vp)

	require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uidA, "10.99.2.10", "rt-a", "att-a", 1, vaultAllowPolicy())).Code)
	require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uidB, "10.99.2.11", "rt-b", "att-b", 1, vaultAllowPolicy())).Code)
	require.Equal(t, http.StatusCreated, doVault(t, s, http.MethodPost, uidB, vaultCredential(), "").Code)

	var wg sync.WaitGroup
	wg.Add(1)
	var codeA int
	go func() {
		defer wg.Done()
		codeA = doVault(t, s, http.MethodPost, uidA, vaultCredential(), "").Code
	}()

	select {
	case <-persistEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("vault write A did not reach file persist")
	}

	// While vault write A is blocked on disk I/O, s.mu must stay free so
	// unrelated subjects can read Vault and Policy without head-of-line blocking.
	doneB := make(chan int, 1)
	go func() {
		doneB <- doVault(t, s, http.MethodGet, uidB, "", "").Code
	}()
	select {
	case codeB := <-doneB:
		require.Equal(t, http.StatusOK, codeB)
	case <-time.After(2 * time.Second):
		close(releasePersist)
		t.Fatal("unrelated GET /vault blocked on global s.mu while another subject persisted")
	}

	close(releasePersist)
	wg.Wait()
	require.Equal(t, http.StatusCreated, codeA)
}

func TestFastSandboxPolicyRelayPatchAndDeleteTargets(t *testing.T) {
	s, _, _ := fastSandboxTestServer(t)
	uid := "patch-u"
	require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uid, "10.99.4.10", "rt-1", "att-1", 1,
		strPtr(`{"defaultAction":"allow","egress":[{"action":"deny","target":"a.com"},{"action":"allow","target":"b.com"},{"action":"deny","ports":[25,587]}]}`))).Code)
	require.Equal(t, http.StatusOK, doAction(t, s, hookBody(t, uid, "rt-1", "att-1", constants.HookDataPlaneReady)).Code)

	// Merge rules in a single PATCH hop: incoming rules prepended (first-wins), existing same-scope evicted.
	rec := doPolicy(t, s, http.MethodPatch, uid, `{
		"expectedRevision": 1,
		"egress": [
			{"action":"allow","target":"A.COM"},
			{"action":"deny","target":"a.com"},
			{"action":"allow","ports":[587,25]},
			{"action":"deny","target":"c.com"}
		]
	}`, "rt-1")
	rev, doc := mustPolicyRevision(t, rec)
	require.Equal(t, http.StatusOK, rec.Code)
	require.EqualValues(t, 2, rev)
	var got policy.NetworkPolicy
	require.NoError(t, json.Unmarshal(doc.Policy, &got))
	require.Equal(t, policy.ActionAllow, got.DefaultAction)
	require.Len(t, got.Egress, 4)
	require.Equal(t, "allow", got.Egress[0].Action)
	require.Equal(t, "A.COM", got.Egress[0].Target)
	require.Equal(t, "allow", got.Egress[1].Action)
	require.Equal(t, []int{587, 25}, got.Egress[1].Ports)
	require.Equal(t, "c.com", got.Egress[2].Target)
	require.Equal(t, "b.com", got.Egress[3].Target)

	// Stale expectedRevision returns 412 without mutating.
	stale := doPolicy(t, s, http.MethodPatch, uid, `{"expectedRevision":1,"egress":[{"action":"allow","target":"d.com"}]}`, "rt-1")
	require.Equal(t, http.StatusPreconditionFailed, stale.Code)

	// Single-hop deleteTargets removes matching targets case-insensitively and empty target drops port-only rules.
	del := doPolicy(t, s, http.MethodPatch, uid, `{"deleteTargets":["", "a.com", "missing.com"]}`, "rt-1")
	rev, doc = mustPolicyRevision(t, del)
	require.Equal(t, http.StatusOK, del.Code)
	require.EqualValues(t, 3, rev)
	var afterDel policy.NetworkPolicy
	require.NoError(t, json.Unmarshal(doc.Policy, &afterDel))
	require.Equal(t, policy.ActionAllow, afterDel.DefaultAction)
	require.Len(t, afterDel.Egress, 2)
	require.Equal(t, "c.com", afterDel.Egress[0].Target)
	require.Equal(t, "b.com", afterDel.Egress[1].Target)

	// Validation errors return 400.
	require.Equal(t, http.StatusBadRequest, doPolicy(t, s, http.MethodPatch, uid, `{}`, "").Code)
	require.Equal(t, http.StatusBadRequest, doPolicy(t, s, http.MethodPatch, uid, `{"egress":[],"deleteTargets":[]}`, "").Code)
	require.Equal(t, http.StatusBadRequest, doPolicy(t, s, http.MethodPatch, uid, `{"egress":[{"action":"allow","target":"a.com","ports":[443]}]}`, "").Code)
	require.Equal(t, http.StatusBadRequest, doPolicy(t, s, http.MethodPatch, uid, `{"unknown":true}`, "").Code)

	// Unknown subject returns 404.
	require.Equal(t, http.StatusNotFound, doPolicy(t, s, http.MethodPatch, "absent-u", `{"egress":[]}`, "").Code)

	// Unsupported method advertises PATCH in Allow header.
	badMethod := doPolicy(t, s, http.MethodPost, uid, `{}`, "")
	require.Equal(t, http.StatusMethodNotAllowed, badMethod.Code)
	require.Contains(t, badMethod.Header().Get("Allow"), "PATCH")
}

func TestFastSandboxServerMutexNotHeldAcrossLifecycleAndSnapshotDiskIO(t *testing.T) {
	assertUnrelatedSubjectUnblocked := func(t *testing.T, s *fastSandboxPolicyServer, uidB, ipB string, entered <-chan struct{}, release chan<- struct{}) {
		t.Helper()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("subject A did not reach disk I/O hook")
		}
		gotRLock := s.mu.TryRLock()
		if gotRLock {
			s.mu.RUnlock()
		}
		require.True(t, gotRLock, "global s.mu must not be write-locked during subject A disk I/O")

		doneB := make(chan [2]int, 1)
		go func() {
			getCode := doVault(t, s, http.MethodGet, uidB, "", "").Code
			activeRec := httptest.NewRecorder()
			s.handleCredentialVaultActive(activeRec, httptest.NewRequest(http.MethodGet, "/credential-vault/_active?clientIp="+ipB, nil))
			doneB <- [2]int{getCode, activeRec.Code}
		}()
		select {
		case codes := <-doneB:
			require.Equal(t, [2]int{http.StatusOK, http.StatusOK}, codes)
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatal("unrelated subject B blocked while subject A performed disk I/O")
		}
		close(release)
	}

	t.Run("remove-binding-purge", func(t *testing.T) {
		s, _, _ := fastSandboxTestServer(t)
		uidA, uidB := "rm-io-a", "rm-io-b"
		ipA, ipB := "10.99.5.10", "10.99.5.11"
		subjA, subjB := subject.FromSandboxUID(uidA), subject.FromSandboxUID(uidB)
		require.NotEqual(t, s.subjectCommitStripe(subjA), s.subjectCommitStripe(subjB))

		storeA := &blockingVaultFileStore{}
		vp := &vaultPersistence{
			dir:     t.TempDir(),
			files:   map[subject.Subject]vaultFileStore{subjA: storeA, subjB: &blockingVaultFileStore{}},
			newFile: func(string) (vaultFileStore, error) { return &blockingVaultFileStore{}, nil },
		}
		s.SetVaultFiles(vp)

		require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uidA, ipA, "rt-a", "att-a", 1, vaultAllowPolicy())).Code)
		require.Equal(t, http.StatusCreated, doVault(t, s, http.MethodPost, uidA, vaultCredential(), "").Code)
		require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uidB, ipB, "rt-b", "att-b", 1, vaultAllowPolicy())).Code)
		require.Equal(t, http.StatusCreated, doVault(t, s, http.MethodPost, uidB, vaultCredential(), "").Code)

		entered, release := make(chan struct{}), make(chan struct{})
		storeA.onDelete = sync.OnceFunc(func() {
			close(entered)
			<-release
		})
		resA := make(chan int, 1)
		go func() { resA <- doAction(t, s, removeBody(t, uidA, "rt-a", "att-a")).Code }()
		assertUnrelatedSubjectUnblocked(t, s, uidB, ipB, entered, release)
		require.Equal(t, http.StatusOK, <-resA)
	})

	t.Run("vault-export-and-import", func(t *testing.T) {
		s, _, _ := fastSandboxTestServer(t)
		uidA, uidB := "snap-io-a", "snap-io-b"
		ipA, ipB := "10.99.6.10", "10.99.6.11"
		subjA, subjB := subject.FromSandboxUID(uidA), subject.FromSandboxUID(uidB)
		require.NotEqual(t, s.subjectCommitStripe(subjA), s.subjectCommitStripe(subjB))

		storeA := &blockingVaultFileStore{}
		bundleDir := t.TempDir()
		bundlePath := filepath.Join(bundleDir, "bundle.json")
		vp := &vaultPersistence{
			dir:     t.TempDir(),
			files:   map[subject.Subject]vaultFileStore{subjA: storeA, subjB: &blockingVaultFileStore{}},
			newFile: func(path string) (vaultFileStore, error) { return policy.NewAtomicBundleFile(path) },
		}
		// Use an in-memory store for bundle writes on non-Linux hosts too.
		bundleStore := &blockingVaultFileStore{}
		vp.newFile = func(string) (vaultFileStore, error) { return bundleStore, nil }
		s.SetVaultFiles(vp)

		require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uidA, ipA, "rt-a", "att-a", 1, vaultAllowPolicy())).Code)
		require.Equal(t, http.StatusCreated, doVault(t, s, http.MethodPost, uidA, vaultCredential(), "").Code)
		require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uidB, ipB, "rt-b", "att-b", 1, vaultAllowPolicy())).Code)
		require.Equal(t, http.StatusCreated, doVault(t, s, http.MethodPost, uidB, vaultCredential(), "").Code)

		enteredExport, releaseExport := make(chan struct{}), make(chan struct{})
		storeA.onSnapshot = sync.OnceFunc(func() {
			close(enteredExport)
			<-releaseExport
		})
		resExport := make(chan int, 1)
		go func() {
			resExport <- doAction(t, s, snapshotBody(t, uidA, "rt-a", "att-a", "VAULT_EXPORT", bundlePath)).Code
		}()
		assertUnrelatedSubjectUnblocked(t, s, uidB, ipB, enteredExport, releaseExport)
		require.Equal(t, http.StatusOK, <-resExport)
		storeA.onSnapshot = nil

		// Stage real bundle bytes on disk for readVaultBundle during VAULT_IMPORT.
		rawBundle, err := credentialvault.EncodeVaultFile("old-rt", "old-att", 5, bundleVaultBody(t))
		require.NoError(t, err)
		require.NoError(t, writeTestBundleFile(bundlePath, rawBundle))

		enteredImport, releaseImport := make(chan struct{}), make(chan struct{})
		storeA.onSave = sync.OnceFunc(func() {
			close(enteredImport)
			<-releaseImport
		})
		resImport := make(chan int, 1)
		go func() {
			resImport <- doAction(t, s, snapshotBody(t, uidA, "rt-a", "att-a", "VAULT_IMPORT", bundlePath)).Code
		}()
		assertUnrelatedSubjectUnblocked(t, s, uidB, ipB, enteredImport, releaseImport)
		require.Equal(t, http.StatusOK, <-resImport)
	})

	t.Run("actions-v2-vault-writer", func(t *testing.T) {
		srv, ownerA := writerTestServer(t)
		ownerB := actionsV2Owner("b", "runtime-b", "attachment-b", 1)
		subjA, subjB := subject.FromSandboxUID("a"), subject.FromSandboxUID("b")
		require.NotEqual(t, srv.subjectCommitStripe(subjA), srv.subjectCommitStripe(subjB))
		require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationSetBinding, ownerB, vaultAllowPolicy())).Code)
		require.Equal(t, http.StatusCreated, doActionsV2Relay(t, srv, http.MethodPost, constants.ActionsV2VaultRelayPathPrefix+"b", ownerB, vaultCredential()).Code)

		storeA := &blockingVaultFileStore{}
		srv.vaultFiles.files[subjA] = storeA

		enteredInit, releaseInit := make(chan struct{}), make(chan struct{})
		storeA.onSave = sync.OnceFunc(func() {
			close(enteredInit)
			<-releaseInit
		})
		resInit := make(chan int, 1)
		go func() { resInit <- writerInit(t, srv, ownerA, true) }()

		select {
		case <-enteredInit:
		case <-time.After(5 * time.Second):
			t.Fatal("writerInit did not reach vault file SaveRaw")
		}
		gotRLock := srv.mu.TryRLock()
		if gotRLock {
			srv.mu.RUnlock()
		}
		require.True(t, gotRLock, "global s.mu must not be held during writerInit SaveRaw")
		recB := doActionsV2Relay(t, srv, http.MethodGet, constants.ActionsV2VaultRelayPathPrefix+"b", ownerB, "")
		require.Equal(t, http.StatusOK, recB.Code)
		close(releaseInit)
		require.Equal(t, http.StatusOK, <-resInit)
	})
}

func writeTestBundleFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0o600)
}

var _ fastSandboxNftApplier = (*blockingNftApplier)(nil)
var _ actionhandler.NetworkAttachment
