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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/mitmproxy"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/revision"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

func attachMutationReceiver(t *testing.T, s *fastSandboxPolicyServer) *mitmproxy.SubjectRevisionIPCConfig {
	t.Helper()
	o := subjectTestOwner(t)
	launch, configs := subjectAddonLauncher(t, o)
	child, err := o.launch(context.Background(), mitmproxy.Config{}, launch)
	require.NoError(t, err)
	o.attach(s, child)
	t.Cleanup(o.stopDrain)
	return (*configs)[0].SubjectRevisionIPC
}

func mutationPersistence(t *testing.T, s *fastSandboxPolicyServer) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("atomic policy storage requires Linux")
	}
	s.policyFiles.newFile = func(path string) (vaultFileStore, error) { return policy.NewAtomicPolicyFile(path) }
	vp, err := newVaultPersistence(filepath.Join(t.TempDir(), "vault"))
	require.NoError(t, err)
	s.SetVaultFiles(vp)
}

// Build the expectation from committed state, independently of the producer
// mirror. Reading only that mirror would let a missed producer pass silently.
func committedMutationSnapshot(t *testing.T, s *fastSandboxPolicyServer, uid string) *fastSandboxSubjectSnapshot {
	t.Helper()
	s.policyCommitMu.Lock()
	defer s.policyCommitMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	subj := subject.FromSandboxUID(uid)
	var active credentialvault.ActiveSnapshot
	if entry := s.vaults[subj]; entry.store != nil {
		var err error
		active, err = entry.store.ActiveSnapshot()
		require.True(t, err == nil || errors.Is(err, credentialvault.ErrNotFound))
	}
	var epoch int64
	if entry := s.policies[subj]; entry != nil {
		epoch = entry.revision
	}
	payload, err := credentialvault.MarshalDecisionSnapshot(active, epoch)
	require.NoError(t, err)
	return &fastSandboxSubjectSnapshot{payload: payload, vaultRevision: active.Revision, policyEpoch: epoch}
}

func checkMutationInstalled(t *testing.T, s *fastSandboxPolicyServer, h *mitmproxy.SubjectRevisionIPCConfig, uid, runtimeID, attachmentID string) revision.Identity {
	t.Helper()
	want := committedMutationSnapshot(t, s, uid)
	requireSnapshotContent(t, want, latestSubjectSnapshot(t, s, uid))
	return waitSubjectInstalled(t, h, lifecycleTarget(t, uid, runtimeID, attachmentID), want)
}

func TestFastSandboxSubjectSnapshotMutationLegacyVault(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		t.Run(fmt.Sprint(persistent), func(t *testing.T) {
			s, _, _ := fastSandboxTestServer(t)
			if persistent {
				mutationPersistence(t, s)
			}
			h := attachMutationReceiver(t, s)
			require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
			checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
			for _, tc := range []struct {
				method, body string
				code         int
				revision     int64
			}{
				{http.MethodPost, vaultCredential(), 201, 1},
				{http.MethodPut, vaultPut("1"), 200, 2},
				{http.MethodDelete, "", 204, 0},
			} {
				rec := doVault(t, s, tc.method, testUID, tc.body, "")
				require.Equal(t, tc.code, rec.Code, rec.Body.String())
				active := checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
				require.Equal(t, tc.revision, active.VaultRevision)
			}
		})
	}
}

func TestFastSandboxAbsentVaultDeleteRequiresCurrentEmptyACK(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	uid := testUID
	require.Equal(t, http.StatusOK, doAction(t, srv, bindBody(t, uid, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
	remove := func() int { return doVault(t, srv, http.MethodDelete, uid, "", "").Code }
	require.Equal(t, http.StatusNotFound, remove(), "without credential-bound admission")

	// Model only the ACK state of an already absent Vault; no receiver
	// process, IPC, or credentials are needed for this HTTP test.
	subj := subject.FromSandboxUID(uid)
	fence := srv.subjFence[subj]
	current := &fastSandboxSubjectSnapshot{}
	prior := &fastSandboxSubjectSnapshot{}
	const epoch = "current-child"
	ack := fastSandboxSubjectACK{fence: fence, controlEpoch: epoch, registration: 1, emptySnapshot: prior}
	drain := &fastSandboxSubjectDrain{
		tlsAdmission:  true,
		current:       &fastSandboxSubjectEpoch{handoff: mitmproxy.SubjectRevisionIPCConfig{ControlGeneration: epoch}},
		snapshots:     map[subject.Subject]*fastSandboxSubjectSnapshot{subj: current},
		registrations: map[subject.Subject]uint64{subj: 1},
		acked:         make(map[subject.Subject]fastSandboxSubjectACK),
	}
	srv.subjectDrain = drain
	require.Equal(t, http.StatusServiceUnavailable, remove(), "missing ACK")
	drain.acked[subj] = ack
	require.Equal(t, http.StatusServiceUnavailable, remove(), "an identical predecessor is insufficient")
	ack.emptySnapshot = current
	drain.acked[subj] = ack
	require.Equal(t, http.StatusNotFound, remove(), "current empty snapshot acknowledged")
}

func TestFastSandboxCredentialBoundVaultWriteACK(t *testing.T) {
	for _, tc := range []struct {
		name       string
		persistent bool
		rejected   bool
	}{
		{name: "v1-memory"},
		{name: "v1-persistent", persistent: true, rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uid, runtimeID, attachmentID := testUID, testFenceR, testFenceA
			s, _, _ := fastSandboxTestServer(t)
			if tc.persistent {
				mutationPersistence(t, s)
			}
			require.Equal(t, 200, doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 1, vaultAllowPolicy())).Code)
			require.Equal(t, 201, doVault(t, s, http.MethodPost, uid, vaultCredential(), "").Code)
			remove := func() int { return doVault(t, s, http.MethodDelete, uid, "", "").Code }

			o := subjectTestOwner(t)
			launch, configs := subjectAddonLauncher(t, o)
			_, err := o.launch(context.Background(), mitmproxy.Config{}, launch)
			require.NoError(t, err)
			h := (*configs)[0].SubjectRevisionIPC
			outcome := ""
			if tc.rejected {
				outcome = "revision_rejected"
			}
			fault, proxy := startSnapshotFaultForUID(t, h, uid, outcome, "vault-write")
			proxy.TLSAdmission = true
			client, err := revision.NewSubjectLifecycleClient(proxy.SocketPath, proxy.SessionToken, proxy.ControlGeneration)
			require.NoError(t, err)
			readinessDrain(t, s)
			s.policyCommitMu.Lock()
			s.recordBindingSnapshot(subject.FromSandboxUID(uid), subject.Fencing{RuntimeInstanceID: runtimeID, AttachmentID: attachmentID})
			s.policyCommitMu.Unlock()
			s.publishSubjectClient(client, proxy)
			before := checkMutationInstalled(t, s, h, uid, runtimeID, attachmentID)
			require.EqualValues(t, 1, before.VaultRevision)

			result := make(chan int, 1)
			go func() { result <- remove() }()
			select {
			case <-fault.retryReached:
			case <-time.After(5 * time.Second):
				t.Fatal("receiver did not receive the Vault delete snapshot")
			}
			select {
			case status := <-result:
				t.Fatalf("Vault DELETE returned %d before the receiver confirmed the snapshot", status)
			case <-time.After(50 * time.Millisecond):
			}
			close(fault.retryRelease)
			want := http.StatusNoContent
			if tc.rejected {
				want = http.StatusServiceUnavailable
			}
			select {
			case status := <-result:
				require.Equal(t, want, status)
			case <-time.After(5 * time.Second):
				t.Fatal("Vault delete did not return after the receiver answered")
			}
			if !tc.rejected {
				s.mu.Lock()
				ack := s.subjectDrain.acked[subject.FromSandboxUID(uid)]
				s.mu.Unlock()
				require.Greater(t, ack.identity.DecisionEpoch, before.DecisionEpoch)
				require.Zero(t, ack.identity.VaultRevision)
			}
		})
	}
}

func decodePolicyRelayDoc(t *testing.T, rec *httptest.ResponseRecorder) (policyRelayDocument, *policy.NetworkPolicy) {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, "policy GET body: %s", rec.Body.String())
	var doc policyRelayDocument
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &doc))
	pol, err := policy.ParsePolicy(string(doc.Policy))
	require.NoError(t, err)
	return doc, pol
}

func TestFastSandboxCredentialBoundPolicyWriteACK(t *testing.T) {
	for _, tc := range []struct {
		name         string
		method       string
		body         string
		tlsAdmission bool
		rejected     bool
		unconfirmed  bool
		wantStatus   int
	}{
		{
			name:         "put-confirmed",
			method:       http.MethodPut,
			body:         policyPutDoc(policyAllowAlt(), 0, false, false),
			tlsAdmission: true,
			wantStatus:   http.StatusOK,
		},
		{
			name:         "patch-confirmed",
			method:       http.MethodPatch,
			body:         `{"egress":[{"action":"allow","target":"patch.example.com"}]}`,
			tlsAdmission: true,
			wantStatus:   http.StatusOK,
		},
		{
			name:         "delete-confirmed",
			method:       http.MethodDelete,
			tlsAdmission: true,
			wantStatus:   http.StatusNoContent,
		},
		{
			name:         "put-rejected",
			method:       http.MethodPut,
			body:         policyPutDoc(policyAllowAlt(), 0, false, false),
			tlsAdmission: true,
			rejected:     true,
			wantStatus:   http.StatusServiceUnavailable,
		},
		{
			name:         "patch-rejected",
			method:       http.MethodPatch,
			body:         `{"egress":[{"action":"allow","target":"patch.example.com"}]}`,
			tlsAdmission: true,
			rejected:     true,
			wantStatus:   http.StatusServiceUnavailable,
		},
		{
			name:         "delete-rejected",
			method:       http.MethodDelete,
			tlsAdmission: true,
			rejected:     true,
			wantStatus:   http.StatusServiceUnavailable,
		},
		{
			name:         "unconfirmed-deadline",
			method:       http.MethodPut,
			body:         policyPutDoc(policyAllowAlt(), 0, false, false),
			tlsAdmission: true,
			unconfirmed:  true,
			wantStatus:   http.StatusServiceUnavailable,
		},
		{
			name:         "non-tls-admission-immediate",
			method:       http.MethodPut,
			body:         policyPutDoc(policyAllowAlt(), 0, false, false),
			tlsAdmission: false,
			wantStatus:   http.StatusOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := fastSandboxTestServer(t)
			uid, runtimeID, attachmentID := testUID, testFenceR, testFenceA
			require.Equal(t, 200, doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 1, vaultAllowPolicy())).Code)
			require.Equal(t, 200, doPolicy(t, s, http.MethodPut, uid, policyPutDoc(*vaultAllowPolicy(), 0, false, false), "").Code)

			o := subjectTestOwner(t)
			launch, configs := subjectAddonLauncher(t, o)
			_, err := o.launch(context.Background(), mitmproxy.Config{}, launch)
			require.NoError(t, err)
			h := (*configs)[0].SubjectRevisionIPC
			outcome := ""
			if tc.rejected {
				outcome = "revision_rejected"
			}
			fault, proxy := startSnapshotFaultForUID(t, h, uid, outcome, "vault-write")
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(fault.retryRelease) }) }
			t.Cleanup(release)
			proxy.TLSAdmission = tc.tlsAdmission
			client, err := revision.NewSubjectLifecycleClient(proxy.SocketPath, proxy.SessionToken, proxy.ControlGeneration)
			require.NoError(t, err)
			s.startSubjectDrainWithTLSAdmission(tc.tlsAdmission)
			t.Cleanup(func() { s.subjectDrain.cancel(); <-s.subjectDrain.done })
			s.policyCommitMu.Lock()
			s.recordBindingSnapshot(subject.FromSandboxUID(uid), subject.Fencing{RuntimeInstanceID: runtimeID, AttachmentID: attachmentID})
			s.policyCommitMu.Unlock()
			s.publishSubjectClient(client, proxy)
			before := checkMutationInstalled(t, s, h, uid, runtimeID, attachmentID)

			started := time.Now()
			result := make(chan *httptest.ResponseRecorder, 1)
			go func() { result <- doPolicy(t, s, tc.method, uid, tc.body, "") }()

			select {
			case <-fault.retryReached:
			case <-time.After(5 * time.Second):
				t.Fatal("receiver did not receive the policy snapshot")
			}
			if tc.tlsAdmission {
				select {
				case rec := <-result:
					t.Fatalf("Policy %s returned %d before the receiver confirmed the snapshot", tc.method, rec.Code)
				case <-time.After(50 * time.Millisecond):
				}
				// Verify the commit stripe is released while ACK is pending:
				// a concurrent GET on the same subject must complete before retryRelease.
				getDone := make(chan *httptest.ResponseRecorder, 1)
				go func() { getDone <- doPolicy(t, s, http.MethodGet, uid, "", "") }()
				select {
				case getRec := <-getDone:
					doc, _ := decodePolicyRelayDoc(t, getRec)
					require.Equal(t, before.PolicyEpoch+1, doc.Revision)
				case <-time.After(1 * time.Second):
					t.Fatal("concurrent GET blocked while policy write awaited proxy ACK")
				}
				if !tc.unconfirmed {
					release()
				}
			}
			var rec *httptest.ResponseRecorder
			waitBudget := 5 * time.Second
			if tc.unconfirmed {
				waitBudget = subjectLifecycleDeadline + 5*time.Second
			}
			select {
			case rec = <-result:
				require.Equal(t, tc.wantStatus, rec.Code)
			case <-time.After(waitBudget):
				t.Fatalf("Policy %s did not return", tc.method)
			}
			release()
			if tc.unconfirmed {
				require.GreaterOrEqual(t, time.Since(started), subjectLifecycleDeadline-100*time.Millisecond)
			}
			if tc.rejected || tc.unconfirmed {
				require.Equal(t, policyProxyInstallationNotConfirmed+"\n", rec.Body.String())
				// A 503 means proxy installation was not confirmed, not rollback:
				// GET must return the new committed revision so callers can re-read
				// before retrying with expectedRevision.
				doc, pol := decodePolicyRelayDoc(t, doPolicy(t, s, http.MethodGet, uid, "", ""))
				require.Equal(t, before.PolicyEpoch+1, doc.Revision)
				if tc.method == http.MethodDelete {
					require.Equal(t, policy.ActionDeny, pol.DefaultAction)
					require.Empty(t, pol.Egress)
				}
			}
			if tc.tlsAdmission && !tc.rejected && !tc.unconfirmed {
				s.mu.Lock()
				ack := s.subjectDrain.acked[subject.FromSandboxUID(uid)]
				s.mu.Unlock()
				require.Greater(t, ack.identity.DecisionEpoch, before.DecisionEpoch)
				require.Equal(t, before.PolicyEpoch+1, ack.identity.PolicyEpoch)
			}
		})
	}
}

func TestFastSandboxCredentialBoundPolicyWriteNonAuthoritativeVault(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry func(subject.Fencing) vaultEntry
	}{
		{
			name: "vault-degraded",
			entry: func(fence subject.Fencing) vaultEntry {
				return vaultEntry{store: credentialvault.NewSubjectStore(), fence: fence, degraded: "vault file unreadable"}
			},
		},
		{
			name: "vault-unknown",
			entry: func(fence subject.Fencing) vaultEntry {
				return vaultEntry{store: credentialvault.NewSubjectStore(), fence: fence, vaultStateUnknown: true}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := fastSandboxTestServer(t)
			uid, runtimeID, attachmentID := testUID, testFenceR, testFenceA
			subj := subject.FromSandboxUID(uid)
			fence := subject.Fencing{RuntimeInstanceID: runtimeID, AttachmentID: attachmentID}
			require.Equal(t, 200, doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 1, vaultAllowPolicy())).Code)
			require.Equal(t, 200, doPolicy(t, s, http.MethodPut, uid, policyPutDoc(*vaultAllowPolicy(), 0, false, false), "").Code)

			o := subjectTestOwner(t)
			launch, configs := subjectAddonLauncher(t, o)
			child, err := o.launch(context.Background(), mitmproxy.Config{}, launch)
			require.NoError(t, err)
			h := (*configs)[0].SubjectRevisionIPC
			session := o.sessions[child]
			session.handoff.TLSAdmission = true
			s.startSubjectDrainWithTLSAdmission(true)
			t.Cleanup(func() { s.subjectDrain.cancel(); <-s.subjectDrain.done })
			s.policyCommitMu.Lock()
			s.recordBindingSnapshot(subj, fence)
			s.policyCommitMu.Unlock()
			s.publishSubjectClient(session.client, session.handoff)
			before := checkMutationInstalled(t, s, h, uid, runtimeID, attachmentID)

			s.mu.Lock()
			s.setSubjectVaultEntryLocked(subj, tc.entry(fence))
			s.mu.Unlock()

			putRec := doPolicy(t, s, http.MethodPut, uid, policyPutDoc(policyAllowAlt(), 0, false, false), "")
			require.Equal(t, http.StatusServiceUnavailable, putRec.Code)
			require.Equal(t, policyProxyInstallationNotConfirmed+"\n", putRec.Body.String())
			doc, _ := decodePolicyRelayDoc(t, doPolicy(t, s, http.MethodGet, uid, "", ""))
			require.Equal(t, before.PolicyEpoch+1, doc.Revision)

			delRec := doPolicy(t, s, http.MethodDelete, uid, "", "")
			require.Equal(t, http.StatusServiceUnavailable, delRec.Code)
			require.Equal(t, policyProxyInstallationNotConfirmed+"\n", delRec.Body.String())
			doc, pol := decodePolicyRelayDoc(t, doPolicy(t, s, http.MethodGet, uid, "", ""))
			require.Equal(t, before.PolicyEpoch+2, doc.Revision)
			require.Equal(t, policy.ActionDeny, pol.DefaultAction)
			require.Empty(t, pol.Egress)
		})
	}
}

func TestFastSandboxCredentialBoundVaultWriteSameFenceReplay(t *testing.T) {
	s, _, fault := metricsSnapshotHarness(t, "", "vault-write", 10*time.Second)
	bind := bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())
	require.Equal(t, http.StatusOK, doAction(t, s, bind).Code)
	waitReadinessACK(t, s)

	// Hold Prepare so neither the write nor the replay can get an ACK.
	result := make(chan int, 1)
	go func() { result <- doVault(t, s, http.MethodPost, testUID, vaultCredential(), "").Code }()
	awaitMetricsFault(t, fault.retryReached, "Vault Prepare")
	subj := subject.FromSandboxUID(testUID)
	var waiter <-chan struct{}
	require.Eventually(t, func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		waiter = s.subjectDrain.ackWaiters[subj]
		return waiter != nil
	}, 5*time.Second, time.Millisecond)
	require.Equal(t, http.StatusOK, doAction(t, s, bind).Code)
	select {
	case <-waiter:
	default:
		t.Fatal("retired write still waiting for an ACK after same-fence SET_BINDING")
	}
	require.Equal(t, http.StatusServiceUnavailable, <-result)
	close(fault.retryRelease)
	waitReadinessACK(t, s)
}

func TestFastSandboxCredentialBoundVaultWriteCoalescedAndConcurrent(t *testing.T) {
	t.Run("coalesced-with-policy-update", func(t *testing.T) {
		s, h, fault := metricsSnapshotHarness(t, "", "", 100*time.Millisecond)
		const targetUID, r2, a2 = "vault-coalesce", "r2", "a2"
		require.Equal(t, 200, doAction(t, s, bindBody(t, targetUID, "10.0.0.9", r2, a2, 1, vaultAllowPolicy())).Code)
		waitSubjectInstalled(t, h, lifecycleTarget(t, targetUID, r2, a2), latestSubjectSnapshot(t, s, targetUID))
		// Hold the drain worker on another subject so targetUID's Vault and Policy updates coalesce in queue.
		require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
		awaitMetricsFault(t, fault.reached, "blocker subject Commit")

		vaultDone := make(chan int, 1)
		go func() {
			vaultDone <- doVault(t, s, http.MethodPost, targetUID, vaultCredential(), "").Code
		}()
		subj := subject.FromSandboxUID(targetUID)
		require.Eventually(t, func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.subjectDrain.queue.installs[subj] != nil && s.subjectDrain.snapshots[subj].vaultRevision == 1
		}, 5*time.Second, 5*time.Millisecond)

		// Supersede the queued Vault snapshot with a concurrent NetworkPolicy update.
		policyDone := make(chan int, 1)
		go func() {
			policyDone <- doPolicy(t, s, http.MethodPut, targetUID, policyPutDoc(*vaultAllowPolicy(), 0, false, false), "").Code
		}()
		require.Eventually(t, func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.subjectDrain.queue.installs[subj] != nil && s.subjectDrain.snapshots[subj].policyEpoch == 2
		}, 5*time.Second, 5*time.Millisecond)
		select {
		case code := <-vaultDone:
			t.Fatalf("Vault write returned %d before coalesced install was confirmed", code)
		case code := <-policyDone:
			t.Fatalf("Policy write returned %d before coalesced install was confirmed", code)
		case <-time.After(30 * time.Millisecond):
		}

		close(fault.release)
		select {
		case code := <-vaultDone:
			require.Equal(t, http.StatusCreated, code)
		case <-time.After(5 * time.Second):
			t.Fatal("Vault write did not complete after coalesced install")
		}
		select {
		case code := <-policyDone:
			require.Equal(t, http.StatusOK, code)
		case <-time.After(5 * time.Second):
			t.Fatal("Policy write did not complete after coalesced install")
		}
		installed := checkMutationInstalled(t, s, h, targetUID, r2, a2)
		require.EqualValues(t, 1, installed.VaultRevision)
		require.EqualValues(t, 2, installed.PolicyEpoch)
	})

	t.Run("coalesced-put-then-delete-with-revision-reset", func(t *testing.T) {
		s, h, fault := metricsSnapshotHarness(t, "", "", 100*time.Millisecond)
		const targetUID, r2, a2 = "vault-del-coalesce", "r2", "a2"
		require.Equal(t, 200, doAction(t, s, bindBody(t, targetUID, "10.0.0.9", r2, a2, 1, vaultAllowPolicy())).Code)
		waitSubjectInstalled(t, h, lifecycleTarget(t, targetUID, r2, a2), latestSubjectSnapshot(t, s, targetUID))
		require.Equal(t, 201, doVault(t, s, http.MethodPost, targetUID, vaultCredential(), "").Code)
		// Block the worker on another subject, then coalesce PUT (rev 2) -> DELETE (rev 0).
		require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
		awaitMetricsFault(t, fault.reached, "blocker subject Commit")

		subj := subject.FromSandboxUID(targetUID)
		putDone := make(chan int, 1)
		go func() { putDone <- doVault(t, s, http.MethodPut, targetUID, vaultPut("1"), "").Code }()
		require.Eventually(t, func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.subjectDrain.queue.installs[subj] != nil && s.subjectDrain.snapshots[subj].vaultRevision == 2
		}, 5*time.Second, 5*time.Millisecond)

		delDone := make(chan int, 1)
		go func() { delDone <- doVault(t, s, http.MethodDelete, targetUID, "", "").Code }()
		require.Eventually(t, func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.subjectDrain.queue.installs[subj] != nil && s.subjectDrain.snapshots[subj].vaultRevision == 0
		}, 5*time.Second, 5*time.Millisecond)

		close(fault.release)
		require.Equal(t, http.StatusOK, <-putDone)
		require.Equal(t, http.StatusNoContent, <-delDone)
		installed := checkMutationInstalled(t, s, h, targetUID, r2, a2)
		require.Zero(t, installed.VaultRevision)
	})

	t.Run("superseded-after-install-before-recheck", func(t *testing.T) {
		s, _, _ := fastSandboxTestServer(t)
		o := subjectTestOwner(t)
		o.cfg.tlsAdmission = true
		launch, configs := subjectAddonLauncher(t, o)
		child, err := o.launch(context.Background(), mitmproxy.Config{}, launch)
		require.NoError(t, err)
		o.attach(s, child)
		t.Cleanup(o.stopDrain)
		h := (*configs)[0].SubjectRevisionIPC

		require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
		waitSubjectInstalled(t, h, lifecycleTarget(t, testUID, testFenceR, testFenceA), latestSubjectSnapshot(t, s, testUID))

		subj := subject.FromSandboxUID(testUID)
		fence := subject.Fencing{RuntimeInstanceID: testFenceR, AttachmentID: testFenceA}
		s.mu.Lock()
		first := s.recordSubjectSnapshotLocked(subj, fence)
		s.mu.Unlock()
		require.True(t, s.awaitVaultWriteACK(context.Background(), first))

		// Replace d.snapshots[subj] with an unacknowledged newer policy snapshot
		// before awaitVaultWriteACK runs for first.
		s.mu.Lock()
		s.subjectDrain.snapshots[subj] = &fastSandboxSubjectSnapshot{seq: first.snapshot.seq + 1, policyEpoch: 99}
		s.mu.Unlock()
		require.True(t, s.awaitVaultWriteACK(context.Background(), first))
	})

	t.Run("concurrent-policy-and-vault-updates-zero-503", func(t *testing.T) {
		s, _, _ := fastSandboxTestServer(t)
		o := subjectTestOwner(t)
		o.cfg.tlsAdmission = true
		launch, configs := subjectAddonLauncher(t, o)
		child, err := o.launch(context.Background(), mitmproxy.Config{}, launch)
		require.NoError(t, err)
		o.attach(s, child)
		t.Cleanup(o.stopDrain)
		h := (*configs)[0].SubjectRevisionIPC

		require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
		waitSubjectInstalled(t, h, lifecycleTarget(t, testUID, testFenceR, testFenceA), latestSubjectSnapshot(t, s, testUID))
		require.Equal(t, 201, doVault(t, s, http.MethodPost, testUID, vaultCredential(), "").Code)

		const rounds = 20
		policyErrs := make(chan int, rounds)
		vaultErrs := make(chan int, rounds)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range rounds {
				rec := doPolicy(t, s, http.MethodPut, testUID, policyPutDoc(*vaultAllowPolicy(), 0, false, false), "")
				if rec.Code != http.StatusOK {
					policyErrs <- rec.Code
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range rounds {
				rec := doVault(t, s, http.MethodPut, testUID, vaultFullBody(), "")
				if rec.Code != http.StatusOK {
					vaultErrs <- rec.Code
				}
			}
		}()
		wg.Wait()
		close(policyErrs)
		close(vaultErrs)
		for code := range policyErrs {
			t.Errorf("unexpected policy PUT status: %d", code)
		}
		for code := range vaultErrs {
			t.Errorf("unexpected vault PUT status: %d", code)
		}
		checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
	})

	t.Run("unload-and-suspend-still-return-503", func(t *testing.T) {
		s, h, fault := metricsSnapshotHarness(t, "", "", 100*time.Millisecond)
		const unloadUID, suspendUID = "vault-unload", "vault-suspend"
		require.Equal(t, 200, doAction(t, s, bindBody(t, unloadUID, "10.0.0.8", "r2", "a2", 1, vaultAllowPolicy())).Code)
		require.Equal(t, 200, doAction(t, s, bindBody(t, suspendUID, "10.0.0.9", "r3", "a3", 1, vaultAllowPolicy())).Code)
		waitSubjectInstalled(t, h, lifecycleTarget(t, unloadUID, "r2", "a2"), latestSubjectSnapshot(t, s, unloadUID))
		waitSubjectInstalled(t, h, lifecycleTarget(t, suspendUID, "r3", "a3"), latestSubjectSnapshot(t, s, suspendUID))
		require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
		awaitMetricsFault(t, fault.reached, "blocker subject Commit")

		unloadDone := make(chan int, 1)
		go func() { unloadDone <- doVault(t, s, http.MethodPost, unloadUID, vaultCredential(), "").Code }()
		suspendDone := make(chan int, 1)
		go func() { suspendDone <- doVault(t, s, http.MethodPost, suspendUID, vaultCredential(), "").Code }()
		uSubj, sSubj := subject.FromSandboxUID(unloadUID), subject.FromSandboxUID(suspendUID)
		require.Eventually(t, func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.subjectDrain.queue.installs[uSubj] != nil && s.subjectDrain.queue.installs[sSubj] != nil
		}, 5*time.Second, 5*time.Millisecond)

		require.Equal(t, 200, doAction(t, s, removeBody(t, unloadUID, "r2", "a2")).Code)
		s.mu.Lock()
		entry := s.vaults[sSubj]
		entry.vaultStateUnknown = true
		s.setSubjectVaultEntryLocked(sSubj, entry)
		s.mu.Unlock()

		select {
		case code := <-unloadDone:
			require.Equal(t, http.StatusServiceUnavailable, code)
		case <-time.After(time.Second):
			t.Fatal("unloaded Vault write did not fail promptly")
		}
		select {
		case code := <-suspendDone:
			require.Equal(t, http.StatusServiceUnavailable, code)
		case <-time.After(time.Second):
			t.Fatal("suspended Vault write did not fail promptly")
		}
		close(fault.release)
	})

	t.Run("rejected-install-returns-503-promptly", func(t *testing.T) {
		s, _, _ := fastSandboxTestServer(t)
		require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
		require.Equal(t, 201, doVault(t, s, http.MethodPost, testUID, vaultCredential(), "").Code)

		o := subjectTestOwner(t)
		launch, configs := subjectAddonLauncher(t, o)
		_, err := o.launch(context.Background(), mitmproxy.Config{}, launch)
		require.NoError(t, err)
		h := (*configs)[0].SubjectRevisionIPC
		fault, proxy := startSnapshotFaultForUID(t, h, testUID, "revision_rejected", "vault-write")
		proxy.TLSAdmission = true
		client, err := revision.NewSubjectLifecycleClient(proxy.SocketPath, proxy.SessionToken, proxy.ControlGeneration)
		require.NoError(t, err)
		readinessDrain(t, s)
		s.policyCommitMu.Lock()
		s.recordBindingSnapshot(subject.FromSandboxUID(testUID), subject.Fencing{RuntimeInstanceID: testFenceR, AttachmentID: testFenceA})
		s.policyCommitMu.Unlock()
		s.publishSubjectClient(client, proxy)
		checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)

		done := make(chan int, 1)
		go func() { done <- doVault(t, s, http.MethodDelete, testUID, "", "").Code }()
		select {
		case <-fault.retryReached:
		case <-time.After(5 * time.Second):
			t.Fatal("receiver did not receive the Vault delete snapshot")
		}
		started := time.Now()
		close(fault.retryRelease)
		select {
		case code := <-done:
			require.Equal(t, http.StatusServiceUnavailable, code)
			require.Less(t, time.Since(started), subjectLifecycleDeadline, "terminal rejection must wake waiters promptly without waiting for deadline")
		case <-time.After(5 * time.Second):
			t.Fatal("rejected Vault write did not return")
		}
	})
}

func TestFastSandboxSubjectSnapshotMutationActivation(t *testing.T) {
	s, _, _, _, configs := snapshotDrainHarness(t)
	h := (*configs)[0].SubjectRevisionIPC
	require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
	first := checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
	waitReadiness(t, s, testUID, testFenceR, testFenceA)
	// Activation has the same digest, but still passes through the producer.
	frozen := latestSubjectSnapshot(t, s, testUID)
	require.Eventually(t, func() bool {
		transport, err := revision.NewSubjectUnixTransport(h.SocketPath, h.SessionToken, h.ControlGeneration, lifecycleTarget(t, testUID, testFenceR, testFenceA), h.MaxSnapshotBytes)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		active, err := transport.Readback(ctx)
		return err == nil && active != nil && active.DecisionEpoch > first.DecisionEpoch
	}, 5*time.Second, 10*time.Millisecond)
	requireSnapshotContent(t, frozen, committedMutationSnapshot(t, s, testUID))
}

func TestFastSandboxSubjectSnapshotMutationPolicyAndRemoval(t *testing.T) {
	s, reg, _, _, configs := snapshotDrainHarness(t)
	h := (*configs)[0].SubjectRevisionIPC
	require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
	waitReadiness(t, s, testUID, testFenceR, testFenceA)
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		rec := doPolicy(t, s, method, testUID, policyPutDoc(policyAllowAlt(), 0, false, false), "")
		require.Contains(t, []int{200, 204}, rec.Code)
		checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
	}
	require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 2, nil)).Code)
	removed := checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
	require.Zero(t, removed.PolicyEpoch)
	require.Contains(t, string(latestSubjectSnapshot(t, s, testUID).payload), `"state":"active-empty"`)
	state, known := reg.Get(subject.FromSandboxUID(testUID))
	require.True(t, known)
	require.Equal(t, subject.StateDenying, state)
	require.Nil(t, reg.EffectivePolicy(subject.FromSandboxUID(testUID)))
	require.Equal(t, 409, doAction(t, s, hookBody(t, testUID, testFenceR, testFenceA, constants.HookDataPlaneReady)).Code)
}

func mutationBundles(t *testing.T, rev int64) (string, string) {
	t.Helper()
	dir := t.TempDir()
	vaultPath, policyPath := filepath.Join(dir, "vault.json"), filepath.Join(dir, "policy.json")
	vault, err := credentialvault.EncodeVaultFile("old-r", "old-a", rev, bundleVaultBody(t))
	require.NoError(t, err)
	pol, err := policy.EncodePolicyFile("old-r", "old-a", rev+10, []byte(policyAllow()))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(vaultPath, vault, 0600))
	require.NoError(t, os.WriteFile(policyPath, pol, 0600))
	return vaultPath, policyPath
}

func TestFastSandboxSubjectSnapshotMutationImports(t *testing.T) {
	for _, when := range []string{"before-set", "before-ready", "after-ready"} {
		t.Run(when, func(t *testing.T) {
			s, _, _ := fastSandboxTestServer(t)
			mutationPersistence(t, s)
			h := attachMutationReceiver(t, s)
			set := func() {
				require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
			}
			ready := func() {
				waitReadiness(t, s, testUID, testFenceR, testFenceA)
			}
			if when != "before-set" {
				set()
				checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
			}
			if when == "after-ready" {
				ready()
			}
			vaultPath, policyPath := mutationBundles(t, 3)
			for _, tc := range []struct{ op, path string }{{"POLICY_IMPORT", policyPath}, {"VAULT_IMPORT", vaultPath}} {
				rec := doAction(t, s, snapshotBody(t, testUID, testFenceR, testFenceA, tc.op, tc.path))
				require.Equal(t, 200, rec.Code, rec.Body.String())
				if when != "before-set" {
					checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
				}
			}
			if when == "before-set" {
				s.mu.Lock()
				require.Empty(t, s.subjectDrain.snapshots)
				require.Empty(t, s.subjectDrain.queue.contents())
				s.mu.Unlock()
				waitSubjectKnown(t, h, lifecycleTarget(t, testUID, testFenceR, testFenceA), false)
				set()
			}
			active := checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
			require.Equal(t, int64(3), active.VaultRevision)
			require.Equal(t, int64(13), active.PolicyEpoch)
			ready()
			checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
			require.Equal(t, "allow", reg_UserEvaluate(s, subject.FromSandboxUID(testUID), "api.example.com"))
		})
	}
}

func TestFastSandboxSubjectSnapshotMutationCoalesce(t *testing.T) {
	s, h, fault := snapshotFaultHarness(t, "", "")
	mutationPersistence(t, s)
	require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
	select {
	case <-fault.reached:
	case <-time.After(5 * time.Second):
		t.Fatal("initial Commit not reached")
	}
	first := latestSubjectSnapshot(t, s, testUID)
	// No SET producer intervenes: every update here must enqueue on its own,
	// and none may wait for the unresolved IPC transaction or acquire its lock.
	require.Equal(t, 201, doVault(t, s, http.MethodPost, testUID, vaultCredential(), "").Code)
	require.Equal(t, 200, doPolicy(t, s, http.MethodPut, testUID, policyPutDoc(policyAllow(), 0, false, false), "").Code)
	vaultPath, policyPath := mutationBundles(t, 5)
	for _, tc := range []struct{ op, path string }{{"VAULT_IMPORT", vaultPath}, {"POLICY_IMPORT", policyPath}} {
		require.Equal(t, 200, doAction(t, s, snapshotBody(t, testUID, testFenceR, testFenceA, tc.op, tc.path)).Code)
	}
	requireReadinessBlocked(t, s, testUID, testFenceR, testFenceA)
	want := committedMutationSnapshot(t, s, testUID)
	require.NotEqual(t, first.payload, want.payload)
	s.mu.Lock()
	queued := s.subjectDrain.queue.contents()
	s.mu.Unlock()
	require.Len(t, queued, 1)
	requireSnapshotContent(t, want, queued[0].snapshot)
	close(fault.release)
	active := checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
	require.Equal(t, int64(2), active.DecisionEpoch)
	fault.mu.Lock()
	defer fault.mu.Unlock()
	var payloads [][]byte
	for _, event := range fault.events {
		if strings.HasSuffix(event.Path, "/prepare") {
			payloads = append(payloads, event.Payload)
		}
	}
	require.Equal(t, [][]byte{first.payload, want.payload}, payloads)
}

type mutationObservation struct {
	Code  int
	Body  string
	Ready bool
	Allow string
}

func exerciseMutationHTTP(t *testing.T, s *fastSandboxPolicyServer, waitForACK bool) []mutationObservation {
	t.Helper()
	var out []mutationObservation
	observe := func(rec *httptest.ResponseRecorder) {
		out = append(out, mutationObservation{rec.Code, rec.Body.String(), s.actionStatusResponse().Ready, reg_UserEvaluate(s, subject.FromSandboxUID(testUID), "api.example.com")})
	}
	observe(doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())))
	for _, hook := range []string{constants.HookRuntimeReady, constants.HookDataPlaneReady} {
		if waitForACK && s.subjectDrain != nil && hook == constants.HookDataPlaneReady {
			waitReadiness(t, s, testUID, testFenceR, testFenceA)
		}
		observe(doAction(t, s, hookBody(t, testUID, testFenceR, testFenceA, hook)))
	}
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		body := vaultCredential()
		if method == "PUT" {
			body = vaultPut("1")
		}
		observe(doVault(t, s, method, testUID, body, ""))
	}
	for _, method := range []string{"PUT", "DELETE"} {
		observe(doPolicy(t, s, method, testUID, policyPutDoc(policyAllow(), 0, false, false), ""))
	}
	observe(doPolicy(t, s, "PUT", testUID, policyPutDoc(policyAllow(), 0, false, false), ""))
	vaultPath, policyPath := mutationBundles(t, 5)
	for _, tc := range []struct{ op, path string }{{"VAULT_IMPORT", vaultPath}, {"POLICY_IMPORT", policyPath}} {
		observe(doAction(t, s, snapshotBody(t, testUID, testFenceR, testFenceA, tc.op, tc.path)))
	}
	if waitForACK && s.subjectDrain != nil {
		waitReadiness(t, s, testUID, testFenceR, testFenceA)
	}
	observe(doAction(t, s, hookBody(t, testUID, testFenceR, testFenceA, constants.HookDataPlaneReady)))
	observe(doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 2, nil)))
	observe(doAction(t, s, hookBody(t, testUID, testFenceR, testFenceA, constants.HookDataPlaneReady)))
	return out
}

func TestFastSandboxSubjectSnapshotMutationHTTPDifferential(t *testing.T) {
	var baseline []mutationObservation
	for _, mode := range []string{"disabled", "enabled", "rejected"} {
		s, _, _ := fastSandboxTestServer(t)
		mutationPersistence(t, s)
		if mode == "enabled" {
			attachMutationReceiver(t, s)
		} else if mode == "rejected" {
			h := attachMutationReceiver(t, s)
			_, proxy := startSnapshotFault(t, h, "revision_rejected", "prepare")
			client, err := revision.NewSubjectLifecycleClient(proxy.SocketPath, proxy.SessionToken, proxy.ControlGeneration)
			require.NoError(t, err)
			s.publishSubjectClient(client, proxy)
		}
		observed := exerciseMutationHTTP(t, s, mode != "rejected")
		if mode == "disabled" {
			baseline = observed
			require.Nil(t, s.subjectDrain)
			raw, err := json.Marshal(observed)
			require.NoError(t, err)
			t.Logf("HTTP-BASELINE %s", raw)
		} else {
			if mode == "rejected" {
				for i := range observed {
					require.Equal(t, "no-policy", observed[i].Allow, "failed installation must never activate policy")
					observed[i].Allow = baseline[i].Allow // only the expected deny-first consequence differs
					if i == 2 || i == 11 {
						require.Equal(t, 503, observed[i].Code)
						require.Contains(t, observed[i].Body, "subject snapshot not acknowledged")
						observed[i].Code, observed[i].Body = baseline[i].Code, baseline[i].Body
					}
				}
				require.Eventually(t, func() bool {
					return fmt.Sprint(s.subjectLifecycleDegraded()) == fmt.Sprint([]string{"subject_prepare_rejected"})
				}, 5*time.Second, 5*time.Millisecond)
			}
			require.Equal(t, baseline, observed, "status/body/Ready/hooks and policy evaluation: %s", mode)
		}
	}
}

// Compare committed inputs independently of the mirror's derived digest.
func requireSnapshotContent(t *testing.T, want, got *fastSandboxSubjectSnapshot) {
	t.Helper()
	require.Equal(t, want.payload, got.payload)
	require.Equal(t, want.vaultRevision, got.vaultRevision)
	require.Equal(t, want.policyEpoch, got.policyEpoch)
}

func attachTLSAdmissionFault(
	t *testing.T,
	s *fastSandboxPolicyServer,
	uid, runtimeID, attachmentID, outcome string,
) (*mitmproxy.SubjectRevisionIPCConfig, *snapshotFault, func()) {
	t.Helper()
	o := subjectTestOwner(t)
	launch, configs := subjectAddonLauncher(t, o)
	_, err := o.launch(context.Background(), mitmproxy.Config{}, launch)
	require.NoError(t, err)
	h := (*configs)[0].SubjectRevisionIPC
	fault, proxy := startSnapshotFaultForUID(t, h, uid, outcome, "vault-write")
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(fault.retryRelease) }) }
	t.Cleanup(release)
	proxy.TLSAdmission = true
	client, err := revision.NewSubjectLifecycleClient(proxy.SocketPath, proxy.SessionToken, proxy.ControlGeneration)
	require.NoError(t, err)
	s.startSubjectDrainWithTLSAdmission(true)
	t.Cleanup(func() { s.subjectDrain.cancel(); <-s.subjectDrain.done })
	s.policyCommitMu.Lock()
	s.recordBindingSnapshot(subject.FromSandboxUID(uid), subject.Fencing{RuntimeInstanceID: runtimeID, AttachmentID: attachmentID})
	s.policyCommitMu.Unlock()
	s.publishSubjectClient(client, proxy)
	return h, fault, release
}

func publishReplacementTLSFault(
	t *testing.T,
	s *fastSandboxPolicyServer,
	uid, outcome string,
) (*mitmproxy.SubjectRevisionIPCConfig, *snapshotFault, func()) {
	t.Helper()
	o := subjectTestOwner(t)
	launch, configs := subjectAddonLauncher(t, o)
	_, err := o.launch(context.Background(), mitmproxy.Config{}, launch)
	require.NoError(t, err)
	h := (*configs)[0].SubjectRevisionIPC
	fault, proxy := startSnapshotFaultForUID(t, h, uid, outcome, "vault-write")
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(fault.retryRelease) }) }
	t.Cleanup(release)
	proxy.TLSAdmission = true
	client, err := revision.NewSubjectLifecycleClient(proxy.SocketPath, proxy.SessionToken, proxy.ControlGeneration)
	require.NoError(t, err)
	s.publishSubjectClient(client, proxy)
	return h, fault, release
}

func TestFastSandboxCredentialBoundLiveSetBindingACK(t *testing.T) {
	altPolicy := policyAllowAlt()

	t.Run("active-update-confirmed-and-releases-action-gate", func(t *testing.T) {
		s, _, _ := fastSandboxTestServer(t)
		uid, runtimeID, attachmentID := testUID, testFenceR, testFenceA
		require.Equal(t, 200, doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 1, vaultAllowPolicy())).Code)
		require.Equal(t, 200, doAction(t, s, hookBody(t, uid, runtimeID, attachmentID, constants.HookDataPlaneReady)).Code)

		h, fault, release := attachTLSAdmissionFault(t, s, uid, runtimeID, attachmentID, "")
		before := checkMutationInstalled(t, s, h, uid, runtimeID, attachmentID)

		result := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			result <- doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 2, &altPolicy))
		}()

		select {
		case <-fault.retryReached:
		case <-time.After(5 * time.Second):
			t.Fatal("receiver did not receive active SET_BINDING snapshot")
		}
		select {
		case rec := <-result:
			t.Fatalf("active SET_BINDING returned %d before receiver confirmed", rec.Code)
		case <-time.After(50 * time.Millisecond):
		}

		var otherUID string
		for i := 0; ; i++ {
			otherUID = fmt.Sprintf("u-other-%d", i)
			if s.subjectCommitStripe(subject.FromSandboxUID(otherUID)) == s.subjectCommitStripe(subject.FromSandboxUID(uid)) {
				break
			}
		}
		// A distinct subject on the same commit stripe must complete its initial
		// SET_BINDING while ACK is pending, proving both locks are released.
		otherDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			otherDone <- doAction(t, s, bindBody(t, otherUID, "10.0.0.99", "rt-other", "att-other", 1, vaultAllowPolicy()))
		}()
		select {
		case rec := <-otherDone:
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		case <-time.After(1 * time.Second):
			t.Fatal("same-stripe SET_BINDING blocked while active SET_BINDING awaited proxy ACK")
		}

		release()
		select {
		case rec := <-result:
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		case <-time.After(5 * time.Second):
			t.Fatal("active SET_BINDING did not return after receiver confirmed")
		}
		s.mu.Lock()
		ack := s.subjectDrain.acked[subject.FromSandboxUID(uid)]
		s.mu.Unlock()
		require.Greater(t, ack.identity.DecisionEpoch, before.DecisionEpoch)
	})

	t.Run("active-update-rejected", func(t *testing.T) {
		s, _, _ := fastSandboxTestServer(t)
		uid, runtimeID, attachmentID := testUID, testFenceR, testFenceA
		require.Equal(t, 200, doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 1, vaultAllowPolicy())).Code)
		require.Equal(t, 200, doAction(t, s, hookBody(t, uid, runtimeID, attachmentID, constants.HookDataPlaneReady)).Code)

		h, fault, release := attachTLSAdmissionFault(t, s, uid, runtimeID, attachmentID, "revision_rejected")
		checkMutationInstalled(t, s, h, uid, runtimeID, attachmentID)

		result := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			result <- doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 2, &altPolicy))
		}()
		select {
		case <-fault.retryReached:
		case <-time.After(5 * time.Second):
			t.Fatal("receiver did not receive active SET_BINDING snapshot")
		}
		release()
		select {
		case rec := <-result:
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.Equal(t, bindingProxyInstallationNotConfirmed+"\n", rec.Body.String())
		case <-time.After(5 * time.Second):
			t.Fatal("rejected active SET_BINDING did not return")
		}
	})

	t.Run("active-removal-and-same-fence-retry-require-ack", func(t *testing.T) {
		s, _, _ := fastSandboxTestServer(t)
		uid, runtimeID, attachmentID := testUID, testFenceR, testFenceA
		require.Equal(t, 200, doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 1, vaultAllowPolicy())).Code)
		require.Equal(t, 200, doAction(t, s, hookBody(t, uid, runtimeID, attachmentID, constants.HookDataPlaneReady)).Code)

		// First attempt: receiver rejects the removal snapshot -> 503.
		h, fault, release := attachTLSAdmissionFault(t, s, uid, runtimeID, attachmentID, "revision_rejected")
		checkMutationInstalled(t, s, h, uid, runtimeID, attachmentID)

		result := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			result <- doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 2, nil))
		}()
		select {
		case <-fault.retryReached:
		case <-time.After(5 * time.Second):
			t.Fatal("receiver did not receive active removal snapshot")
		}
		release()
		select {
		case rec := <-result:
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.Equal(t, bindingProxyInstallationNotConfirmed+"\n", rec.Body.String())
		case <-time.After(5 * time.Second):
			t.Fatal("rejected active removal did not return")
		}

		// Subject is now StateDenying, but removalConfirmPending must prevent
		// a same-fence retry from bypassing proxy confirmation — even if an
		// intervening Denying non-removal SET_BINDING lands before the retry.
		st, ok := s.reg.Get(subject.FromSandboxUID(uid))
		require.True(t, ok)
		require.Equal(t, subject.StateDenying, st)
		require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 2, &altPolicy)).Code)

		// Attach a fresh healthy barrier receiver (new child epoch) and retry same-fence null SET_BINDING.
		h2, fault2, release2 := publishReplacementTLSFault(t, s, uid, "")
		checkMutationInstalled(t, s, h2, uid, runtimeID, attachmentID)

		retryResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			retryResult <- doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 2, nil))
		}()
		select {
		case <-fault2.retryReached:
		case <-time.After(5 * time.Second):
			t.Fatal("receiver did not receive retried removal snapshot")
		}
		select {
		case rec := <-retryResult:
			t.Fatalf("retried removal bypassed ACK with status %d", rec.Code)
		case <-time.After(50 * time.Millisecond):
		}
		release2()
		select {
		case rec := <-retryResult:
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		case <-time.After(5 * time.Second):
			t.Fatal("retried removal did not return after receiver confirmed")
		}
		s.mu.Lock()
		_, stillPending := s.subjectDrain.removalConfirmPending[subject.FromSandboxUID(uid)]
		s.mu.Unlock()
		require.False(t, stillPending)
	})

	t.Run("reactivation-clears-rejected-removal-pending", func(t *testing.T) {
		s, _, _ := fastSandboxTestServer(t)
		uid, runtimeID, attachmentID := testUID, testFenceR, testFenceA
		subj := subject.FromSandboxUID(uid)
		fence := subject.Fencing{RuntimeInstanceID: runtimeID, AttachmentID: attachmentID}
		require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 1, vaultAllowPolicy())).Code)
		require.Equal(t, http.StatusOK, doAction(t, s, hookBody(t, uid, runtimeID, attachmentID, constants.HookDataPlaneReady)).Code)
		require.Equal(t, subject.StateActive, mustState(s.reg.Get(subj)))

		h, _, release := attachTLSAdmissionFault(t, s, uid, runtimeID, attachmentID, "revision_rejected")
		checkMutationInstalled(t, s, h, uid, runtimeID, attachmentID)
		release()
		rec := doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 2, nil))
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.Equal(t, bindingProxyInstallationNotConfirmed+"\n", rec.Body.String())
		require.Equal(t, subject.StateDenying, mustState(s.reg.Get(subj)))
		s.mu.Lock()
		pendingFence := s.subjectDrain.removalConfirmPending[subj]
		s.mu.Unlock()
		require.Equal(t, fence, pendingFence)

		require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 3, &altPolicy)).Code)
		require.Equal(t, subject.StateDenying, mustState(s.reg.Get(subj)))
		s.mu.Lock()
		pendingFence = s.subjectDrain.removalConfirmPending[subj]
		s.mu.Unlock()
		require.Equal(t, fence, pendingFence, "Denying SET_BINDING must preserve the unconfirmed removal")

		h2, _, release2 := publishReplacementTLSFault(t, s, uid, "")
		release2()
		checkMutationInstalled(t, s, h2, uid, runtimeID, attachmentID)
		rec = doAction(t, s, hookBody(t, uid, runtimeID, attachmentID, constants.HookDataPlaneReady))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, subject.StateActive, mustState(s.reg.Get(subj)))
		s.mu.Lock()
		_, stillPending := s.subjectDrain.removalConfirmPending[subj]
		s.mu.Unlock()
		require.False(t, stillPending, "successful activation must clear the unconfirmed removal")
	})

	t.Run("denying-initial-and-null-set-stay-async", func(t *testing.T) {
		s, _, _ := fastSandboxTestServer(t)
		uid, runtimeID, attachmentID := testUID, testFenceR, testFenceA
		require.Equal(t, 200, doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 1, vaultAllowPolicy())).Code)

		// Subject stays Denying (no data-plane-ready). Hold receiver at barrier.
		h, fault, release := attachTLSAdmissionFault(t, s, uid, runtimeID, attachmentID, "")
		checkMutationInstalled(t, s, h, uid, runtimeID, attachmentID)

		// Both a Denying policy SET_BINDING and a Denying null SET_BINDING must
		// return 200 immediately without waiting for retryRelease.
		require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 2, &altPolicy)).Code)
		select {
		case <-fault.retryReached:
		case <-time.After(5 * time.Second):
			t.Fatal("receiver did not receive denying SET_BINDING snapshot")
		}
		require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 3, nil)).Code)
		release()
	})
}

func TestFastSandboxCredentialBoundLiveImportACK(t *testing.T) {
	t.Run("policy-import-active-confirmed-and-superseded", func(t *testing.T) {
		ph := newPolicyPersistHarness(t)
		uid, runtimeID, attachmentID := policyTestUID, testFenceR, testFenceA
		ph.readySubject(t, uid, vaultTestIP)

		h, fault, release := attachTLSAdmissionFault(t, ph.srv, uid, runtimeID, attachmentID, "")
		before := checkMutationInstalled(t, ph.srv, h, uid, runtimeID, attachmentID)
		ph.srv.mu.Lock()
		seqBefore := ph.srv.subjectDrain.nextSnapshotSeq
		ph.srv.mu.Unlock()

		bundleRev5 := filepath.Join(t.TempDir(), "bundle", uid+"-r5.json")
		ph.seedPolicyBundle(t, bundleRev5, 5, policyAllowAlt())
		bundleRev3 := filepath.Join(t.TempDir(), "bundle", uid+"-r3.json")
		ph.seedPolicyBundle(t, bundleRev3, 3, policyAllow())

		impResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			impResult <- doAction(t, ph.srv, policySnapshotBody(t, uid, runtimeID, attachmentID, "POLICY_IMPORT", bundleRev5, nil))
		}()
		select {
		case <-fault.retryReached:
		case <-time.After(5 * time.Second):
			t.Fatal("receiver did not receive active POLICY_IMPORT snapshot")
		}
		select {
		case rec := <-impResult:
			t.Fatalf("active POLICY_IMPORT returned %d before receiver confirmed", rec.Code)
		case <-time.After(50 * time.Millisecond):
		}

		// Commit stripe must be released while waiting: concurrent GET succeeds.
		getDone := make(chan *httptest.ResponseRecorder, 1)
		go func() { getDone <- doPolicy(t, ph.srv, http.MethodGet, uid, "", "") }()
		select {
		case rec := <-getDone:
			doc, _ := decodePolicyRelayDoc(t, rec)
			require.Equal(t, int64(5), doc.Revision)
		case <-time.After(1 * time.Second):
			t.Fatal("concurrent policy GET blocked while POLICY_IMPORT awaited proxy ACK")
		}

		// Superseded import (rev 3 < local rev 5) must also wait until rev 5 is confirmed.
		supersededResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			supersededResult <- doAction(t, ph.srv, policySnapshotBody(t, uid, runtimeID, attachmentID, "POLICY_IMPORT", bundleRev3, nil))
		}()
		select {
		case rec := <-supersededResult:
			t.Fatalf("superseded POLICY_IMPORT returned %d before rev 5 was confirmed", rec.Code)
		case <-time.After(50 * time.Millisecond):
		}

		release()
		for _, ch := range []chan *httptest.ResponseRecorder{impResult, supersededResult} {
			select {
			case rec := <-ch:
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			case <-time.After(5 * time.Second):
				t.Fatal("POLICY_IMPORT did not complete after receiver confirmed")
			}
		}
		doc, _ := decodePolicyRelayDoc(t, doPolicy(t, ph.srv, http.MethodGet, uid, "", ""))
		require.Equal(t, int64(5), doc.Revision, "superseded import must not roll back revision 5")
		ph.srv.mu.Lock()
		ack := ph.srv.subjectDrain.acked[subject.FromSandboxUID(uid)]
		seqAfter := ph.srv.subjectDrain.nextSnapshotSeq
		ph.srv.mu.Unlock()
		require.Equal(t, seqBefore+1, seqAfter, "live POLICY_IMPORT must enqueue exactly one snapshot")
		require.Equal(t, before.DecisionEpoch+1, ack.identity.DecisionEpoch)
		require.EqualValues(t, 5, ack.identity.PolicyEpoch)
	})

	t.Run("policy-import-active-rejected", func(t *testing.T) {
		ph := newPolicyPersistHarness(t)
		uid, runtimeID, attachmentID := policyTestUID, testFenceR, testFenceA
		ph.readySubject(t, uid, vaultTestIP)

		h, fault, release := attachTLSAdmissionFault(t, ph.srv, uid, runtimeID, attachmentID, "revision_rejected")
		checkMutationInstalled(t, ph.srv, h, uid, runtimeID, attachmentID)

		bundleRev5 := filepath.Join(t.TempDir(), "bundle", uid+"-r5.json")
		ph.seedPolicyBundle(t, bundleRev5, 5, policyAllowAlt())
		bundleRev3 := filepath.Join(t.TempDir(), "bundle", uid+"-r3.json")
		ph.seedPolicyBundle(t, bundleRev3, 3, policyAllow())

		impResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			impResult <- doAction(t, ph.srv, policySnapshotBody(t, uid, runtimeID, attachmentID, "POLICY_IMPORT", bundleRev5, nil))
		}()
		select {
		case <-fault.retryReached:
		case <-time.After(5 * time.Second):
			t.Fatal("receiver did not receive active POLICY_IMPORT snapshot")
		}
		release()
		select {
		case rec := <-impResult:
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.Equal(t, policyProxyInstallationNotConfirmed+"\n", rec.Body.String())
		case <-time.After(5 * time.Second):
			t.Fatal("rejected POLICY_IMPORT did not return")
		}

		// After rejection, a superseded import for the same active subject must
		// still return 503 because rev 5 was never confirmed at the proxy.
		supRec := doAction(t, ph.srv, policySnapshotBody(t, uid, runtimeID, attachmentID, "POLICY_IMPORT", bundleRev3, nil))
		require.Equal(t, http.StatusServiceUnavailable, supRec.Code)
		require.Equal(t, policyProxyInstallationNotConfirmed+"\n", supRec.Body.String())
	})

	t.Run("vault-import-active-confirmed-superseded-and-rejected", func(t *testing.T) {
		for _, rejected := range []bool{false, true} {
			name := "confirmed"
			if rejected {
				name = "rejected"
			}
			t.Run(name, func(t *testing.T) {
				vh := newVaultPersistHarness(t)
				uid, runtimeID, attachmentID := snapshotTestUID, testFenceR, testFenceA
				require.Equal(t, 200, doAction(t, vh.srv, bindBody(t, uid, snapshotTestIP, runtimeID, attachmentID, 1, vaultAllowPolicy())).Code)
				require.Equal(t, 200, doAction(t, vh.srv, hookBody(t, uid, runtimeID, attachmentID, constants.HookDataPlaneReady)).Code)

				outcome := ""
				if rejected {
					outcome = "revision_rejected"
				}
				h, fault, release := attachTLSAdmissionFault(t, vh.srv, uid, runtimeID, attachmentID, outcome)
				before := checkMutationInstalled(t, vh.srv, h, uid, runtimeID, attachmentID)
				vh.srv.mu.Lock()
				seqBefore := vh.srv.subjectDrain.nextSnapshotSeq
				vh.srv.mu.Unlock()

				bundleRev3 := filepath.Join(t.TempDir(), "bundle", uid+"-r3.json")
				vh.seedBundle(t, bundleRev3)
				bundleRev2 := filepath.Join(t.TempDir(), "bundle", uid+"-r2.json")
				raw2, err := credentialvault.EncodeVaultFile(runtimeID, attachmentID, 2, bundleVaultBody(t))
				require.NoError(t, err)
				require.NoError(t, os.MkdirAll(filepath.Dir(bundleRev2), 0o700))
				require.NoError(t, os.WriteFile(bundleRev2, raw2, 0o600))

				impResult := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					impResult <- doAction(t, vh.srv, snapshotBody(t, uid, runtimeID, attachmentID, "VAULT_IMPORT", bundleRev3))
				}()
				select {
				case <-fault.retryReached:
				case <-time.After(5 * time.Second):
					t.Fatal("receiver did not receive active VAULT_IMPORT snapshot")
				}
				select {
				case rec := <-impResult:
					t.Fatalf("active VAULT_IMPORT returned %d before receiver confirmed", rec.Code)
				case <-time.After(50 * time.Millisecond):
				}

				// Both s.mu and commit stripe must be released while waiting:
				// concurrent Vault GET succeeds without blocking.
				getDone := make(chan *httptest.ResponseRecorder, 1)
				go func() { getDone <- doVault(t, vh.srv, http.MethodGet, uid, "", "") }()
				select {
				case rec := <-getDone:
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					require.Contains(t, rec.Body.String(), `"revision":3`)
				case <-time.After(1 * time.Second):
					t.Fatal("concurrent vault GET blocked while VAULT_IMPORT awaited proxy ACK")
				}

				// Superseded import (rev 2 < local rev 3) also waits while rev 3 is unconfirmed.
				supResult := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					supResult <- doAction(t, vh.srv, snapshotBody(t, uid, runtimeID, attachmentID, "VAULT_IMPORT", bundleRev2))
				}()
				select {
				case rec := <-supResult:
					t.Fatalf("superseded VAULT_IMPORT returned %d before rev 3 was confirmed", rec.Code)
				case <-time.After(50 * time.Millisecond):
				}

				release()
				wantStatus := http.StatusOK
				if rejected {
					wantStatus = http.StatusServiceUnavailable
				}
				for _, ch := range []chan *httptest.ResponseRecorder{impResult, supResult} {
					select {
					case rec := <-ch:
						require.Equal(t, wantStatus, rec.Code, rec.Body.String())
						if rejected {
							require.Equal(t, vaultProxyInstallationNotConfirmed+"\n", rec.Body.String())
						}
					case <-time.After(5 * time.Second):
						t.Fatal("VAULT_IMPORT did not return after receiver answered")
					}
				}
				vh.srv.mu.Lock()
				ack := vh.srv.subjectDrain.acked[subject.FromSandboxUID(uid)]
				seqAfter := vh.srv.subjectDrain.nextSnapshotSeq
				vh.srv.mu.Unlock()
				require.Equal(t, seqBefore+1, seqAfter, "live VAULT_IMPORT must enqueue exactly one snapshot")
				if !rejected {
					require.Equal(t, before.DecisionEpoch+1, ack.identity.DecisionEpoch)
					require.EqualValues(t, 3, ack.identity.VaultRevision)
				}
			})
		}
	})

	t.Run("superseded-import-waits-when-identical-digest-ack-is-older-seq", func(t *testing.T) {
		ph := newPolicyPersistHarness(t)
		uid, runtimeID, attachmentID := policyTestUID, testFenceR, testFenceA
		ph.readySubject(t, uid, vaultTestIP)

		h, _, _ := attachTLSAdmissionFault(t, ph.srv, uid, runtimeID, attachmentID, "")
		checkMutationInstalled(t, ph.srv, h, uid, runtimeID, attachmentID)

		subj := subject.FromSandboxUID(uid)
		fence := subject.Fencing{RuntimeInstanceID: runtimeID, AttachmentID: attachmentID}
		ph.srv.mu.Lock()
		d := ph.srv.subjectDrain
		curSnap := d.snapshots[subj]
		require.NotNil(t, curSnap)
		// Model an in-flight identical-digest snapshot (e.g. post-activation
		// mirror or 0->1->0 ABA) whose seq is newer than the last ACKed seq.
		d.nextSnapshotSeq++
		newer := *curSnap
		newer.seq = d.nextSnapshotSeq
		d.snapshots[subj] = &newer
		intent, confirmed := ph.srv.currentSnapshotIntentLocked(subj, fence)
		ph.srv.mu.Unlock()

		require.False(t, confirmed, "stale identical-digest ACK must not short-circuit a newer in-flight snapshot")
		require.Equal(t, newer.seq, intent.snapshot.seq)
	})

	t.Run("same-fence-removal-replay-wakes-parked-waiter-and-keeps-removal-pending", func(t *testing.T) {
		s, _, _ := fastSandboxTestServer(t)
		uid, runtimeID, attachmentID := testUID, testFenceR, testFenceA
		require.Equal(t, 200, doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 1, vaultAllowPolicy())).Code)
		require.Equal(t, 200, doAction(t, s, hookBody(t, uid, runtimeID, attachmentID, constants.HookDataPlaneReady)).Code)

		h, fault, release := attachTLSAdmissionFault(t, s, uid, runtimeID, attachmentID, "")
		checkMutationInstalled(t, s, h, uid, runtimeID, attachmentID)

		first := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			first <- doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 2, nil))
		}()
		select {
		case <-fault.retryReached:
		case <-time.After(5 * time.Second):
			t.Fatal("receiver did not receive first active removal snapshot")
		}

		// A same-fence removal retry retires the first registration and wakes
		// the parked waiter immediately (well under subjectLifecycleDeadline)
		// without clearing removalConfirmPending.
		second := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			second <- doAction(t, s, bindBody(t, uid, testIP, runtimeID, attachmentID, 2, nil))
		}()
		select {
		case rec := <-first:
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.Equal(t, bindingProxyInstallationNotConfirmed+"\n", rec.Body.String())
		case <-time.After(500 * time.Millisecond):
			t.Fatal("retired removal waiter did not wake promptly on same-fence replay")
		}

		subj := subject.FromSandboxUID(uid)
		s.mu.Lock()
		_, stillPending := s.subjectDrain.removalConfirmPending[subj]
		s.mu.Unlock()
		require.True(t, stillPending, "same-fence retry must preserve removalConfirmPending until confirmed")

		release()
		select {
		case rec := <-second:
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		case <-time.After(5 * time.Second):
			t.Fatal("second removal did not return after receiver confirmed")
		}
		s.mu.Lock()
		_, stillPending = s.subjectDrain.removalConfirmPending[subj]
		s.mu.Unlock()
		require.False(t, stillPending)
	})
}
