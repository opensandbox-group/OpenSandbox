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

package policy

import (
	"encoding/json"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParsePolicy_EmptyOrNullDefaultsDeny(t *testing.T) {
	cases := []string{
		"",
		"   ",
		"null",
		"{}\n",
	}
	for _, raw := range cases {
		p, err := ParsePolicy(raw)
		require.NoErrorf(t, err, "raw %q returned error", raw)
		require.NotNilf(t, p, "raw %q expected default deny policy, got nil", raw)
		require.Equalf(t, ActionDeny, p.DefaultAction, "raw %q expected defaultAction deny", raw)
		require.Equalf(t, ActionDeny, p.Evaluate("example.com."), "raw %q expected deny evaluation", raw)
	}
}

func TestParsePolicy_DefaultActionFallback(t *testing.T) {
	p, err := ParsePolicy(`{"egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	require.NotNil(t, p, "expected policy object, got nil")
	require.Equal(t, ActionDeny, p.DefaultAction, "expected defaultAction fallback to deny")
}

func TestParsePolicy_EmptyEgressDefaultsDeny(t *testing.T) {
	p, err := ParsePolicy(`{"defaultAction":""}`)
	require.NoError(t, err)
	require.Equal(t, ActionDeny, p.DefaultAction, "expected default deny when defaultAction missing")
	require.Equal(t, ActionDeny, p.Evaluate("anything.com."), "expected evaluation deny for empty egress")
}

func TestParsePolicy_IPAndCIDRSupported(t *testing.T) {
	raw := `{
		"defaultAction":"deny",
		"egress":[
			{"action":"allow","target":"1.1.1.1"},
			{"action":"allow","target":"2.2.0.0/16"},
			{"action":"deny","target":"2001:db8::/32"},
			{"action":"deny","target":"2001:db8::1"}
		]
	}`
	p, err := ParsePolicy(raw)
	require.NoError(t, err)
	allowV4, allowV6, denyV4, denyV6 := p.StaticIPSets()
	require.Len(t, allowV4, 2, "allowV4 length mismatch")
	require.Equal(t, "1.1.1.1", allowV4[0])
	require.Equal(t, "2.2.0.0/16", allowV4[1])
	require.Len(t, denyV6, 2, "expected 2 denyV6 entries")
	require.Empty(t, allowV6, "allowV6 should be empty")
	require.Empty(t, denyV4, "denyV4 should be empty")
}

func TestParsePolicy_InvalidAction(t *testing.T) {
	_, err := ParsePolicy(`{"egress":[{"action":"foo","target":"example.com"}]}`)
	require.Error(t, err, "expected error for invalid action")
}

func TestParsePolicy_InvalidDefaultAction(t *testing.T) {
	for _, action := range []string{"alow", "permit", "drop"} {
		_, err := ParsePolicy(`{"defaultAction":"` + action + `","egress":[{"action":"deny","target":"example.com"}]}`)
		require.ErrorContains(t, err, "unsupported defaultAction", "defaultAction %q", action)
	}

	p, err := ParsePolicy(`{"defaultAction":" ALLOW ","egress":[{"action":"deny","target":"example.com"}]}`)
	require.NoError(t, err)
	require.Equal(t, ActionAllow, p.DefaultAction)
}

func TestParsePolicy_EmptyTargetError(t *testing.T) {
	_, err := ParsePolicy(`{"egress":[{"action":"allow","target":""}]}`)
	require.Error(t, err, "expected error for empty target")
}

func TestParsePolicy_PortOnlyRuleAppliesToAllDestinations(t *testing.T) {
	p, err := ParsePolicy(`{
		"defaultAction":"deny",
		"egress":[
			{"action":"deny","ports":[25]},
			{"action":"allow","ports":[443,80]}
		]
	}`)
	require.NoError(t, err, "a rule with ports and no target should parse")

	deny, allow := p.PortScopedRules()
	require.Len(t, deny, 1)
	require.Equal(t, PortScopedRule{Action: ActionDeny, Target: "", Ports: []int{25}}, deny[0])
	require.Len(t, allow, 1)
	require.Equal(t, PortScopedRule{Action: ActionAllow, Target: "", Ports: []int{443, 80}}, allow[0])

	// Port-only rules never appear in StaticIPSets: they have no IP/CIDR target.
	allowV4, allowV6, denyV4, denyV6 := p.StaticIPSets()
	require.Empty(t, allowV4)
	require.Empty(t, allowV6)
	require.Empty(t, denyV4)
	require.Empty(t, denyV6)
}

func TestParsePolicy_TargetWithPortsScopesThatTargetOnly(t *testing.T) {
	p, err := ParsePolicy(`{
		"defaultAction":"deny",
		"egress":[
			{"action":"allow","target":"10.0.0.5","ports":[22]},
			{"action":"deny","target":"2001:db8::/32","ports":[8080]},
			{"action":"allow","target":"1.1.1.1"}
		]
	}`)
	require.NoError(t, err)

	deny, allow := p.PortScopedRules()
	require.Equal(t, []PortScopedRule{{Action: ActionDeny, Target: "2001:db8::/32", IsV6: true, Ports: []int{8080}}}, deny)
	require.Equal(t, []PortScopedRule{{Action: ActionAllow, Target: "10.0.0.5", Ports: []int{22}}}, allow)

	// A rule with Ports set must not also land in StaticIPSets: doing so
	// would additionally grant/deny the target on every port, defeating the
	// scoping. The portless "1.1.1.1" rule is unaffected.
	allowV4, allowV6, denyV4, denyV6 := p.StaticIPSets()
	require.Equal(t, []string{"1.1.1.1"}, allowV4)
	require.Empty(t, allowV6)
	require.Empty(t, denyV4)
	require.Empty(t, denyV6)
}

func TestParsePolicy_DomainWithPortsRejected(t *testing.T) {
	_, err := ParsePolicy(`{"egress":[{"action":"allow","target":"example.com","ports":[443]}]}`)
	require.Error(t, err, "domain targets do not support ports yet")
}

func TestParsePolicy_InvalidPortsRejected(t *testing.T) {
	cases := []string{
		`{"egress":[{"action":"allow","ports":[0]}]}`,
		`{"egress":[{"action":"allow","ports":[65536]}]}`,
		`{"egress":[{"action":"allow","ports":[-1]}]}`,
		`{"egress":[{"action":"allow","ports":[443,443]}]}`,
	}
	for _, raw := range cases {
		_, err := ParsePolicy(raw)
		require.Errorf(t, err, "raw %q expected a port validation error", raw)
	}
}

func TestParsePolicy_TooManyPortsRejected(t *testing.T) {
	ports := make([]int, maxPortsPerRule+1)
	for i := range ports {
		ports[i] = i + 1
	}
	b, err := json.Marshal(map[string]any{
		"egress": []map[string]any{{"action": "allow", "ports": ports}},
	})
	require.NoError(t, err)
	_, err = ParsePolicy(string(b))
	require.Error(t, err, "expected a rule with more than maxPortsPerRule ports to be rejected")

	// Exactly at the cap must still be accepted.
	b, err = json.Marshal(map[string]any{
		"egress": []map[string]any{{"action": "allow", "ports": ports[:maxPortsPerRule]}},
	})
	require.NoError(t, err)
	_, err = ParsePolicy(string(b))
	require.NoError(t, err, "expected a rule with exactly maxPortsPerRule ports to be accepted")
}

func TestWithResolverAllow(t *testing.T) {
	p, err := ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)

	merged := p.WithResolverAllow([]netip.AddrPort{
		netip.MustParseAddrPort("192.168.65.7:53"),
		netip.MustParseAddrPort("[2001:db8::1]:5353"),
		{},
	})
	require.NotSame(t, p, merged, "expected new policy instance")
	require.Len(t, p.Egress, 1, "the input policy must not change")

	allowV4, allowV6, _, _ := merged.StaticIPSets()
	require.Empty(t, allowV4, "a resolver must not be allowed on every port")
	require.Empty(t, allowV6, "a resolver must not be allowed on every port")
	deny, allow := merged.PortScopedRules()
	require.Empty(t, deny)
	require.Equal(t, []PortScopedRule{
		{Action: ActionAllow, Target: "192.168.65.7", Ports: []int{53}, UDP: true},
		{Action: ActionAllow, Target: "2001:db8::1", IsV6: true, Ports: []int{5353}, UDP: true},
	}, allow)

	require.Same(t, p, p.WithResolverAllow(nil), "WithResolverAllow(nil) should return same policy")
	require.Same(t, p, p.WithResolverAllow([]netip.AddrPort{}), "WithResolverAllow([]) should return same policy")
}

func TestEvaluate_CompiledIndexMatchesLinear(t *testing.T) {
	p, err := ParsePolicy(`{
		"defaultAction":"deny",
		"egress":[
			{"action":"allow","target":"*.example.com"},
			{"action":"deny","target":"api.example.com"},
			{"action":"allow","target":"*.internal.example.com"},
			{"action":"deny","target":"10.0.0.1"},
			{"action":"allow","target":"10.0.0.0/24"}
		]
	}`)
	require.NoError(t, err)
	require.NotNil(t, p.domainIndex, "parsed policy should build compiled domain index")

	queries := []string{
		"api.example.com.",
		"www.example.com.",
		"a.internal.example.com.",
		"internal.example.com.",
		"unknown.test.",
	}
	for _, q := range queries {
		got := p.Evaluate(q)
		want, matched := p.evaluateLinear(normalizeQueryForTest(q))
		if !matched {
			want = p.DefaultAction
		}
		require.Equalf(t, want, got, "compiled evaluate mismatch for query=%s", q)
	}
}

func TestEvaluate_ManualPolicyFallsBackToLinear(t *testing.T) {
	manual := &NetworkPolicy{
		DefaultAction: ActionDeny,
		Egress: []EgressRule{
			{Action: ActionAllow, Target: "*.example.com", targetKind: targetDomain},
			{Action: ActionDeny, Target: "api.example.com", targetKind: targetDomain},
		},
	}
	require.Nil(t, manual.domainIndex, "manual policy intentionally skips compile")
	require.Equal(t, ActionAllow, manual.Evaluate("api.example.com."))
	require.Equal(t, ActionAllow, manual.Evaluate("www.example.com."))
	require.Equal(t, ActionDeny, manual.Evaluate("unknown.example."))
}

func TestEvaluate_CompiledIndexKeepsFirstMatchPriority(t *testing.T) {
	p := &NetworkPolicy{
		DefaultAction: ActionDeny,
		Egress: []EgressRule{
			{Action: ActionAllow, Target: "*.example.com", targetKind: targetDomain},
			{Action: ActionDeny, Target: "api.example.com", targetKind: targetDomain},
		},
	}
	p = ensureDefaults(p)
	require.NotNil(t, p.domainIndex)
	require.Equal(t, ActionAllow, p.Evaluate("api.example.com."))
}

func normalizeQueryForTest(domain string) string {
	return strings.ToLower(strings.TrimSuffix(domain, "."))
}

func TestEvaluate_DomainTargetWithTrailingDot(t *testing.T) {
	p, err := ParsePolicy(`{
		"defaultAction":"deny",
		"egress":[
			{"action":"allow","target":"pypi.org."},
			{"action":"allow","target":"*.github.com."}
		]
	}`)
	require.NoError(t, err)

	for _, q := range []string{"pypi.org.", "pypi.org", "api.github.com.", "api.github.com"} {
		require.Equalf(t, ActionAllow, p.Evaluate(q), "query=%s", q)
	}
	require.Equal(t, ActionDeny, p.Evaluate("github.com."), "wildcard must still not match the apex")

	manual := &NetworkPolicy{
		DefaultAction: ActionDeny,
		Egress:        []EgressRule{{Action: ActionAllow, Target: "pypi.org.", targetKind: targetDomain}},
	}
	require.Equal(t, ActionAllow, manual.Evaluate("pypi.org."), "linear fallback must agree with the compiled index")
}

func TestEvaluate_TrailingDotDenyRules(t *testing.T) {
	p, err := ParsePolicy(`{
		"defaultAction":"allow",
		"egress":[
			{"action":"deny","target":"pypi.org."},
			{"action":"deny","target":"*.github.com."}
		]
	}`)
	require.NoError(t, err)

	for _, q := range []string{"pypi.org", "pypi.org.", "api.github.com", "api.github.com."} {
		require.Equalf(t, ActionDeny, p.Evaluate(q), "query=%s", q)
	}
	require.Equal(t, ActionAllow, p.Evaluate("github.com."), "wildcard deny must still not cover the apex")
	require.Equal(t, ActionAllow, p.Evaluate("example.com"), "unrelated hosts keep the default action")
}

func TestEvaluate_TrailingDotKeepsFirstMatchPriority(t *testing.T) {
	// The dotted and non-dotted spellings compile to one pattern, so the
	// first rule in list order wins in both orders.
	dottedFirst, err := ParsePolicy(`{
		"defaultAction":"deny",
		"egress":[
			{"action":"allow","target":"api.example.com."},
			{"action":"deny","target":"api.example.com"}
		]
	}`)
	require.NoError(t, err)
	require.Equal(t, ActionAllow, dottedFirst.Evaluate("api.example.com"))
	require.Equal(t, ActionAllow, dottedFirst.Evaluate("api.example.com."))

	plainFirst, err := ParsePolicy(`{
		"defaultAction":"deny",
		"egress":[
			{"action":"deny","target":"api.example.com"},
			{"action":"allow","target":"api.example.com."}
		]
	}`)
	require.NoError(t, err)
	require.Equal(t, ActionDeny, plainFirst.Evaluate("api.example.com"))
	require.Equal(t, ActionDeny, plainFirst.Evaluate("api.example.com."))
}

func TestParsePolicy_RejectsMalformedTargetsAndZones(t *testing.T) {
	malformed := []string{
		"10.0.0.0/33",
		"10.0.0.1/-1",
		"2001:db8::/129",
		"192.168.1.999",
		"10.0.0.256",
		"127.0.01.1",
		"1.2.3.4.5",
		"12345",
		"fe80::1%eth0",
		"fe80::1%eth0/64",
		"2001:db8:::1",
		"[2001:db8::1]",
		"example.com:443",
		"https://example.com/path",
		"foo.*.bar",
		"*example.com",
		"*.*.example.com",
		"example.*",
		"*",
		"*.",
		".",
		".example.com",
		"example..com",
		"example.com..",
		"-bad.example.com",
		"bad-.example.com",
		"bad space.example.com",
	}
	for _, target := range malformed {
		raw, err := json.Marshal(map[string]any{
			"defaultAction": "allow",
			"egress":        []map[string]any{{"action": "deny", "target": target}},
		})
		require.NoError(t, err)
		_, err = ParsePolicy(string(raw))
		require.Errorf(t, err, "malformed target %q must be rejected rather than silently treated as a domain", target)
	}
}

func TestParsePolicy_UnmapsIPv4MappedIPv6Targets(t *testing.T) {
	p, err := ParsePolicy(`{
		"defaultAction":"deny",
		"egress":[
			{"action":"allow","target":"::ffff:1.2.3.4"},
			{"action":"deny","target":"::ffff:10.0.0.0/104"},
			{"action":"deny","target":"::ffff:192.0.2.5","ports":[8443]},
			{"action":"allow","target":"::ffff:198.51.100.1/120","ports":[443]}
		]
	}`)
	require.NoError(t, err)

	allowV4, allowV6, denyV4, denyV6 := p.StaticIPSets()
	require.Equal(t, []string{"1.2.3.4"}, allowV4)
	require.Empty(t, allowV6)
	require.Equal(t, []string{"10.0.0.0/8"}, denyV4)
	require.Empty(t, denyV6)

	require.Equal(t, ActionAllow, p.EvaluateIP(netip.MustParseAddr("1.2.3.4")))
	require.Equal(t, ActionAllow, p.EvaluateIP(netip.MustParseAddr("::ffff:1.2.3.4")))
	require.Equal(t, ActionDeny, p.EvaluateIP(netip.MustParseAddr("10.1.2.3")))
	require.Equal(t, ActionDeny, p.EvaluateIP(netip.MustParseAddr("::ffff:10.1.2.3")))

	portDeny, portAllow := p.PortScopedRules()
	require.Equal(t, []PortScopedRule{{Action: ActionDeny, Target: "192.0.2.5", IsV6: false, Ports: []int{8443}}}, portDeny)
	require.Equal(t, []PortScopedRule{{Action: ActionAllow, Target: "198.51.100.0/24", IsV6: false, Ports: []int{443}}}, portAllow)

	// Valid hostnames with numeric non-TLD labels or underscores must still parse as domains.
	validDomains, err := ParsePolicy(`{
		"defaultAction":"deny",
		"egress":[
			{"action":"allow","target":"0.pool.ntp.org"},
			{"action":"allow","target":"1.2.3.example.com"},
			{"action":"allow","target":"_sip._tcp.example.com"},
			{"action":"allow","target":"svc.ns1"}
		]
	}`)
	require.NoError(t, err)
	require.Equal(t, ActionAllow, validDomains.Evaluate("0.pool.ntp.org"))
	require.Equal(t, ActionAllow, validDomains.Evaluate("1.2.3.example.com"))
	require.Equal(t, ActionAllow, validDomains.Evaluate("_sip._tcp.example.com"))
	require.Equal(t, ActionAllow, validDomains.Evaluate("svc.ns1"))
}

func TestParsePolicy_NormalizesIDNAUnicodeAndPunycodeConsistently(t *testing.T) {
	// Deny rule written in Unicode must block DNS wire Punycode A-label queries (no Fail-Open).
	p, err := ParsePolicy(`{
		"defaultAction":"allow",
		"egress":[
			{"action":"deny","target":"BÜCHER.example."},
			{"action":"deny","target":"*.例子.测试"},
			{"action":"deny","target":"_dmarc.faß.de"}
		]
	}`)
	require.NoError(t, err)
	require.Equal(t, ActionDeny, p.Evaluate("xn--bcher-kva.example."))
	require.Equal(t, ActionDeny, p.Evaluate("bücher.example"))
	require.Equal(t, ActionDeny, p.Evaluate("api.xn--fsqu00a.xn--0zwm56d."))
	require.Equal(t, ActionDeny, p.Evaluate("api.例子.测试"))
	require.Equal(t, ActionDeny, p.Evaluate("_dmarc.xn--fa-hia.de."))
	require.Equal(t, ActionDeny, p.Evaluate("_dmarc.faß.de"))

	// CanonicalTargetKey equates Unicode, fullwidth dots, and Punycode for PATCH/DELETE.
	require.Equal(t, "xn--bcher-kva.example", CanonicalTargetKey("BÜCHER。example."))
	require.Equal(t, "xn--bcher-kva.example", CanonicalTargetKey("XN--BCHER-KVA.EXAMPLE"))
	require.Equal(t, "xn--i-9bb.example.com", CanonicalTargetKey("İ.example.com"))
	require.Equal(t, "fass.de", CanonicalTargetKey("FAẞ.de"))
	require.True(t, p.AllowsEntireHostSelector("other.example.com"))
	require.False(t, p.AllowsEntireHostSelector("*.xn--fsqu00a.xn--0zwm56d"))

	// Invalid Punycode A-labels must fail closed at ParsePolicy time.
	_, err = ParsePolicy(`{"defaultAction":"allow","egress":[{"action":"deny","target":"xn--.example.com"}]}`)
	require.Error(t, err)
}
