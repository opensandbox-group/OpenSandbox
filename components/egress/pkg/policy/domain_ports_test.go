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
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDomainPortsCombineWithoutWholeAddressGrant(t *testing.T) {
	p, err := ParseClassicPolicy(`{"egress":[
		{"action":"allow","target":"*.example.com","ports":[443]},
		{"action":"allow","target":"api.example.com","ports":[8443,443]}]}`)
	require.NoError(t, err)
	permission := p.DomainPermissions("API.EXAMPLE.COM.")
	require.True(t, permission.Allowed)
	require.False(t, permission.Unrestricted)
	require.Equal(t, []int{443, 8443}, permission.AllowPorts)
	require.Equal(t, ActionDeny, p.Evaluate("example.com"), "wildcard does not include its apex")
}

func TestDomainPortsWildcardSuffixBoundary(t *testing.T) {
	// Single-label private suffixes such as *.internal are valid for both
	// legacy portless and TCP-port-scoped Classic rules, matching dotted FQDNs.
	for _, raw := range []string{
		`{"egress":[{"action":"allow","target":"*.internal","ports":[443]}]}`,
		`{"egress":[{"action":"allow","target":"*.svc.internal","ports":[443]}]}`,
		`{"egress":[{"action":"allow","target":"db.internal","ports":[5432]}]}`,
	} {
		scoped, err := ParseClassicPolicy(raw)
		require.NoError(t, err, raw)
		require.NoError(t, scoped.ValidateClassicDomainPorts(), raw)
	}

	scoped, err := ParseClassicPolicy(`{"egress":[{"action":"allow","target":"*.internal","ports":[443]}]}`)
	require.NoError(t, err)
	require.Equal(t, DomainPermissions{Allowed: true, AllowPorts: []int{443}}, scoped.DomainPermissions("registry.internal"))
	require.Equal(t, ActionDeny, scoped.Evaluate("internal"), "wildcard does not include its apex")

	for _, badTarget := range []string{
		".",
		"*",
		"*.",
		"db",
		"internal",
		"*.*.internal",
		"a.*.example.com",
		"bad-.example.com",
		"-bad.example.com",
		"api.example.com..",
		"*.192.0.2.7",
		"*.123",
		"10.0.0.0/255.0.0.0",
		"bücher.example.com",
	} {
		p, err := ParseClassicPolicy(`{"egress":[{"action":"allow","target":"` + badTarget + `","ports":[443]}]}`)
		require.NoError(t, err, badTarget)
		require.Error(t, p.ValidateClassicDomainPorts(), "target %q must be rejected", badTarget)
	}
}

func TestClassicScopedPolicyRejectsUnsupportedActions(t *testing.T) {
	for _, raw := range []string{
		`{"defaultAction":"allow","egress":[{"action":"allow","target":"api.example.com","ports":[443]}]}`,
		`{"egress":[{"action":"deny","target":"api.example.com","ports":[443]}]}`,
		`{"egress":[{"action":"allow","target":"10.0.0.0/255.0.0.0","ports":[443]}]}`,
	} {
		p, err := ParseClassicPolicy(raw)
		require.NoError(t, err)
		require.Error(t, p.ValidateClassicDomainPorts())
	}
}

func TestDomainPortsFollowDeclarationOrder(t *testing.T) {
	// Specific scoped allow before broad portless deny stays allowed on its port.
	allowBeforeDeny, err := ParseClassicPolicy(`{"egress":[
		{"action":"allow","target":"api.blocked.test","ports":[443]},
		{"action":"deny","target":"*.blocked.test"}]}`)
	require.NoError(t, err)
	require.Equal(t, DomainPermissions{Allowed: true, AllowPorts: []int{443}}, allowBeforeDeny.DomainPermissions("api.blocked.test"))
	require.Equal(t, ActionAllow, allowBeforeDeny.Evaluate("api.blocked.test"))
	require.Empty(t, allowBeforeDeny.DomainPermissions("other.blocked.test"))
	require.Equal(t, ActionDeny, allowBeforeDeny.Evaluate("other.blocked.test"))

	// Earlier portless deny blocks later scoped allows (including deny.always at index 0).
	denyBeforeAllow, err := ParseClassicPolicy(`{"egress":[
		{"action":"deny","target":"*.blocked.test"},
		{"action":"allow","target":"api.blocked.test","ports":[443]}]}`)
	require.NoError(t, err)
	require.Empty(t, denyBeforeAllow.DomainPermissions("api.blocked.test"))
	require.Equal(t, ActionDeny, denyBeforeAllow.Evaluate("api.blocked.test"))

	alwaysDeny, err := ParseValidatedEgressRule(ActionDeny, "*.blocked.test")
	require.NoError(t, err)
	withAlwaysDeny := MergeAlwaysOverlay(allowBeforeDeny, []EgressRule{alwaysDeny}, nil)
	require.Empty(t, withAlwaysDeny.DomainPermissions("api.blocked.test"))
	require.Equal(t, ActionDeny, withAlwaysDeny.Evaluate("api.blocked.test"))
}

func TestValidateClassicDomainPortsWorksOnStructLiterals(t *testing.T) {
	valid := &NetworkPolicy{
		DefaultAction: ActionDeny,
		Egress:        []EgressRule{{Action: ActionAllow, Target: "db.internal", Ports: []int{5432}}},
	}
	require.True(t, valid.HasDomainPorts())
	require.NoError(t, valid.ValidateClassicDomainPorts())
	require.Equal(t, DomainPermissions{Allowed: true, AllowPorts: []int{5432}}, valid.DomainPermissions("db.internal"))

	for _, ports := range [][]int{{0}, {65537}, {443, 443}} {
		rule, err := ParseValidatedEgressRule(ActionAllow, "api.example.com")
		require.NoError(t, err)
		rule.Ports = ports
		p := ensureDefaults(&NetworkPolicy{DefaultAction: ActionDeny, Egress: []EgressRule{rule}})
		require.True(t, p.HasDomainPorts())
		require.Error(t, p.ValidateClassicDomainPorts())
	}
}
