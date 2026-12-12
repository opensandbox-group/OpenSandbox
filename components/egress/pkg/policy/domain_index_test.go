// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package policy

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDomainPermissionsScopedLookupOrder(t *testing.T) {
	rules := []string{
		`{"action":"allow","target":"*.EXample.Test.","ports":[1443,443]}`,
		`{"action":"allow","target":"api.example.test.","ports":[8443,443]}`,
		`{"action":"allow","target":"*.api.example.test","ports":[10443,443]}`,
		`{"action":"allow","target":"*.example.test","ports":[2443,1443]}`,
		`{"action":"allow","target":"leaf.api.example.test","ports":[30443,2443,31443,32443,33443]}`,
	}
	for _, tc := range []struct {
		name              string
		order             []int
		apex, leaf, child []int
	}{
		{"forward", []int{0, 1, 2, 3, 4}, []int{1443, 443, 8443, 2443},
			[]int{1443, 443, 10443, 2443, 30443, 31443, 32443, 33443}, []int{1443, 443, 10443, 2443}},
		{"reverse", []int{4, 3, 2, 1, 0}, []int{2443, 1443, 8443, 443},
			[]int{30443, 2443, 31443, 32443, 33443, 1443, 10443, 443}, []int{2443, 1443, 10443, 443}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ordered := make([]string, 0, len(rules))
			for _, i := range tc.order {
				ordered = append(ordered, rules[i])
			}
			p, err := ParseClassicPolicy(`{"egress":[` + strings.Join(ordered, ",") + `]}`)
			require.NoError(t, err)
			require.NoError(t, p.ValidateClassicDomainPorts())
			linear := *p
			linear.domainIndex = nil
			for _, query := range []struct {
				name  string
				ports []int
			}{
				{"API.Example.Test.", tc.apex},
				{"LEAF.api.Example.test.", tc.leaf},
				{"nested.leaf.api.example.test", tc.child},
				{"example.test.", nil},
				{"example.test.invalid", nil},
				{"notexample.test", nil},
				{`x\.api.example.test.`, nil},
				{`x\046api.example.test.`, nil},
			} {
				want := DomainPermissions{Allowed: len(query.ports) != 0, AllowPorts: query.ports}
				got := p.DomainPermissions(query.name)
				require.Equal(t, want, got, query.name)
				require.Equal(t, want, linear.DomainPermissions(query.name), query.name)
				wantAction := ActionDeny
				if want.Allowed {
					wantAction = ActionAllow
				}
				require.Equal(t, wantAction, p.Evaluate(query.name))
				require.Equal(t, wantAction, linear.Evaluate(query.name))
				if len(got.AllowPorts) != 0 {
					got.AllowPorts[0] = 1
					require.Equal(t, want, p.DomainPermissions(query.name), "returned ports must not alias policy state")
				}
			}
		})
	}
}

func TestDomainPermissionsScopedLookupFollowsDeclarationOrder(t *testing.T) {
	p, err := ParseClassicPolicy(`{"egress":[
		{"action":"allow","target":"api.blocked.test","ports":[443]},
		{"action":"deny","target":"*.blocked.test"},
		{"action":"allow","target":"api.blocked.test"},
		{"action":"allow","target":"*.blocked.test","ports":[8443]},
		{"action":"allow","target":"*.open.test"},
		{"action":"deny","target":"api.open.test"},
		{"action":"allow","target":"api.open.test","ports":[443]},
		{"action":"deny","target":"*.closed.test"},
		{"action":"allow","target":"api.closed.test","ports":[443]}]}`)
	require.NoError(t, err)
	linear := *p
	linear.domainIndex = nil
	for _, candidate := range []*NetworkPolicy{p, &linear} {
		// Rule 0 precedes rule 1's deny, while rules 2 and 3 are blocked by rule 1.
		require.Equal(t, DomainPermissions{Allowed: true, AllowPorts: []int{443}}, candidate.DomainPermissions("API.BLOCKED.TEST."))
		require.Equal(t, ActionAllow, candidate.Evaluate("API.BLOCKED.TEST."))
		require.Empty(t, candidate.DomainPermissions("other.blocked.test"))
		require.Equal(t, ActionDeny, candidate.Evaluate("other.blocked.test"))
		// Rule 4 precedes rule 5's deny -> unrestricted.
		require.Equal(t, DomainPermissions{Allowed: true, Unrestricted: true}, candidate.DomainPermissions("api.open.test"))
		require.Equal(t, ActionAllow, candidate.Evaluate("api.open.test"))
		// Rule 7 precedes rule 8 -> denied.
		require.Empty(t, candidate.DomainPermissions("api.closed.test"))
		require.Equal(t, ActionDeny, candidate.Evaluate("api.closed.test"))
		// Escaped DNS wire labels stay rejected on scoped policies.
		require.Empty(t, candidate.DomainPermissions(`x\.open.test`))
		require.Equal(t, ActionDeny, candidate.Evaluate(`x\.open.test`))
	}
}

func TestDomainPermissionsNestedGroupsPreserveFirstPortOrder(t *testing.T) {
	const query = "a.b.c.d.e.example.test"
	targets := []string{"*.d.e.example.test", query, "*.example.test", "*.b.c.d.e.example.test", "*.e.example.test", "*.c.d.e.example.test"}
	declared := []int{8443, 22, 9443, 3000, 80, 8000, 443, 9000, 5432, 81, 8080, 1443}
	var rules []string
	for i, port := range declared {
		rules = append(rules, fmt.Sprintf(`{"action":"allow","target":%q,"ports":[%d,53]}`, targets[i%len(targets)], port))
	}
	p, err := ParseClassicPolicy(`{"egress":[` + strings.Join(rules, ",") + `]}`)
	require.NoError(t, err)
	require.Equal(t, []int{8443, 53, 22, 9443, 3000, 80, 8000, 443, 9000, 5432, 81, 8080, 1443}, p.DomainPermissions(query).AllowPorts)
}

func TestDomainPermissionsScopedIndexRetainsRejectedDeclarations(t *testing.T) {
	for _, tc := range []struct {
		action, target, reason string
	}{
		{"allow", ".", "must be ASCII FQDNs or leftmost wildcards"},
		{"deny", "api.example.test", "only allow rules may combine domain targets with TCP ports"},
	} {
		p, err := ParseClassicPolicy(fmt.Sprintf(`{"egress":[{"action":%q,"target":%q,"ports":[443]}]}`, tc.action, tc.target))
		require.NoError(t, err)
		require.True(t, p.HasDomainPorts(), "unsupported declarations must still be visible to validation")
		require.ErrorContains(t, p.ValidateClassicDomainPorts(), tc.reason)
		require.Empty(t, p.DomainPermissions(tc.target))
	}
}
