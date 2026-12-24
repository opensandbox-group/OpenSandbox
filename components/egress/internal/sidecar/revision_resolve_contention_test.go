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

package sidecar

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/mitmproxy"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/passthrough"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/revision"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

type barrierRevisionTransport struct {
	mu              sync.Mutex
	active          *revision.Identity
	prepareEnter    chan struct{}
	prepareRelease  chan struct{}
	commitEnter     chan struct{}
	commitRelease   chan struct{}
	commitErr       error
	readbackEnter   chan struct{}
	readbackRelease chan struct{}
}

func (t *barrierRevisionTransport) Prepare(ctx context.Context, id revision.Identity, _ []byte) (revision.Identity, error) {
	t.mu.Lock()
	enter := t.prepareEnter
	release := t.prepareRelease
	t.prepareEnter = nil
	t.prepareRelease = nil
	t.mu.Unlock()
	if enter != nil {
		close(enter)
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return revision.Identity{}, ctx.Err()
		}
	}
	return id, nil
}

func (t *barrierRevisionTransport) Commit(ctx context.Context, id revision.Identity) (revision.Identity, error) {
	t.mu.Lock()
	enter := t.commitEnter
	release := t.commitRelease
	commitErr := t.commitErr
	t.commitEnter = nil
	t.commitRelease = nil
	t.commitErr = nil
	t.mu.Unlock()
	if enter != nil {
		close(enter)
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return revision.Identity{}, ctx.Err()
		}
	}
	t.mu.Lock()
	cp := id
	t.active = &cp
	t.mu.Unlock()
	if commitErr != nil {
		return revision.Identity{}, commitErr
	}
	return id, nil
}

func (t *barrierRevisionTransport) Abort(_ context.Context, id revision.Identity) (revision.Identity, error) {
	return id, nil
}

func (t *barrierRevisionTransport) Readback(ctx context.Context) (*revision.Identity, error) {
	t.mu.Lock()
	enter := t.readbackEnter
	release := t.readbackRelease
	t.readbackEnter = nil
	t.readbackRelease = nil
	t.mu.Unlock()
	if enter != nil {
		close(enter)
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active == nil {
		return nil, nil
	}
	cp := *t.active
	return &cp, nil
}

type coordinatorBackedTestSession struct {
	fakeRevisionProcessSession
	coord *revision.Coordinator
}

func (s *coordinatorBackedTestSession) Coordinator() (*revision.Coordinator, error) {
	return s.coord, nil
}

func (s *coordinatorBackedTestSession) Update(ctx context.Context, snapshot credentialvault.ActiveSnapshot, epoch int64) (revision.Identity, error) {
	s.updateCalls++
	payload, err := credentialvault.MarshalDecisionSnapshot(snapshot, epoch)
	if err != nil {
		return revision.Identity{}, err
	}
	return s.coord.Apply(ctx, snapshot.Revision, epoch, payload)
}

func (s *coordinatorBackedTestSession) ReconcileUpdate(ctx context.Context, id revision.Identity) (bool, error) {
	s.reconcileUpdateCalls++
	confirmed, err := s.coord.Reconcile(ctx)
	if err != nil {
		return false, err
	}
	return confirmed != nil && *confirmed == id, nil
}

func contentionTestFixture(t *testing.T, resolverDelay time.Duration) (*policyServer, *mitmTransparent, *barrierRevisionTransport, *revision.Coordinator, *fakeResolverServer) {
	t.Helper()
	t.Setenv(constants.EnvMitmproxyTransparent, "true")
	t.Setenv(constants.EnvSandboxID, "sidecar-sandbox")
	gate := mitmproxy.NewHealthGate()
	gate.SetReady(true)
	s := &policyServer{
		proxy: &stubProxy{updated: &policy.NetworkPolicy{
			DefaultAction: policy.ActionDeny,
			Egress:        []policy.EgressRule{{Action: policy.ActionAllow, Target: "api.example.com"}},
		}},
		mitmGate:        gate,
		credentialVault: credentialvault.NewLiveStore(gate, func() bool { return true }, passthrough.Config{}),
	}
	s.credentialVault.SetResolverConfig(credentialvault.ResolverConfig{TimeoutConfigured: true})
	require.NoError(t, s.initRevisionRecoveryLocked(effectivePolicyInputs{user: s.proxy.CurrentPolicy()}))

	transport := &barrierRevisionTransport{}
	coord, err := revision.New("control-a", "subject-a", transport, 1<<20)
	require.NoError(t, err)
	session := &coordinatorBackedTestSession{
		fakeRevisionProcessSession: fakeRevisionProcessSession{config: validFakeRevisionIPCConfig()},
		coord:                      coord,
	}
	m := &mitmTransparent{
		running:         &mitmproxy.Running{},
		revisionSession: session,
		currentGen:      7,
		revisionOwner:   &revisionLaunchOwner{stop: func(*mitmproxy.Running) {}},
	}
	s.setRevisionMitm(m)

	resolver := startFakeResolverServer(t, resolverDelay)
	var body credentialvault.CreateRequest
	require.NoError(t, json.Unmarshal([]byte(exchangeVaultBody(resolver.endpoint())), &body))
	_, err = s.mutateRevisionVault(mutationContext(t), m, func(store *credentialvault.Store, pol *policy.NetworkPolicy) (*credentialvault.MutationCandidate, error) {
		cand, pErr := store.PrepareCreate(body, pol)
		require.NoError(t, pErr)
		return cand, nil
	})
	require.NoError(t, err)
	return s, m, transport, coord, resolver
}

func admissionRequest(t *testing.T, id revision.Identity) *http.Request {
	t.Helper()
	raw, err := json.Marshal(credentialvault.ResolveAdmission{Revision: id})
	require.NoError(t, err)
	req := exchangeResolveRequest(testIP)
	req.URL.RawQuery = "admission=" + url.QueryEscape(string(raw))
	return req
}

func TestResolveVaultAccessContentionDuringMutationPrepareAndCommit(t *testing.T) {
	const holdDuration = 250 * time.Millisecond

	for _, phase := range []string{"held_at_prepare", "held_at_commit"} {
		t.Run(phase, func(t *testing.T) {
			s, m, transport, coord, _ := contentionTestFixture(t, 0)
			confirmed, err := coord.Confirmed()
			require.NoError(t, err)
			require.NotNil(t, confirmed)

			entered := make(chan struct{})
			release := make(chan struct{})
			transport.mu.Lock()
			if phase == "held_at_prepare" {
				transport.prepareEnter = entered
				transport.prepareRelease = release
			} else {
				transport.commitEnter = entered
				transport.commitRelease = release
			}
			transport.mu.Unlock()

			mutDone := make(chan error, 1)
			go func() {
				_, mErr := s.mutateRevisionVault(mutationContext(t), m, func(store *credentialvault.Store, pol *policy.NetworkPolicy) (*credentialvault.MutationCandidate, error) {
					return store.PrepareDelete()
				})
				mutDone <- mErr
			}()

			<-entered
			time.AfterFunc(holdDuration, func() { close(release) })

			req := admissionRequest(t, *confirmed)
			start := time.Now()
			_, accessErr := s.resolveVaultAccess(req)
			elapsed := time.Since(start)

			t.Logf("[%s] resolveVaultAccess elapsed=%s accessErr=%v", phase, elapsed, accessErr)
			require.Less(t, elapsed, 50*time.Millisecond, "resolveVaultAccess must not block on %s", phase)
			if phase == "held_at_prepare" {
				require.Nil(t, accessErr)
			} else {
				require.NotNil(t, accessErr)
				require.Equal(t, http.StatusConflict, accessErr.Status)
			}

			require.NoError(t, <-mutDone)

			// Once mutation commits V2, stale V1 admission must be rejected with 409 immediately.
			_, staleErr := s.resolveVaultAccess(req)
			require.NotNil(t, staleErr)
			require.Equal(t, http.StatusConflict, staleErr.Status)
		})
	}
}

func TestResolveHandlerContentionAtRecheck(t *testing.T) {
	const holdDuration = 250 * time.Millisecond

	s, m, transport, coord, _ := contentionTestFixture(t, 0)
	confirmed, err := coord.Confirmed()
	require.NoError(t, err)
	require.NotNil(t, confirmed)

	// Override resolver with barrier so we can pause between capture and recheck.
	resolverEntered := make(chan struct{})
	resolverRelease := make(chan struct{})
	resolver := startFakeResolverServerWithWait(t, func(ctx context.Context, _ string) {
		close(resolverEntered)
		select {
		case <-resolverRelease:
		case <-ctx.Done():
		}
	})
	// Delete and recreate with barrier-controlled resolver.
	_, err = s.mutateRevisionVault(mutationContext(t), m, func(store *credentialvault.Store, pol *policy.NetworkPolicy) (*credentialvault.MutationCandidate, error) {
		return store.PrepareDelete()
	})
	require.NoError(t, err)
	var body credentialvault.CreateRequest
	require.NoError(t, json.Unmarshal([]byte(exchangeVaultBody(resolver.endpoint())), &body))
	_, err = s.mutateRevisionVault(mutationContext(t), m, func(store *credentialvault.Store, pol *policy.NetworkPolicy) (*credentialvault.MutationCandidate, error) {
		return store.PrepareCreate(body, pol)
	})
	require.NoError(t, err)
	confirmed, err = coord.Confirmed()
	require.NoError(t, err)

	handler := credentialvault.NewResolveHandler(s.resolveVaultAccess)
	req := admissionRequest(t, *confirmed)
	rec := httptest.NewRecorder()
	serveDone := make(chan struct{})
	go func() {
		handler.ServeHTTP(rec, req)
		close(serveDone)
	}()

	<-resolverEntered

	prepEntered := make(chan struct{})
	prepRelease := make(chan struct{})
	transport.mu.Lock()
	transport.prepareEnter = prepEntered
	transport.prepareRelease = prepRelease
	transport.mu.Unlock()

	mutDone := make(chan error, 1)
	go func() {
		_, mErr := s.mutateRevisionVault(mutationContext(t), m, func(store *credentialvault.Store, pol *policy.NetworkPolicy) (*credentialvault.MutationCandidate, error) {
			return store.PrepareDelete()
		})
		mutDone <- mErr
	}()

	<-prepEntered
	recheckStart := time.Now()
	close(resolverRelease)
	<-serveDone
	recheckElapsed := time.Since(recheckStart)

	t.Logf("[recheck_in_flight] total_after_resolver=%s status=%d", recheckElapsed, rec.Code)
	require.Less(t, recheckElapsed, 50*time.Millisecond)
	require.Equal(t, http.StatusOK, rec.Code)

	close(prepRelease)
	require.NoError(t, <-mutDone)
}

func TestResolveHandlerRecheckRejectsAfterMutationCommit(t *testing.T) {
	s, m, _, coord, _ := contentionTestFixture(t, 0)

	resolverEntered := make(chan struct{})
	resolverRelease := make(chan struct{})
	resolver := startFakeResolverServerWithWait(t, func(ctx context.Context, _ string) {
		close(resolverEntered)
		select {
		case <-resolverRelease:
		case <-ctx.Done():
		}
	})
	_, err := s.mutateRevisionVault(mutationContext(t), m, func(store *credentialvault.Store, pol *policy.NetworkPolicy) (*credentialvault.MutationCandidate, error) {
		return store.PrepareDelete()
	})
	require.NoError(t, err)
	var body credentialvault.CreateRequest
	require.NoError(t, json.Unmarshal([]byte(exchangeVaultBody(resolver.endpoint())), &body))
	_, err = s.mutateRevisionVault(mutationContext(t), m, func(store *credentialvault.Store, pol *policy.NetworkPolicy) (*credentialvault.MutationCandidate, error) {
		return store.PrepareCreate(body, pol)
	})
	require.NoError(t, err)
	confirmed, err := coord.Confirmed()
	require.NoError(t, err)

	handler := credentialvault.NewResolveHandler(s.resolveVaultAccess)
	req := admissionRequest(t, *confirmed)
	rec := httptest.NewRecorder()
	serveDone := make(chan struct{})
	go func() {
		handler.ServeHTTP(rec, req)
		close(serveDone)
	}()

	<-resolverEntered
	_, err = s.mutateRevisionVault(mutationContext(t), m, func(store *credentialvault.Store, pol *policy.NetworkPolicy) (*credentialvault.MutationCandidate, error) {
		return store.PrepareDelete()
	})
	require.NoError(t, err)
	close(resolverRelease)
	<-serveDone

	require.Equal(t, http.StatusConflict, rec.Code)
}

func TestResolveHandlerDoesNotStallBehindMutation(t *testing.T) {
	const resolverBudget = 50 * time.Millisecond

	t.Setenv(constants.EnvCredentialResolverTimeout, resolverBudget.String())
	s, m, transport, coord, _ := contentionTestFixture(t, 0)
	confirmed, err := coord.Confirmed()
	require.NoError(t, err)
	require.NotNil(t, confirmed)

	prepEntered := make(chan struct{})
	prepRelease := make(chan struct{})
	transport.mu.Lock()
	transport.prepareEnter = prepEntered
	transport.prepareRelease = prepRelease
	transport.mu.Unlock()

	mutDone := make(chan error, 1)
	go func() {
		_, mErr := s.mutateRevisionVault(mutationContext(t), m, func(store *credentialvault.Store, pol *policy.NetworkPolicy) (*credentialvault.MutationCandidate, error) {
			return store.PrepareDelete()
		})
		mutDone <- mErr
	}()

	<-prepEntered
	defer func() {
		close(prepRelease)
		require.NoError(t, <-mutDone)
	}()

	handler := credentialvault.NewResolveHandler(s.resolveVaultAccess)
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	req := admissionRequest(t, *confirmed).WithContext(ctx)
	rec := httptest.NewRecorder()

	start := time.Now()
	handler.ServeHTTP(rec, req)
	elapsed := time.Since(start)

	t.Logf("[no_stall] elapsed=%s resolver_budget=%s req_ctx_err=%v status=%d", elapsed, resolverBudget, ctx.Err(), rec.Code)
	require.Less(t, elapsed, resolverBudget)
	require.NoError(t, ctx.Err())
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestResolveVaultAccessFailClosedOnLifecycleInvalidation(t *testing.T) {
	for _, mode := range []string{"shutdown", "exit", "recovery"} {
		t.Run(mode, func(t *testing.T) {
			s, m, _, coord, _ := contentionTestFixture(t, 0)
			m.revisionOwner.server = s
			confirmed, err := coord.Confirmed()
			require.NoError(t, err)
			req := admissionRequest(t, *confirmed)

			_, okErr := s.resolveVaultAccess(req)
			require.Nil(t, okErr)

			switch mode {
			case "shutdown":
				m.claimForShutdown()
			case "exit":
				m.recordExit(m.currentGen)
			case "recovery":
				s.mu.Lock()
				s.requireRevisionRecoveryLocked(revisionRecoveryUnknown)
				s.mu.Unlock()
			}

			_, invErr := s.resolveVaultAccess(req)
			require.NotNil(t, invErr)
			require.Equal(t, http.StatusConflict, invErr.Status)
		})
	}
}

func TestResolveVaultAccessContentionDuringPolicyUpdate(t *testing.T) {
	const holdDuration = 250 * time.Millisecond

	s, m, transport, coord, _ := contentionTestFixture(t, 0)
	v1, err := coord.Confirmed()
	require.NoError(t, err)
	require.NotNil(t, v1)

	prepEntered := make(chan struct{})
	prepRelease := make(chan struct{})
	transport.mu.Lock()
	transport.prepareEnter = prepEntered
	transport.prepareRelease = prepRelease
	transport.mu.Unlock()

	nextPolicy := &policy.NetworkPolicy{
		DefaultAction: policy.ActionDeny,
		Egress: []policy.EgressRule{
			{Action: policy.ActionAllow, Target: "api.example.com"},
			{Action: policy.ActionAllow, Target: "extra.example.com"},
		},
	}

	mutDone := make(chan error, 1)
	go func() {
		s.mu.Lock()
		m.mu.Lock()
		_, pErr := s.applyRevisionPolicyLocked(mutationContext(t), m, effectivePolicyInputs{user: nextPolicy}, false)
		m.mu.Unlock()
		s.mu.Unlock()
		mutDone <- pErr
	}()

	<-prepEntered
	time.AfterFunc(holdDuration, func() { close(prepRelease) })

	reqV1 := admissionRequest(t, *v1)
	start := time.Now()
	_, accessErr := s.resolveVaultAccess(reqV1)
	elapsed := time.Since(start)

	t.Logf("[policy_update] resolveVaultAccess elapsed=%s accessErr=%v", elapsed, accessErr)
	require.Less(t, elapsed, 50*time.Millisecond)
	require.Nil(t, accessErr)

	require.NoError(t, <-mutDone)

	// After policy update commits, stale V1 (PolicyEpoch 0) must be rejected with 409,
	// while the new V2 (PolicyEpoch 1) is accepted.
	_, staleErr := s.resolveVaultAccess(reqV1)
	require.NotNil(t, staleErr)
	require.Equal(t, http.StatusConflict, staleErr.Status)

	v2, err := coord.Confirmed()
	require.NoError(t, err)
	require.NotNil(t, v2)
	require.Equal(t, int64(1), v2.PolicyEpoch)
	_, okErr := s.resolveVaultAccess(admissionRequest(t, *v2))
	require.Nil(t, okErr)
}

func TestResolveVaultAccessFencedDuringIndeterminateCommitReconcile(t *testing.T) {
	s, m, transport, coord, _ := contentionTestFixture(t, 0)
	v1, err := coord.Confirmed()
	require.NoError(t, err)
	require.NotNil(t, v1)

	readbackEntered := make(chan struct{})
	readbackRelease := make(chan struct{})
	transport.mu.Lock()
	transport.commitErr = errors.New("lost commit ack")
	transport.readbackEnter = readbackEntered
	transport.readbackRelease = readbackRelease
	transport.mu.Unlock()

	mutDone := make(chan error, 1)
	go func() {
		_, mErr := s.mutateRevisionVault(mutationContext(t), m, func(store *credentialvault.Store, pol *policy.NetworkPolicy) (*credentialvault.MutationCandidate, error) {
			return store.PrepareDelete()
		})
		mutDone <- mErr
	}()

	<-readbackEntered

	// While commit outcome is indeterminate and reconciling, stale V1 must be fenced (409) immediately.
	reqV1 := admissionRequest(t, *v1)
	start := time.Now()
	_, fencedErr := s.resolveVaultAccess(reqV1)
	elapsed := time.Since(start)
	t.Logf("[indeterminate_reconcile] resolveVaultAccess elapsed=%s err=%v", elapsed, fencedErr)
	require.Less(t, elapsed, 50*time.Millisecond)
	require.NotNil(t, fencedErr)
	require.Equal(t, http.StatusConflict, fencedErr.Status)

	close(readbackRelease)
	require.NoError(t, <-mutDone)

	v2, err := coord.Confirmed()
	require.NoError(t, err)
	require.NotNil(t, v2)
	_, staleErr := s.resolveVaultAccess(reqV1)
	require.NotNil(t, staleErr)
	require.Equal(t, http.StatusConflict, staleErr.Status)
}

func TestResolveHandlerFencedDuringPolicyOnlyCommit(t *testing.T) {
	s, m, transport, coord, _ := contentionTestFixture(t, 0)
	v1, err := coord.Confirmed()
	require.NoError(t, err)
	require.NotNil(t, v1)

	commitEntered := make(chan struct{})
	commitRelease := make(chan struct{})
	transport.mu.Lock()
	transport.commitEnter = commitEntered
	transport.commitRelease = commitRelease
	transport.mu.Unlock()

	nextPolicy := &policy.NetworkPolicy{
		DefaultAction: policy.ActionDeny,
		Egress: []policy.EgressRule{
			{Action: policy.ActionAllow, Target: "api.example.com"},
			{Action: policy.ActionAllow, Target: "extra.example.com"},
		},
	}

	mutDone := make(chan error, 1)
	go func() {
		s.mu.Lock()
		m.mu.Lock()
		_, pErr := s.applyRevisionPolicyLocked(mutationContext(t), m, effectivePolicyInputs{user: nextPolicy}, false)
		m.mu.Unlock()
		s.mu.Unlock()
		mutDone <- pErr
	}()

	<-commitEntered

	reqV1 := admissionRequest(t, *v1)
	start := time.Now()
	_, accessErr := s.resolveVaultAccess(reqV1)
	elapsed := time.Since(start)
	require.Less(t, elapsed, 50*time.Millisecond)
	require.NotNil(t, accessErr)
	require.Equal(t, http.StatusConflict, accessErr.Status)

	handler := credentialvault.NewResolveHandler(s.resolveVaultAccess)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, admissionRequest(t, *v1))
	require.Equal(t, http.StatusConflict, rec.Code)

	close(commitRelease)
	require.NoError(t, <-mutDone)

	// Stale V1 (PolicyEpoch 0, same VaultRevision) must stay 409; V2 (PolicyEpoch 1) must succeed.
	recStale := httptest.NewRecorder()
	handler.ServeHTTP(recStale, admissionRequest(t, *v1))
	require.Equal(t, http.StatusConflict, recStale.Code)

	v2, err := coord.Confirmed()
	require.NoError(t, err)
	require.NotNil(t, v2)
	require.Equal(t, v1.VaultRevision, v2.VaultRevision)
	require.Equal(t, int64(1), v2.PolicyEpoch)

	recV2 := httptest.NewRecorder()
	handler.ServeHTTP(recV2, admissionRequest(t, *v2))
	require.Equal(t, http.StatusOK, recV2.Code)
}

func TestResolveVaultAccessFencedBetweenCommitAckAndPublishAndOnClose(t *testing.T) {
	s, _, _, coord, _ := contentionTestFixture(t, 0)
	v1, err := coord.Confirmed()
	require.NoError(t, err)
	require.NotNil(t, v1)

	// Simulate Coordinator having committed V2 before s.resolveAdmission is republished.
	v2, err := coord.Apply(context.Background(), v1.VaultRevision, v1.PolicyEpoch+1, []byte("v2"))
	require.NoError(t, err)

	_, v1Err := s.resolveVaultAccess(admissionRequest(t, *v1))
	require.NotNil(t, v1Err)
	require.Equal(t, http.StatusConflict, v1Err.Status)

	_, v2Err := s.resolveVaultAccess(admissionRequest(t, v2))
	require.NotNil(t, v2Err)
	require.Equal(t, http.StatusConflict, v2Err.Status)

	// Re-publish V2, then close Coordinator without calling clearResolveAdmission().
	s.mu.Lock()
	s.mitm.mu.RLock()
	s.publishResolveAdmissionLocked(s.mitm)
	s.mitm.mu.RUnlock()
	s.mu.Unlock()

	_, okErr := s.resolveVaultAccess(admissionRequest(t, v2))
	require.Nil(t, okErr)

	coord.Close()
	_, closedErr := s.resolveVaultAccess(admissionRequest(t, v2))
	require.NotNil(t, closedErr)
	require.Equal(t, http.StatusConflict, closedErr.Status)
}

type contentionMockNft struct {
	stubNft
	mu           sync.Mutex
	applyEnter   chan struct{}
	applyRelease chan struct{}
	applyErr     error
}

func (n *contentionMockNft) ApplyStatic(ctx context.Context, p *policy.NetworkPolicy) error {
	n.mu.Lock()
	enter := n.applyEnter
	release := n.applyRelease
	err := n.applyErr
	n.mu.Unlock()
	if enter != nil {
		close(enter)
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err != nil {
		return err
	}
	return n.stubNft.ApplyStatic(ctx, p)
}

func TestResolveHandlerFencedFromNftApplyStaticThroughCommit(t *testing.T) {
	s, m, transport, coord, _ := contentionTestFixture(t, 0)
	v1, err := coord.Confirmed()
	require.NoError(t, err)
	require.NotNil(t, v1)

	applyEntered := make(chan struct{})
	applyRelease := make(chan struct{})
	nftMock := &contentionMockNft{
		applyEnter:   applyEntered,
		applyRelease: applyRelease,
	}
	s.nft = nftMock

	prepEntered := make(chan struct{})
	prepRelease := make(chan struct{})
	transport.mu.Lock()
	transport.prepareEnter = prepEntered
	transport.prepareRelease = prepRelease
	transport.mu.Unlock()

	nextPolicy := &policy.NetworkPolicy{
		DefaultAction: policy.ActionDeny,
		Egress: []policy.EgressRule{
			{Action: policy.ActionAllow, Target: "api.example.com"},
		},
	}

	mutDone := make(chan error, 1)
	go func() {
		s.mu.Lock()
		m.mu.Lock()
		_, pErr := s.applyRevisionPolicyLocked(mutationContext(t), m, effectivePolicyInputs{user: nextPolicy}, false)
		m.mu.Unlock()
		s.mu.Unlock()
		mutDone <- pErr
	}()

	// Phase 1: while nft.ApplyStatic is in flight, V1 must be fenced fast with 409.
	<-applyEntered
	handler := credentialvault.NewResolveHandler(s.resolveVaultAccess)
	start := time.Now()
	recApply := httptest.NewRecorder()
	handler.ServeHTTP(recApply, admissionRequest(t, *v1))
	require.Less(t, time.Since(start), 50*time.Millisecond)
	require.Equal(t, http.StatusConflict, recApply.Code)

	// Phase 2: after ApplyStatic finishes and while receiver Prepare is blocked, V1 must stay fenced.
	close(applyRelease)
	<-prepEntered
	start = time.Now()
	recPrep := httptest.NewRecorder()
	handler.ServeHTTP(recPrep, admissionRequest(t, *v1))
	require.Less(t, time.Since(start), 50*time.Millisecond)
	require.Equal(t, http.StatusConflict, recPrep.Code)

	// Phase 3: after Prepare and Commit finish, V2 is admitted with 200 OK.
	close(prepRelease)
	require.NoError(t, <-mutDone)

	v2, err := coord.Confirmed()
	require.NoError(t, err)
	require.NotNil(t, v2)
	recV2 := httptest.NewRecorder()
	handler.ServeHTTP(recV2, admissionRequest(t, *v2))
	require.Equal(t, http.StatusOK, recV2.Code)
}

func TestResolveHandlerFencedWhenReceiverFailsAfterNftApplyStatic(t *testing.T) {
	s, m, transport, coord, _ := contentionTestFixture(t, 0)
	v1, err := coord.Confirmed()
	require.NoError(t, err)
	require.NotNil(t, v1)

	s.nft = &contentionMockNft{}

	prepEntered := make(chan struct{})
	prepRelease := make(chan struct{})
	transport.mu.Lock()
	transport.prepareEnter = prepEntered
	transport.prepareRelease = prepRelease
	transport.mu.Unlock()

	nextPolicy := &policy.NetworkPolicy{
		DefaultAction: policy.ActionDeny,
		Egress: []policy.EgressRule{
			{Action: policy.ActionAllow, Target: "api.example.com"},
		},
	}

	ctx, cancel := context.WithCancel(mutationContext(t))
	defer cancel()

	mutDone := make(chan error, 1)
	go func() {
		s.mu.Lock()
		m.mu.Lock()
		_, pErr := s.applyRevisionPolicyLocked(ctx, m, effectivePolicyInputs{user: nextPolicy}, false)
		m.mu.Unlock()
		s.mu.Unlock()
		mutDone <- pErr
	}()

	<-prepEntered
	handler := credentialvault.NewResolveHandler(s.resolveVaultAccess)
	recDuring := httptest.NewRecorder()
	handler.ServeHTTP(recDuring, admissionRequest(t, *v1))
	require.Equal(t, http.StatusConflict, recDuring.Code)

	// Fail receiver publication after nft.ApplyStatic already committed.
	cancel()
	close(prepRelease)
	require.Error(t, <-mutDone)

	recAfter := httptest.NewRecorder()
	handler.ServeHTTP(recAfter, admissionRequest(t, *v1))
	require.Equal(t, http.StatusConflict, recAfter.Code)
}

func TestResolveHandlerRestoresV1AfterNftApplyUnchangedFailure(t *testing.T) {
	s, m, _, coord, _ := contentionTestFixture(t, 0)
	v1, err := coord.Confirmed()
	require.NoError(t, err)
	require.NotNil(t, v1)

	s.nft = &contentionMockNft{
		applyErr: &nftables.ApplyError{
			Effect: nftables.ApplyUnchanged,
			Err:    errors.New("nft unchanged"),
		},
	}

	nextPolicy := &policy.NetworkPolicy{
		DefaultAction: policy.ActionDeny,
		Egress: []policy.EgressRule{
			{Action: policy.ActionAllow, Target: "api.example.com"},
		},
	}

	s.mu.Lock()
	m.mu.Lock()
	_, pErr := s.applyRevisionPolicyLocked(mutationContext(t), m, effectivePolicyInputs{user: nextPolicy}, false)
	m.mu.Unlock()
	s.mu.Unlock()
	require.Error(t, pErr)
	require.False(t, s.revisionRecoveryRequired.Load())

	handler := credentialvault.NewResolveHandler(s.resolveVaultAccess)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, admissionRequest(t, *v1))
	require.Equal(t, http.StatusOK, rec.Code)
}
