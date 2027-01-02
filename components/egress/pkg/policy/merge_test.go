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
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMergeRulesMatchesSidecarSemantics(t *testing.T) {
	base, err := ParsePolicy(`{
		"defaultAction": "allow",
		"egress": [
			{"action": "deny", "ports": [25, 587]},
			{"action": "deny", "target": "A.COM"},
			{"action": "allow", "target": "a.com"},
			{"action": "allow", "target": "b.com"},
			{"action": "deny", "target": "10.0.0.5", "ports": [443, 80]}
		]
	}`)
	require.NoError(t, err)

	merged, err := MergeRules(base, []EgressRule{
		{Action: "allow", Target: "a.com"},
		{Action: "deny", Target: "A.COM"},
		{Action: "allow", Target: "", Ports: []int{587, 25}},
		{Action: "allow", Target: "10.0.0.5", Ports: []int{80, 443}},
		{Action: "deny", Target: "c.com"},
		{Action: "allow", Target: "c.com"},
	})
	require.NoError(t, err)
	require.Equal(t, ActionAllow, merged.DefaultAction)
	require.Len(t, merged.Egress, 5)
	require.Equal(t, EgressRule{Action: "allow", Target: "a.com"}, stripInternal(merged.Egress[0]))
	require.Equal(t, EgressRule{Action: "allow", Target: "", Ports: []int{587, 25}}, stripInternal(merged.Egress[1]))
	require.Equal(t, EgressRule{Action: "allow", Target: "10.0.0.5", Ports: []int{80, 443}}, stripInternal(merged.Egress[2]))
	require.Equal(t, EgressRule{Action: "deny", Target: "c.com"}, stripInternal(merged.Egress[3]))
	require.Equal(t, EgressRule{Action: "allow", Target: "b.com"}, stripInternal(merged.Egress[4]))
}

func TestMergeRulesPrependsSpecificDenyAheadOfWildcardAllow(t *testing.T) {
	base, err := ParsePolicy(`{
		"defaultAction": "deny",
		"egress": [
			{"action": "allow", "target": "*.example.com"}
		]
	}`)
	require.NoError(t, err)
	require.Equal(t, ActionAllow, base.Evaluate("secret.example.com"))

	merged, err := MergeRules(base, []EgressRule{
		{Action: ActionDeny, Target: "secret.example.com"},
	})
	require.NoError(t, err)
	require.Equal(t, ActionDeny, merged.Evaluate("secret.example.com"))
	require.Equal(t, ActionAllow, merged.Evaluate("api.example.com"))
}

func TestDeleteRuleTargetsAndEmptyJSONArray(t *testing.T) {
	base, err := ParsePolicy(`{
		"defaultAction": "allow",
		"egress": [
			{"action": "deny", "ports": [25, 587]},
			{"action": "allow", "target": "Example.COM"},
			{"action": "deny", "target": "10.0.0.5", "ports": [443]},
			{"action": "allow", "target": "10.0.0.5"}
		]
	}`)
	require.NoError(t, err)

	kept, err := DeleteRuleTargets(base, []string{"", " example.com ", "10.0.0.5"})
	require.NoError(t, err)
	require.Equal(t, ActionAllow, kept.DefaultAction)
	require.Empty(t, kept.Egress)

	raw, err := json.Marshal(kept)
	require.NoError(t, err)
	require.JSONEq(t, `{"defaultAction":"allow","egress":[]}`, string(raw))
}

func TestPolicyWithoutRulesSerializesAnEmptyArray(t *testing.T) {
	for raw, want := range map[string]string{
		``:                                       `{"defaultAction":"deny","egress":[]}`,
		`{}`:                                     `{"defaultAction":"deny","egress":[]}`,
		`{"defaultAction":"allow"}`:              `{"defaultAction":"allow","egress":[]}`,
		`{"defaultAction":"deny","egress":null}`: `{"defaultAction":"deny","egress":[]}`,
	} {
		pol, err := ParsePolicy(raw)
		require.NoError(t, err)
		got, err := json.Marshal(pol)
		require.NoError(t, err)
		require.JSONEq(t, want, string(got), "policy %q", raw)
	}
}

func TestValidatePatchRulesRejectsInvalid(t *testing.T) {
	_, err := ValidatePatchRules([]EgressRule{{Target: "a.com"}})
	require.Error(t, err)

	_, err = ValidatePatchRules([]EgressRule{{Action: "allow", Target: "a.com", Ports: []int{443}}})
	require.Error(t, err)

	_, err = ValidatePatchRules([]EgressRule{{Action: "deny", Target: ""}})
	require.Error(t, err)
}

func stripInternal(r EgressRule) EgressRule {
	return EgressRule{Action: r.Action, Target: r.Target, Ports: r.Ports}
}
