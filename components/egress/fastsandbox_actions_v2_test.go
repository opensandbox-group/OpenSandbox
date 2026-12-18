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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/stretchr/testify/require"
)

func actionsV2Owner(uid, runtimeID, attachmentID string, generation int64) actionhandler.Owner {
	return actionhandler.Owner{
		SandboxUID: uid, FastletPodUID: "fastlet-pod", RuntimeInstanceID: runtimeID,
		InstanceGeneration: generation, AssignmentAttempt: 1, RouteGeneration: 1, AttachmentID: attachmentID,
	}
}

func actionsV2Body(t *testing.T, operation actionhandler.Operation, owner actionhandler.Owner, input *string) string {
	t.Helper()
	env := actionhandler.Envelope{
		Mode:       "legacy",
		APIVersion: actionhandler.APIVersionV2, Operation: operation, InvocationID: "v2-test",
		Sandbox: actionhandler.SandboxRef{UID: owner.SandboxUID}, Owner: &owner,
		Revision: actionhandler.Revision{SpecGeneration: 1, RuntimeInstanceID: owner.RuntimeInstanceID, AttachmentID: owner.AttachmentID, RouteGeneration: uint64(owner.RouteGeneration)},
	}
	if operation == actionhandler.OperationSetBinding {
		env.Attachment = testAttachment()
		if owner.SandboxUID == "b" {
			env.Attachment.Network.IP = netip.MustParseAddr("10.0.0.6")
		}
		if input == nil {
			null := []byte("null")
			env.Binding = &actionhandler.Binding{Input: null}
		} else {
			encoded, err := json.Marshal(*input)
			require.NoError(t, err)
			env.Binding = &actionhandler.Binding{Input: encoded}
		}
	}
	if operation == actionhandler.OperationLifecycleHook {
		env.Hook = &actionhandler.Hook{Name: actionhandler.HookDataPlaneReady, Sequence: 2}
	}
	encoded, err := json.Marshal(env)
	require.NoError(t, err)
	return string(encoded)
}

func doActionsV2(t *testing.T, srv *fastSandboxPolicyServer, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doRequest(t, srv, http.MethodPost, constants.ActionsV2DispatchPath, body)
}

func doActionsV2Relay(t *testing.T, srv *fastSandboxPolicyServer, method, path string, owner actionhandler.Owner, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	encoded, err := json.Marshal(owner)
	require.NoError(t, err)
	req.Header.Set(constants.EgressActionsOwnerHeader, base64.RawURLEncoding.EncodeToString(encoded))
	req.Header.Set(constants.EgressActionsSandboxUIDHeader, owner.SandboxUID)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestActionsV2IsOptInAndDoesNotMountLegacyMutationRoutes(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	legacy := srv.Handler()
	for _, path := range []string{constants.ActionsV2StatusPath, constants.ActionsV2DispatchPath, constants.ActionsV2VaultRelayPathPrefix + "a"} {
		rec := httptest.NewRecorder()
		legacy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusNotFound, rec.Code, path)
	}

	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	strict := srv.Handler()
	for _, path := range []string{constants.ActionsStatusPath, constants.ActionsDispatchPath, constants.VaultRelayPathPrefix + "a"} {
		rec := httptest.NewRecorder()
		strict.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusNotFound, rec.Code, path)
	}
	status := httptest.NewRecorder()
	strict.ServeHTTP(status, httptest.NewRequest(http.MethodGet, constants.ActionsV2StatusPath, nil))
	require.Equal(t, http.StatusOK, status.Code)
	var response actionhandler.StatusResponse
	require.NoError(t, json.Unmarshal(status.Body.Bytes(), &response))
	require.Equal(t, actionhandler.APIVersionV2, response.APIVersion)
	require.True(t, response.OwnerStatus)
	require.False(t, response.VaultTransfer)
	require.False(t, response.PolicyTransfer)
	require.False(t, response.TemplateStateExport)
}

func TestActionsV2SeparatesSubjectsAndFencesOwnerChanges(t *testing.T) {
	srv, reg, nft := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	policyInput := vaultAllowPolicy()
	a := actionsV2Owner("a", "runtime-a", "attachment-a", 1)
	b := actionsV2Owner("b", "runtime-b", "attachment-b", 1)
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationSetBinding, a, policyInput)).Code)
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationSetBinding, b, policyInput)).Code)
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationLifecycleHook, a, nil)).Code)

	subjA, subjB := subject.FromSandboxUID("a"), subject.FromSandboxUID("b")
	beforeDeny, beforePolicy := len(nft.denyFirst), len(nft.policyApplied)
	newOwnerA := actionsV2Owner("a", "runtime-a2", "attachment-a2", 2)
	require.Equal(t, http.StatusConflict, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationSetBinding, newOwnerA, policyInput)).Code,
		"a replacement owner must first retire the old exact owner")
	require.Len(t, nft.denyFirst, beforeDeny)
	require.Len(t, nft.policyApplied, beforePolicy)

	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationRemoveBinding, a, nil)).Code)
	_, foundA := reg.Fence(subjA)
	_, foundB := reg.Fence(subjB)
	require.False(t, foundA)
	require.True(t, foundB, "retiring subject A must not affect B")
	srv.mu.Lock()
	gotB, foundB := srv.actionOwners[subjB]
	srv.mu.Unlock()
	require.True(t, foundB)
	require.True(t, gotB.Matches(b))

	newOwnerABody := actionsV2Body(t, actionhandler.OperationSetBinding, newOwnerA, policyInput)
	require.Equal(t, http.StatusConflict, doActionsV2(t, srv, newOwnerABody).Code, "strict rebind requires a new Sandbox UID")
}

func TestActionsV2RejectsSnapshotAndRelayPathOwnerMismatchBeforeEffects(t *testing.T) {
	srv, reg, nft := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	owner := actionsV2Owner("a", "runtime-a", "attachment-a", 1)
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationSetBinding, owner, vaultAllowPolicy())).Code)
	fenceBefore, registeredBefore := reg.Fence(subject.FromSandboxUID("a"))
	require.True(t, registeredBefore)
	beforeDeny := len(nft.denyFirst)
	snapshot, err := json.Marshal(actionhandler.Envelope{
		Mode:       "legacy",
		APIVersion: actionhandler.APIVersionV2, Operation: actionhandler.OperationVaultExport, InvocationID: "snap",
		Sandbox: actionhandler.SandboxRef{UID: "a"}, Revision: actionhandler.Revision{SpecGeneration: 1, RuntimeInstanceID: owner.RuntimeInstanceID, AttachmentID: owner.AttachmentID, RouteGeneration: 1},
		Owner: &owner, Snapshot: &actionhandler.SnapshotTransfer{Path: "/tmp/state"},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusNotImplemented, doActionsV2(t, srv, string(snapshot)).Code)
	fenceAfter, registered := reg.Fence(subject.FromSandboxUID("a"))
	require.True(t, registered)
	require.True(t, fenceBefore.Matches(fenceAfter))
	require.Len(t, nft.denyFirst, beforeDeny)

	other := actionsV2Owner("b", "runtime-b", "attachment-b", 1)
	rec := doActionsV2Relay(t, srv, http.MethodGet, constants.ActionsV2VaultRelayPathPrefix+"b", owner, "")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	_, registered = reg.Fence(subject.FromSandboxUID("b"))
	require.False(t, registered)
	require.NotEqual(t, owner.SandboxUID, other.SandboxUID)
}

func TestActionsV2CarriesOwnerThroughVaultAndPolicyRelayCRUD(t *testing.T) {
	srv, reg, _ := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	input := vaultAllowPolicy()
	ownerA := actionsV2Owner("a", "runtime-a", "attachment-a", 1)
	ownerB := actionsV2Owner("b", "runtime-b", "attachment-b", 1)
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationSetBinding, ownerA, input)).Code)
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationLifecycleHook, ownerA, nil)).Code)

	created := doActionsV2Relay(t, srv, http.MethodPost, constants.ActionsV2VaultRelayPathPrefix+"a", ownerA, vaultCredential())
	require.Equal(t, http.StatusCreated, created.Code, created.Body.String())
	readVault := doActionsV2Relay(t, srv, http.MethodGet, constants.ActionsV2VaultRelayPathPrefix+"a", ownerA, "")
	require.Equal(t, http.StatusOK, readVault.Code, readVault.Body.String())
	require.Contains(t, readVault.Body.String(), `"name":"tok"`)

	readPolicy := doActionsV2Relay(t, srv, http.MethodGet, constants.ActionsV2PolicyRelayPathPrefix+"a", ownerA, "")
	require.Equal(t, http.StatusOK, readPolicy.Code, readPolicy.Body.String())
	revision, current := mustPolicyRevision(t, readPolicy)
	require.EqualValues(t, 1, revision)
	updated := doActionsV2Relay(t, srv, http.MethodPut, constants.ActionsV2PolicyRelayPathPrefix+"a", ownerA,
		policyPutDoc(policyAllowAlt(), revision, true, false))
	require.Equal(t, http.StatusOK, updated.Code, updated.Body.String())
	require.Contains(t, updated.Body.String(), "other.example.com")
	_ = current

	deleted := doActionsV2Relay(t, srv, http.MethodDelete, constants.ActionsV2VaultRelayPathPrefix+"a", ownerA, "")
	require.Equal(t, http.StatusNoContent, deleted.Code, deleted.Body.String())

	// A different, unbound Sandbox cannot use A's shared management routes.
	for _, request := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, constants.ActionsV2VaultRelayPathPrefix + "b", ""},
		{http.MethodPost, constants.ActionsV2VaultRelayPathPrefix + "b", vaultCredential()},
		{http.MethodGet, constants.ActionsV2PolicyRelayPathPrefix + "b", ""},
	} {
		rec := doActionsV2Relay(t, srv, request.method, request.path, ownerB, request.body)
		require.Equal(t, http.StatusPreconditionFailed, rec.Code, rec.Body.String())
	}
	_, found := reg.Fence(subject.FromSandboxUID("b"))
	require.False(t, found, "relay must not materialize an unbound subject")
}

func TestActionsV2RequiresModeBeforeSideEffects(t *testing.T) {
	for _, mode := range []string{"", "explicit", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			srv, reg, _ := fastSandboxTestServer(t)
			srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
			owner := actionsV2Owner("a", "runtime-a", "attachment-a", 1)
			var body map[string]any
			require.NoError(t, json.Unmarshal([]byte(actionsV2Body(t, actionhandler.OperationSetBinding, owner, vaultAllowPolicy())), &body))
			body["mode"] = mode
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, doActionsV2(t, srv, string(raw)).Code)
			_, registered := reg.Fence(subject.FromSandboxUID("a"))
			require.False(t, registered)
			record, err := srv.readOwnerRecord(subject.FromSandboxUID("a"))
			require.NoError(t, err)
			require.Nil(t, record)
		})
	}
}

func TestActionsV2RetirementSurvivesRestartAndRejectsOldSet(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("atomic policy storage requires Linux")
	}
	srv, _, _ := fastSandboxTestServer(t)
	// Exercise actual atomic files, not just the in-memory file seam.
	srv.policyFiles.newFile = func(path string) (vaultFileStore, error) { return policy.NewAtomicPolicyFile(path) }
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	owner := actionsV2Owner("a", "runtime-a", "attachment-a", 1)
	set := actionsV2Body(t, actionhandler.OperationSetBinding, owner, vaultAllowPolicy())
	remove := actionsV2Body(t, actionhandler.OperationRemoveBinding, owner, nil)
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, set).Code)
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, remove).Code)
	require.FileExists(t, filepath.Join(srv.policyFiles.dir, "a.json.owner"))
	require.Error(t, validateOwnerDomain(srv.policyFiles.dir, constants.ActionsAPIVersion))
	require.NoError(t, validateOwnerDomain(srv.policyFiles.dir, constants.ActionsAPIVersionV2))
	require.Equal(t, http.StatusConflict, doActionsV2(t, srv, set).Code)
	restarted, reg, _ := fastSandboxTestServer(t)
	restarted.SetPolicyFiles(srv.policyFiles)
	restarted.SetActionsAPIVersion(actionhandler.APIVersionV2)
	require.Equal(t, http.StatusConflict, doActionsV2(t, restarted, set).Code)
	require.Equal(t, http.StatusOK, doActionsV2(t, restarted, remove).Code)
	observation := doActionsV2Relay(t, restarted, http.MethodGet, constants.ActionsV2OwnerPathPrefix+"a", owner, "")
	require.Equal(t, http.StatusOK, observation.Code)
	require.Contains(t, observation.Body.String(), `"state":"retired"`)
	_, registered := reg.Fence(subject.FromSandboxUID("a"))
	require.False(t, registered)
}

func TestActionsV2RetiresAnOwnerBeforeItsFirstSet(t *testing.T) {
	srv, reg, _ := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	owner := actionsV2Owner("a", "runtime-a", "attachment-a", 1)
	observation := doActionsV2Relay(t, srv, http.MethodGet, constants.ActionsV2OwnerPathPrefix+"a", owner, "")
	require.Equal(t, http.StatusOK, observation.Code)
	require.Contains(t, observation.Body.String(), `"state":"absent"`)
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationRemoveBinding, owner, nil)).Code)
	require.Equal(t, http.StatusConflict, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationSetBinding, owner, vaultAllowPolicy())).Code)
	_, registered := reg.Fence(subject.FromSandboxUID("a"))
	require.False(t, registered)
}

func TestActionsV2RestoresSameOwnerButRejectsUnknownPersistentState(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	owner := actionsV2Owner("a", "runtime-a", "attachment-a", 1)
	set := actionsV2Body(t, actionhandler.OperationSetBinding, owner, vaultAllowPolicy())
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, set).Code)
	restarted, _, _ := fastSandboxTestServer(t)
	restarted.SetPolicyFiles(srv.policyFiles)
	restarted.SetActionsAPIVersion(actionhandler.APIVersionV2)
	require.Equal(t, http.StatusOK, doActionsV2(t, restarted, set).Code)
	f, err := restarted.ownerFile(subject.FromSandboxUID("a"))
	require.NoError(t, err)
	_, err = f.SaveRaw([]byte(`{"version":"unknown"}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, doActionsV2(t, restarted, set).Code)
	require.Equal(t, http.StatusPreconditionFailed, doActionsV2Relay(t, restarted, http.MethodPost, constants.ActionsV2VaultRelayPathPrefix+"a", owner, vaultCredential()).Code)
}

func TestActionsV2OwnerPersistenceAndRetirementFailuresRemainClosed(t *testing.T) {
	srv, reg, nft := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	owner := actionsV2Owner("a", "runtime-a", "attachment-a", 1)
	subj := subject.FromSandboxUID("a")
	file, err := srv.ownerFile(subj)
	require.NoError(t, err)
	fault := file.(*fakeVaultFile)
	fault.saveState, fault.saveErr = policy.FileUnknown, fmt.Errorf("injected uncertain owner persistence")
	set := actionsV2Body(t, actionhandler.OperationSetBinding, owner, vaultAllowPolicy())
	require.Equal(t, http.StatusServiceUnavailable, doActionsV2(t, srv, set).Code)
	_, registered := reg.Fence(subj)
	require.False(t, registered, "no SET effects before owner persistence")
	fault.saveState, fault.saveErr = policy.FileCommitted, nil
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, set).Code)
	nft.removeErr = fmt.Errorf("injected cleanup failure")
	remove := actionsV2Body(t, actionhandler.OperationRemoveBinding, owner, nil)
	require.NotEqual(t, http.StatusOK, doActionsV2(t, srv, remove).Code)
	record, err := srv.readOwnerRecord(subj)
	require.NoError(t, err)
	require.Equal(t, "retiring", record.Phase)
	require.Equal(t, http.StatusConflict, doActionsV2(t, srv, set).Code)
	nft.removeErr = nil
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, remove).Code)
	record, err = srv.readOwnerRecord(subj)
	require.NoError(t, err)
	require.Equal(t, "retired", record.Phase)
}

func TestActionsV2SetBindingReplaySkipsRedundantOwnerSaveAndReadsOnce(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	owner := actionsV2Owner("a", "runtime-a", "attachment-a", 1)
	subj := subject.FromSandboxUID("a")

	ownerFile, err := srv.ownerFile(subj)
	require.NoError(t, err)
	fakeOwner := ownerFile.(*fakeVaultFile)

	baseFactory := srv.policyFiles.newFile
	ownerPath := filepath.Join(srv.policyFiles.dir, "a.json.owner")
	ownerOpens := 0
	srv.policyFiles.newFile = func(path string) (vaultFileStore, error) {
		if path == ownerPath {
			ownerOpens++
		}
		return baseFactory(path)
	}

	set := actionsV2Body(t, actionhandler.OperationSetBinding, owner, vaultAllowPolicy())

	// Initial SET_BINDING: constructs cached owner store once and writes active owner once.
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, set).Code)
	require.Equal(t, 1, fakeOwner.saveCalls, "initial SET_BINDING must persist active owner")
	initialOpens := ownerOpens
	require.Equal(t, 1, initialOpens, "initial SET_BINDING constructs and caches the owner store once")

	// Replay SET_BINDING with unchanged active owner: reuses cached owner store and skips rewrite.
	ownerOpens = 0
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, set).Code)
	require.Equal(t, 1, fakeOwner.saveCalls, "duplicate SET_BINDING with unchanged active owner must skip SaveRaw")
	require.Equal(t, 0, ownerOpens, "replay SET_BINDING must reuse cached owner store without reconstructing it")

	// A restarted process flushes earlier renames through its first
	// directory-sync preflight, so an unchanged replay skips SaveRaw while still
	// restoring in-memory actionOwners.
	restarted, _, _ := fastSandboxTestServer(t)
	restarted.SetPolicyFiles(srv.policyFiles)
	restarted.SetActionsAPIVersion(actionhandler.APIVersionV2)
	require.Equal(t, http.StatusOK, doActionsV2(t, restarted, set).Code)
	require.Equal(t, 1, fakeOwner.saveCalls, "restart replay with unchanged active owner must skip SaveRaw")
	restarted.mu.Lock()
	gotOwner, found := restarted.actionOwners[subj]
	restarted.mu.Unlock()
	require.True(t, found)
	require.True(t, gotOwner.Matches(owner))
}

func TestActionsV2SetBindingRetryAfterUncertainOwnerCommitRepersists(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	owner := actionsV2Owner("a", "runtime-a", "attachment-a", 1)
	ownerFile, err := srv.ownerFile(subject.FromSandboxUID("a"))
	require.NoError(t, err)
	fakeOwner := ownerFile.(*fakeVaultFile)
	set := actionsV2Body(t, actionhandler.OperationSetBinding, owner, vaultAllowPolicy())
	hook := actionsV2Body(t, actionhandler.OperationLifecycleHook, owner, nil)
	observe := func() int {
		return doActionsV2Relay(t, srv, http.MethodGet, constants.ActionsV2OwnerPathPrefix+"a", owner, "").Code
	}

	// Rename visible, directory fsync failed: the record reads back as active
	// but is not durable.
	fakeOwner.saveState = policy.FileUnknown
	require.Equal(t, http.StatusServiceUnavailable, doActionsV2(t, srv, set).Code)
	require.Equal(t, 1, fakeOwner.saveCalls)
	require.Equal(t, http.StatusServiceUnavailable, observe(), "unconfirmed owner must not be observed")
	require.Equal(t, http.StatusConflict, doActionsV2(t, srv, hook).Code, "non-persisting operations must fail closed")

	fakeOwner.saveState = policy.FileCommitted
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, set).Code)
	require.Equal(t, 2, fakeOwner.saveCalls, "retry must not ack an owner record that was never confirmed durable")
	require.Equal(t, http.StatusOK, observe())
}

func TestActionsV2RemoveRetryAfterUncertainRetiringRepersistsBeforeEffects(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	owner := actionsV2Owner("a", "runtime-a", "attachment-a", 1)
	ownerFile, err := srv.ownerFile(subject.FromSandboxUID("a"))
	require.NoError(t, err)
	fakeOwner := ownerFile.(*fakeVaultFile)
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationSetBinding, owner, vaultAllowPolicy())).Code)
	require.Equal(t, 1, fakeOwner.saveCalls)
	remove := actionsV2Body(t, actionhandler.OperationRemoveBinding, owner, nil)

	// retiring is visible but unconfirmed; actionOwners still holds the owner
	// from the earlier SET and must not count as confirmation of retiring.
	fakeOwner.saveState = policy.FileUnknown
	require.Equal(t, http.StatusServiceUnavailable, doActionsV2(t, srv, remove).Code)
	require.Equal(t, 2, fakeOwner.saveCalls)

	var phases []string
	fakeOwner.saveState = policy.FileCommitted
	fakeOwner.onSave = func() {
		var record strictOwnerRecord
		require.NoError(t, json.Unmarshal(fakeOwner.lastSaved, &record))
		phases = append(phases, record.Phase)
	}
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, remove).Code)
	require.Equal(t, []string{"retiring", "retired"}, phases, "retiring must be re-persisted before retirement effects")
}

func TestActionsV2RemoveRetryAfterUncertainRetiredRepersistsBeforeAck(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	owner := actionsV2Owner("a", "runtime-a", "attachment-a", 1)
	ownerFile, err := srv.ownerFile(subject.FromSandboxUID("a"))
	require.NoError(t, err)
	fakeOwner := ownerFile.(*fakeVaultFile)
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationSetBinding, owner, vaultAllowPolicy())).Code)
	remove := actionsV2Body(t, actionhandler.OperationRemoveBinding, owner, nil)
	observe := func() *httptest.ResponseRecorder {
		return doActionsV2Relay(t, srv, http.MethodGet, constants.ActionsV2OwnerPathPrefix+"a", owner, "")
	}

	// SET=1, retiring=2, retired=3: only the final retirement is uncertain.
	fakeOwner.onSave = func() {
		fakeOwner.saveState = policy.FileCommitted
		if fakeOwner.saveCalls == 3 {
			fakeOwner.saveState = policy.FileUnknown
		}
	}
	require.Equal(t, http.StatusServiceUnavailable, doActionsV2(t, srv, remove).Code)
	require.Equal(t, 3, fakeOwner.saveCalls)
	require.Equal(t, http.StatusServiceUnavailable, observe().Code, "unconfirmed retirement must stay distinguishable from success")

	require.Equal(t, http.StatusOK, doActionsV2(t, srv, remove).Code)
	require.Equal(t, 4, fakeOwner.saveCalls, "retry must re-persist the visible retired record before acking")
	observation := observe()
	require.Equal(t, http.StatusOK, observation.Code)
	require.Contains(t, observation.Body.String(), `"retired"`)

	// Once confirmed, idempotent REMOVE replays no longer rewrite.
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, remove).Code)
	require.Equal(t, 4, fakeOwner.saveCalls)
}

func TestActionsV2AbsentOwnerRemovePersistsRetiredInSingleWrite(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	owner := actionsV2Owner("absent-u", "runtime-a", "attachment-a", 1)
	ownerFile, err := srv.ownerFile(subject.FromSandboxUID("absent-u"))
	require.NoError(t, err)
	fakeOwner := ownerFile.(*fakeVaultFile)

	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationRemoveBinding, owner, nil)).Code)
	require.Equal(t, 1, fakeOwner.saveCalls, "absent-owner REMOVE_BINDING must write retired directly without an intermediate retiring fsync")
	record, err := srv.readOwnerRecord(subject.FromSandboxUID("absent-u"))
	require.NoError(t, err)
	require.NotNil(t, record)
	require.Equal(t, "retired", record.Phase)
}

func TestActionsV2RelayRejectsUnregisteredOwnerWithoutTouchingDisk(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	baseFactory := srv.policyFiles.newFile
	diskOpens := 0
	srv.policyFiles.newFile = func(path string) (vaultFileStore, error) {
		diskOpens++
		return baseFactory(path)
	}

	unregistered := actionsV2Owner("never-bound", "rt-1", "att-1", 1)
	rec := doActionsV2Relay(t, srv, http.MethodGet, constants.ActionsV2PolicyRelayPathPrefix+"never-bound", unregistered, "")
	require.Equal(t, http.StatusPreconditionFailed, rec.Code)
	rec = doActionsV2Relay(t, srv, http.MethodGet, constants.ActionsV2VaultRelayPathPrefix+"never-bound", unregistered, "")
	require.Equal(t, http.StatusPreconditionFailed, rec.Code)
	require.Zero(t, diskOpens, "unregistered owner relay requests must fail fast in memory without constructing owner file stores")
}

func TestActionsV2RetiredOwnerTombstoneEvictionByCapAndTTL(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	srv.policyFiles.newFile = func(path string) (vaultFileStore, error) {
		return newDiskBackedFakeVaultFile(path), nil
	}
	srv.maxRetiredOwners = 2
	srv.retiredOwnerMinAge = 5 * time.Minute
	srv.retiredOwnerTTL = time.Hour

	base := time.Now()
	retireSubject := func(uid string, offset time.Duration) actionhandler.Owner {
		t.Helper()
		owner := actionsV2Owner(uid, "rt-"+uid, "att-"+uid, 1)
		require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationRemoveBinding, owner, nil)).Code)
		subj := subject.FromSandboxUID(uid)
		srv.policyFiles.mu.Lock()
		_, cachedAfterRetire := srv.policyFiles.ownerFiles[subj]
		srv.policyFiles.mu.Unlock()
		require.False(t, cachedAfterRetire, "confirmed retirement must immediately evict cached ownerFiles entry")
		srv.retiredOwnerMu.Lock()
		srv.retiredOwners[subj] = base.Add(offset)
		srv.retiredOwnerMu.Unlock()
		return owner
	}

	retireSubject("u1", 1*time.Minute)
	retireSubject("u2", 2*time.Minute)
	retireSubject("u3", 3*time.Minute)
	// Keep one active owner and one retiring owner — neither may ever be evicted.
	activeOwner := actionsV2Owner("active-u", "rt-act", "att-act", 1)
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationSetBinding, activeOwner, vaultAllowPolicy())).Code)
	retiringOwner := actionsV2Owner("retiring-u", "rt-ret", "att-ret", 1)
	require.NoError(t, srv.writeOwnerRecord(subject.FromSandboxUID("retiring-u"), retiringOwner, "retiring"))

	// Minimum age floor (5m): u1 is only 3m old at base+4m, so capacity overflow must not evict it prematurely.
	require.Zero(t, srv.pruneRetiredOwnerRecords(base.Add(4*time.Minute)))
	require.FileExists(t, filepath.Join(srv.policyFiles.dir, "u1.json.owner"))

	// Capacity prune once u1 exceeds minAge (base+10m, maxRetiredOwners=2): oldest u1 is evicted; u2, u3, active-u, retiring-u remain.
	evicted := srv.pruneRetiredOwnerRecords(base.Add(10 * time.Minute))
	require.Equal(t, 1, evicted)
	require.NoFileExists(t, filepath.Join(srv.policyFiles.dir, "u1.json.owner"))
	require.FileExists(t, filepath.Join(srv.policyFiles.dir, "u2.json.owner"))
	require.FileExists(t, filepath.Join(srv.policyFiles.dir, "u3.json.owner"))
	require.FileExists(t, filepath.Join(srv.policyFiles.dir, "active-u.json.owner"))
	require.FileExists(t, filepath.Join(srv.policyFiles.dir, "retiring-u.json.owner"))

	// TTL prune while active-u is still live: both expired retired tombstones (u2, u3) are evicted.
	evicted = srv.pruneRetiredOwnerRecords(base.Add(2 * time.Hour))
	require.Equal(t, 2, evicted)
	require.NoFileExists(t, filepath.Join(srv.policyFiles.dir, "u2.json.owner"))
	require.NoFileExists(t, filepath.Join(srv.policyFiles.dir, "u3.json.owner"))
	require.FileExists(t, filepath.Join(srv.policyFiles.dir, "active-u.json.owner"))
	require.FileExists(t, filepath.Join(srv.policyFiles.dir, "retiring-u.json.owner"))

	// Retire active-u and retiring-u; once zero active/retiring owners remain,
	// TTL eviction still retains 1 newest .json.owner sentinel so validateOwnerDomain
	// continues preventing accidental downgrade to Actions v1.
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationRemoveBinding, activeOwner, nil)).Code)
	require.NoError(t, srv.writeOwnerRecord(subject.FromSandboxUID("retiring-u"), retiringOwner, "retired"))
	srv.retiredOwnerMu.Lock()
	srv.retiredOwners[subject.FromSandboxUID("active-u")] = base.Add(3 * time.Hour)
	srv.retiredOwners[subject.FromSandboxUID("retiring-u")] = base.Add(4 * time.Hour)
	srv.retiredOwnerMu.Unlock()

	evicted = srv.pruneRetiredOwnerRecords(base.Add(10 * time.Hour))
	require.Equal(t, 1, evicted)
	require.NoFileExists(t, filepath.Join(srv.policyFiles.dir, "active-u.json.owner"))
	require.FileExists(t, filepath.Join(srv.policyFiles.dir, "retiring-u.json.owner"))
	require.Error(t, validateOwnerDomain(srv.policyFiles.dir, constants.ActionsAPIVersion))
}

func TestActionsV2OwnerTombstoneGCJobWakeupAndShutdown(t *testing.T) {
	srv, reg, nft := fastSandboxTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gcSrv := newFastSandboxPolicyServer(ctx, reg, nft)
	gcSrv.SetPolicyFiles(srv.policyFiles)
	gcSrv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	gcSrv.policyFiles.newFile = func(path string) (vaultFileStore, error) {
		return newDiskBackedFakeVaultFile(path), nil
	}
	gcSrv.maxRetiredOwners = 1
	gcSrv.retiredOwnerMinAge = 0
	gcSrv.retiredOwnerTTL = time.Hour
	gcSrv.startOwnerTombstoneGCJob()

	for _, uid := range []string{"w1", "w2", "w3"} {
		owner := actionsV2Owner(uid, "rt-"+uid, "att-"+uid, 1)
		require.Equal(t, http.StatusOK, doActionsV2(t, gcSrv, actionsV2Body(t, actionhandler.OperationRemoveBinding, owner, nil)).Code)
		time.Sleep(2 * time.Millisecond)
	}

	require.Eventually(t, func() bool {
		_, err1 := os.Stat(filepath.Join(gcSrv.policyFiles.dir, "w1.json.owner"))
		_, err2 := os.Stat(filepath.Join(gcSrv.policyFiles.dir, "w2.json.owner"))
		_, err3 := os.Stat(filepath.Join(gcSrv.policyFiles.dir, "w3.json.owner"))
		return os.IsNotExist(err1) && os.IsNotExist(err2) && err3 == nil
	}, 2*time.Second, 10*time.Millisecond, "background GC job must wake on capacity overflow and evict oldest tombstones")

	cancel()
}

type diskBackedFakeVaultFile struct {
	*fakeVaultFile
}

func newDiskBackedFakeVaultFile(path string) *diskBackedFakeVaultFile {
	f := newFakeVaultFile(path)
	if raw, err := os.ReadFile(path); err == nil {
		f.data = raw
		f.exists = true
	}
	return &diskBackedFakeVaultFile{fakeVaultFile: f}
}

func (f *diskBackedFakeVaultFile) SaveRaw(data []byte) (policy.FileMutationState, error) {
	state, err := f.fakeVaultFile.SaveRaw(data)
	if err == nil && state == policy.FileCommitted {
		_ = os.WriteFile(f.path, data, 0o600)
	}
	return state, err
}

func (f *diskBackedFakeVaultFile) Delete() (policy.FileMutationState, error) {
	state, err := f.fakeVaultFile.Delete()
	if err == nil && (state == policy.FileCommitted || state == policy.FileUnchanged) {
		_ = os.Remove(f.path)
	}
	return state, err
}

func TestActionsV2DataPlaneReadyWaitsForSubjectSnapshotACK(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	srv.SetActionsAPIVersion(actionhandler.APIVersionV2)
	mutationPersistence(t, srv)
	readinessDrain(t, srv)
	srv.mu.Lock()
	srv.subjectDrain.readyWait = 10 * time.Second
	srv.mu.Unlock()

	owner := actionsV2Owner("a", "runtime-a", "attachment-a", 1)
	require.Equal(t, http.StatusOK, doActionsV2(t, srv, actionsV2Body(t, actionhandler.OperationSetBinding, owner, vaultAllowPolicy())).Code)

	hookBodyStr := actionsV2Body(t, actionhandler.OperationLifecycleHook, owner, nil)
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() { out <- doActionsV2(t, srv, hookBodyStr) }()
	require.Eventually(t, func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		_, waiting := srv.subjectDrain.ackWaiters[subject.FromSandboxUID("a")]
		return waiting
	}, 5*time.Second, time.Millisecond, "Actions v2 data-plane-ready must park on the ACK wait")

	h := readinessReceiver(t, srv)
	waitSubjectInstalled(t, h, lifecycleTarget(t, "a", "runtime-a", "attachment-a"), latestSubjectSnapshot(t, srv, "a"))
	rec := requireReadyHookResult(t, out, http.StatusOK)
	require.Equal(t, http.StatusOK, rec.Code)
}
