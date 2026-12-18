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
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// CanonicalTargetKey normalizes an egress rule target so semantically identical
// domains (trailing root dot, case), IP literals (IPv6 compression, mapped v4),
// and CIDRs (unmasked host bits) compare equal during PATCH merge and DELETE.
func CanonicalTargetKey(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if ip, err := netip.ParseAddr(trimmed); err == nil && ip.Zone() == "" {
		return ip.Unmap().String()
	}
	if pfx, err := netip.ParsePrefix(trimmed); err == nil && pfx.Addr().Zone() == "" {
		if pfx.Addr().Is4In6() {
			return netip.PrefixFrom(pfx.Addr().Unmap(), pfx.Bits()-96).Masked().String()
		}
		return pfx.Masked().String()
	}
	return strings.TrimSuffix(strings.ToLower(trimmed), ".")
}

func ruleScopeKey(r EgressRule) string {
	target := CanonicalTargetKey(r.Target)
	if len(r.Ports) == 0 {
		return target
	}
	sorted := slices.Clone(r.Ports)
	slices.Sort(sorted)
	var b strings.Builder
	b.Grow(len(target) + 1 + len(sorted)*6)
	b.WriteString(target)
	b.WriteByte('|')
	for i, p := range sorted {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(p))
	}
	return b.String()
}

func cloneRule(r EgressRule) EgressRule {
	out := EgressRule{
		Action: r.Action,
		Target: r.Target,
	}
	if len(r.Ports) > 0 {
		out.Ports = slices.Clone(r.Ports)
	}
	return out
}

// ValidatePatchRules validates incoming PATCH egress rules before acquiring
// commit locks so invalid client input fails fast without lock contention.
func ValidatePatchRules(rules []EgressRule) ([]EgressRule, error) {
	if len(rules) == 0 {
		return []EgressRule{}, nil
	}
	candidate := &NetworkPolicy{
		DefaultAction: ActionDeny,
		Egress:        make([]EgressRule, len(rules)),
	}
	for i, r := range rules {
		if strings.TrimSpace(r.Action) == "" {
			return nil, fmt.Errorf("egress rule action is required")
		}
		candidate.Egress[i] = cloneRule(r)
	}
	if err := normalizePolicy(candidate); err != nil {
		return nil, err
	}
	return candidate.Egress, nil
}

// MergeRules applies sidecar/server PATCH merge semantics onto base:
//   - Incoming rules replace every existing rule sharing the same
//     (case-insensitive target, sorted ports) scope at the first match's slot.
//   - Within one patch payload, the first rule for a scope wins.
//   - Existing rules for other scopes remain untouched (duplicates included),
//     and base.DefaultAction is preserved.
func MergeRules(base *NetworkPolicy, rules []EgressRule) (*NetworkPolicy, error) {
	normalizedIncoming, err := ValidatePatchRules(rules)
	if err != nil {
		return nil, err
	}
	incoming := make(map[string]EgressRule, len(normalizedIncoming))
	incomingOrder := make([]string, 0, len(normalizedIncoming))
	for _, r := range normalizedIncoming {
		key := ruleScopeKey(r)
		if _, exists := incoming[key]; !exists {
			incoming[key] = r
			incomingOrder = append(incomingOrder, key)
		}
	}

	defaultAction := ActionDeny
	var baseRules []EgressRule
	if base != nil {
		if base.DefaultAction != "" {
			defaultAction = base.DefaultAction
		}
		baseRules = base.Egress
	}

	merged := make([]EgressRule, 0, len(baseRules)+len(incomingOrder))
	replaced := make(map[string]bool, len(incomingOrder))
	for _, r := range baseRules {
		key := ruleScopeKey(r)
		inc, ok := incoming[key]
		if !ok {
			merged = append(merged, cloneRule(r))
			continue
		}
		if !replaced[key] {
			merged = append(merged, cloneRule(inc))
			replaced[key] = true
		}
	}
	for _, key := range incomingOrder {
		if !replaced[key] {
			merged = append(merged, cloneRule(incoming[key]))
		}
	}

	out := &NetworkPolicy{
		DefaultAction: defaultAction,
		Egress:        merged,
	}
	if err := normalizePolicy(out); err != nil {
		return nil, err
	}
	return ensureDefaults(out), nil
}

// DeleteRuleTargets removes all rules whose target matches any entry in targets
// case-insensitively (an empty target drops all port-only rules), preserving
// base.DefaultAction.
func DeleteRuleTargets(base *NetworkPolicy, targets []string) (*NetworkPolicy, error) {
	removed := make(map[string]struct{}, len(targets))
	for _, t := range targets {
		removed[CanonicalTargetKey(t)] = struct{}{}
	}
	defaultAction := ActionDeny
	var baseRules []EgressRule
	if base != nil {
		if base.DefaultAction != "" {
			defaultAction = base.DefaultAction
		}
		baseRules = base.Egress
	}
	kept := make([]EgressRule, 0, len(baseRules))
	for _, r := range baseRules {
		if _, drop := removed[CanonicalTargetKey(r.Target)]; !drop {
			kept = append(kept, cloneRule(r))
		}
	}
	out := &NetworkPolicy{
		DefaultAction: defaultAction,
		Egress:        kept,
	}
	if err := normalizePolicy(out); err != nil {
		return nil, err
	}
	return ensureDefaults(out), nil
}
