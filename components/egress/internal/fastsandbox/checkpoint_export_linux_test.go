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
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

func checkpointAction(t *testing.T, s *fastSandboxPolicyServer, op, path string, c actionhandler.CheckpointExport, want int) {
	t.Helper()
	var env actionhandler.Envelope
	require.NoError(t, json.Unmarshal([]byte(snapshotBody(t, testUID, testFenceR, testFenceA, op, path)), &env))
	env.Snapshot.Checkpoint = &c
	raw, err := json.Marshal(env)
	require.NoError(t, err)
	rec := doAction(t, s, string(raw))
	require.Equal(t, want, rec.Code, "%s: %s", op, rec.Body.String())
}

func TestCheckpointExportAbort(t *testing.T) {
	for _, kind := range []string{"VAULT", "POLICY"} {
		t.Run(kind, func(t *testing.T) {
			s, reg, _ := fastSandboxTestServer(t)
			mutationPersistence(t, s)
			setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
			require.Positive(t, s.actionStatusResponse().CheckpointExportEpoch)
			require.Equal(t, 201, doVault(t, s, "POST", testUID, vaultCredential(), "").Code)
			dir := s.vaultFiles.dir
			if kind == "POLICY" {
				dir = s.policyFiles.dir
			}
			source := filepath.Join(dir, testUID+".json")
			before, err := os.ReadFile(source)
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "bundle.json")
			a := actionhandler.CheckpointExport{UID: "a", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
			b := actionhandler.CheckpointExport{UID: "b", Epoch: a.Epoch + 1, HandlerInstanceID: s.instanceID}
			export, abort := kind+"_EXPORT", kind+"_ABORT_EXPORT"
			checkpointAction(t, s, export, path, a, 200)
			checkpointAction(t, s, export, path, a, 200)
			checkpointAction(t, s, abort, "", b, 409)
			checkpointAction(t, s, export, path, b, 409)
			require.Equal(t, 409, doAction(t, s, snapshotBody(t, testUID, testFenceR, testFenceA, kind+"_IMPORT", path)).Code)
			require.FileExists(t, source+".sealed")
			require.NoError(t, os.Remove(path))
			checkpointAction(t, s, abort, "", a, 200)
			checkpointAction(t, s, abort, "", a, 200)
			checkpointAction(t, s, export, path, a, 409)
			require.NoFileExists(t, source+".sealed")
			require.NoFileExists(t, path)
			after, err := os.ReadFile(source)
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.Equal(t, http.StatusOK, doVault(t, s, "GET", testUID, "", "").Code)
			require.Equal(t, http.StatusOK, doPolicy(t, s, "GET", testUID, "", "").Code)

			checkpointAction(t, s, export, path, b, 200)
			checkpointAction(t, s, abort, "", a, 409)
			require.FileExists(t, source+".sealed")
			// The process can be replaced while the VM is paused. Durable
			// ownership survives, but exports to the retired process do not.
			restarted, _, _ := fastSandboxTestServer(t)
			restarted.SetVaultFiles(s.vaultFiles)
			restarted.SetPolicyFiles(s.policyFiles)
			checkpointAction(t, restarted, abort, "", a, 409)
			checkpointAction(t, restarted, abort, "", b, 200)
			require.NoFileExists(t, source+".sealed")
			require.Equal(t, 200, doAction(t, restarted, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
			checkpointAction(t, restarted, export, path, b, 409)
		})
	}
}

func TestCheckpointExportAbortDuringCopy(t *testing.T) {
	h := newVaultPersistHarness(t)
	setBindingAndReady(t, h.srv, h.reg, testUID, testIP, vaultAllowPolicy())
	require.Equal(t, 201, doVault(t, h.srv, "POST", testUID, vaultCredential(), "").Code)
	path := filepath.Join(t.TempDir(), "vault.json")
	c := actionhandler.CheckpointExport{UID: "a", Epoch: h.srv.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: h.srv.instanceID}
	h.fakeForPath(path).onSave = func() { checkpointAction(t, h.srv, "VAULT_ABORT_EXPORT", "", c, 200) }
	checkpointAction(t, h.srv, "VAULT_EXPORT", path, c, 409)
	require.Equal(t, 200, doVault(t, h.srv, "GET", testUID, "", "").Code)
}

func TestCheckpointExportAbortEmptyAndLegacy(t *testing.T) {
	s, reg, _ := fastSandboxTestServer(t)
	mutationPersistence(t, s)
	setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
	path := filepath.Join(t.TempDir(), "vault.json")
	c := actionhandler.CheckpointExport{UID: "a", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
	checkpointAction(t, s, "VAULT_EXPORT", path, c, 200)
	require.NoFileExists(t, path)
	require.Equal(t, 409, doVault(t, s, "POST", testUID, vaultCredential(), "").Code)
	checkpointAction(t, s, "VAULT_ABORT_EXPORT", "", c, 200)
	require.Equal(t, 201, doVault(t, s, "POST", testUID, vaultCredential(), "").Code)
	require.Equal(t, 200, doAction(t, s, snapshotBody(t, testUID, testFenceR, testFenceA, "VAULT_EXPORT", path)).Code)
	checkpointAction(t, s, "VAULT_ABORT_EXPORT", "", c, 409)
	require.Equal(t, 409, doVault(t, s, "GET", testUID, "", "").Code)
}

func TestCheckpointExportBeforeRegistration(t *testing.T) {
	s, reg, _ := fastSandboxTestServer(t)
	mutationPersistence(t, s)
	path := filepath.Join(t.TempDir(), "bundle.json")
	c := actionhandler.CheckpointExport{UID: "a", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
	for _, kind := range []string{"VAULT", "POLICY"} {
		checkpointAction(t, s, kind+"_EXPORT", path, c, 200)
		checkpointAction(t, s, kind+"_ABORT_EXPORT", "", c, 200)
	}
	setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
	for _, kind := range []string{"VAULT", "POLICY"} {
		checkpointAction(t, s, kind+"_EXPORT", path, c, 409)
	}
}

type unconfirmedSealRemoval struct{ vaultFileStore }

func (f unconfirmedSealRemoval) Restore(before *policy.PolicyFileSnapshot) (policy.FileMutationState, error) {
	if _, err := f.vaultFileStore.Restore(before); err != nil {
		return policy.FileUnknown, err
	}
	return policy.FileUnknown, errors.New("directory sync unconfirmed after unlink")
}

func TestCheckpointExportAbortRetriesUnconfirmedRemoval(t *testing.T) {
	s, reg, _ := fastSandboxTestServer(t)
	mutationPersistence(t, s)
	setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
	path := filepath.Join(t.TempDir(), "bundle.json")
	c := actionhandler.CheckpointExport{UID: "a", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
	checkpointAction(t, s, "VAULT_EXPORT", path, c, 200)
	open := s.vaultFiles.newFile
	s.vaultFiles.newFile = func(path string) (vaultFileStore, error) {
		f, err := open(path)
		return unconfirmedSealRemoval{f}, err
	}
	checkpointAction(t, s, "VAULT_ABORT_EXPORT", "", c, 503)
	require.NoFileExists(t, filepath.Join(s.vaultFiles.dir, testUID+".json.sealed"))
	s.vaultFiles.newFile = open
	other := c
	other.UID = "b"
	checkpointAction(t, s, "VAULT_ABORT_EXPORT", "", other, 409)
	require.Equal(t, 409, doVault(t, s, "POST", testUID, vaultCredential(), "").Code)
	checkpointAction(t, s, "VAULT_ABORT_EXPORT", "", c, 200)
	require.Equal(t, 201, doVault(t, s, "POST", testUID, vaultCredential(), "").Code)
}

func TestCheckpointExportAbortBeforeRegistrationRetriesUnconfirmedRemoval(t *testing.T) {
	for _, kind := range []string{"VAULT", "POLICY"} {
		t.Run(kind, func(t *testing.T) {
			s, reg, _ := fastSandboxTestServer(t)
			mutationPersistence(t, s)
			setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
			require.Equal(t, 201, doVault(t, s, "POST", testUID, vaultCredential(), "").Code)
			path := filepath.Join(t.TempDir(), "bundle.json")
			c := actionhandler.CheckpointExport{UID: "a", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
			checkpointAction(t, s, kind+"_EXPORT", path, c, 200)

			next, _, _ := fastSandboxTestServer(t)
			next.SetVaultFiles(s.vaultFiles)
			next.SetPolicyFiles(s.policyFiles)
			dir := &next.vaultFiles.subjectStateDir
			if kind == "POLICY" {
				dir = &next.policyFiles.subjectStateDir
			}
			open := dir.newFile
			dir.newFile = func(path string) (vaultFileStore, error) {
				f, err := open(path)
				return unconfirmedSealRemoval{f}, err
			}
			checkpointAction(t, next, kind+"_ABORT_EXPORT", "", c, 503)
			dir.newFile = open
			require.NoFileExists(t, filepath.Join(dir.dir, testUID+".json.sealed"))

			// Only the same operation can confirm the removal.
			other := c
			other.UID = "b"
			checkpointAction(t, next, kind+"_ABORT_EXPORT", "", other, 409)
			bind := bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())
			require.Equal(t, 503, doAction(t, next, bind).Code)
			require.Equal(t, 503, doAction(t, next, snapshotBody(t, testUID, snapshotResumeR, snapshotResumeA, kind+"_IMPORT", path)).Code)
			checkpointAction(t, next, kind+"_ABORT_EXPORT", "", c, 200)
			require.Empty(t, next.checkpointFences)
			checkpointAction(t, next, kind+"_ABORT_EXPORT", "", other, 200)
			require.Equal(t, 200, doAction(t, next, bind).Code)
			require.Equal(t, 200, doVault(t, next, "GET", testUID, "", "").Code)
			require.Equal(t, 200, doPolicy(t, next, "GET", testUID, "", "").Code)
		})
	}
}

// A failed deny-first install leaves the subject in the registry without a
// published fence. Its retry must not overwrite the pending abort.
func TestCheckpointExportAbortSurvivesFailedRegistration(t *testing.T) {
	for _, kind := range []string{"VAULT", "POLICY"} {
		t.Run(kind, func(t *testing.T) {
			s, reg, _ := fastSandboxTestServer(t)
			mutationPersistence(t, s)
			setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
			require.Equal(t, 201, doVault(t, s, "POST", testUID, vaultCredential(), "").Code)
			c := actionhandler.CheckpointExport{UID: "a", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
			checkpointAction(t, s, kind+"_EXPORT", filepath.Join(t.TempDir(), "bundle.json"), c, 200)

			next, nextReg, nft := fastSandboxTestServer(t)
			next.SetVaultFiles(s.vaultFiles)
			next.SetPolicyFiles(s.policyFiles)
			bind := bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())
			nft.denyFirstErr = errors.New("nft busy")
			require.Equal(t, 500, doAction(t, next, bind).Code)
			nft.denyFirstErr = nil
			dir := &next.vaultFiles.subjectStateDir
			if kind == "POLICY" {
				dir = &next.policyFiles.subjectStateDir
			}
			open := dir.newFile
			dir.newFile = func(path string) (vaultFileStore, error) {
				f, err := open(path)
				return unconfirmedSealRemoval{f}, err
			}
			checkpointAction(t, next, kind+"_ABORT_EXPORT", "", c, 503)
			dir.newFile = open
			require.Equal(t, 503, doAction(t, next, bind).Code)
			checkpointAction(t, next, kind+"_ABORT_EXPORT", "", c, 200)
			setBindingAndReady(t, next, nextReg, testUID, testIP, vaultAllowPolicy())
			require.Equal(t, 200, doVault(t, next, "GET", testUID, "", "").Code)
			require.Equal(t, 200, doPolicy(t, next, "GET", testUID, "", "").Code)
		})
	}
}

// Fastlet cancels both kinds even if one fails. The Policy confirmation must
// not open a Vault whose own cancellation is still unconfirmed.
func TestCheckpointExportUnconfirmedVaultAbortStaysSealed(t *testing.T) {
	s, reg, _ := fastSandboxTestServer(t)
	mutationPersistence(t, s)
	setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
	require.Equal(t, 201, doVault(t, s, "POST", testUID, vaultCredential(), "").Code)
	vault := doVault(t, s, "GET", testUID, "", "").Body.String()
	require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 2, nil)).Code)
	c := actionhandler.CheckpointExport{UID: "pause", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
	for _, kind := range []string{"VAULT", "POLICY"} {
		checkpointAction(t, s, kind+"_EXPORT", filepath.Join(t.TempDir(), "bundle.json"), c, 200)
	}

	next, nextReg, _ := fastSandboxTestServer(t)
	next.SetVaultFiles(s.vaultFiles)
	next.SetPolicyFiles(s.policyFiles)
	bind := bindBody(t, testUID, testIP, testFenceR, testFenceA, 3, vaultAllowPolicy())
	require.Equal(t, 409, doAction(t, next, bind).Code)
	open := next.vaultFiles.newFile
	next.vaultFiles.newFile = func(path string) (vaultFileStore, error) {
		f, err := open(path)
		return unconfirmedSealRemoval{f}, err
	}
	checkpointAction(t, next, "VAULT_ABORT_EXPORT", "", c, 503)
	next.vaultFiles.newFile = open
	checkpointAction(t, next, "POLICY_ABORT_EXPORT", "", c, 200)
	for range 2 {
		require.Equal(t, 409, doVault(t, next, "GET", testUID, "", "").Code)
		require.Equal(t, 409, doVault(t, next, "POST", testUID, vaultCredential(), "").Code)
		require.Equal(t, 409, doVault(t, next, "DELETE", testUID, "", "").Code)
		require.Equal(t, 503, doAction(t, next, bind).Code)
	}
	checkpointAction(t, next, "VAULT_ABORT_EXPORT", "", c, 200)
	setBindingAndReady(t, next, nextReg, testUID, testIP, vaultAllowPolicy())
	rec := doVault(t, next, "GET", testUID, "", "")
	require.Equal(t, 200, rec.Code)
	require.JSONEq(t, vault, rec.Body.String())
}

// A canceled pause must leave a policy-less subject exactly as it was, or a
// later binding would count as superseded and never reach data-plane-ready.
func TestCheckpointExportAbortFilelessPolicyAllowsRebind(t *testing.T) {
	for _, tc := range []struct {
		name           string
		early, restart bool
	}{
		{name: "after abort"},
		{name: "while sealed", early: true},
		{name: "while sealed after restart", early: true, restart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, reg, _ := fastSandboxTestServer(t)
			mutationPersistence(t, s)
			setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
			require.Equal(t, 201, doVault(t, s, "POST", testUID, vaultCredential(), "").Code)
			vault := doVault(t, s, "GET", testUID, "", "").Body.String()
			require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 2, nil)).Code)
			require.Equal(t, 404, doPolicy(t, s, "GET", testUID, "", "").Code)
			c := actionhandler.CheckpointExport{UID: "pause", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
			checkpointAction(t, s, "POLICY_EXPORT", filepath.Join(t.TempDir(), "policy.json"), c, 200)
			if tc.restart {
				next, nextReg, _ := fastSandboxTestServer(t)
				next.SetPolicyFiles(s.policyFiles)
				next.SetVaultFiles(s.vaultFiles)
				s, reg = next, nextReg
			}
			bind := bindBody(t, testUID, testIP, testFenceR, testFenceA, 3, vaultAllowPolicy())
			if tc.early {
				require.Equal(t, 409, doAction(t, s, bind).Code)
				require.Equal(t, subject.StateDenying, mustState(reg.Get(subject.FromSandboxUID(testUID))))
			}
			checkpointAction(t, s, "POLICY_ABORT_EXPORT", "", c, 200)
			require.Equal(t, 404, doPolicy(t, s, "GET", testUID, "", "").Code)
			require.Equal(t, 404, doPolicy(t, s, "DELETE", testUID, "", "").Code)
			setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
			rec := doPolicy(t, s, "GET", testUID, "", "")
			require.Equal(t, 200, rec.Code)
			require.Contains(t, rec.Body.String(), `"revision":1`)
			require.FileExists(t, filepath.Join(s.policyFiles.dir, testUID+".json"))
			rec = doVault(t, s, "GET", testUID, "", "")
			require.Equal(t, 200, rec.Code)
			require.JSONEq(t, vault, rec.Body.String())
			require.Empty(t, s.actionStatusResponse().DegradedVaults)
		})
	}
}

func TestCheckpointExportEpochIsSubjectLocal(t *testing.T) {
	s, reg, _ := fastSandboxTestServer(t)
	mutationPersistence(t, s)
	setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
	c := actionhandler.CheckpointExport{UID: "a", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
	setBindingAndReady(t, s, reg, "another", "10.0.0.6", vaultAllowPolicy())
	require.Greater(t, s.actionStatusResponse().CheckpointExportEpoch, c.Epoch)
	path := filepath.Join(t.TempDir(), "policy.json")
	checkpointAction(t, s, "POLICY_EXPORT", path, c, 200)
	checkpointAction(t, s, "POLICY_ABORT_EXPORT", "", c, 200)

	// A newly started process sees the persisted source before replaying
	// SET_BINDING. It must not report a successful empty export.
	next, _, _ := fastSandboxTestServer(t)
	next.SetPolicyFiles(s.policyFiles)
	c.Epoch = next.actionStatusResponse().CheckpointExportEpoch
	c.HandlerInstanceID = next.instanceID
	checkpointAction(t, next, "POLICY_EXPORT", filepath.Join(t.TempDir(), "retry"), c, 503)
}

func TestCheckpointExportImportRestoresPolicyOwner(t *testing.T) {
	s, reg, nft := fastSandboxTestServer(t)
	mutationPersistence(t, s)
	// A missing state file does not prove that the earlier export was empty.
	subj := subject.FromSandboxUID(testUID)
	previous := subject.Fencing{RuntimeInstanceID: snapshotResumeR, AttachmentID: snapshotResumeA}
	c := actionhandler.CheckpointExport{UID: "pause", Epoch: 1, HandlerInstanceID: "previous"}
	require.NoError(t, s.policyFiles.writeCheckpointSeal(subj, previous, &c, false))
	marker, err := s.policyFiles.markerFor(subj)
	require.NoError(t, err)
	before, err := os.ReadFile(marker)
	require.NoError(t, err)
	// Distinguish restoring the original bytes from re-encoding the owner.
	before = append(before, '\n')
	require.NoError(t, os.WriteFile(marker, before, 0o600))
	setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
	require.Equal(t, 409, doPolicy(t, s, "GET", testUID, "", "").Code)

	path := filepath.Join(t.TempDir(), "policy.json")
	raw, err := policy.EncodePolicyFile(snapshotResumeR, snapshotResumeA, 5, json.RawMessage(policyAllowAlt()))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	request := snapshotBody(t, testUID, testFenceR, testFenceA, "POLICY_IMPORT", path)
	nft.policyErr = errors.New("nft busy")
	require.Equal(t, 500, doAction(t, s, request).Code)
	after, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, 409, doPolicy(t, s, "GET", testUID, "", "").Code)
	nft.policyErr = nil
	require.Equal(t, 200, doAction(t, s, request).Code)
	require.NoFileExists(t, marker)
	require.Equal(t, 200, doPolicy(t, s, "GET", testUID, "", "").Code)
}

func TestCheckpointExportImportRequiresConfirmedRemoval(t *testing.T) {
	for _, kind := range []string{"VAULT", "POLICY"} {
		t.Run(kind, func(t *testing.T) {
			s, reg, _ := fastSandboxTestServer(t)
			mutationPersistence(t, s)
			setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
			require.Equal(t, 201, doVault(t, s, "POST", testUID, vaultCredential(), "").Code)
			path := filepath.Join(t.TempDir(), "bundle.json")
			c := actionhandler.CheckpointExport{UID: "a", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
			checkpointAction(t, s, kind+"_EXPORT", path, c, 200)

			next, _, _ := fastSandboxTestServer(t)
			next.SetVaultFiles(s.vaultFiles)
			next.SetPolicyFiles(s.policyFiles)
			dir := &next.vaultFiles.subjectStateDir
			if kind == "POLICY" {
				dir = &next.policyFiles.subjectStateDir
			}
			source := filepath.Join(dir.dir, testUID+".json")
			marker := source + ".sealed"
			before, err := os.ReadFile(marker)
			require.NoError(t, err)
			original, err := os.ReadFile(source)
			require.NoError(t, err)
			open := dir.newFile
			dir.newFile = func(path string) (vaultFileStore, error) {
				file, err := open(path)
				if path == marker {
					return unconfirmedSealRemoval{file}, err
				}
				return file, err
			}
			request := snapshotBody(t, testUID, snapshotResumeR, snapshotResumeA, kind+"_IMPORT", path)
			require.Equal(t, 500, doAction(t, next, request).Code)
			after, err := os.ReadFile(marker)
			require.NoError(t, err)
			require.Equal(t, before, after)
			data, err := os.ReadFile(source)
			require.NoError(t, err)
			require.Equal(t, original, data)
			dir.newFile = open
			require.Equal(t, 200, doAction(t, next, request).Code)
			require.NoFileExists(t, marker)
		})
	}
}

func TestCheckpointExportLiveRemovalKeepsSeal(t *testing.T) {
	s, reg, _ := fastSandboxTestServer(t)
	mutationPersistence(t, s)
	setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
	path := filepath.Join(t.TempDir(), "policy.json")
	c := actionhandler.CheckpointExport{UID: "pause", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
	checkpointAction(t, s, "POLICY_EXPORT", path, c, 200)
	source := filepath.Join(s.policyFiles.dir, testUID+".json")
	before, err := os.ReadFile(source + ".sealed")
	require.NoError(t, err)
	remove := bindBody(t, testUID, testIP, testFenceR, testFenceA, 2, nil)
	require.Equal(t, 409, doAction(t, s, remove).Code)
	require.Equal(t, 409, doPolicy(t, s, "GET", testUID, "", "").Code)
	after, err := os.ReadFile(source + ".sealed")
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.FileExists(t, source)

	restarted, _, _ := fastSandboxTestServer(t)
	restarted.SetPolicyFiles(s.policyFiles)
	require.Equal(t, 409, doAction(t, restarted, remove).Code)
	other := c
	other.UID = "other"
	checkpointAction(t, restarted, "POLICY_ABORT_EXPORT", "", other, 409)
	checkpointAction(t, restarted, "POLICY_ABORT_EXPORT", "", c, 200)
	require.Equal(t, 200, doAction(t, restarted, remove).Code)
	require.NoFileExists(t, source)
}

func TestCheckpointExportFilelessRestart(t *testing.T) {
	s, reg, _ := fastSandboxTestServer(t)
	mutationPersistence(t, s)
	setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
	require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 2, nil)).Code)
	c := actionhandler.CheckpointExport{UID: "pause", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
	for _, kind := range []string{"VAULT", "POLICY"} {
		path := filepath.Join(t.TempDir(), "missing.json")
		checkpointAction(t, s, kind+"_EXPORT", path, c, 200)
		require.NoFileExists(t, path)
	}
	// Same-attachment replay still protects both kinds until the source
	// retires. Its input cannot take effect, so it is not acknowledged.
	same, _, _ := fastSandboxTestServer(t)
	same.SetPolicyFiles(s.policyFiles)
	same.SetVaultFiles(s.vaultFiles)
	require.Equal(t, 409, doAction(t, same, bindBody(t, testUID, testIP, testFenceR, testFenceA, 3, vaultAllowPolicy())).Code)
	require.Equal(t, 409, doPolicy(t, same, "GET", testUID, "", "").Code)
	require.Equal(t, 409, doVault(t, same, "GET", testUID, "", "").Code)
	// A lost terminal REMOVE and a restart leave no live registration. With
	// no bundle for either kind the successor receives no IMPORT.
	next, _, _ := fastSandboxTestServer(t)
	next.SetPolicyFiles(s.policyFiles)
	next.SetVaultFiles(s.vaultFiles)
	require.Equal(t, 200, doAction(t, next, bindBody(t, testUID, testIP, snapshotResumeR, snapshotResumeA, 1, vaultAllowPolicy())).Code)
	require.Equal(t, 200, doPolicy(t, next, "GET", testUID, "", "").Code)
	require.Equal(t, 404, doVault(t, next, "GET", testUID, "", "").Code)
	require.Equal(t, 201, doVault(t, next, "POST", testUID, vaultCredential(), "").Code)
	for _, dir := range []string{next.policyFiles.dir, next.vaultFiles.dir} {
		require.NoFileExists(t, filepath.Join(dir, testUID+".json.sealed"))
	}
}

// Key rotation skips sealed Vaults, so a canceled pause has to migrate the
// file itself. Otherwise it stays on a key that operators are about to retire.
func TestCheckpointExportAbortReencryptsAfterKeyRotation(t *testing.T) {
	s, reg, _ := fastSandboxTestServer(t)
	mutationPersistence(t, s)
	k1, k2 := testSealKey(1), testSealKey(2)
	kw, _, rewrite := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1})
	s.SetVaultKeyring(kw)
	kw.SetOnKeyringChange(nil) // only the explicit pass and the abort may re-encrypt
	setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
	require.Equal(t, 201, doVault(t, s, "POST", testUID, vaultCredential(), "").Code)
	c := actionhandler.CheckpointExport{UID: "a", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
	checkpointAction(t, s, "VAULT_EXPORT", filepath.Join(t.TempDir(), "vault.json"), c, 200)

	rewrite("..v2", "k2", map[string][]byte{"k1": k1, "k2": k2}, "")
	kw.RefreshIfChanged()
	s.resealLiveVaults()
	require.Equal(t, []string{"k1"}, s.actionStatusResponse().VaultLocalKeyIds)

	checkpointAction(t, s, "VAULT_ABORT_EXPORT", "", c, 200)
	require.Eventually(t, func() bool {
		ids := s.actionStatusResponse().VaultLocalKeyIds
		return len(ids) == 1 && ids[0] == "k2"
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, 200, doVault(t, s, "GET", testUID, "", "").Code)
}

// Healing may delete or re-encrypt the file. After an unconfirmed abort the
// marker is already gone from disk, so healing has to wait for confirmation.
func TestCheckpointExportUnconfirmedAbortDefersHealing(t *testing.T) {
	s, reg, _ := fastSandboxTestServer(t)
	mutationPersistence(t, s)
	k1, k2 := testSealKey(1), testSealKey(2)
	kw, _, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1})
	s.SetVaultKeyring(kw)
	setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
	require.Equal(t, 201, doVault(t, s, "POST", testUID, vaultCredential(), "").Code)
	c := actionhandler.CheckpointExport{UID: "a", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
	checkpointAction(t, s, "VAULT_EXPORT", filepath.Join(t.TempDir(), "vault.json"), c, 200)

	next, nextReg, _ := fastSandboxTestServer(t)
	next.SetVaultFiles(s.vaultFiles)
	next.SetPolicyFiles(s.policyFiles)
	nextKeys, _, rewrite := newTestKeyringWatcher(t, "k2", map[string][]byte{"k2": k2})
	next.SetVaultKeyring(nextKeys)
	nextKeys.SetOnKeyringChange(nil)
	setBindingAndReady(t, next, nextReg, testUID, testIP, vaultAllowPolicy())
	require.Equal(t, []string{testUID}, next.actionStatusResponse().DegradedVaults)
	open := next.vaultFiles.newFile
	next.vaultFiles.newFile = func(path string) (vaultFileStore, error) {
		f, err := open(path)
		return unconfirmedSealRemoval{f}, err
	}
	checkpointAction(t, next, "VAULT_ABORT_EXPORT", "", c, 503)
	next.vaultFiles.newFile = open

	rewrite("..v2", "k2", map[string][]byte{"k1": k1, "k2": k2}, "")
	nextKeys.RefreshIfChanged()
	next.healDegradedVaults()
	require.Equal(t, []string{testUID}, next.actionStatusResponse().DegradedVaults)
	require.Equal(t, []string{"k1"}, next.actionStatusResponse().VaultLocalKeyIds)
	require.Equal(t, 409, doVault(t, next, "GET", testUID, "", "").Code)

	checkpointAction(t, next, "VAULT_ABORT_EXPORT", "", c, 200)
	require.Eventually(t, func() bool {
		ids := next.actionStatusResponse().VaultLocalKeyIds
		return len(ids) == 1 && ids[0] == "k2"
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, 200, doVault(t, next, "GET", testUID, "", "").Code)
}

// The marker can reach the disk although its export reported a failure. That
// seal exists only on disk, but rotation skips the Vault all the same.
func TestCheckpointExportAbortReencryptsAfterFailedSeal(t *testing.T) {
	s, reg, _ := fastSandboxTestServer(t)
	mutationPersistence(t, s)
	k1, k2 := testSealKey(1), testSealKey(2)
	kw, _, rewrite := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1})
	s.SetVaultKeyring(kw)
	kw.SetOnKeyringChange(nil)
	setBindingAndReady(t, s, reg, testUID, testIP, vaultAllowPolicy())
	require.Equal(t, 201, doVault(t, s, "POST", testUID, vaultCredential(), "").Code)
	c := actionhandler.CheckpointExport{UID: "a", Epoch: s.actionStatusResponse().CheckpointExportEpoch, HandlerInstanceID: s.instanceID}
	marker := filepath.Join(s.vaultFiles.dir, testUID+".json.sealed")
	open := s.vaultFiles.newFile
	s.vaultFiles.newFile = func(path string) (vaultFileStore, error) {
		f, err := open(path)
		if path == marker {
			return unconfirmedSave{f}, err
		}
		return f, err
	}
	checkpointAction(t, s, "VAULT_EXPORT", filepath.Join(t.TempDir(), "vault.json"), c, 500)
	require.FileExists(t, marker)
	s.vaultFiles.newFile = open

	rewrite("..v2", "k2", map[string][]byte{"k1": k1, "k2": k2}, "")
	kw.RefreshIfChanged()
	s.resealLiveVaults()
	require.Equal(t, []string{"k1"}, s.actionStatusResponse().VaultLocalKeyIds)

	// Once the marker is gone, only the retained owner holds rotation back.
	s.vaultFiles.newFile = func(path string) (vaultFileStore, error) {
		f, err := open(path)
		return unconfirmedSealRemoval{f}, err
	}
	checkpointAction(t, s, "VAULT_ABORT_EXPORT", "", c, 503)
	require.NoFileExists(t, marker)
	s.vaultFiles.newFile = open
	s.resealLiveVaults()
	require.Equal(t, []string{"k1"}, s.actionStatusResponse().VaultLocalKeyIds)
	checkpointAction(t, s, "VAULT_ABORT_EXPORT", "", c, 200)
	require.Eventually(t, func() bool {
		ids := s.actionStatusResponse().VaultLocalKeyIds
		return len(ids) == 1 && ids[0] == "k2"
	}, 5*time.Second, 10*time.Millisecond)
}

type unconfirmedSave struct{ vaultFileStore }

func (f unconfirmedSave) SaveRaw(data []byte) (policy.FileMutationState, error) {
	if _, err := f.vaultFileStore.SaveRaw(data); err != nil {
		return policy.FileUnknown, err
	}
	return policy.FileUnknown, errors.New("directory sync unconfirmed after rename")
}
