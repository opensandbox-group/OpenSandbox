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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

type closedDNSTestProxy struct {
	stubProxy
	resolvedHost string
	resolvedPort int
	err          error
}

func (p *closedDNSTestProxy) ResolveClosedDomain(_ context.Context, host string, port int) (string, error) {
	p.resolvedHost = host
	p.resolvedPort = port
	if p.err != nil {
		return "", p.err
	}
	return "203.0.113.7", nil
}

func TestClosedDNSRequiresSupportedRuntime(t *testing.T) {
	pol, err := policy.ParsePolicy(`{"dnsMode":"closed","defaultAction":"deny"}`)
	require.NoError(t, err)
	t.Setenv(constants.EnvMitmproxyTransparent, "false")
	require.ErrorContains(t, validateClosedDNSPolicy(pol, constants.PolicyDnsNft), "transparent mitmproxy")
	t.Setenv(constants.EnvMitmproxyTransparent, "true")
	require.ErrorContains(t, validateClosedDNSPolicy(pol, constants.PolicyDnsOnly), "dns+nft")
	require.NoError(t, validateClosedDNSPolicy(pol, constants.PolicyDnsNft))
	t.Setenv(constants.EnvNameserverExempt, "1.1.1.1")
	require.ErrorContains(t, validateClosedDNSPolicy(pol, constants.PolicyDnsNft), constants.EnvNameserverExempt)
}

func TestClosedDNSPrivateResolverRejectsInvalidAndDeniedRequests(t *testing.T) {
	closed, err := policy.ParsePolicy(`{"dnsMode":"closed","defaultAction":"deny"}`)
	require.NoError(t, err)
	proxy := &closedDNSTestProxy{stubProxy: stubProxy{updated: closed}}
	srv := &policyServer{proxy: proxy}
	for _, tc := range []struct {
		body   string
		status int
	}{
		{`{"host":"free.example.com"}`, http.StatusBadRequest},
		{`{"host":"free.example.com","port":443}`, http.StatusOK},
		{`{"host":"free.example.com","port":0}`, http.StatusBadRequest},
		{`{"host":"free.example.com","port":65536}`, http.StatusBadRequest},
		{`{"host":1}`, http.StatusBadRequest},
		{`{"host":"free.example.com","extra":true}`, http.StatusBadRequest},
		{`{"host":"free.example.com"}{}`, http.StatusBadRequest},
	} {
		w := httptest.NewRecorder()
		srv.handleClosedDNSResolve(w, httptest.NewRequest(http.MethodPost, "/dns/_resolve", strings.NewReader(tc.body)))
		require.Equal(t, tc.status, w.Code, tc.body)
	}
	require.Equal(t, "free.example.com", proxy.resolvedHost)
	require.Equal(t, 443, proxy.resolvedPort)
	proxy.err = errors.New("denied")
	w := httptest.NewRecorder()
	srv.handleClosedDNSResolve(w, httptest.NewRequest(http.MethodPost, "/dns/_resolve", strings.NewReader(`{"host":"blocked.example.com","port":443}`)))
	require.Equal(t, http.StatusForbidden, w.Code)
}

func TestClosedDNSPrivateResolverPreservesForwardMode(t *testing.T) {
	forward, err := policy.ParsePolicy(`{"dnsMode":"forward","defaultAction":"deny"}`)
	require.NoError(t, err)
	proxy := &closedDNSTestProxy{stubProxy: stubProxy{updated: forward}}
	srv := &policyServer{proxy: proxy}
	w := httptest.NewRecorder()
	srv.handleClosedDNSResolve(w, httptest.NewRequest(http.MethodPost, "/dns/_resolve", strings.NewReader(`{"host":"","port":443}`)))
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"mode":"forward"}`, w.Body.String())
	require.Empty(t, proxy.resolvedHost, "forward mode must not call the closed resolver")
}

func TestClosedDNSModeSurvivesPolicyPatchAndDelete(t *testing.T) {
	t.Setenv(constants.EnvMitmproxyTransparent, "true")
	initial, err := policy.ParsePolicy(`{"dnsMode":"closed","defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	proxy := &stubProxy{updated: initial}
	srv := &policyServer{proxy: proxy, nft: &stubNft{}, enforcementMode: constants.PolicyDnsNft}
	patch := httptest.NewRequest(http.MethodPatch, "/policy", strings.NewReader(`[{"action":"deny","target":"blocked.example.com"}]`))
	w := httptest.NewRecorder()
	srv.handlePolicy(w, patch)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, policy.DNSModeClosed, proxy.updated.DNSMode)
	remove := httptest.NewRequest(http.MethodDelete, "/policy", strings.NewReader(`["blocked.example.com"]`))
	w = httptest.NewRecorder()
	srv.handlePolicy(w, remove)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, policy.DNSModeClosed, proxy.updated.DNSMode)
}
