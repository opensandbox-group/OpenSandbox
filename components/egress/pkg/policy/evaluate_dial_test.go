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
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAddrPortRuleAction(t *testing.T) {
	p, err := ParsePolicy(`{"defaultAction":"allow","egress":[
		{"action":"allow","target":"10.0.0.0/8"},
		{"action":"deny","target":"10.1.2.3"},
		{"action":"deny","target":"203.0.113.9","ports":[443]},
		{"action":"allow","ports":[8080]},
		{"action":"deny","target":"spoofed.example.com"}
	]}`)
	require.NoError(t, err)

	check := func(ip string, port int, wantAction string, wantMatched bool) {
		t.Helper()
		var addr netip.Addr
		if ip != "" {
			addr = netip.MustParseAddr(ip)
		}
		action, matched := p.AddrPortRuleAction(addr, port)
		require.Equal(t, wantMatched, matched)
		require.Equal(t, wantAction, action)
	}

	check("10.9.9.9", 443, ActionAllow, true)
	// Any matching deny wins over any allow, regardless of order.
	check("10.1.2.3", 443, ActionDeny, true)
	check("::ffff:10.1.2.3", 443, ActionDeny, true)
	// Port scoping restricts the deny to its ports.
	check("203.0.113.9", 443, ActionDeny, true)
	check("203.0.113.9", 8443, "", false)
	// Port-only rules match every destination, even an unknown address.
	check("203.0.113.9", 8080, ActionAllow, true)
	check("", 8080, ActionAllow, true)
	// Domain rules and defaultAction never participate.
	check("198.51.100.1", 22, "", false)
	check("", 22, "", false)
}

func TestAddrPortRuleActionPortRanges(t *testing.T) {
	floor := NewPortFloorDenyRule([]PortRange{{Lo: 1, Hi: 442}, {Lo: 444, Hi: 65535}})
	p := MergeAlwaysOverlay(DefaultDenyPolicy(), []EgressRule{floor}, nil)

	action, matched := p.AddrPortRuleAction(netip.MustParseAddr("198.51.100.1"), 8443)
	require.True(t, matched)
	require.Equal(t, ActionDeny, action)
	_, matched = p.AddrPortRuleAction(netip.MustParseAddr("198.51.100.1"), 443)
	require.False(t, matched)
}

func TestDomainRuleAction(t *testing.T) {
	p, err := ParsePolicy(`{"defaultAction":"allow","egress":[
		{"action":"allow","target":"ok.example.com"},
		{"action":"deny","target":"*.example.com"},
		{"action":"deny","target":"10.1.2.3"}
	]}`)
	require.NoError(t, err)

	action, matched := p.DomainRuleAction("ok.example.com")
	require.True(t, matched)
	require.Equal(t, ActionAllow, action)

	// First matching rule wins (Evaluate parity), apex is not covered.
	action, matched = p.DomainRuleAction("Other.Example.Com.")
	require.True(t, matched)
	require.Equal(t, ActionDeny, action)
	_, matched = p.DomainRuleAction("example.com")
	require.False(t, matched)
	_, matched = p.DomainRuleAction("unrelated.test")
	require.False(t, matched)
}
