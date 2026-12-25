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
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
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
