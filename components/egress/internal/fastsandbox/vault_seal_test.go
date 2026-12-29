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
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

func testSealKey(seed byte) []byte {
	return bytes.Repeat([]byte{seed}, credentialvault.VaultKeyBytes)
}

func writeTestKeyringFile(t *testing.T, path, activeKid string, keys map[string][]byte) {
	t.Helper()
	encoded := make(map[string]string, len(keys))
	for k, v := range keys {
		encoded[k] = base64.StdEncoding.EncodeToString(v)
	}
	raw, err := json.Marshal(map[string]any{
		"activeKid": activeKid,
		"keys":      encoded,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0o600))
}

func newTestKeyringWatcher(t *testing.T, activeKid string, keys map[string][]byte) (*credentialvault.KeyringWatcher, string, func(version, active string, nextKeys map[string][]byte, rawOverride string)) {
	t.Helper()
	mountDir := t.TempDir()
	swap := func(version, active string, nextKeys map[string][]byte, rawOverride string) {
		t.Helper()
		verDir := filepath.Join(mountDir, version)
		require.NoError(t, os.MkdirAll(verDir, 0o700))
		targetFile := filepath.Join(verDir, "keyring.json")
		if rawOverride != "" {
			require.NoError(t, os.WriteFile(targetFile, []byte(rawOverride), 0o600))
		} else {
			writeTestKeyringFile(t, targetFile, active, nextKeys)
		}
		tmpLink := filepath.Join(mountDir, "..data_tmp")
		_ = os.Remove(tmpLink)
		require.NoError(t, os.Symlink(version, tmpLink))
		require.NoError(t, os.Rename(tmpLink, filepath.Join(mountDir, "..data")))
	}
	swap("..v1", activeKid, keys, "")
	keyringPath := filepath.Join(mountDir, "keyring.json")
	require.NoError(t, os.Symlink(filepath.Join("..data", "keyring.json"), keyringPath))

	w, err := credentialvault.NewKeyringWatcher(keyringPath)
	require.NoError(t, err)
	return w, keyringPath, swap
}

func scopedSnapshotBody(t *testing.T, uid, runtimeID, attID, op, path, scope string, seal *bool) string {
	t.Helper()
	env := actionhandler.Envelope{
		APIVersion:   constants.ActionsAPIVersion,
		Operation:    actionhandler.Operation(op),
		InvocationID: fmt.Sprintf("inv-%s-%s", uid, op),
		Sandbox:      actionhandler.SandboxRef{UID: uid, Name: "sb", Namespace: "ns"},
		Revision: actionhandler.Revision{
			SpecGeneration:    1,
			RuntimeInstanceID: runtimeID,
			AttachmentID:      attID,
			RouteGeneration:   1,
		},
		Snapshot: &actionhandler.SnapshotTransfer{
			Path:  path,
			Seal:  seal,
			Scope: scope,
		},
	}
	raw, err := json.Marshal(env)
	require.NoError(t, err)
	return string(raw)
}

func TestVaultSealedLocalPersistenceAndRestartReload(t *testing.T) {
	h := newVaultPersistHarness(t)
	kw, _, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": testSealKey(0x11)})
	h.srv.SetVaultKeyring(kw)

	h.readySubject(t, vaultTestUID, vaultTestIP)
	rec := doVault(t, h.srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
	require.Equal(t, http.StatusCreated, rec.Code)

	// Local vault file must be AEAD-sealed with scope="local" and zero plaintext secret bytes.
	f := h.fileFor(vaultTestUID)
	require.True(t, f.exists)
	assert.NotContains(t, string(f.data), "sekret")
	var env credentialvault.SealedVaultEnvelope
	require.NoError(t, json.Unmarshal(f.data, &env))
	assert.Equal(t, credentialvault.SealedVaultFormat, env.Format)
	assert.Equal(t, "k1", env.Kid)
	assert.Equal(t, credentialvault.VaultScopeLocal, env.Scope)

	// Status reports ScopedStateTransfer, VaultSealed, VaultActiveKid, VaultKeyIDs.
	status := mustStatus(t, h.srv)
	assert.True(t, status.ScopedStateTransfer)
	assert.True(t, status.VaultSealed)
	assert.Equal(t, "k1", status.VaultActiveKid)
	assert.Equal(t, []string{"k1"}, status.VaultKeyIDs)
	assert.Empty(t, status.VaultKeyringReloadError)

	// Restart egress with the same keyring: rehydrateVaultReload opens the sealed file.
	srv2, _, _ := fastSandboxTestServer(t)
	vp2, err := newVaultPersistence(h.dir)
	require.NoError(t, err)
	vp2.newFile = h.vp.newFile
	srv2.SetVaultFiles(vp2)
	srv2.SetVaultKeyring(kw)

	require.Equal(t, http.StatusOK, doAction(t, srv2, bindBody(t, vaultTestUID, vaultTestIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
	require.Equal(t, http.StatusOK, doAction(t, srv2, hookBody(t, vaultTestUID, testFenceR, testFenceA, constants.HookRuntimeReady)).Code)
	require.Equal(t, http.StatusOK, doAction(t, srv2, hookBody(t, vaultTestUID, testFenceR, testFenceA, constants.HookDataPlaneReady)).Code)

	rec = doVault(t, srv2, http.MethodGet, vaultTestUID, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"revision":1`)
	assert.Contains(t, rec.Body.String(), `"sekret"`)

	// Restart egress WITHOUT keyring: sealed local file is preserved (not quarantined) and subject degrades.
	srvNoKey, _, _ := fastSandboxTestServer(t)
	vp3, err := newVaultPersistence(h.dir)
	require.NoError(t, err)
	vp3.newFile = h.vp.newFile
	srvNoKey.SetVaultFiles(vp3)

	require.Equal(t, http.StatusOK, doAction(t, srvNoKey, bindBody(t, vaultTestUID, vaultTestIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
	assert.True(t, f.exists, "sealed local file must be preserved when keyring is absent")
	assert.Equal(t, []string{vaultTestUID}, mustStatus(t, srvNoKey).DegradedVaults)
	rec = doVault(t, srvNoKey, http.MethodGet, vaultTestUID, "", "")
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestVaultSealedCheckpointAndTemplateRoundTripAndIsolation(t *testing.T) {
	k1 := testSealKey(0x21)
	kw, _, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1})
	otherPoolKW, _, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": testSealKey(0x99)})

	src := newVaultPersistHarness(t)
	src.srv.SetVaultKeyring(kw)
	src.snapshotSubject(t)

	// 1. Export checkpoint (Scope="checkpoint", Seal=nil).
	checkpointPath := filepath.Join(t.TempDir(), "checkpoint", "vault.json")
	rec := doAction(t, src.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", checkpointPath, actionhandler.SnapshotScopeCheckpoint, nil))
	require.Equal(t, http.StatusOK, rec.Code)
	checkpointBytes := src.fakeForPath(checkpointPath).data
	require.NotEmpty(t, checkpointBytes)
	assert.NotContains(t, string(checkpointBytes), "sekret")
	require.NoError(t, os.MkdirAll(filepath.Dir(checkpointPath), 0o700))
	require.NoError(t, os.WriteFile(checkpointPath, checkpointBytes, 0o600))

	var cpEnv credentialvault.SealedVaultEnvelope
	require.NoError(t, json.Unmarshal(checkpointBytes, &cpEnv))
	assert.Equal(t, credentialvault.VaultScopeCheckpoint, cpEnv.Scope)

	// 2. Resume checkpoint on destination egress with same UID succeeds.
	dst := newVaultPersistHarness(t)
	dst.srv.SetVaultKeyring(kw)
	rec = doAction(t, dst.srv, scopedSnapshotBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA, "VAULT_IMPORT", checkpointPath, actionhandler.SnapshotScopeCheckpoint, nil))
	require.Equal(t, http.StatusOK, rec.Code)
	// Local file on destination is re-sealed with scope="local".
	var dstLocalEnv credentialvault.SealedVaultEnvelope
	require.NoError(t, json.Unmarshal(dst.fileFor(snapshotTestUID).data, &dstLocalEnv))
	assert.Equal(t, credentialvault.VaultScopeLocal, dstLocalEnv.Scope)

	// 3. Cross-sandbox replay (uid-other) fails closed with 400.
	rec = doAction(t, dst.srv, scopedSnapshotBody(t, "uid-other", snapshotResumeR, snapshotResumeA, "VAULT_IMPORT", checkpointPath, actionhandler.SnapshotScopeCheckpoint, nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 4. Cross-kind downgrade (checkpoint imported with Scope="template") fails closed with 400.
	rec = doAction(t, dst.srv, scopedSnapshotBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA, "VAULT_IMPORT", checkpointPath, actionhandler.SnapshotScopeTemplate, nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 5. Unconfigured egress (no keyring) rejects sealed bundle with 409 Conflict.
	noKeyDst := newVaultPersistHarness(t)
	rec = doAction(t, noKeyDst.srv, scopedSnapshotBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA, "VAULT_IMPORT", checkpointPath, actionhandler.SnapshotScopeCheckpoint, nil))
	assert.Equal(t, http.StatusConflict, rec.Code)

	// 6. Raw local vault file cannot be injected into VAULT_IMPORT (400).
	localFilePath := filepath.Join(t.TempDir(), "stolen", "local.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(localFilePath), 0o700))
	require.NoError(t, os.WriteFile(localFilePath, src.fileFor(snapshotTestUID).data, 0o600))
	for _, scope := range []string{"", actionhandler.SnapshotScopeCheckpoint, actionhandler.SnapshotScopeTemplate} {
		rec = doAction(t, dst.srv, scopedSnapshotBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA, "VAULT_IMPORT", localFilePath, scope, nil))
		assert.Equal(t, http.StatusBadRequest, rec.Code, "raw local file must be rejected for scope=%q", scope)
	}

	// 7. Seal-free template export (Scope="template", Seal=false) from a live subject.
	tplSrc := newVaultPersistHarness(t)
	tplSrc.srv.SetVaultKeyring(kw)
	tplSrc.snapshotSubject(t)
	sealFalse := false
	templatePath := filepath.Join(t.TempDir(), "template", "vault.json")
	rec = doAction(t, tplSrc.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", templatePath, actionhandler.SnapshotScopeTemplate, &sealFalse))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.False(t, tplSrc.srv.vaultSealedLocked(subject.FromSandboxUID(snapshotTestUID)), "template export must keep source live")
	tplBytes := tplSrc.fakeForPath(templatePath).data
	assert.NotContains(t, string(tplBytes), "sekret")
	require.NoError(t, os.MkdirAll(filepath.Dir(templatePath), 0o700))
	require.NoError(t, os.WriteFile(templatePath, tplBytes, 0o600))

	// 8. Clone fresh sandbox (different UID) on same pool keyring succeeds.
	const cloneUID = "clone-uid-fresh"
	rec = doAction(t, dst.srv, scopedSnapshotBody(t, cloneUID, "rt-clone", "att-clone", "VAULT_IMPORT", templatePath, actionhandler.SnapshotScopeTemplate, nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, http.StatusOK, doAction(t, dst.srv, bindBody(t, cloneUID, "10.9.1.9", "rt-clone", "att-clone", 1, vaultAllowPolicy())).Code)
	rec = doVault(t, dst.srv, http.MethodGet, cloneUID, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"sekret"`)

	// 9. Template imported as checkpoint fails scope check (400).
	rec = doAction(t, dst.srv, scopedSnapshotBody(t, "clone-2", "rt-c2", "att-c2", "VAULT_IMPORT", templatePath, actionhandler.SnapshotScopeCheckpoint, nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 10. Template imported on different pool keyring fails AEAD auth (400).
	otherDst := newVaultPersistHarness(t)
	otherDst.srv.SetVaultKeyring(otherPoolKW)
	rec = doAction(t, otherDst.srv, scopedSnapshotBody(t, "clone-other-pool", "rt-c3", "att-c3", "VAULT_IMPORT", templatePath, actionhandler.SnapshotScopeTemplate, nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestVaultSealedDualReadLegacyPlaintextV1AndLegacyFastletCompat(t *testing.T) {
	kw, _, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": testSealKey(0x31)})
	h := newVaultPersistHarness(t)
	h.srv.SetVaultKeyring(kw)

	// Pre-existing Plaintext v1 bundle imports seamlessly and re-seals locally under activeKid.
	plainBundle := filepath.Join(t.TempDir(), "legacy", "vault.json")
	h.seedBundle(t, plainBundle)
	rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA, "VAULT_IMPORT", plainBundle, "", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	localData := h.fileFor(snapshotTestUID).data
	assert.NotContains(t, string(localData), "sekret", "imported legacy plaintext bundle must be re-sealed locally")
	var env credentialvault.SealedVaultEnvelope
	require.NoError(t, json.Unmarshal(localData, &env))
	assert.Equal(t, "k1", env.Kid)
	assert.Equal(t, credentialvault.VaultScopeLocal, env.Scope)

	// Legacy Fastlet export without Scope infers checkpoint (Seal=nil) and template (Seal=false).
	require.Equal(t, http.StatusOK, doAction(t, h.srv, bindBody(t, snapshotTestUID, snapshotTestIP, snapshotResumeR, snapshotResumeA, 1, vaultAllowPolicy())).Code)
	sealFalse := false
	tplPath := filepath.Join(t.TempDir(), "legacy-out", "tpl.json")
	rec = doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA, "VAULT_EXPORT", tplPath, "", &sealFalse))
	require.Equal(t, http.StatusOK, rec.Code)
	var tplEnv credentialvault.SealedVaultEnvelope
	require.NoError(t, json.Unmarshal(h.fakeForPath(tplPath).data, &tplEnv))
	assert.Equal(t, credentialvault.VaultScopeTemplate, tplEnv.Scope)
}

func TestVaultSealedLiveKeyRotationAndMalformedReloadSurface(t *testing.T) {
	k1 := testSealKey(0x51)
	k2 := testSealKey(0x52)
	kw, _, swap := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1})

	h := newVaultPersistHarness(t)
	h.srv.SetVaultKeyring(kw)
	h.snapshotSubject(t)

	// Export checkpoint under k1.
	cp1Path := filepath.Join(t.TempDir(), "rot", "cp1.json")
	rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", cp1Path, actionhandler.SnapshotScopeCheckpoint, nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, os.MkdirAll(filepath.Dir(cp1Path), 0o700))
	require.NoError(t, os.WriteFile(cp1Path, h.fakeForPath(cp1Path).data, 0o600))

	// Step 1: Pre-distribute k2 while activeKid stays k1.
	swap("..v2", "k1", map[string][]byte{"k1": k1, "k2": k2}, "")
	st := mustStatus(t, h.srv)
	assert.Equal(t, "k1", st.VaultActiveKid)
	assert.Equal(t, []string{"k1", "k2"}, st.VaultKeyIDs)

	// Step 2: Activate k2 while keeping k1 for decrypt.
	swap("..v3", "k2", map[string][]byte{"k1": k1, "k2": k2}, "")
	st = mustStatus(t, h.srv)
	assert.Equal(t, "k2", st.VaultActiveKid)
	assert.Equal(t, []string{"k1", "k2"}, st.VaultKeyIDs)

	// Resume k1 checkpoint on same server under new fence -> succeeds and re-seals locally under k2.
	require.Equal(t, http.StatusOK, doAction(t, h.srv, removeBody(t, snapshotTestUID, testFenceR, testFenceA)).Code)
	rec = doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA, "VAULT_IMPORT", cp1Path, actionhandler.SnapshotScopeCheckpoint, nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var localEnv credentialvault.SealedVaultEnvelope
	require.NoError(t, json.Unmarshal(h.fileFor(snapshotTestUID).data, &localEnv))
	assert.Equal(t, "k2", localEnv.Kid)

	// Re-export under k2 -> bundle sealed with kid="k2".
	require.Equal(t, http.StatusOK, doAction(t, h.srv, bindBody(t, snapshotTestUID, snapshotTestIP, snapshotResumeR, snapshotResumeA, 1, vaultAllowPolicy())).Code)
	cp2Path := filepath.Join(t.TempDir(), "rot", "cp2.json")
	rec = doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA, "VAULT_EXPORT", cp2Path, actionhandler.SnapshotScopeCheckpoint, nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var cp2Env credentialvault.SealedVaultEnvelope
	require.NoError(t, json.Unmarshal(h.fakeForPath(cp2Path).data, &cp2Env))
	assert.Equal(t, "k2", cp2Env.Kid)

	// Malformed live Secret update: keeps k2 active and surfaces vaultKeyringReloadError on both /status and /healthz.
	swap("..v4-bad", "", nil, `{"activeKid":"k2","keys":`)
	st = mustStatus(t, h.srv)
	assert.True(t, st.Ready)
	assert.Equal(t, "k2", st.VaultActiveKid)
	assert.NotEmpty(t, st.VaultKeyringReloadError)

	hzRec := doRequest(t, h.srv, http.MethodGet, "/healthz", "")
	require.Equal(t, http.StatusOK, hzRec.Code)
	var hz healthzResponse
	require.NoError(t, json.Unmarshal(hzRec.Body.Bytes(), &hz))
	assert.Equal(t, "ok", hz.Status)
	assert.NotEmpty(t, hz.VaultKeyringReloadError)

	// Step 3: Fix Secret and retire k1 -> reload error clears, old k1 checkpoint returns 409 Conflict.
	swap("..v5-retire", "k2", map[string][]byte{"k2": k2}, "")
	st = mustStatus(t, h.srv)
	assert.Empty(t, st.VaultKeyringReloadError)
	assert.Equal(t, []string{"k2"}, st.VaultKeyIDs)

	hzRec = doRequest(t, h.srv, http.MethodGet, "/healthz", "")
	require.Equal(t, http.StatusOK, hzRec.Code)
	hz = healthzResponse{}
	require.NoError(t, json.Unmarshal(hzRec.Body.Bytes(), &hz))
	assert.Empty(t, hz.VaultKeyringReloadError)

	rec = doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, "rt-3", "att-3", "VAULT_IMPORT", cp1Path, actionhandler.SnapshotScopeCheckpoint, nil))
	assert.Equal(t, http.StatusConflict, rec.Code)
}

func TestVaultSnapshotMaxSizeMatchesOSEP0040(t *testing.T) {
	assert.Equal(t, credentialvault.MaxSealedVaultBundleBytes, maxVaultSnapshotBytes)
	assert.Greater(t, maxVaultSnapshotBytes, credentialvault.MaxEncodedVaultFileBytes)
	assert.LessOrEqual(t, maxVaultSnapshotBytes, 4<<20)
}

func TestVaultSealedLiveSandboxKeyRetirementResealExportAndPurge(t *testing.T) {
	k1 := testSealKey(0x61)
	k2 := testSealKey(0x62)

	t.Run("activeKid rotation proactively reseals live local files before k1 retirement", func(t *testing.T) {
		kw, _, swap := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1})
		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(kw)
		h.snapshotSubject(t)

		// Initially sealed under k1.
		require.True(t, credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k1", credentialvault.VaultScopeLocal))

		// Step 1: pre-distribute k2 (activeKid stays k1).
		swap("..v2", "k1", map[string][]byte{"k1": k1, "k2": k2}, "")
		st := mustStatus(t, h.srv)
		assert.Equal(t, "k1", st.VaultActiveKid)

		// Step 2: activate k2 -> background re-seal rotates the live local file to k2.
		swap("..v3", "k2", map[string][]byte{"k1": k1, "k2": k2}, "")
		st = mustStatus(t, h.srv)
		assert.Equal(t, "k2", st.VaultActiveKid)
		require.Eventually(t, func() bool {
			unlock := h.srv.rlockSubjectCommit(subject.FromSandboxUID(snapshotTestUID))
			defer unlock()
			return credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k2", credentialvault.VaultScopeLocal)
		}, 2*time.Second, 10*time.Millisecond, "live local vault file must be re-sealed under activeKid=k2")

		// Step 3: retire k1 -> live VAULT_EXPORT and post-restart reload both succeed cleanly.
		swap("..v4", "k2", map[string][]byte{"k2": k2}, "")
		bundlePath := filepath.Join(t.TempDir(), "post-retire", "vault.json")
		rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
		require.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, credentialvault.IsSealedWith(h.fakeForPath(bundlePath).data, "k2", credentialvault.VaultScopeCheckpoint))

		// Restart egress with k2-only keyring: reloads seamlessly without degradation.
		srv2, _, _ := fastSandboxTestServer(t)
		vp2, err := newVaultPersistence(h.dir)
		require.NoError(t, err)
		vp2.newFile = h.vp.newFile
		srv2.SetVaultFiles(vp2)
		srv2.SetVaultKeyring(kw)
		require.Equal(t, http.StatusOK, doAction(t, srv2, bindBody(t, snapshotTestUID, snapshotTestIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
		assert.Empty(t, mustStatus(t, srv2).DegradedVaults)
	})

	t.Run("live VAULT_EXPORT falls back to healthy in-memory Store if local file still holds retired kid", func(t *testing.T) {
		k1Ring, err := credentialvault.NewKeyring("k1", map[string][]byte{"k1": k1})
		require.NoError(t, err)
		k2Watcher, _, _ := newTestKeyringWatcher(t, "k2", map[string][]byte{"k2": k2})

		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(k2Watcher)
		h.snapshotSubject(t)

		// Overwrite the on-disk file with a k1-sealed copy of the same vault
		// to simulate k1 retirement racing ahead of background re-seal.
		staleK1, err := credentialvault.SealVaultFile(testFenceR, testFenceA, 1, bundleVaultBody(t), k1Ring, credentialvault.VaultScopeLocal, snapshotTestUID)
		require.NoError(t, err)
		f := h.fileFor(snapshotTestUID)
		f.data = staleK1
		f.exists = true

		bundlePath := filepath.Join(t.TempDir(), "mem-fallback", "vault.json")
		rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.True(t, credentialvault.IsSealedWith(h.fakeForPath(bundlePath).data, "k2", credentialvault.VaultScopeCheckpoint))
	})

	t.Run("post-restart retired-kid file stays fail-closed on reads/writes without wedging DELETE, REMOVE_BINDING, or IP reuse", func(t *testing.T) {
		k1Ring, err := credentialvault.NewKeyring("k1", map[string][]byte{"k1": k1})
		require.NoError(t, err)
		k1Local, err := credentialvault.SealVaultFile(testFenceR, testFenceA, 3, bundleVaultBody(t), k1Ring, credentialvault.VaultScopeLocal, snapshotTestUID)
		require.NoError(t, err)

		setupRestartedWithRetiredK1 := func(t *testing.T) *vaultPersistHarness {
			t.Helper()
			h := newVaultPersistHarness(t)
			kw, _, _ := newTestKeyringWatcher(t, "k2", map[string][]byte{"k2": k2})
			h.srv.SetVaultKeyring(kw)
			f := h.fileFor(snapshotTestUID)
			f.data = append([]byte(nil), k1Local...)
			f.exists = true

			require.Equal(t, http.StatusOK, doAction(t, h.srv, bindBody(t, snapshotTestUID, snapshotTestIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
			require.Equal(t, http.StatusOK, doAction(t, h.srv, hookBody(t, snapshotTestUID, testFenceR, testFenceA, constants.HookRuntimeReady)).Code)
			require.Equal(t, http.StatusOK, doAction(t, h.srv, hookBody(t, snapshotTestUID, testFenceR, testFenceA, constants.HookDataPlaneReady)).Code)

			// File preserved on disk; GET and PUT stay fail-closed (503).
			assert.True(t, f.exists, "retired-kid local file must be preserved across restart")
			assert.Equal(t, []string{snapshotTestUID}, mustStatus(t, h.srv).DegradedVaults)
			assert.Equal(t, http.StatusServiceUnavailable, doVault(t, h.srv, http.MethodGet, snapshotTestUID, "", "").Code)
			assert.Equal(t, http.StatusServiceUnavailable, doVault(t, h.srv, http.MethodPut, snapshotTestUID, vaultFullBody(), "").Code)
			return h
		}

		// 1) Explicit DELETE /vault heals the subject to empty and unlinks the retired-kid file.
		hDel := setupRestartedWithRetiredK1(t)
		rec := doVault(t, hDel.srv, http.MethodDelete, snapshotTestUID, "", "")
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		assert.False(t, hDel.fileFor(snapshotTestUID).exists)
		assert.Empty(t, mustStatus(t, hDel.srv).DegradedVaults)
		assert.Equal(t, http.StatusNotFound, doVault(t, hDel.srv, http.MethodGet, snapshotTestUID, "", "").Code)
		assert.Equal(t, http.StatusCreated, doVault(t, hDel.srv, http.MethodPost, snapshotTestUID, vaultCredential(), "").Code)
		assert.True(t, credentialvault.IsSealedWith(hDel.fileFor(snapshotTestUID).data, "k2", credentialvault.VaultScopeLocal))

		// 2) REMOVE_BINDING succeeds (200) and purges the retired-kid file.
		hRem := setupRestartedWithRetiredK1(t)
		rec = doAction(t, hRem.srv, removeBody(t, snapshotTestUID, testFenceR, testFenceA))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.False(t, hRem.fileFor(snapshotTestUID).exists)

		// 3) Successor sandbox claiming the same IP succeeds (200) without 503 deadlock.
		hSucc := setupRestartedWithRetiredK1(t)
		rec = doAction(t, hSucc.srv, bindBody(t, "successor-u", snapshotTestIP, "rt-succ", "att-succ", 1, vaultAllowPolicy()))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.False(t, hSucc.fileFor(snapshotTestUID).exists)

		// 4) Changed-fence rebind succeeds (200) and purges the retired-kid file.
		hRebind := setupRestartedWithRetiredK1(t)
		rec = doAction(t, hRebind.srv, bindBody(t, snapshotTestUID, snapshotTestIP, snapshotResumeR, snapshotResumeA, 2, vaultAllowPolicy()))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.False(t, hRebind.fileFor(snapshotTestUID).exists)
	})
}

func TestVaultSealedStatusFalseWithoutVaultDir(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	kw, _, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": testSealKey(0x71)})
	srv.SetVaultKeyring(kw)

	st := mustStatus(t, srv)
	assert.False(t, st.VaultTransfer)
	assert.False(t, st.VaultSealed, "vaultSealed must stay false when OPENSANDBOX_EGRESS_VAULT_DIR is unset")
	assert.Equal(t, "k1", st.VaultActiveKid)
	assert.Equal(t, []string{"k1"}, st.VaultKeyIDs)
}

func tamperSealedCiphertext(t *testing.T, raw []byte) []byte {
	t.Helper()
	var env map[string]any
	require.NoError(t, json.Unmarshal(raw, &env))
	ctB64, ok := env["ciphertext"].(string)
	require.True(t, ok, "expected sealed envelope ciphertext field")
	ct, err := base64.RawStdEncoding.DecodeString(ctB64)
	require.NoError(t, err)
	require.NotEmpty(t, ct)
	ct[len(ct)-1] ^= 0xff
	env["ciphertext"] = base64.RawStdEncoding.EncodeToString(ct)
	out, err := json.Marshal(env)
	require.NoError(t, err)
	return out
}

func TestVaultSealedDecryptFailedAndScopeMismatchPreservedAndFailClosed(t *testing.T) {
	k1A := testSealKey(0x81)
	k1B := testSealKey(0x82)

	t.Run("tampered local ciphertext fails VAULT_EXPORT closed instead of dropping vault", func(t *testing.T) {
		kw, _, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1A})
		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(kw)
		h.snapshotSubject(t)

		f := h.fileFor(snapshotTestUID)
		f.data = tamperSealedCiphertext(t, f.data)

		bundlePath := filepath.Join(t.TempDir(), "tampered-export", "vault.json")
		rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.False(t, h.fakeForPath(bundlePath).exists, "tampered local file must never produce an empty/absent 200 export")
	})

	t.Run("malformed Base64 or nonce length in local sealed file fails VAULT_EXPORT closed instead of dropping vault", func(t *testing.T) {
		kw, _, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1A})

		cases := []struct {
			name   string
			mutate func(*credentialvault.SealedVaultEnvelope)
		}{
			{
				name: "invalid base64 ciphertext",
				mutate: func(env *credentialvault.SealedVaultEnvelope) {
					env.Ciphertext = "!!!not-base64!!!"
				},
			},
			{
				name: "truncated nonce length",
				mutate: func(env *credentialvault.SealedVaultEnvelope) {
					env.Nonce = base64.RawStdEncoding.EncodeToString([]byte("short"))
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newVaultPersistHarness(t)
				h.srv.SetVaultKeyring(kw)
				h.snapshotSubject(t)

				f := h.fileFor(snapshotTestUID)
				var env credentialvault.SealedVaultEnvelope
				require.NoError(t, json.Unmarshal(f.data, &env))
				tc.mutate(&env)
				corrupted, err := json.Marshal(env)
				require.NoError(t, err)
				f.data = corrupted

				bundlePath := filepath.Join(t.TempDir(), "malformed-export", "vault.json")
				rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
				require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
				assert.False(t, h.fakeForPath(bundlePath).exists, "malformed sealed local file must fail closed (409) instead of returning 200 absent")
			})
		}
	})

	t.Run("wrong key under same kid is preserved across restart without quarantine, fails closed, recovers when key fixed, and allows lifecycle purge", func(t *testing.T) {
		k1ARing, err := credentialvault.NewKeyring("k1", map[string][]byte{"k1": k1A})
		require.NoError(t, err)
		sealedOriginal, err := credentialvault.SealVaultFile(testFenceR, testFenceA, 3, bundleVaultBody(t), k1ARing, credentialvault.VaultScopeLocal, snapshotTestUID)
		require.NoError(t, err)

		setupWrongKey := func(t *testing.T) *vaultPersistHarness {
			t.Helper()
			h := newVaultPersistHarness(t)
			wrongKW, _, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1B})
			h.srv.SetVaultKeyring(wrongKW)
			f := h.fileFor(snapshotTestUID)
			f.data = append([]byte(nil), sealedOriginal...)
			f.exists = true

			require.Equal(t, http.StatusOK, doAction(t, h.srv, bindBody(t, snapshotTestUID, snapshotTestIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
			require.Equal(t, http.StatusOK, doAction(t, h.srv, hookBody(t, snapshotTestUID, testFenceR, testFenceA, constants.HookRuntimeReady)).Code)
			require.Equal(t, http.StatusOK, doAction(t, h.srv, hookBody(t, snapshotTestUID, testFenceR, testFenceA, constants.HookDataPlaneReady)).Code)

			assert.True(t, f.exists, "ErrVaultDecryptFailed must preserve the local file instead of quarantining it")
			assert.Equal(t, sealedOriginal, f.data)
			assert.Equal(t, []string{snapshotTestUID}, mustStatus(t, h.srv).DegradedVaults)
			assert.Equal(t, http.StatusServiceUnavailable, doVault(t, h.srv, http.MethodGet, snapshotTestUID, "", "").Code)
			assert.Equal(t, http.StatusServiceUnavailable, doVault(t, h.srv, http.MethodPut, snapshotTestUID, vaultFullBody(), "").Code)
			bundlePath := filepath.Join(t.TempDir(), "wrong-key-export", "vault.json")
			expRec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
			assert.Equal(t, http.StatusServiceUnavailable, expRec.Code)
			assert.False(t, h.fakeForPath(bundlePath).exists)
			return h
		}

		// 1) Restarting with the right key material recovers the preserved file intact.
		hRecover := setupWrongKey(t)
		srv2, _, _ := fastSandboxTestServer(t)
		vp2, err := newVaultPersistence(hRecover.dir)
		require.NoError(t, err)
		vp2.newFile = hRecover.vp.newFile
		srv2.SetVaultFiles(vp2)
		goodKW, _, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1A})
		srv2.SetVaultKeyring(goodKW)
		require.Equal(t, http.StatusOK, doAction(t, srv2, bindBody(t, snapshotTestUID, snapshotTestIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
		assert.Empty(t, mustStatus(t, srv2).DegradedVaults)
		assert.Equal(t, http.StatusOK, doVault(t, srv2, http.MethodGet, snapshotTestUID, "", "").Code)

		// 2) Explicit DELETE /vault and REMOVE_BINDING remain unblocked.
		hDel := setupWrongKey(t)
		assert.Equal(t, http.StatusNoContent, doVault(t, hDel.srv, http.MethodDelete, snapshotTestUID, "", "").Code)
		assert.False(t, hDel.fileFor(snapshotTestUID).exists)

		hRem := setupWrongKey(t)
		assert.Equal(t, http.StatusOK, doAction(t, hRem.srv, removeBody(t, snapshotTestUID, testFenceR, testFenceA)).Code)
		assert.False(t, hRem.fileFor(snapshotTestUID).exists)
	})

	t.Run("scope mismatch on local file is preserved and fails VAULT_EXPORT closed", func(t *testing.T) {
		k1Ring, err := credentialvault.NewKeyring("k1", map[string][]byte{"k1": k1A})
		require.NoError(t, err)
		wrongScope, err := credentialvault.SealVaultFile(testFenceR, testFenceA, 1, bundleVaultBody(t), k1Ring, credentialvault.VaultScopeCheckpoint, snapshotTestUID)
		require.NoError(t, err)

		kw, _, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1A})
		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(kw)
		h.snapshotSubject(t)

		f := h.fileFor(snapshotTestUID)
		f.data = append([]byte(nil), wrongScope...)

		bundlePath := filepath.Join(t.TempDir(), "wrong-scope-export", "vault.json")
		rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.False(t, h.fakeForPath(bundlePath).exists)

		// Restart keeps the mismatched-scope file preserved and fails closed, while REMOVE_BINDING cleans up.
		srv2, _, _ := fastSandboxTestServer(t)
		vp2, err := newVaultPersistence(h.dir)
		require.NoError(t, err)
		vp2.newFile = h.vp.newFile
		srv2.SetVaultFiles(vp2)
		srv2.SetVaultKeyring(kw)
		require.Equal(t, http.StatusOK, doAction(t, srv2, bindBody(t, snapshotTestUID, snapshotTestIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
		assert.True(t, f.exists, "scope-mismatched local file must be preserved across restart")
		assert.Equal(t, http.StatusServiceUnavailable, doVault(t, srv2, http.MethodGet, snapshotTestUID, "", "").Code)
		assert.Equal(t, http.StatusOK, doAction(t, srv2, removeBody(t, snapshotTestUID, testFenceR, testFenceA)).Code)
		assert.False(t, f.exists)
	})
}

func TestVaultSealedResealConcurrencySafety(t *testing.T) {
	k1 := testSealKey(0x91)
	k2 := testSealKey(0x92)
	k3 := testSealKey(0x93)

	t.Run("rapid k1->k2->k3 rotation never downgrades file back to k2", func(t *testing.T) {
		kw, _, swap := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1})
		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(kw)
		h.snapshotSubject(t)
		require.True(t, credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k1", credentialvault.VaultScopeLocal))

		// Block background re-seal goroutines while rotating k1 -> k2 -> k3.
		h.srv.vaultResealMu.Lock()
		swap("..v2", "k2", map[string][]byte{"k1": k1, "k2": k2}, "")
		kw.RefreshIfChanged()
		swap("..v3", "k3", map[string][]byte{"k1": k1, "k2": k2, "k3": k3}, "")
		kw.RefreshIfChanged()
		h.srv.vaultResealMu.Unlock()

		require.Eventually(t, func() bool {
			unlock := h.srv.rlockSubjectCommit(subject.FromSandboxUID(snapshotTestUID))
			defer unlock()
			return credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k3", credentialvault.VaultScopeLocal)
		}, 2*time.Second, 10*time.Millisecond)

		// Running another re-seal pass stays on k3 and never downgrades.
		h.srv.resealLiveVaults()
		assert.True(t, credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k3", credentialvault.VaultScopeLocal))
	})

	t.Run("reseal skips sealed subjects and subjects with in-flight VAULT_EXPORT", func(t *testing.T) {
		kw, _, swap := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1, "k2": k2})
		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(kw)
		h.snapshotSubject(t)
		subj := subject.FromSandboxUID(snapshotTestUID)

		// Simulate an in-flight VAULT_EXPORT Phase 2 (no commit lock held).
		beforeExport := append([]byte(nil), h.fileFor(snapshotTestUID).data...)
		h.srv.mu.Lock()
		h.srv.vaultExportsInFlight = map[subject.Subject]int{subj: 1}
		h.srv.mu.Unlock()

		swap("..v2", "k2", map[string][]byte{"k1": k1, "k2": k2}, "")
		kw.RefreshIfChanged()
		h.srv.resealLiveVaults()
		assert.Equal(t, beforeExport, h.fileFor(snapshotTestUID).data, "in-flight VAULT_EXPORT must not have its local file rewritten during Phase 2")

		// Clear in-flight guard and complete a sealed checkpoint export under k2.
		h.srv.mu.Lock()
		delete(h.srv.vaultExportsInFlight, subj)
		h.srv.mu.Unlock()
		bundlePath := filepath.Join(t.TempDir(), "sealed-skip", "vault.json")
		rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		// Once sealed, rotating k2 -> k3 must not mutate the sealed subject's file.
		beforeSealed := append([]byte(nil), h.fileFor(snapshotTestUID).data...)
		swap("..v3", "k3", map[string][]byte{"k1": k1, "k2": k2, "k3": k3}, "")
		kw.RefreshIfChanged()
		h.srv.resealLiveVaults()
		assert.Equal(t, beforeSealed, h.fileFor(snapshotTestUID).data, "sealed subject's local vault file must not be mutated by background re-seal")
	})

	t.Run("rotation overlapping seal-free template export requeues reseal on export exit", func(t *testing.T) {
		kw, _, swap := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1, "k2": k2})
		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(kw)
		h.snapshotSubject(t)
		require.True(t, credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k1", credentialvault.VaultScopeLocal))

		tplPath := filepath.Join(t.TempDir(), "tpl-overlap", "vault.json")
		exportInPhase2 := make(chan struct{})
		releaseExport := make(chan struct{})
		h.fakeForPath(tplPath).onSave = func() {
			close(exportInPhase2)
			<-releaseExport
		}

		sealFalse := false
		exportCodeCh := make(chan int, 1)
		go func() {
			rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", tplPath, actionhandler.SnapshotScopeTemplate, &sealFalse))
			exportCodeCh <- rec.Code
		}()

		// Wait until Phase 2 is active (vaultExportsInFlight > 0, no commit lock held).
		<-exportInPhase2

		// Rotate activeKid k1 -> k2 while the seal-free template export is in flight.
		// Background reseal skips this subject so Phase 3 does not see a local file change.
		swap("..v2", "k2", map[string][]byte{"k1": k1, "k2": k2}, "")
		kw.RefreshIfChanged()
		h.srv.resealLiveVaults()
		assert.True(t, credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k1", credentialvault.VaultScopeLocal))

		// Let the template export complete; its defer must schedule a catch-up reseal to k2.
		close(releaseExport)
		require.Equal(t, http.StatusOK, <-exportCodeCh)

		require.Eventually(t, func() bool {
			unlock := h.srv.rlockSubjectCommit(subject.FromSandboxUID(snapshotTestUID))
			defer unlock()
			return credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k2", credentialvault.VaultScopeLocal) &&
				assert.ObjectsAreEqual([]string{"k2"}, mustStatus(t, h.srv).VaultLocalKeyIds)
		}, 2*time.Second, 10*time.Millisecond, "skipped reseal during seal-free template export must converge to activeKid=k2 once export exits")
	})

	t.Run("keyring update first observed by export defer does not deadlock and converges", func(t *testing.T) {
		kw, _, swap := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1})
		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(kw)
		h.snapshotSubject(t)

		// Case 1: Adding a decrypt key (activeKid unchanged) is first observed
		// by applyVaultExport's defer after a Phase 2 failure (no Phase 3 refresh).
		tplPath1 := filepath.Join(t.TempDir(), "defer-obs-1", "vault.json")
		bundle1 := h.fakeForPath(tplPath1)
		bundle1.saveErr = errors.New("simulated phase 2 write error")
		bundle1.saveState = policy.FileUnchanged
		bundle1.onSave = func() {
			swap("..v2-add-k2", "k1", map[string][]byte{"k1": k1, "k2": k2}, "")
		}

		sealFalse := false
		done := make(chan int, 1)
		go func() {
			rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", tplPath1, actionhandler.SnapshotScopeTemplate, &sealFalse))
			done <- rec.Code
		}()
		select {
		case code := <-done:
			assert.Equal(t, http.StatusInternalServerError, code)
		case <-time.After(3 * time.Second):
			t.Fatal("applyVaultExport defer deadlocked when observing keyring Secret update")
		}
		st := mustStatus(t, h.srv)
		assert.Equal(t, []string{"k1", "k2"}, st.VaultKeyIDs)

		// Case 2: activeKid rotation first observed by applyVaultExport's defer
		// does not deadlock and schedules catch-up reseal to k2.
		tplPath2 := filepath.Join(t.TempDir(), "defer-obs-2", "vault.json")
		bundle2 := h.fakeForPath(tplPath2)
		bundle2.saveErr = errors.New("simulated phase 2 write error")
		bundle2.saveState = policy.FileUnchanged
		bundle2.onSave = func() {
			swap("..v3-activate-k2", "k2", map[string][]byte{"k1": k1, "k2": k2}, "")
		}

		done2 := make(chan int, 1)
		go func() {
			rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", tplPath2, actionhandler.SnapshotScopeTemplate, &sealFalse))
			done2 <- rec.Code
		}()
		select {
		case code := <-done2:
			assert.Equal(t, http.StatusInternalServerError, code)
		case <-time.After(3 * time.Second):
			t.Fatal("applyVaultExport defer deadlocked when observing activeKid rotation")
		}
		require.Eventually(t, func() bool {
			unlock := h.srv.rlockSubjectCommit(subject.FromSandboxUID(snapshotTestUID))
			defer unlock()
			return credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k2", credentialvault.VaultScopeLocal) &&
				assert.ObjectsAreEqual([]string{"k2"}, mustStatus(t, h.srv).VaultLocalKeyIds)
		}, 2*time.Second, 10*time.Millisecond, "export defer observing activeKid=k2 must converge local file to k2")
	})

	t.Run("registered VAULT_IMPORT selects activeKid inside lockSubjectCommit after rotation", func(t *testing.T) {
		k1Ring, err := credentialvault.NewKeyring("k1", map[string][]byte{"k1": k1})
		require.NoError(t, err)
		bundleBytes, err := credentialvault.SealVaultFile(testFenceR, testFenceA, 5, bundleVaultBody(t), k1Ring, credentialvault.VaultScopeCheckpoint, snapshotTestUID)
		require.NoError(t, err)

		bundleDir := filepath.Join(t.TempDir(), "import-rot")
		require.NoError(t, os.MkdirAll(bundleDir, 0o700))
		bundlePath := filepath.Join(bundleDir, "vault.json")
		require.NoError(t, os.WriteFile(bundlePath, bundleBytes, 0o600))

		kw, _, swap := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1, "k2": k2})
		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(kw)
		h.snapshotSubject(t)
		subj := subject.FromSandboxUID(snapshotTestUID)
		require.True(t, credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k1", credentialvault.VaultScopeLocal))

		// Hold vaultResealMu so background resealing cannot mask a stale-key import,
		// and hold lockSubjectCommit so the concurrent registered VAULT_IMPORT
		// decodes the k1 bundle first and then blocks waiting on lockSubjectCommit.
		h.srv.vaultResealMu.Lock()
		unlockCommit := h.srv.lockSubjectCommit(subj)
		importCodeCh := make(chan int, 1)
		go func() {
			rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_IMPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
			importCodeCh <- rec.Code
		}()

		// Give the import goroutine a moment to finish reading/decoding the bundle
		// under k1 before rotating activeKid to k2.
		time.Sleep(25 * time.Millisecond)
		swap("..v2", "k2", map[string][]byte{"k1": k1, "k2": k2}, "")
		kw.RefreshIfChanged()
		unlockCommit()

		require.Equal(t, http.StatusOK, <-importCodeCh)
		// Even before any background reseal goroutine can run, the import itself
		// must have sealed under activeKid=k2 inside lockSubjectCommit.
		unlockRead := h.srv.rlockSubjectCommit(subj)
		assert.True(t, credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k2", credentialvault.VaultScopeLocal))
		unlockRead()
		assert.Equal(t, []string{"k2"}, mustStatus(t, h.srv).VaultLocalKeyIds)
		h.srv.vaultResealMu.Unlock()
	})

	t.Run("pre-registration VAULT_IMPORT synchronously reseals if activeKid rotates during SaveRaw", func(t *testing.T) {
		k1Ring, err := credentialvault.NewKeyring("k1", map[string][]byte{"k1": k1})
		require.NoError(t, err)
		bundleBytes, err := credentialvault.SealVaultFile(testFenceR, testFenceA, 2, bundleVaultBody(t), k1Ring, credentialvault.VaultScopeCheckpoint, snapshotTestUID)
		require.NoError(t, err)

		bundleDir := filepath.Join(t.TempDir(), "pre-reg-save-rot")
		require.NoError(t, os.MkdirAll(bundleDir, 0o700))
		bundlePath := filepath.Join(bundleDir, "vault.json")
		require.NoError(t, os.WriteFile(bundlePath, bundleBytes, 0o600))

		kw, _, swap := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1, "k2": k2})
		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(kw)

		// During the first SaveRaw of the unregistered import, rotate activeKid
		// from k1 to k2 AND immediately retire k1. The import must catch up
		// synchronously from its already-decoded body before returning 200 OK.
		saveCalls := 0
		f := h.fileFor(snapshotTestUID)
		f.onSave = func() {
			saveCalls++
			if saveCalls == 1 {
				swap("..v2-retire-k1", "k2", map[string][]byte{"k2": k2}, "")
			}
		}

		rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA, "VAULT_IMPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, 2, saveCalls, "unregistered import must perform a synchronous catch-up SaveRaw under k2")
		assert.True(t, credentialvault.IsSealedWith(f.data, "k2", credentialvault.VaultScopeLocal))
		assert.Equal(t, []string{"k2"}, mustStatus(t, h.srv).VaultLocalKeyIds)

		// Subsequent SET_BINDING under k2-only keyring reloads cleanly with zero degradation.
		require.Equal(t, http.StatusOK, doAction(t, h.srv, bindBody(t, snapshotTestUID, snapshotTestIP, snapshotResumeR, snapshotResumeA, 1, vaultAllowPolicy())).Code)
		assert.Empty(t, mustStatus(t, h.srv).DegradedVaults)
	})

	t.Run("ErrVaultDecryptFailed retries with ReloadNow after in-place keyring correction", func(t *testing.T) {
		k1Good := testSealKey(0xc1)
		k1Wrong := testSealKey(0xc2)
		goodRing, err := credentialvault.NewKeyring("k1", map[string][]byte{"k1": k1Good})
		require.NoError(t, err)
		sealedLocal, err := credentialvault.SealVaultFile(testFenceR, testFenceA, 4, bundleVaultBody(t), goodRing, credentialvault.VaultScopeLocal, snapshotTestUID)
		require.NoError(t, err)

		// Start watcher with wrong key material for k1, then overwrite the same
		// backing target preserving its mtime and size so Current()'s signature
		// check misses the update until ReloadNow() runs on ErrVaultDecryptFailed.
		kw, keyringPath, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1Wrong})
		resolvedPath, err := filepath.EvalSymlinks(keyringPath)
		require.NoError(t, err)
		infoBefore, err := os.Stat(resolvedPath)
		require.NoError(t, err)
		writeTestKeyringFile(t, resolvedPath, "k1", map[string][]byte{"k1": k1Good})
		require.NoError(t, os.Chtimes(resolvedPath, infoBefore.ModTime(), infoBefore.ModTime()))

		vf, _, meta, openErr := openVaultDataWithWatcher(sealedLocal, kw, credentialvault.VaultScopeLocal, snapshotTestUID)
		require.NoError(t, openErr, "openVaultDataWithWatcher must retry via ReloadNow on ErrVaultDecryptFailed")
		assert.Equal(t, int64(4), vf.Revision)
		assert.True(t, meta.Sealed)
		assert.Equal(t, "k1", meta.Kid)
	})
}

func TestVaultSealedPreRegistrationImportAndRestartResealUnderActiveKid(t *testing.T) {
	k1 := testSealKey(0xa1)
	k2 := testSealKey(0xa2)

	t.Run("pre-registration VAULT_IMPORT followed by key rotation re-seals on SET_BINDING", func(t *testing.T) {
		k1Ring, err := credentialvault.NewKeyring("k1", map[string][]byte{"k1": k1})
		require.NoError(t, err)
		bundleBytes, err := credentialvault.SealVaultFile(testFenceR, testFenceA, 2, bundleVaultBody(t), k1Ring, credentialvault.VaultScopeCheckpoint, snapshotTestUID)
		require.NoError(t, err)

		kw, _, swap := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1, "k2": k2})
		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(kw)

		// 1) Pre-registration VAULT_IMPORT lands disk file sealed under k1.
		bundleDir := filepath.Join(t.TempDir(), "pre-reg")
		require.NoError(t, os.MkdirAll(bundleDir, 0o700))
		bundlePath := filepath.Join(bundleDir, "vault.json")
		require.NoError(t, os.WriteFile(bundlePath, bundleBytes, 0o600))
		rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA, "VAULT_IMPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.True(t, credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k1", credentialvault.VaultScopeLocal))

		// 2) activeKid rotates to k2 before SET_BINDING arrives.
		swap("..v2", "k2", map[string][]byte{"k1": k1, "k2": k2}, "")
		kw.RefreshIfChanged()

		// 3) SET_BINDING reloads the k1 file and asynchronously re-seals it under activeKid=k2.
		require.Equal(t, http.StatusOK, doAction(t, h.srv, bindBody(t, snapshotTestUID, snapshotTestIP, snapshotResumeR, snapshotResumeA, 1, vaultAllowPolicy())).Code)
		require.Eventually(t, func() bool {
			unlock := h.srv.rlockSubjectCommit(subject.FromSandboxUID(snapshotTestUID))
			defer unlock()
			return credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k2", credentialvault.VaultScopeLocal)
		}, 2*time.Second, 10*time.Millisecond, "rehydrated pre-registration vault must be re-sealed under activeKid=k2")
	})

	t.Run("restart with legacy Plaintext v1 file re-seals under activeKid", func(t *testing.T) {
		plainV1, err := credentialvault.EncodeVaultFile(testFenceR, testFenceA, 1, bundleVaultBody(t))
		require.NoError(t, err)

		kw, _, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1})
		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(kw)
		f := h.fileFor(snapshotTestUID)
		f.data = plainV1
		f.exists = true

		require.Equal(t, http.StatusOK, doAction(t, h.srv, bindBody(t, snapshotTestUID, snapshotTestIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
		require.Eventually(t, func() bool {
			unlock := h.srv.rlockSubjectCommit(subject.FromSandboxUID(snapshotTestUID))
			defer unlock()
			return credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k1", credentialvault.VaultScopeLocal)
		}, 2*time.Second, 10*time.Millisecond, "legacy Plaintext v1 file reloaded under active keyring must be re-sealed under activeKid=k1")
		assert.Equal(t, []string{"k1"}, mustStatus(t, h.srv).VaultLocalKeyIds)
	})
}

func TestVaultSealedLocalKeyIDsAndHotReloadSelfHealing(t *testing.T) {
	k1 := testSealKey(0xb1)
	k2 := testSealKey(0xb2)

	t.Run("vaultLocalKeyIds tracks live local key migration and delete", func(t *testing.T) {
		kw, _, swap := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1})
		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(kw)
		h.snapshotSubject(t)
		assert.Equal(t, []string{"k1"}, mustStatus(t, h.srv).VaultLocalKeyIds)

		// Rotate activeKid k1 -> k2: vaultLocalKeyIds converges to ["k2"].
		swap("..v2", "k2", map[string][]byte{"k1": k1, "k2": k2}, "")
		kw.RefreshIfChanged()
		require.Eventually(t, func() bool {
			return assert.ObjectsAreEqual([]string{"k2"}, mustStatus(t, h.srv).VaultLocalKeyIds)
		}, 2*time.Second, 10*time.Millisecond)

		// DELETE /vault clears vaultLocalKeyIds.
		require.Equal(t, http.StatusNoContent, doVault(t, h.srv, http.MethodDelete, snapshotTestUID, "", "").Code)
		assert.Empty(t, mustStatus(t, h.srv).VaultLocalKeyIds)
	})

	t.Run("re-adding a missing kid via hot-reload self-heals degraded subject and reseals to activeKid", func(t *testing.T) {
		k1Ring, err := credentialvault.NewKeyring("k1", map[string][]byte{"k1": k1})
		require.NoError(t, err)
		k1Local, err := credentialvault.SealVaultFile(testFenceR, testFenceA, 3, bundleVaultBody(t), k1Ring, credentialvault.VaultScopeLocal, snapshotTestUID)
		require.NoError(t, err)

		h := newVaultPersistHarness(t)
		kw, _, swap := newTestKeyringWatcher(t, "k2", map[string][]byte{"k2": k2})
		h.srv.SetVaultKeyring(kw)
		f := h.fileFor(snapshotTestUID)
		f.data = append([]byte(nil), k1Local...)
		f.exists = true

		// Restart with k1 missing: subject is degraded (503) and file reports k1 in vaultLocalKeyIds.
		require.Equal(t, http.StatusOK, doAction(t, h.srv, bindBody(t, snapshotTestUID, snapshotTestIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
		require.Equal(t, http.StatusOK, doAction(t, h.srv, hookBody(t, snapshotTestUID, testFenceR, testFenceA, constants.HookRuntimeReady)).Code)
		require.Equal(t, http.StatusOK, doAction(t, h.srv, hookBody(t, snapshotTestUID, testFenceR, testFenceA, constants.HookDataPlaneReady)).Code)
		assert.Equal(t, []string{snapshotTestUID}, mustStatus(t, h.srv).DegradedVaults)
		assert.Equal(t, []string{"k1"}, mustStatus(t, h.srv).VaultLocalKeyIds)
		assert.Equal(t, http.StatusServiceUnavailable, doVault(t, h.srv, http.MethodGet, snapshotTestUID, "", "").Code)

		// Hot-reload keyring adding k1 back (activeKid stays k2): subject self-heals
		// without restarting egress AND proactively re-seals its local file to k2.
		swap("..v2-restore-k1", "k2", map[string][]byte{"k1": k1, "k2": k2}, "")
		kw.RefreshIfChanged()

		require.Eventually(t, func() bool {
			st := mustStatus(t, h.srv)
			return len(st.DegradedVaults) == 0 && assert.ObjectsAreEqual([]string{"k2"}, st.VaultLocalKeyIds)
		}, 2*time.Second, 10*time.Millisecond, "degraded vault must self-heal and migrate to activeKid=k2 on keyring hot-reload")

		assert.Equal(t, http.StatusOK, doVault(t, h.srv, http.MethodGet, snapshotTestUID, "", "").Code)
		assert.True(t, credentialvault.IsSealedWith(h.fileFor(snapshotTestUID).data, "k2", credentialvault.VaultScopeLocal))
	})

	t.Run("vaultLocalKeyIds reports pre-registration import, post-restart disk files, and clears on purge", func(t *testing.T) {
		k1Ring, err := credentialvault.NewKeyring("k1", map[string][]byte{"k1": k1})
		require.NoError(t, err)
		bundleBytes, err := credentialvault.SealVaultFile(testFenceR, testFenceA, 2, bundleVaultBody(t), k1Ring, credentialvault.VaultScopeCheckpoint, snapshotTestUID)
		require.NoError(t, err)

		// 1) Pre-registration VAULT_IMPORT (!registered) immediately surfaces k1 in VaultLocalKeyIds.
		kw, _, _ := newTestKeyringWatcher(t, "k1", map[string][]byte{"k1": k1, "k2": k2})
		h := newVaultPersistHarness(t)
		h.srv.SetVaultKeyring(kw)

		bundleDir := filepath.Join(t.TempDir(), "bundle")
		require.NoError(t, os.MkdirAll(bundleDir, 0o700))
		bundlePath := filepath.Join(bundleDir, "vault.json")
		require.NoError(t, os.WriteFile(bundlePath, bundleBytes, 0o600))
		rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA, "VAULT_IMPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, []string{"k1"}, mustStatus(t, h.srv).VaultLocalKeyIds, "pre-registration VAULT_IMPORT must surface disk kid before SET_BINDING")

		// 2) Fresh egress restart before SET_BINDING replay seeds diskKeyID from <vaultDir>/*.json
		// (both sealed k1 and legacy plaintext v1 files).
		vaultDir := filepath.Join(t.TempDir(), "vault")
		require.NoError(t, os.MkdirAll(vaultDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(vaultDir, snapshotTestUID+".json"), h.fileFor(snapshotTestUID).data, 0o600))
		plainUID := "legacy-plain-uid"
		plainBytes, err := credentialvault.EncodeVaultFile(testFenceR, testFenceA, 1, bundleVaultBody(t))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(vaultDir, plainUID+".json"), plainBytes, 0o600))

		vp2, err := newVaultPersistence(vaultDir)
		require.NoError(t, err)
		vp2.newFile = h.vp.newFile
		srv2, _, _ := fastSandboxTestServer(t)
		srv2.SetVaultFiles(vp2)
		srv2.SetVaultKeyring(kw)
		assert.Equal(t, []string{"k1", credentialvault.VaultLocalKeyIDPlaintext}, mustStatus(t, srv2).VaultLocalKeyIds, "restarted egress must report on-disk kids before SET_BINDING replay")

		// 3) Removal binding (binding.input=null) still reports k1; REMOVE_BINDING purges and clears it.
		require.Equal(t, http.StatusOK, doAction(t, srv2, bindBody(t, snapshotTestUID, snapshotTestIP, snapshotResumeR, snapshotResumeA, 1, nil)).Code)
		assert.Equal(t, []string{"k1", credentialvault.VaultLocalKeyIDPlaintext}, mustStatus(t, srv2).VaultLocalKeyIds)
		require.Equal(t, http.StatusOK, doAction(t, srv2, removeBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA)).Code)
		assert.Equal(t, []string{credentialvault.VaultLocalKeyIDPlaintext}, mustStatus(t, srv2).VaultLocalKeyIds)
	})

	t.Run("pre-registration VAULT_IMPORT overwrites stale retired-kid local file while preserving unknown schema and registered conflicts", func(t *testing.T) {
		k1Ring, err := credentialvault.NewKeyring("k1", map[string][]byte{"k1": k1})
		require.NoError(t, err)
		k2Ring, err := credentialvault.NewKeyring("k2", map[string][]byte{"k2": k2})
		require.NoError(t, err)
		staleK1Local, err := credentialvault.SealVaultFile(testFenceR, testFenceA, 5, bundleVaultBody(t), k1Ring, credentialvault.VaultScopeLocal, snapshotTestUID)
		require.NoError(t, err)
		freshK2Bundle, err := credentialvault.SealVaultFile(testFenceR, testFenceA, 2, bundleVaultBody(t), k2Ring, credentialvault.VaultScopeCheckpoint, snapshotTestUID)
		require.NoError(t, err)

		bundleDir := filepath.Join(t.TempDir(), "k2-bundle")
		require.NoError(t, os.MkdirAll(bundleDir, 0o700))
		bundlePath := filepath.Join(bundleDir, "vault.json")
		require.NoError(t, os.WriteFile(bundlePath, freshK2Bundle, 0o600))

		// 1) !registered with stale retired-k1 local file -> 200 OK, cleanly overwritten with k2.
		h := newVaultPersistHarness(t)
		kw2, _, _ := newTestKeyringWatcher(t, "k2", map[string][]byte{"k2": k2})
		h.srv.SetVaultKeyring(kw2)
		f := h.fileFor(snapshotTestUID)
		f.data = append([]byte(nil), staleK1Local...)
		f.exists = true

		rec := doAction(t, h.srv, scopedSnapshotBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA, "VAULT_IMPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.True(t, credentialvault.IsSealedWith(f.data, "k2", credentialvault.VaultScopeLocal))
		assert.Equal(t, []string{"k2"}, mustStatus(t, h.srv).VaultLocalKeyIds)

		// Subsequent SET_BINDING reloads the newly imported k2 vault cleanly.
		require.Equal(t, http.StatusOK, doAction(t, h.srv, bindBody(t, snapshotTestUID, snapshotTestIP, snapshotResumeR, snapshotResumeA, 1, vaultAllowPolicy())).Code)
		assert.Empty(t, mustStatus(t, h.srv).DegradedVaults)

		// 2) !registered with unknown future schema version -> still 409 Conflict and preserved.
		hFuture := newVaultPersistHarness(t)
		hFuture.srv.SetVaultKeyring(kw2)
		fFuture := hFuture.fileFor(snapshotTestUID)
		futureBytes := []byte(`{"v":99,"incarnation":"x","revision":1,"vault":{}}` + "\n")
		fFuture.data = append([]byte(nil), futureBytes...)
		fFuture.exists = true

		rec = doAction(t, hFuture.srv, scopedSnapshotBody(t, snapshotTestUID, snapshotResumeR, snapshotResumeA, "VAULT_IMPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Equal(t, futureBytes, fFuture.data)

		// 3) registered live subject whose on-disk file suddenly holds an unknown kid -> still 409 Conflict.
		hLive := newVaultPersistHarness(t)
		hLive.srv.SetVaultKeyring(kw2)
		hLive.snapshotSubject(t)
		fLive := hLive.fileFor(snapshotTestUID)
		fLive.data = append([]byte(nil), staleK1Local...)
		rec = doAction(t, hLive.srv, scopedSnapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_IMPORT", bundlePath, actionhandler.SnapshotScopeCheckpoint, nil))
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Equal(t, staleK1Local, fLive.data)
	})
}
