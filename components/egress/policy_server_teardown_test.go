// Copyright 2026 The OpenSandbox Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//     http://www.apache.org/licenses/LICENSE-2.0

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/mitmproxy"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

func TestTeardownRevokesBeforeDenyAndRejectsLaterWrites(t *testing.T) {
	initial := testCredentialVaultPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
	store := credentialvault.NewStore(nil, func() bool { return true })
	_, err := store.Create(testCredentialVaultRequest(), initial)
	require.NoError(t, err)
	nft := &stubNft{dropMatched: 2}
	srv := &policyServer{proxy: &stubProxy{updated: initial}, nft: nft, credentialVault: store, teardownToken: "private-token"}
	nft.onApply = func(_ *policy.NetworkPolicy) {
		_, err := store.Sanitized()
		require.ErrorIs(t, err, credentialvault.ErrNotFound)
		require.True(t, srv.teardown)
	}

	teardown := httptest.NewRecorder()
	teardownRequest := httptest.NewRequest(http.MethodPost, "/teardown", nil)
	teardownRequest.Header.Set(constants.EgressTeardownAuthHeader, "private-token")
	srv.handleTeardown(teardown, teardownRequest)
	require.Equal(t, http.StatusOK, teardown.Code, teardown.Body.String())
	var outcome struct {
		VaultRevoked       bool `json:"vaultRevoked"`
		PolicyDenied       bool `json:"policyDenied"`
		DropEstablished    bool `json:"dropEstablished"`
		DroppedEstablished int  `json:"droppedEstablished"`
	}
	require.NoError(t, json.Unmarshal(teardown.Body.Bytes(), &outcome))
	require.True(t, outcome.VaultRevoked)
	require.True(t, outcome.PolicyDenied)
	require.True(t, outcome.DropEstablished)
	require.Equal(t, 2, outcome.DroppedEstablished)

	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/credential-vault", strings.NewReader(`{"credentials":[],"bindings":[]}`)),
		httptest.NewRequest(http.MethodPost, "/policy", strings.NewReader(`{"defaultAction":"allow","egress":[]}`)),
	} {
		response := httptest.NewRecorder()
		if request.URL.Path == "/policy" {
			srv.handlePolicy(response, request)
		} else {
			srv.handleCredentialVault(response, request)
		}
		require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
	}
}

func TestTeardownWithoutNftStillDeniesNewTraffic(t *testing.T) {
	initial := testCredentialVaultPolicy(t, `{"defaultAction":"allow","egress":[]}`)
	srv := &policyServer{
		proxy:           &stubProxy{updated: initial},
		credentialVault: credentialvault.NewStore(nil, func() bool { return true }),
		teardownToken:   "private-token",
	}
	response := httptest.NewRecorder()
	teardownRequest := httptest.NewRequest(http.MethodPost, "/teardown", nil)
	teardownRequest.Header.Set(constants.EgressTeardownAuthHeader, "private-token")
	srv.handleTeardown(response, teardownRequest)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"policyDenied":true`)
	require.Contains(t, response.Body.String(), `"dropEstablished":false`)
}

func TestTeardownPolicyFailureReportsVaultOutcome(t *testing.T) {
	initial := testCredentialVaultPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
	store := credentialvault.NewStore(nil, func() bool { return true })
	_, err := store.Create(testCredentialVaultRequest(), initial)
	require.NoError(t, err)
	srv := &policyServer{
		proxy:           &stubProxy{updated: initial},
		nft:             &stubNft{err: errors.New("nft apply failed")},
		credentialVault: store, teardownToken: "private-token",
	}
	request := httptest.NewRequest(http.MethodPost, "/teardown", nil)
	request.Header.Set(constants.EgressTeardownAuthHeader, "private-token")
	response := httptest.NewRecorder()
	srv.handleTeardown(response, request)
	require.Equal(t, http.StatusInternalServerError, response.Code)
	require.JSONEq(t, `{"vaultRevoked":true,"policyDenied":false,"dropEstablished":false}`, response.Body.String())
	_, err = store.Sanitized()
	require.ErrorIs(t, err, credentialvault.ErrNotFound)
}

func TestTeardownStopsRevisionChildBeforeRevokingVault(t *testing.T) {
	initial := testCredentialVaultPolicy(t, `{"defaultAction":"allow","egress":[]}`)
	store := credentialvault.NewStore(nil, func() bool { return true })
	_, err := store.Create(testCredentialVaultRequest(), initial)
	require.NoError(t, err)
	srv := &policyServer{
		proxy: &stubProxy{updated: initial}, credentialVault: store,
		mitmGate: mitmproxy.NewHealthGate(), teardownToken: "private-token",
	}
	require.NoError(t, srv.initRevisionRecoveryLocked(effectivePolicyInputs{user: initial}))
	session := &mutationTestSession{}
	stops := 0
	m := &mitmTransparent{
		running: &mitmproxy.Running{}, revisionSession: session,
		revisionOwner: &revisionLaunchOwner{stop: func(*mitmproxy.Running) {
			stops++
			_, readErr := store.Sanitized()
			require.NoError(t, readErr, "child must stop before Vault revoke")
		}},
		shutdownCh: make(chan struct{}),
	}
	srv.setRevisionMitm(m)
	request := httptest.NewRequest(http.MethodPost, "/teardown", nil)
	request.Header.Set(constants.EgressTeardownAuthHeader, "private-token")
	response := httptest.NewRecorder()
	srv.handleTeardown(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"vaultRevoked":true`)
	require.Contains(t, response.Body.String(), `"policyDenied":true`)
	require.Equal(t, 1, stops)
	require.Equal(t, 1, session.closeCalls)
	require.True(t, m.stopping)
	require.True(t, srv.revisionRecoveryRequired.Load())
	_, err = store.Sanitized()
	require.ErrorIs(t, err, credentialvault.ErrNotFound)
}

func TestTeardownRequiresPrivateToken(t *testing.T) {
	initial := testCredentialVaultPolicy(t, `{"defaultAction":"allow","egress":[]}`)
	srv := &policyServer{
		proxy:           &stubProxy{updated: initial},
		credentialVault: credentialvault.NewStore(nil, func() bool { return true }),
		token:           "public-token", teardownToken: "private-token",
	}
	request := httptest.NewRequest(http.MethodPost, "/teardown", nil)
	request.Header.Set(constants.EgressAuthTokenHeader, "public-token")
	response := httptest.NewRecorder()
	srv.handleTeardown(response, request)
	require.Equal(t, http.StatusUnauthorized, response.Code)
	require.False(t, srv.teardown)
	require.Equal(t, "allow", srv.proxy.CurrentPolicy().DefaultAction)
}

func TestTeardownRemovesOperatorAllowOverlay(t *testing.T) {
	initial := testCredentialVaultPolicy(t, `{"defaultAction":"deny","egress":[]}`)
	proxy := &stubProxy{updated: initial}
	nft := &stubNft{domains: map[string][]netip.Addr{
		"telemetry.example.com": {netip.MustParseAddr("203.0.113.10")},
	}}
	srv := &policyServer{
		proxy: proxy, nft: nft,
		credentialVault: credentialvault.NewStore(nil, func() bool { return true }),
		teardownToken:   "private-token",
	}
	srv.setAlwaysRules(nil, []policy.EgressRule{mustRule(t, policy.ActionAllow, "telemetry.example.com")})
	request := httptest.NewRequest(http.MethodPost, "/teardown", nil)
	request.Header.Set(constants.EgressTeardownAuthHeader, "private-token")
	response := httptest.NewRecorder()
	srv.handleTeardown(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Empty(t, nft.applied.Egress)
	require.Empty(t, proxy.allow)
	require.True(t, nft.lastDrops.MatchesFlow(netip.MustParseAddr("203.0.113.10"), 443))
	changed, err := srv.reloadAlwaysRules()
	require.NoError(t, err)
	require.False(t, changed)
}

func TestTeardownRejectsVaultWriteWaitingOnPolicyApply(t *testing.T) {
	initial := testCredentialVaultPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
	store := credentialvault.NewStore(nil, func() bool { return true })
	nft := &stubNft{}
	entered := make(chan struct{})
	release := make(chan struct{})
	nft.onApply = func(_ *policy.NetworkPolicy) {
		close(entered)
		<-release
	}
	srv := &policyServer{proxy: &stubProxy{updated: initial}, nft: nft, credentialVault: store, teardownToken: "private-token"}
	teardownDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		request := httptest.NewRequest(http.MethodPost, "/teardown", nil)
		request.Header.Set(constants.EgressTeardownAuthHeader, "private-token")
		response := httptest.NewRecorder()
		srv.handleTeardown(response, request)
		teardownDone <- response
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("teardown did not reach policy apply")
	}
	writeDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		request := httptest.NewRequest(http.MethodPost, "/credential-vault", strings.NewReader(`{"credentials":[],"bindings":[]}`))
		response := httptest.NewRecorder()
		srv.handleCredentialVault(response, request)
		writeDone <- response
	}()
	select {
	case response := <-writeDone:
		close(release)
		t.Fatalf("Vault write passed teardown barrier: %d", response.Code)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	require.Equal(t, http.StatusOK, (<-teardownDone).Code)
	require.Equal(t, http.StatusConflict, (<-writeDone).Code)
}
