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
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

// The probe's matchDomain mirrors the sidecar evaluator. Every case asserts
// the expected verdict twice: against the real pkg/policy Evaluate, and
// against the probe, so the diagnostic tool can never drift from enforcement.
func TestMatchDomainAgreesWithEvaluator(t *testing.T) {
	cases := []struct {
		name   string
		policy string
		query  string
		want   string
	}{
		{"default deny, dotted exact allow", `{"defaultAction":"deny","egress":[{"action":"allow","target":"pypi.org."}]}`, "pypi.org.", "allow"},
		{"same rule, query without dot", `{"defaultAction":"deny","egress":[{"action":"allow","target":"pypi.org."}]}`, "pypi.org", "allow"},
		{"default deny, dotted wildcard allow", `{"defaultAction":"deny","egress":[{"action":"allow","target":"*.github.com."}]}`, "api.github.com", "allow"},
		{"dotted wildcard still denies apex", `{"defaultAction":"deny","egress":[{"action":"allow","target":"*.github.com."}]}`, "github.com.", "deny"},
		{"default allow, dotted exact deny", `{"defaultAction":"allow","egress":[{"action":"deny","target":"pypi.org."}]}`, "pypi.org", "deny"},
		{"default allow, dotted wildcard deny", `{"defaultAction":"allow","egress":[{"action":"deny","target":"*.github.com."}]}`, "api.github.com.", "deny"},
		{"first match, dotted rule first", `{"defaultAction":"deny","egress":[{"action":"allow","target":"api.example.com."},{"action":"deny","target":"api.example.com"}]}`, "api.example.com", "allow"},
		{"first match, plain rule first", `{"defaultAction":"deny","egress":[{"action":"deny","target":"api.example.com"},{"action":"allow","target":"api.example.com."}]}`, "api.example.com.", "deny"},
		{"IP and CIDR targets skipped", `{"defaultAction":"deny","egress":[{"action":"allow","target":"10.0.0.0/8"},{"action":"allow","target":"1.2.3.4"},{"action":"allow","target":"pypi.org"}]}`, "pypi.org.", "allow"},
		{"plain IP literal is still skipped", `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.4"}]}`, "1.2.3.4.", "deny"},
		{"numeric non-TLD domain with trailing dot", `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.example.com."}]}`, "1.2.3.example.com", "allow"},
		{"unmatched query falls to defaultAction", `{"defaultAction":"deny","egress":[{"action":"allow","target":"pypi.org."}]}`, "example.com", "deny"},
		{"Unicode target, A-label query", `{"defaultAction":"deny","egress":[{"action":"allow","target":"bücher.example"}]}`, "xn--bcher-kva.example", "allow"},
		{"A-label target, Unicode query", `{"defaultAction":"deny","egress":[{"action":"allow","target":"xn--bcher-kva.example"}]}`, "BÜCHER.example.", "allow"},
		{"Unicode wildcard target, A-label query", `{"defaultAction":"allow","egress":[{"action":"deny","target":"*.bücher.example"}]}`, "api.xn--bcher-kva.example", "deny"},
	}

	for _, malformed := range []string{
		`{"defaultAction":"allow","egress":[{"action":"deny","target":"1.2.3.4."}]}`,
		`{"defaultAction":"deny","egress":[{"action":"allow","target":"10.0.0.0/8."}]}`,
	} {
		_, err := policy.ParsePolicy(malformed)
		require.Errorf(t, err, "malformed dotted IP/CIDR %s must be rejected by ParsePolicy", malformed)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			evaluated, err := policy.ParsePolicy(tc.policy)
			require.NoError(t, err)
			want := evaluated.Evaluate(tc.query)
			require.Equalf(t, tc.want, want, "evaluator verdict for query=%s", tc.query)

			var probe NetworkPolicy
			require.NoError(t, json.Unmarshal([]byte(tc.policy), &probe))
			action, _ := probe.matchDomain(tc.query)
			require.Equalf(t, tc.want, orDeny(action),
				"probe verdict must agree with the evaluator for query=%s", tc.query)
		})
	}
}

// matchIP follows the nft chain: port-scoped denies, then the deny sets, then
// port-scoped allows, then the allow sets. Port 0 stands for a set element,
// which only plain (portless) rules produce.
func TestMatchIPFollowsNftPrecedence(t *testing.T) {
	cases := []struct {
		name       string
		policy     string
		ip         string
		port       int
		wantAction string
		wantTarget string
	}{
		{"port-scoped deny leaves other ports", `{"defaultAction":"allow","egress":[{"action":"deny","target":"1.2.3.4","ports":[22]}]}`, "1.2.3.4", 443, "", ""},
		{"port-scoped deny on its port", `{"defaultAction":"allow","egress":[{"action":"deny","target":"1.2.3.4","ports":[22]}]}`, "1.2.3.4", 22, "deny", "1.2.3.4 ports [22]"},
		{"set element skips port-scoped rules", `{"defaultAction":"deny","egress":[{"action":"deny","target":"1.2.3.4","ports":[22]},{"action":"allow","target":"1.2.3.4"}]}`, "1.2.3.4", 0, "allow", "1.2.3.4"},
		{"deny wins over an earlier allow", `{"defaultAction":"deny","egress":[{"action":"allow","target":"10.0.0.0/8"},{"action":"deny","target":"10.1.2.3"}]}`, "10.1.2.3", 0, "deny", "10.1.2.3"},
		{"port-scoped deny wins over a plain allow", `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.4"},{"action":"deny","target":"1.2.3.0/24","ports":[443]}]}`, "1.2.3.4", 443, "deny", "1.2.3.0/24 ports [443]"},
		{"plain deny wins over a port-scoped allow", `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.4","ports":[443]},{"action":"deny","target":"1.2.3.0/24"}]}`, "1.2.3.4", 443, "deny", "1.2.3.0/24"},
		{"port-scoped IPv6 deny on its port", `{"defaultAction":"allow","egress":[{"action":"deny","target":"2001:db8::/32","ports":[22]}]}`, "2001:db8::1", 22, "deny", "2001:db8::/32 ports [22]"},
		{"IPv4-mapped flow matches an IPv4 port-scoped rule", `{"defaultAction":"allow","egress":[{"action":"deny","target":"1.2.3.0/24","ports":[22]}]}`, "::ffff:1.2.3.4", 22, "deny", "1.2.3.0/24 ports [22]"},
		{"port-only rule covers every destination", `{"defaultAction":"deny","egress":[{"action":"allow","ports":[443]}]}`, "8.8.8.8", 443, "allow", "any ports [443]"},
		{"no static rule", `{"defaultAction":"deny","egress":[{"action":"allow","target":"pypi.org"}]}`, "1.2.3.4", 443, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := policy.ParsePolicy(tc.policy)
			require.NoError(t, err, "the case must be a policy the sidecar accepts")
			var probe NetworkPolicy
			require.NoError(t, json.Unmarshal([]byte(tc.policy), &probe))
			action, target := probe.matchIP(netip.MustParseAddr(tc.ip), tc.port)
			require.Equal(t, tc.wantAction, action)
			require.Equal(t, tc.wantTarget, target)
		})
	}
}

func TestMatchSetElementNamesTheRuleBehindTheSet(t *testing.T) {
	cases := []struct {
		name       string
		policy     string
		set        string
		ip         string
		wantAction string
		wantTarget string
	}{
		{"allow element under a broader deny", `{"defaultAction":"deny","egress":[{"action":"allow","target":"10.1.2.3"},{"action":"deny","target":"10.0.0.0/8"}]}`, "allow_v4", "10.1.2.3", "allow", "10.1.2.3"},
		{"deny element under a broader allow", `{"defaultAction":"deny","egress":[{"action":"allow","target":"10.0.0.0/8"},{"action":"deny","target":"10.1.2.3"}]}`, "deny_v6", "::ffff:10.1.2.3", "deny", "10.1.2.3"},
		{"allow element the policy no longer explains", `{"defaultAction":"deny","egress":[{"action":"deny","target":"10.0.0.0/8"}]}`, "allow_v4", "10.1.2.3", "", ""},
		{"DNS-learned lease shadowed by a static deny", `{"defaultAction":"deny","egress":[{"action":"allow","target":"pypi.org"},{"action":"deny","target":"10.0.0.0/8"}]}`, "dyn_allow_v4", "10.1.2.3", "deny", "10.0.0.0/8"},
		{"DNS-learned lease without a static rule", `{"defaultAction":"deny","egress":[{"action":"allow","target":"pypi.org"}]}`, "dyn_allow_v4", "10.1.2.3", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := policy.ParsePolicy(tc.policy)
			require.NoError(t, err, "the case must be a policy the sidecar accepts")
			var probe NetworkPolicy
			require.NoError(t, json.Unmarshal([]byte(tc.policy), &probe))
			action, target := probe.matchSetElement(tc.set, netip.MustParseAddr(tc.ip))
			require.Equal(t, tc.wantAction, action)
			require.Equal(t, tc.wantTarget, target)
		})
	}
}

func TestMatchDomainReportsNormalizedTarget(t *testing.T) {
	var probe NetworkPolicy
	require.NoError(t, json.Unmarshal([]byte(`{"defaultAction":"deny","egress":[{"action":"allow","target":"pypi.org."}]}`), &probe))
	action, matched := probe.matchDomain("pypi.org")
	require.Equal(t, "allow", action)
	require.Equal(t, "pypi.org", matched, "the matched pattern is reported normalized, without the trailing dot")
}

func TestMatchDomainNilPolicyDenies(t *testing.T) {
	action, matched := (*NetworkPolicy)(nil).matchDomain("pypi.org")
	require.Equal(t, "deny", action)
	require.Equal(t, "policy API unavailable", matched)
	require.Equal(t, "", (*NetworkPolicy)(nil).fingerprint())
	require.NotEqual(t, (&NetworkPolicy{DefaultAction: "allow"}).fingerprint(), (&NetworkPolicy{DefaultAction: "deny"}).fingerprint())
}

func TestFlowWatcherIgnoresSynSentAndMitmListener(t *testing.T) {
	proc := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "net"), 0o755))
	tcpPath := filepath.Join(proc, "net", "tcp")
	// 0100007F:46A1 = 127.0.0.1:18081 (transparent mitmdump listener), 020011AC:C350 = 172.17.0.2:50000
	// 020011AC:C351 = 172.17.0.2:50001 -> 01010101:01BB = 1.1.1.1:443
	require.NoError(t, os.WriteFile(tcpPath, []byte(
		"  sl  local_address rem_address   st tx_queue rx_queue\n"+
			"   0: 0100007F:46A1 020011AC:C350 01 00000000:00000000\n"+
			"   1: 020011AC:C351 01010101:01BB 02 00000000:00000000\n",
	), 0o600))
	fw := newFlowWatcher(proc)
	est, closed, err := fw.poll()
	require.NoError(t, err)
	require.Empty(t, est)
	require.Empty(t, closed)

	// SYN_SENT timing out must not emit a phantom closed event.
	require.NoError(t, os.WriteFile(tcpPath, []byte("  sl  local_address rem_address   st\n"), 0o600))
	est, closed, err = fw.poll()
	require.NoError(t, err)
	require.Empty(t, est)
	require.Empty(t, closed)

	// Established connection superimposed with a concurrent SYN_SENT to same remote must stay established.
	require.NoError(t, os.WriteFile(tcpPath, []byte(
		"  sl  local_address rem_address   st\n"+
			"   0: 020011AC:C351 01010101:01BB 01\n"+
			"   1: 020011AC:C352 01010101:01BB 02\n",
	), 0o600))
	est, closed, err = fw.poll()
	require.NoError(t, err)
	require.Equal(t, []flowKey{{IP: "1.1.1.1", Port: "443"}}, est)
	require.Empty(t, closed)
}
