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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/mitmproxy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	slogger "github.com/alibaba/opensandbox/internal/logger"
)

// Relay vault surface (OSEP-0022): /vault/{sandboxUid}

const (
	vaultTestUID = "vault-u"
	vaultTestIP  = "10.9.0.5"
)

// vaultAllowPolicy is the minimal effective policy a credential binding can
// validate against: the binding host must be explicitly allowed.
func vaultAllowPolicy() *string {
	input := `{"defaultAction":"deny","egress":[{"action":"allow","target":"api.example.com"}]}`
	return &input
}

func vaultReadySubject(t *testing.T, srv *fastSandboxPolicyServer, reg *subject.MemoryRegistry) subject.Subject {
	t.Helper()
	return setBindingAndReady(t, srv, reg, vaultTestUID, vaultTestIP, vaultAllowPolicy())
}

func vaultCredential() string {
	return `{"credentials":[{"name":"tok","source":{"type":"inline","value":"sekret"}}],` +
		`"bindings":[{"name":"api","match":{"hosts":["api.example.com"]},` +
		`"auth":{"type":"bearer","credential":"tok"}}]}`
}

func vaultFullBody() string {
	return `{"credentials":[{"name":"tok","source":{"type":"inline","value":"sekret"}}],` +
		`"bindings":[{"name":"api","match":{"hosts":["api.example.com"]},` +
		`"auth":{"type":"bearer","credential":"tok"}}]}`
}

// vaultPut is a conditional replace body pinning expectedRevision.
func vaultPut(revision string) string {
	return strings.TrimSuffix(vaultFullBody(), "}") + `,"expectedRevision":` + revision + `}`
}

// doVault drives one relay request against the surface; incarnation is the
// optional expectedIncarnation precondition header.
func doVault(t *testing.T, srv *fastSandboxPolicyServer, method, uid, body, incarnation string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, constants.VaultRelayPathPrefix+uid, strings.NewReader(body))
	if incarnation != "" {
		req.Header.Set(constants.EgressVaultIncarnationHeader, incarnation)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestVaultRelayUnknownSubject404NoCache(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := doVault(t, srv, method, "ghost", vaultCredential(), "")
		assert.Equal(t, http.StatusNotFound, rec.Code, method)
	}
	// No vault store was materialized for the unknown subject.
	srv.mu.Lock()
	_, stored := srv.vaults[subject.FromSandboxUID("ghost")]
	srv.mu.Unlock()
	assert.False(t, stored, "the relay surface never materializes state for an unregistered subject")
}

func TestVaultRelayPostCreateOnly(t *testing.T) {
	srv, reg, _ := fastSandboxTestServer(t)
	vaultReadySubject(t, srv, reg)

	rec := doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Contains(t, rec.Body.String(), `"revision":1`)

	// Duplicate POST is a 409 — atomic at egress, safe across server replicas.
	rec = doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
	require.Equal(t, http.StatusConflict, rec.Code)

	// POST after a later replace is still a 409 — create-only, no overwrite.
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, vaultPut("1"), "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"revision":2`)

	rec = doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
	require.Equal(t, http.StatusConflict, rec.Code)
}

func TestVaultRelayPutCreatesAndPreconditions(t *testing.T) {
	srv, reg, _ := fastSandboxTestServer(t)
	vaultReadySubject(t, srv, reg)

	// PUT with no vault present creates (sidecar parity: expectedRevision optional).
	rec := doVault(t, srv, http.MethodPut, vaultTestUID, vaultFullBody(), "")
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Contains(t, rec.Body.String(), `"revision":1`)

	// Matching expectedRevision replaces.
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, vaultPut("1"), "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"revision":2`)

	// Stale expectedRevision is a 412 (sidecar PreconditionFailed parity).
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, vaultPut("1"), "")
	require.Equal(t, http.StatusPreconditionFailed, rec.Code)

	// DELETE, then a conditional PUT against the missing vault: 412, not create.
	rec = doVault(t, srv, http.MethodDelete, vaultTestUID, "", "")
	require.Equal(t, http.StatusNoContent, rec.Code)
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, vaultPut("2"), "")
	require.Equal(t, http.StatusPreconditionFailed, rec.Code)

	// Unconditional PUT recreates from scratch at revision 1.
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, vaultFullBody(), "")
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Contains(t, rec.Body.String(), `"revision":1`)
}

func TestVaultRelayCoverageFailureKeepsLastGood(t *testing.T) {
	srv, reg, _ := fastSandboxTestServer(t)
	vaultReadySubject(t, srv, reg)

	rec := doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
	require.Equal(t, http.StatusCreated, rec.Code)

	// A binding host the policy does not allow fails coverage: 400 NACK.
	bad := `{"credentials":[{"name":"tok","source":{"type":"inline","value":"sekret"}}],` +
		`"bindings":[{"name":"other","match":{"hosts":["other.example.com"]},` +
		`"auth":{"type":"bearer","credential":"tok"}}]}`
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, bad, "")
	require.Equal(t, http.StatusBadRequest, rec.Code)

	// Last-good kept: the full revision is unchanged at revision 1.
	rec = doVault(t, srv, http.MethodGet, vaultTestUID, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"revision":1`)
	assert.Contains(t, rec.Body.String(), `"api"`)
	assert.NotContains(t, rec.Body.String(), `"other"`)

	// Unparseable body is a 400 too.
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, "{not json", "")
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestVaultRelayGetFullRevisionIncludesValues(t *testing.T) {
	srv, reg, _ := fastSandboxTestServer(t)
	s := vaultReadySubject(t, srv, reg)

	// GET with no vault: 404.
	rec := doVault(t, srv, http.MethodGet, vaultTestUID, "", "")
	require.Equal(t, http.StatusNotFound, rec.Code)

	rec = doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
	require.Equal(t, http.StatusCreated, rec.Code)

	// The internal GET returns the FULL revision including source values —
	// exactly what the server merges against for a PATCH.
	rec = doVault(t, srv, http.MethodGet, vaultTestUID, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"revision":1`)
	assert.Contains(t, rec.Body.String(), "sekret")
	assert.Contains(t, rec.Body.String(), `"type":"inline"`)

	_ = s
}

func TestVaultRelayDeleteKeepsPolicy(t *testing.T) {
	srv, reg, _ := fastSandboxTestServer(t)
	s := vaultReadySubject(t, srv, reg)

	rec := doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
	require.Equal(t, http.StatusCreated, rec.Code)

	rec = doVault(t, srv, http.MethodDelete, vaultTestUID, "", "")
	require.Equal(t, http.StatusNoContent, rec.Code)

	rec = doVault(t, srv, http.MethodGet, vaultTestUID, "", "")
	require.Equal(t, http.StatusNotFound, rec.Code)

	// The policy is kept: the subject stays active with its binding policy.
	state, ok := reg.Get(s)
	require.True(t, ok)
	assert.Equal(t, subject.StateActive, state)
	assert.NotNil(t, reg.UserPolicy(s))

	// Duplicate DELETE is a 404 (sidecar ErrNotFound parity).
	rec = doVault(t, srv, http.MethodDelete, vaultTestUID, "", "")
	require.Equal(t, http.StatusNotFound, rec.Code)
}

func TestVaultRelayIncarnationPrecondition(t *testing.T) {
	srv, reg, _ := fastSandboxTestServer(t)
	vaultReadySubject(t, srv, reg) // registers fence runtime-1 (testFenceR)

	// Matching incarnation on a mutation.
	rec := doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), testFenceR)
	require.Equal(t, http.StatusCreated, rec.Code)

	// Mismatch is a 412 — a stale writer must never land on a reset's successor.
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, vaultPut("1"), "runtime-999")
	require.Equal(t, http.StatusPreconditionFailed, rec.Code)

	// GET is validated too.
	rec = doVault(t, srv, http.MethodGet, vaultTestUID, "", "runtime-999")
	require.Equal(t, http.StatusPreconditionFailed, rec.Code)
	rec = doVault(t, srv, http.MethodGet, vaultTestUID, "", testFenceR)
	require.Equal(t, http.StatusOK, rec.Code)

	// Absent means unconditional.
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, vaultPut("1"), "")
	require.Equal(t, http.StatusOK, rec.Code)

	// The incarnation is opaque: any value that does not match the registered
	// runtime instance is a 412, never silently ignored.
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, vaultPut("2"), "not-an-incarnation")
	require.Equal(t, http.StatusPreconditionFailed, rec.Code)
}

func TestVaultRelaySharesActiveVaultStore(t *testing.T) {
	srv, reg, _ := fastSandboxTestServer(t)
	vaultReadySubject(t, srv, reg)

	rec := doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
	require.Equal(t, http.StatusCreated, rec.Code)

	// The mitm addon's active-vault socket resolves the SAME per-subject
	// store by client source IP: the relayed revision is what flows inject.
	req := httptest.NewRequest(http.MethodGet, "/credential-vault/_active?clientIp="+vaultTestIP, nil)
	rec2 := httptest.NewRecorder()
	srv.handleCredentialVaultActive(rec2, req)
	require.Equal(t, http.StatusOK, rec2.Code)
	assert.Contains(t, rec2.Body.String(), "Bearer sekret")
}

func TestVaultRelayMethodNotAllowed(t *testing.T) {
	srv, reg, _ := fastSandboxTestServer(t)
	vaultReadySubject(t, srv, reg)

	rec := doVault(t, srv, http.MethodPatch, vaultTestUID, "{}", "")
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Contains(t, rec.Header().Get("Allow"), "PUT")

	// PATCH composes server-side (relay GET → merge → relay PUT); egress
	// deliberately does not offer it.
	rec = doVault(t, srv, http.MethodPatch, vaultTestUID, `{"credentials":{}}`, "")
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

// Fence binding (the vault slice must never outlive its runtime instance)

func TestVaultRelayRebindDiscardsPreviousVault(t *testing.T) {
	srv, reg, _ := fastSandboxTestServer(t)
	s := vaultReadySubject(t, srv, reg)

	rec := doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
	require.Equal(t, http.StatusCreated, rec.Code)

	// Rebind: same UID, same slot IP, NEW runtime instance — no REMOVE_BINDING.
	const newRuntime = "runtime-2"
	rec = doAction(t, srv, bindBody(t, vaultTestUID, vaultTestIP, newRuntime, "attachment-2", 2, vaultAllowPolicy()))
	require.Equal(t, http.StatusOK, rec.Code)
	rec = doAction(t, srv, hookBody(t, vaultTestUID, newRuntime, "attachment-2", constants.HookRuntimeReady))
	require.Equal(t, http.StatusOK, rec.Code)
	rec = doAction(t, srv, hookBody(t, vaultTestUID, newRuntime, "attachment-2", constants.HookDataPlaneReady))
	require.Equal(t, http.StatusOK, rec.Code)

	// The old vault is gone: relay GET is a 404 (fresh store), and the addon
	// dispatch for the (reused) slot IP injects nothing.
	rec = doVault(t, srv, http.MethodGet, vaultTestUID, "", "")
	require.Equal(t, http.StatusNotFound, rec.Code)
	req := httptest.NewRequest(http.MethodGet, "/credential-vault/_active?clientIp="+vaultTestIP, nil)
	rec2 := httptest.NewRecorder()
	srv.handleCredentialVaultActive(rec2, req)
	require.Equal(t, http.StatusNotFound, rec2.Code)

	// The old incarnation cannot write into the successor.
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, vaultPut("1"), testFenceR)
	require.Equal(t, http.StatusPreconditionFailed, rec.Code)

	// The successor installs its own vault cleanly.
	rec = doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), newRuntime)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, subject.StateActive, mustState(reg.Get(s)))
}

// An absent subject never materializes a store. Explicitly seed legacy
// zero-fence state as well to retain defensive orphan cleanup coverage.
func TestVaultForResetsOrphanMaterializedWhileUnregistered(t *testing.T) {
	srv, reg, _ := fastSandboxTestServer(t)
	s := subject.FromSandboxUID(vaultTestUID)

	require.Nil(t, srv.vaultFor(s))
	require.Empty(t, srv.vaults)
	// Legacy orphan: bindings would require an effective policy.
	orphan := credentialvault.NewStore(nil, func() bool { return true })
	srv.vaults[s] = vaultEntry{store: orphan}
	_, err := orphan.Create(credentialvault.CreateRequest{
		Credentials: []credentialvault.Credential{
			{Name: "tok", Source: json.RawMessage(`{"type":"inline","value":"orphan-secret"}`)},
		},
	}, nil)
	require.NoError(t, err)

	// The successor registers; the orphan must not surface.
	vaultReadySubject(t, srv, reg)
	rec := doVault(t, srv, http.MethodGet, vaultTestUID, "", "")
	require.Equal(t, http.StatusNotFound, rec.Code, "an orphaned store must never be inherited across registration")

	// And the live store is not the orphan: a push lands on a fresh store.
	assert.NotSame(t, orphan, srv.vaultFor(s))
	rec = doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
	require.Equal(t, http.StatusCreated, rec.Code)
	rec = doVault(t, srv, http.MethodGet, vaultTestUID, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "orphan-secret")
}

func TestVaultRelayDenyingSubjectValidatesAgainstPendingPolicy(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)

	// SET_BINDING only: subject registered, still denying, no effective policy.
	rec := doAction(t, srv, bindBody(t, vaultTestUID, vaultTestIP, testFenceR, testFenceA, 1, vaultAllowPolicy()))
	require.Equal(t, http.StatusOK, rec.Code)
	rec = doAction(t, srv, hookBody(t, vaultTestUID, testFenceR, testFenceA, constants.HookRuntimeReady))
	require.Equal(t, http.StatusOK, rec.Code)

	rec = doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
	require.Equal(t, http.StatusCreated, rec.Code, "a denying subject validates against its pending binding policy")

	// A binding the pending policy does not cover still fails coverage.
	bad := strings.Replace(vaultCredential(), "api.example.com", "other.example.com", 1)
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, bad, "")
	require.Equal(t, http.StatusBadRequest, rec.Code)

	// data-plane-ready activates; the held vault is live for flows.
	rec = doAction(t, srv, hookBody(t, vaultTestUID, testFenceR, testFenceA, constants.HookDataPlaneReady))
	require.Equal(t, http.StatusOK, rec.Code)
	req := httptest.NewRequest(http.MethodGet, "/credential-vault/_active?clientIp="+vaultTestIP, nil)
	rec2 := httptest.NewRecorder()
	srv.handleCredentialVaultActive(rec2, req)
	require.Equal(t, http.StatusOK, rec2.Code)
	assert.Contains(t, rec2.Body.String(), "Bearer sekret")
}

// GET → PUT round-trip (revision tolerated as the precondition)

func TestVaultRelayGetPutRoundTrip(t *testing.T) {
	srv, reg, _ := fastSandboxTestServer(t)
	vaultReadySubject(t, srv, reg)

	rec := doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
	require.Equal(t, http.StatusCreated, rec.Code)

	// GET the full revision, PUT it straight back: the "revision" field acts
	// as the precondition.
	rec = doVault(t, srv, http.MethodGet, vaultTestUID, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	full := rec.Body.String()
	assert.Contains(t, full, `"revision":1`)

	rec = doVault(t, srv, http.MethodPut, vaultTestUID, full, "")
	require.Equal(t, http.StatusOK, rec.Code, "the GET body must be re-pushable as a replace body")
	assert.Contains(t, rec.Body.String(), `"revision":2`)

	// Stale read-revision: 412.
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, full, "")
	require.Equal(t, http.StatusPreconditionFailed, rec.Code)

	// expectedRevision wins when both agree; differing values are ambiguous.
	rec = doVault(t, srv, http.MethodGet, vaultTestUID, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	fresh := rec.Body.String()
	require.Contains(t, fresh, `"revision":2`)
	both := strings.Replace(fresh, `"revision":2`, `"revision":2,"expectedRevision":2`, 1)
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, both, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"revision":3`)

	ambig := strings.Replace(fresh, `"revision":2`, `"revision":1,"expectedRevision":3`, 1)
	rec = doVault(t, srv, http.MethodPut, vaultTestUID, ambig, "")
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

// Path-derived subject ID validation

func TestValidVaultSubjectID(t *testing.T) {
	valid := []string{"u-1", "s-8f14e45f", strings.Repeat("a", 128), "...", "a..b"}
	for _, uid := range valid {
		assert.True(t, validVaultSubjectID(uid), uid)
	}
	invalid := []string{"", ".", "..", "a/b", "a\\b", "a\x00b", "a\nb", "a\x1bb", "a\x7fb", strings.Repeat("a", 129)}
	for _, uid := range invalid {
		assert.False(t, validVaultSubjectID(uid), uid)
	}
}

func TestVaultRelayCommittedMutationAuditLogsAndSubjectHeader(t *testing.T) {
	for _, persisted := range []bool{false, true} {
		name := "memory"
		if persisted {
			name = "persisted"
		}
		t.Run(name, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "egress.log")
			previous := log.Logger
			log.Logger = slogger.MustNew(slogger.Config{Level: "info", OutputPaths: []string{logPath}})
			t.Cleanup(func() { log.Logger = previous })

			srv, reg, _ := fastSandboxTestServer(t)
			if persisted {
				vp, err := newVaultPersistence(filepath.Join(t.TempDir(), "vault"))
				require.NoError(t, err)
				vp.newFile = func(path string) (vaultFileStore, error) { return newFakeVaultFile(path), nil }
				srv.SetVaultFiles(vp)
			}
			vaultReadySubject(t, srv, reg)

			rec := doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
			require.Equal(t, http.StatusCreated, rec.Code)

			// Active snapshot response carries X-OpenSandbox-Subject on both 200 and 304.
			active200 := httptest.NewRecorder()
			srv.handleCredentialVaultActive(active200, httptest.NewRequest(http.MethodGet, "/credential-vault/_active?clientIp="+vaultTestIP, nil))
			require.Equal(t, http.StatusOK, active200.Code)
			require.Equal(t, "s-"+vaultTestUID, active200.Header().Get(activeVaultSubjectHeader))
			etag := active200.Header().Get("ETag")
			require.NotEmpty(t, etag)

			condReq := httptest.NewRequest(http.MethodGet, "/credential-vault/_active?clientIp="+vaultTestIP, nil)
			condReq.Header.Set("If-None-Match", etag)
			active304 := httptest.NewRecorder()
			srv.handleCredentialVaultActive(active304, condReq)
			require.Equal(t, http.StatusNotModified, active304.Code)
			require.Equal(t, "s-"+vaultTestUID, active304.Header().Get(activeVaultSubjectHeader))

			rec = doVault(t, srv, http.MethodPut, vaultTestUID, vaultPut("1"), "")
			require.Equal(t, http.StatusOK, rec.Code)

			rec = doVault(t, srv, http.MethodDelete, vaultTestUID, "", "")
			require.Equal(t, http.StatusNoContent, rec.Code)

			require.NoError(t, log.Logger.Sync())
			raw, err := os.ReadFile(logPath)
			require.NoError(t, err)
			logs := string(raw)
			require.Contains(t, logs, "subject s-vault-u: vault committed (action=create, revision=1, credentials=[tok:inline], bindings=[api(api.example.com/*)])")
			require.Contains(t, logs, "subject s-vault-u: vault committed (action=replace, revision=2, credentials=[tok:inline], bindings=[api(api.example.com/*)])")
			require.Contains(t, logs, "subject s-vault-u: vault committed (action=delete)")
			require.NotContains(t, logs, "sekret")
		})
	}
}

func TestLogVaultCommittedFormattingAndStateRevision(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "egress.log")
	previous := log.Logger
	log.Logger = slogger.MustNew(slogger.Config{Level: "info", OutputPaths: []string{logPath}})
	t.Cleanup(func() { log.Logger = previous })

	state := credentialvault.State{
		Revision: 2,
		Credentials: []credentialvault.Metadata{
			{Name: "ait-exchange", SourceType: "exchange", Revision: 2},
			{Name: "app-cred", SourceType: "inline", Revision: 2},
		},
		Bindings: []credentialvault.BindingMetadata{
			{
				Name:  "ait-exchange",
				Match: credentialvault.Match{Hosts: []string{"*.example.com"}, Paths: []string{"/*"}},
			},
			{
				Name:  "app-cred",
				Match: credentialvault.Match{Hosts: []string{"api.example.com", "git.example.com"}, Paths: []string{"/v1/*", "/v2/*"}},
			},
		},
	}
	subj := subject.FromSandboxUID("uid-42")
	logVaultCommitted(subj, "replace", state, 7)
	logVaultCommitted(subj, "delete", credentialvault.State{}, 8)

	require.NoError(t, log.Logger.Sync())
	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	logs := string(raw)
	require.Contains(t, logs, "subject s-uid-42: vault committed (action=replace, revision=2, stateRevision=7, credentials=[ait-exchange:exchange, app-cred:inline], bindings=[ait-exchange(*.example.com/*), app-cred(hosts=api.example.com,git.example.com paths=/v1/*,/v2/*)])")
	require.Contains(t, logs, "subject s-uid-42: vault committed (action=delete, stateRevision=8)")

	// Defense-in-depth: control characters in metadata never split audit log lines.
	require.Equal(t, `bad\nline\r\x1b[31m`, sanitizeAuditValue("bad\nline\r\x1b[31m"))
	require.Equal(t, `api\nforged(api.example.com/v1\r/*)`, formatVaultBindingSummary(credentialvault.BindingMetadata{
		Name:  "api\nforged",
		Match: credentialvault.Match{Hosts: []string{"api.example.com"}, Paths: []string{"/v1\r/*"}},
	}))
}

func TestVaultWritesRequireHealthySecureMitm(t *testing.T) {
	t.Run("mitm addon down rejects v1 relay writes and snapshot import with 503", func(t *testing.T) {
		t.Setenv(constants.EnvMitmproxyTransparent, "true")
		h := newVaultPersistHarness(t)
		h.readySubject(t, vaultTestUID, vaultTestIP)

		gate := mitmproxy.NewHealthGate()
		gate.MarkDown("pinned CA unavailable: missing seed")
		h.srv.SetMitm(gate, 0, nil)

		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			body := vaultCredential()
			if method == http.MethodDelete {
				body = ""
			}
			rec := doVault(t, h.srv, method, vaultTestUID, body, "")
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, method)
			require.Contains(t, rec.Body.String(), "pinned CA unavailable")
		}

		// Policy actions and GET /vault/{uid} remain unaffected while MITM addon is down.
		rec := doPolicy(t, h.srv, http.MethodPut, vaultTestUID, policyPutDoc(*vaultAllowPolicy(), 0, false, false), "")
		require.Equal(t, http.StatusOK, rec.Code)
		rec = doVault(t, h.srv, http.MethodGet, vaultTestUID, "", "")
		require.Equal(t, http.StatusNotFound, rec.Code)

		// VAULT_IMPORT must also fail closed when MITM addon is down.
		bundlePath := filepath.Join(t.TempDir(), "bundle.json")
		raw, err := credentialvault.EncodeVaultFile("old-rt", "old-att", 1, bundleVaultBody(t))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(bundlePath, raw, 0o600))
		rec = doAction(t, h.srv, snapshotBody(t, vaultTestUID, testFenceR, testFenceA, "VAULT_IMPORT", bundlePath))
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("mitm pending rejects writes until gate becomes ready", func(t *testing.T) {
		t.Setenv(constants.EnvMitmproxyTransparent, "true")
		srv, reg, _ := fastSandboxTestServer(t)
		vaultReadySubject(t, srv, reg)

		gate := mitmproxy.NewHealthGate()
		gate.SetReady(false)
		srv.SetMitm(gate, 18081, []int{80, 443})

		rec := doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.Contains(t, rec.Body.String(), "mitmproxy not ready")

		gate.SetReady(true)
		rec = doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
		require.Equal(t, http.StatusCreated, rec.Code)
	})

	t.Run("intercept-all security posture preconditions block unsafe vault writes with 412", func(t *testing.T) {
		cases := []struct {
			name    string
			setup   func(t *testing.T, srv *fastSandboxPolicyServer)
			wantMsg string
		}{
			{
				name: "transparent disabled via SetMitm(nil)",
				setup: func(_ *testing.T, srv *fastSandboxPolicyServer) {
					srv.SetMitm(nil, 0, nil)
				},
				wantMsg: "requires transparent mitmproxy",
			},
			{
				name: "transparent env false",
				setup: func(t *testing.T, _ *fastSandboxPolicyServer) {
					t.Setenv(constants.EnvMitmproxyTransparent, "false")
				},
				wantMsg: "requires transparent mitmproxy",
			},
			{
				name: "ssl_insecure env true",
				setup: func(t *testing.T, _ *fastSandboxPolicyServer) {
					t.Setenv(constants.EnvMitmproxyTransparent, "true")
					t.Setenv(constants.EnvMitmproxySslInsecure, "true")
				},
				wantMsg: "rejects insecure upstream TLS mode",
			},
			{
				name: "dns-only egress mode",
				setup: func(t *testing.T, _ *fastSandboxPolicyServer) {
					t.Setenv(constants.EnvMitmproxyTransparent, "true")
					t.Setenv(constants.EnvEgressMode, "dns")
				},
				wantMsg: "requires dns+nft egress enforcement",
			},
			{
				name: "ssl_insecure in mitmproxy config.yaml",
				setup: func(t *testing.T, srv *fastSandboxPolicyServer) {
					t.Setenv(constants.EnvMitmproxyTransparent, "true")
					home := t.TempDir()
					require.NoError(t, os.MkdirAll(filepath.Join(home, ".mitmproxy"), 0o700))
					require.NoError(t, os.WriteFile(filepath.Join(home, ".mitmproxy", "config.yaml"), []byte("ignore_hosts: ['ok.example.com']\nssl_insecure: true\n"), 0o600))
					old := fsbMitmproxyHome
					fsbMitmproxyHome = func() (string, error) { return home, nil }
					t.Cleanup(func() { fsbMitmproxyHome = old })
					issue := checkFastSandboxVaultMitmConfig()
					require.NotEmpty(t, issue)
					srv.SetVaultInterceptionIssue(issue)
				},
				wantMsg: "rejects insecure upstream TLS mode",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv, reg, _ := fastSandboxTestServer(t)
				vaultReadySubject(t, srv, reg)
				tc.setup(t, srv)

				rec := doVault(t, srv, http.MethodPost, vaultTestUID, vaultCredential(), "")
				require.Equal(t, http.StatusPreconditionFailed, rec.Code)
				require.Contains(t, rec.Body.String(), tc.wantMsg)
			})
		}
	})

	t.Run("v2 strict vault endpoints also enforce MITM security gates", func(t *testing.T) {
		seed, owner := writerTestServer(t)
		t.Setenv(constants.EnvMitmproxyTransparent, "true")
		t.Setenv(constants.EnvMitmproxySslInsecure, "true")
		require.Equal(t, http.StatusPreconditionFailed, writerInit(t, seed, owner, true))

		t.Setenv(constants.EnvMitmproxySslInsecure, "false")
		require.Equal(t, http.StatusOK, writerInit(t, seed, owner, true))
		st := writerState(t, seed, owner)

		gate := mitmproxy.NewHealthGate()
		gate.MarkDown("pinned CA unavailable")
		seed.SetMitm(gate, 0, nil)
		require.Equal(t, http.StatusServiceUnavailable, writerMutation(t, seed, owner, http.MethodPost, st, vaultCredential()))
	})
}
