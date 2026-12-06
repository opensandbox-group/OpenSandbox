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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

func verdictTestServer(t *testing.T, userPolicy string, alwaysDeny, alwaysAllow []policy.EgressRule) *policyServer {
	t.Helper()
	user, err := policy.ParsePolicy(userPolicy)
	require.NoError(t, err)
	srv := &policyServer{proxy: &stubProxy{updated: user}, enforcementMode: "dns+nft"}
	srv.setAlwaysRules(alwaysDeny, alwaysAllow)
	return srv
}

// verdictRequest issues GET /policy/verdict from loopback. host may repeat.
func verdictRequest(t *testing.T, srv *policyServer, ip string, port int, hosts ...string) (int, policyVerdictResponse) {
	t.Helper()
	values := url.Values{"port": []string{strconv.Itoa(port)}}
	if ip != "" {
		values.Set("ip", ip)
	}
	for _, host := range hosts {
		values.Add("host", host)
	}
	req := httptest.NewRequest(http.MethodGet, "/policy/verdict?"+values.Encode(), nil)
	req.RemoteAddr = "127.0.0.1:50321"
	if srv.token != "" {
		req.Header.Set(constants.EgressAuthTokenHeader, srv.token)
	}
	w := httptest.NewRecorder()
	srv.handlePolicyVerdict(w, req)
	var resp policyVerdictResponse
	if w.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	}
	return w.Code, resp
}

func requireVerdict(t *testing.T, srv *policyServer, want, ip string, port int, hosts ...string) policyVerdictResponse {
	t.Helper()
	code, resp := verdictRequest(t, srv, ip, port, hosts...)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, want, resp.Action, "reason: %s", resp.Reason)
	return resp
}

func TestPolicyVerdict_RequiresAuth(t *testing.T) {
	srv := verdictTestServer(t, `{"defaultAction":"allow"}`, nil, nil)
	srv.token = "secret-token"

	req := httptest.NewRequest(http.MethodGet, "/policy/verdict?ip=203.0.113.9&port=443", nil)
	req.RemoteAddr = "127.0.0.1:50321"
	w := httptest.NewRecorder()
	srv.handlePolicyVerdict(w, req)
	require.Equal(t, http.StatusUnauthorized, w.Code)

	requireVerdict(t, srv, policy.ActionAllow, "203.0.113.9", 443)
}

func TestPolicyVerdict_LoopbackOnly(t *testing.T) {
	srv := verdictTestServer(t, `{"defaultAction":"allow"}`, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/policy/verdict?ip=203.0.113.9&port=443", nil)
	req.RemoteAddr = "192.0.2.50:50321"
	w := httptest.NewRecorder()
	srv.handlePolicyVerdict(w, req)
	require.Equal(t, http.StatusForbidden, w.Code)
}

func TestPolicyVerdict_MethodAndParamValidation(t *testing.T) {
	srv := verdictTestServer(t, `{"defaultAction":"allow"}`, nil, nil)
	for _, tc := range []struct {
		name   string
		method string
		query  string
		want   int
	}{
		{"post", http.MethodPost, "ip=203.0.113.9&port=443", http.StatusMethodNotAllowed},
		{"missing port", http.MethodGet, "ip=203.0.113.9", http.StatusBadRequest},
		{"port zero", http.MethodGet, "ip=203.0.113.9&port=0", http.StatusBadRequest},
		{"port overflow", http.MethodGet, "ip=203.0.113.9&port=65536", http.StatusBadRequest},
		{"bad ip", http.MethodGet, "ip=not-an-ip&port=443", http.StatusBadRequest},
		{"no identity", http.MethodGet, "port=443", http.StatusBadRequest},
		{"ip-literal host", http.MethodGet, "host=203.0.113.9&port=443", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/policy/verdict?"+tc.query, nil)
			req.RemoteAddr = "127.0.0.1:50321"
			w := httptest.NewRecorder()
			srv.handlePolicyVerdict(w, req)
			require.Equal(t, tc.want, w.Code, w.Body.String())
		})
	}
}

func TestPolicyVerdict_DefaultAction(t *testing.T) {
	deny := verdictTestServer(t, `{"defaultAction":"deny"}`, nil, nil)
	resp := requireVerdict(t, deny, policy.ActionDeny, "203.0.113.9", 443)
	require.Contains(t, resp.Reason, "defaultAction")

	allow := verdictTestServer(t, `{"defaultAction":"allow"}`, nil, nil)
	requireVerdict(t, allow, policy.ActionAllow, "203.0.113.9", 443)
}

func TestPolicyVerdict_IPRulesDenyWinsOverAllow(t *testing.T) {
	srv := verdictTestServer(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"10.0.0.0/8"},
		{"action":"deny","target":"10.1.2.3"}
	]}`, nil, nil)
	requireVerdict(t, srv, policy.ActionAllow, "10.9.9.9", 443)
	requireVerdict(t, srv, policy.ActionDeny, "10.1.2.3", 443)
	// IPv4-mapped dial addresses meet the v4 rules (Unmap parity).
	requireVerdict(t, srv, policy.ActionDeny, "::ffff:10.1.2.3", 443)
}

func TestPolicyVerdict_PortScopedRules(t *testing.T) {
	srv := verdictTestServer(t, `{"defaultAction":"allow","egress":[
		{"action":"deny","target":"203.0.113.9","ports":[443]}
	]}`, nil, nil)
	requireVerdict(t, srv, policy.ActionDeny, "203.0.113.9", 443)
	requireVerdict(t, srv, policy.ActionAllow, "203.0.113.9", 8443)

	portOnly := verdictTestServer(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","ports":[443]}
	]}`, nil, nil)
	requireVerdict(t, portOnly, policy.ActionAllow, "203.0.113.9", 443)
	requireVerdict(t, portOnly, policy.ActionDeny, "203.0.113.9", 80)
}

func TestPolicyVerdict_OverlayAlwaysDenyWinsOverUserAllow(t *testing.T) {
	srv := verdictTestServer(t,
		`{"defaultAction":"deny","egress":[{"action":"allow","target":"198.51.100.7"}]}`,
		[]policy.EgressRule{mustRule(t, policy.ActionDeny, "198.51.100.7")}, nil)
	requireVerdict(t, srv, policy.ActionDeny, "198.51.100.7", 443)
}

func TestPolicyVerdict_OverlayAlwaysDenyDomainWinsOverAlwaysAllow(t *testing.T) {
	srv := verdictTestServer(t, `{"defaultAction":"deny"}`,
		[]policy.EgressRule{mustRule(t, policy.ActionDeny, "bad.example.com")},
		[]policy.EgressRule{mustRule(t, policy.ActionAllow, "bad.example.com")})
	srv.domainLeaseActive = func(string, netip.Addr) bool {
		t.Fatal("a deny verdict must never consult the lease state")
		return false
	}
	resp := requireVerdict(t, srv, policy.ActionDeny, "203.0.113.9", 443, "bad.example.com")
	require.Contains(t, resp.Reason, "bad.example.com")
}

func TestPolicyVerdict_OverlayAlwaysAllowDomainBeatsUserDeny(t *testing.T) {
	srv := verdictTestServer(t,
		`{"defaultAction":"deny","egress":[{"action":"deny","target":"good.example.com"}]}`,
		nil,
		[]policy.EgressRule{mustRule(t, policy.ActionAllow, "good.example.com")})
	// The overlay allow is still a domain allow: binding applies to it too.
	srv.domainLeaseActive = func(domain string, addr netip.Addr) bool {
		return domain == "good.example.com" && addr == netip.MustParseAddr("198.51.100.7")
	}
	requireVerdict(t, srv, policy.ActionAllow, "198.51.100.7", 443, "good.example.com")
	requireVerdict(t, srv, policy.ActionDeny, "203.0.113.9", 443, "good.example.com")
}

func TestPolicyVerdict_OverlayPortFloorDeniesAllowedDestination(t *testing.T) {
	srv := verdictTestServer(t,
		`{"defaultAction":"deny","egress":[{"action":"allow","target":"198.51.100.7"}]}`,
		[]policy.EgressRule{policy.NewPortFloorDenyRule([]policy.PortRange{{Lo: 1, Hi: 442}, {Lo: 444, Hi: 65535}})},
		nil)
	requireVerdict(t, srv, policy.ActionAllow, "198.51.100.7", 443)
	requireVerdict(t, srv, policy.ActionDeny, "198.51.100.7", 8443)
}

func TestPolicyVerdict_DomainAllowBindsToLease(t *testing.T) {
	srv := verdictTestServer(t,
		`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`,
		nil, nil)
	leased := netip.MustParseAddr("198.51.100.7")
	var asked []string
	srv.domainLeaseActive = func(domain string, addr netip.Addr) bool {
		asked = append(asked, domain)
		return domain == "api.example.com" && addr == leased
	}

	// The DNS proxy really handed out 198.51.100.7 for api.example.com.
	requireVerdict(t, srv, policy.ActionAllow, "198.51.100.7", 443, "api.example.com")
	require.Equal(t, []string{"api.example.com"}, asked)

	// A spoofed SNI on an arbitrary destination must not ride the allow.
	resp := requireVerdict(t, srv, policy.ActionDeny, "203.0.113.9", 443, "api.example.com")
	require.Contains(t, resp.Reason, "no active DNS lease")

	// The wildcard apex is not covered (matchesDomain parity).
	requireVerdict(t, srv, policy.ActionDeny, "198.51.100.7", 443, "example.com")
}

func TestPolicyVerdict_DomainAllowFailsClosedWithoutLeaseSource(t *testing.T) {
	srv := verdictTestServer(t,
		`{"defaultAction":"deny","egress":[{"action":"allow","target":"api.example.com"}]}`,
		nil, nil)
	require.Nil(t, srv.domainLeaseActive)
	resp := requireVerdict(t, srv, policy.ActionDeny, "198.51.100.7", 443, "api.example.com")
	require.Contains(t, resp.Reason, "no DNS lease bookkeeping")
}

func TestPolicyVerdict_IPAllowNeedsNoBinding(t *testing.T) {
	srv := verdictTestServer(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"203.0.113.9"},
		{"action":"allow","target":"api.example.com"}
	]}`, nil, nil)
	srv.domainLeaseActive = func(string, netip.Addr) bool {
		t.Fatal("an IP-rule allow must not consult the lease state")
		return false
	}
	requireVerdict(t, srv, policy.ActionAllow, "203.0.113.9", 443, "api.example.com")
}

func TestPolicyVerdict_DefaultAllowNeedsNoBinding(t *testing.T) {
	// A default-allow chain passes unmatched destinations anyway and the nft
	// manager tracks no leases for it; binding must not be required.
	srv := verdictTestServer(t,
		`{"defaultAction":"allow","egress":[{"action":"allow","target":"api.example.com"}]}`,
		nil, nil)
	require.Nil(t, srv.domainLeaseActive)
	requireVerdict(t, srv, policy.ActionAllow, "203.0.113.9", 443, "api.example.com")
}

func TestPolicyVerdict_HostnameDialNeedsNoBinding(t *testing.T) {
	// A hostname dial resolves through the egress DNS proxy, which evaluates
	// the same policy; there is no original IP to bind yet.
	srv := verdictTestServer(t,
		`{"defaultAction":"deny","egress":[{"action":"allow","target":"api.example.com"}]}`,
		nil, nil)
	requireVerdict(t, srv, policy.ActionAllow, "", 443, "api.example.com")
	requireVerdict(t, srv, policy.ActionDeny, "", 443, "other.example.com")
}

func TestPolicyVerdict_AnyDeniedIdentityRefuses(t *testing.T) {
	srv := verdictTestServer(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"sni.example.com"},
		{"action":"deny","target":"blocked.example.com"}
	]}`, nil, nil)
	srv.domainLeaseActive = func(string, netip.Addr) bool { return true }
	// SNI allowed but the recorded HTTP Host is denied: the dial is refused.
	requireVerdict(t, srv, policy.ActionDeny, "198.51.100.7", 443, "sni.example.com", "blocked.example.com")
	requireVerdict(t, srv, policy.ActionAllow, "198.51.100.7", 443, "sni.example.com")
}

func TestPolicyVerdict_TracksRuntimePolicyUpdates(t *testing.T) {
	srv := verdictTestServer(t, `{"defaultAction":"deny"}`, nil, nil)
	requireVerdict(t, srv, policy.ActionDeny, "198.51.100.7", 443)

	updated, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"198.51.100.7"}]}`)
	require.NoError(t, err)
	srv.proxy.UpdatePolicy(updated)
	requireVerdict(t, srv, policy.ActionAllow, "198.51.100.7", 443)
}

// answersStubProxy is a stubProxy that also exposes the dnsproxy recent-answer
// seam (EnableRecentAnswers/RecentAnswerActive), as *dnsproxy.Proxy does.
type answersStubProxy struct {
	stubProxy
	enabled int
	answers map[string][]netip.Addr
}

func (s *answersStubProxy) EnableRecentAnswers() { s.enabled++ }

func (s *answersStubProxy) RecentAnswerActive(domain string, addr netip.Addr) bool {
	for _, a := range s.answers[domain] {
		if a == addr {
			return true
		}
	}
	return false
}

// Under mode="dns" there is no nft manager and therefore no DNS-lease
// bookkeeping; startPolicyServer must bind domain-rule allows to the egress
// DNS proxy's own answer records instead of failing every such verdict.
func TestStartPolicyServer_DNSModeBindsDomainAllowsToProxyAnswers(t *testing.T) {
	t.Setenv(constants.EnvMitmproxyTransparent, "false")
	user, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"api.example.com"}]}`)
	require.NoError(t, err)
	answered := netip.MustParseAddr("198.51.100.7")
	proxy := &answersStubProxy{
		stubProxy: stubProxy{updated: user},
		answers:   map[string][]netip.Addr{"api.example.com": {answered}},
	}

	srv, handler, err := startPolicyServer(proxy, nil, "dns", "127.0.0.1:0", "", nil, "", nil, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.Background())) })
	require.Equal(t, 1, proxy.enabled, "dns mode must enable the proxy's answer bookkeeping")
	require.NotNil(t, handler.domainLeaseActive)

	// A dialed IP the proxy really answered for the allowed name passes.
	requireVerdict(t, handler, policy.ActionAllow, "198.51.100.7", 443, "api.example.com")
	// One it never answered stays denied (fail closed), SNI notwithstanding.
	resp := requireVerdict(t, handler, policy.ActionDeny, "203.0.113.9", 443, "api.example.com")
	require.Contains(t, resp.Reason, "no active DNS lease")
}

// leaseStubNft is a stubNft that, like nftables.Manager, has DNS-lease
// bookkeeping of its own.
type leaseStubNft struct {
	stubNft
	leases map[string][]netip.Addr
}

func (s *leaseStubNft) DomainLeaseActive(domain string, addr netip.Addr) bool {
	for _, a := range s.leases[domain] {
		if a == addr {
			return true
		}
	}
	return false
}

// Under dns+nft the nft manager's lease state keeps authority: the proxy's
// recent-answer bookkeeping stays disabled and is never consulted.
func TestStartPolicyServer_DNSNftPathStillBindsToNftLeases(t *testing.T) {
	t.Setenv(constants.EnvMitmproxyTransparent, "false")
	user, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"api.example.com"}]}`)
	require.NoError(t, err)
	leased := netip.MustParseAddr("198.51.100.7")
	proxyOnly := netip.MustParseAddr("203.0.113.9")
	proxy := &answersStubProxy{
		stubProxy: stubProxy{updated: user},
		answers:   map[string][]netip.Addr{"api.example.com": {proxyOnly}},
	}
	nft := &leaseStubNft{leases: map[string][]netip.Addr{"api.example.com": {leased}}}

	srv, handler, err := startPolicyServer(proxy, nft, "dns+nft", "127.0.0.1:0", "", nil, "", nil, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.Background())) })
	require.Zero(t, proxy.enabled, "dns+nft must not enable the proxy fallback")

	requireVerdict(t, handler, policy.ActionAllow, "198.51.100.7", 443, "api.example.com")
	requireVerdict(t, handler, policy.ActionDeny, "203.0.113.9", 443, "api.example.com")
}
