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
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
)

const selectorVaultValue = "selector-private-marker"

func selectorVaultBody() string {
	return `{"credentials":[{"name":"tok","source":{"type":"inline","value":"sekret"}}],` +
		`"bindings":[{"name":"api","match":{"hosts":["api.example.com"],` +
		`"requestHeaders":[{"name":"X-Tenant","value":"` + selectorVaultValue + `"}]},` +
		`"auth":{"type":"bearer","credential":"tok"}}]}`
}

func selectorVaultPut(revision string) string {
	return strings.TrimSuffix(selectorVaultBody(), "}") + `,"expectedRevision":` + revision + `}`
}

// legacyVaultFileBody mirrors the pre-selector v1 body schema. Its strict
// decoder rejects requestHeaders — the merge-base reader behavior.
type legacyVaultFileBody struct {
	Credentials []struct {
		Name   string          `json:"name"`
		Source json.RawMessage `json:"source"`
	} `json:"credentials"`
	Bindings []struct {
		Name  string `json:"name"`
		Match struct {
			Schemes []string `json:"schemes"`
			Ports   []int    `json:"ports"`
			Hosts   []string `json:"hosts"`
			Methods []string `json:"methods"`
			Paths   []string `json:"paths"`
		} `json:"match"`
		Auth json.RawMessage `json:"auth"`
	} `json:"bindings"`
}

// legacyDecodeVaultFile reproduces the pre-selector reader classification:
// version > 2 is unsupported (file preserved), while an unknown field inside
// a v1 body is corruption (the reload path quarantines/deletes it).
func legacyDecodeVaultFile(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	var disc struct {
		Version *int `json:"v"`
	}
	if err := json.Unmarshal(trimmed, &disc); err != nil {
		return err
	}
	if disc.Version != nil && *disc.Version > credentialvault.VaultFileVersion2 {
		return credentialvault.ErrUnsupportedFileVersion
	}
	var vf struct {
		Version      int             `json:"v"`
		Incarnation  string          `json:"incarnation"`
		AttachmentID string          `json:"attachmentId"`
		Revision     int64           `json:"revision"`
		Vault        json.RawMessage `json:"vault"`
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&vf); err != nil {
		return err
	}
	var body legacyVaultFileBody
	bodyDec := json.NewDecoder(bytes.NewReader(vf.Vault))
	bodyDec.DisallowUnknownFields()
	return bodyDec.Decode(&body)
}

func driveSubjectWithSelectorVault(t *testing.T, h *vaultPersistHarness) {
	t.Helper()
	rec := doAction(t, h.srv, bindBody(t, snapshotTestUID, snapshotTestIP, testFenceR, testFenceA, 1, vaultAllowPolicy()))
	require.Equal(t, http.StatusOK, rec.Code)
	for _, hook := range []string{constants.HookRuntimeReady, constants.HookDataPlaneReady} {
		rec = doAction(t, h.srv, hookBody(t, snapshotTestUID, testFenceR, testFenceA, hook))
		require.Equal(t, http.StatusOK, rec.Code)
	}
	rec = doVault(t, h.srv, http.MethodPost, snapshotTestUID, selectorVaultBody(), "")
	require.Equal(t, http.StatusCreated, rec.Code)
}

func TestVaultPersistSelectorVaultUsesVersion3AndReloads(t *testing.T) {
	h := newVaultPersistHarness(t)
	h.readySubject(t, vaultTestUID, vaultTestIP)

	rec := doVault(t, h.srv, http.MethodPost, vaultTestUID, selectorVaultBody(), "")
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Contains(t, rec.Body.String(), "X-Tenant")
	assert.NotContains(t, rec.Body.String(), selectorVaultValue)

	f := h.fileFor(vaultTestUID)
	vf, body := decodeFile(t, f)
	assert.Equal(t, credentialvault.VaultFileVersion3, vf.Version)
	require.Len(t, body.Bindings, 1)
	require.Len(t, body.Bindings[0].Match.RequestHeaders, 1)
	before := append([]byte(nil), f.data...)

	// Cross-version: a pre-selector reader treats v3 as unsupported and
	// preserves the file. The same selector body under v1 would instead be
	// classified as corrupt and quarantined.
	require.ErrorIs(t, legacyDecodeVaultFile(before), credentialvault.ErrUnsupportedFileVersion)
	legacyV1 := bytes.Replace(before, []byte(`"v":3`), []byte(`"v":1`), 1)
	legacyV1Err := legacyDecodeVaultFile(legacyV1)
	require.Error(t, legacyV1Err)
	assert.False(t, errors.Is(legacyV1Err, credentialvault.ErrUnsupportedFileVersion),
		"a selector-bearing v1 body would be quarantined by older readers")

	// Reload of the preserved file on a fresh instance at the same fence.
	srv2, _, _ := fastSandboxTestServer(t)
	vp2, err := newVaultPersistence(h.dir)
	require.NoError(t, err)
	vp2.newFile = h.vp.newFile
	srv2.SetVaultFiles(vp2)
	rec = doAction(t, srv2, bindBody(t, vaultTestUID, vaultTestIP, testFenceR, testFenceA, 2, vaultAllowPolicy()))
	require.Equal(t, http.StatusOK, rec.Code)
	for _, hook := range []string{constants.HookRuntimeReady, constants.HookDataPlaneReady} {
		rec = doAction(t, srv2, hookBody(t, vaultTestUID, testFenceR, testFenceA, hook))
		require.Equal(t, http.StatusOK, rec.Code)
	}
	assert.Equal(t, before, f.data, "reload does not rewrite or drop the selector-bearing file")

	rec = doVault(t, srv2, http.MethodGet, vaultTestUID, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "X-Tenant")
	assert.NotContains(t, rec.Body.String(), selectorVaultValue)

	// A reloaded v3 file stays writable (unlike the read-only v2 state).
	rec = doVault(t, srv2, http.MethodPut, vaultTestUID, selectorVaultPut("1"), "")
	require.Equal(t, http.StatusOK, rec.Code)
	vf, _ = decodeFile(t, f)
	assert.Equal(t, credentialvault.VaultFileVersion3, vf.Version)
	assert.Equal(t, int64(2), vf.Revision)
}

func TestVaultSnapshotSelectorVaultRoundTrips(t *testing.T) {
	h := newVaultPersistHarness(t)
	driveSubjectWithSelectorVault(t, h)
	vaultFile := h.fileFor(snapshotTestUID)
	vf, _ := decodeFile(t, vaultFile)
	require.Equal(t, credentialvault.VaultFileVersion3, vf.Version)
	before := append([]byte(nil), vaultFile.data...)

	exportPath := filepath.Join(t.TempDir(), "bundle", snapshotTestUID+".json")
	rec := doAction(t, h.srv, snapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", exportPath))
	require.Equal(t, http.StatusOK, rec.Code)
	bundle := h.fakeForPath(exportPath)
	require.True(t, bundle.exists)
	assert.Equal(t, before, bundle.data, "snapshot export carries the v3 selector file verbatim")
	require.ErrorIs(t, legacyDecodeVaultFile(bundle.data), credentialvault.ErrUnsupportedFileVersion,
		"a pre-selector reader rejects the bundle as unsupported before overwriting local state")

	// Land the exported bytes on the real filesystem for VAULT_IMPORT.
	importPath := filepath.Join(t.TempDir(), "bundle", "selector.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(importPath), 0o700))
	require.NoError(t, os.WriteFile(importPath, bundle.data, 0o600))

	h2 := newVaultPersistHarness(t)
	rec = doAction(t, h2.srv, snapshotBody(t, "restored-u", snapshotResumeR, snapshotResumeA, "VAULT_IMPORT", importPath))
	require.Equal(t, http.StatusOK, rec.Code)
	imported := h2.fileFor("restored-u")
	ivf, ibody := decodeFile(t, imported)
	assert.Equal(t, credentialvault.VaultFileVersion3, ivf.Version)
	assert.Equal(t, snapshotResumeR, ivf.Incarnation)
	assert.Equal(t, snapshotResumeA, ivf.AttachmentID)
	require.Len(t, ibody.Bindings, 1)
	require.Len(t, ibody.Bindings[0].Match.RequestHeaders, 1)
	assert.Equal(t, selectorVaultValue, ibody.Bindings[0].Match.RequestHeaders[0].Value)

	kept, err := os.ReadFile(importPath)
	require.NoError(t, err)
	assert.Equal(t, bundle.data, kept, "snapshot import leaves the source bundle intact")

	rec = doAction(t, h2.srv, bindBody(t, "restored-u", snapshotTestIP, snapshotResumeR, snapshotResumeA, 1, vaultAllowPolicy()))
	require.Equal(t, http.StatusOK, rec.Code)
	for _, hook := range []string{constants.HookRuntimeReady, constants.HookDataPlaneReady} {
		rec = doAction(t, h2.srv, hookBody(t, "restored-u", snapshotResumeR, snapshotResumeA, hook))
		require.Equal(t, http.StatusOK, rec.Code)
	}
	rec = doVault(t, h2.srv, http.MethodGet, "restored-u", "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "X-Tenant")
	assert.NotContains(t, rec.Body.String(), selectorVaultValue)
}
