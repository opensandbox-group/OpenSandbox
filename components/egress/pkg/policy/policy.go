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
	"fmt"
	"math"
	"net/netip"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

var policyIDNALookup = idna.New(idna.MapForLookup(), idna.Transitional(false), idna.BidiRule())

const (
	ActionAllow = "allow"
	ActionDeny  = "deny"
)

type targetKind int

const (
	targetUnknown targetKind = iota
	targetDomain
	targetIP
	targetCIDR
	// targetPortOnly: no Target, scopes by TCP port(s) across all destinations.
	targetPortOnly
)

// PortRange is an inclusive TCP port interval (platform port floor only).
type PortRange struct {
	Lo int
	Hi int
}

// Contains reports whether port falls inside the range.
func (r PortRange) Contains(port int) bool {
	return port >= r.Lo && port <= r.Hi
}

// DefaultDenyPolicy is deny-by-default with an empty egress list.
func DefaultDenyPolicy() *NetworkPolicy {
	return &NetworkPolicy{
		Egress:        []EgressRule{},
		DefaultAction: ActionDeny,
		domainIndex:   compileDomainIndex(nil),
	}
}

// NetworkPolicy: JSON defaultAction + egress; domain rules use first-match (see compiled index).
type NetworkPolicy struct {
	Egress        []EgressRule `json:"egress"`
	DefaultAction string       `json:"defaultAction"`

	domainIndex *compiledDomainIndex
}

type EgressRule struct {
	Action string `json:"action"`
	Target string `json:"target"`
	// Ports restricts the rule to TCP destination ports (1-65535); empty
	// with an empty Target means all destinations. Domain targets with
	// Ports are rejected by normalizePolicy.
	Ports []int `json:"ports,omitempty"`
	// PortRanges is the interval form of Ports, set only by the platform
	// port floor (never serialized: the always overlay is re-read from file
	// on every reload). Enforced like Ports via PortScopedRules.
	PortRanges []PortRange `json:"-"`
	// udp applies Ports to UDP as well as TCP. Set only by WithResolverAllow.
	udp bool

	targetKind targetKind
	ip         netip.Addr
	prefix     netip.Prefix
}

// ParsePolicy unmarshals JSON; empty/null/{} → default deny. defaultAction defaults to deny if unset in JSON.
func ParsePolicy(raw string) (*NetworkPolicy, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return DefaultDenyPolicy(), nil
	}

	var p NetworkPolicy
	if err := json.Unmarshal([]byte(trimmed), &p); err != nil {
		return nil, err
	}
	if err := normalizePolicy(&p); err != nil {
		return nil, err
	}
	return ensureDefaults(&p), nil
}

// Evaluate returns allow or deny for a query name (FQDN with or without trailing dot; ASCII or Unicode IDNA).
func (p *NetworkPolicy) Evaluate(domain string) string {
	if p == nil {
		return ActionDeny
	}
	domain = NormalizeDomainQuery(domain)

	if p.domainIndex != nil {
		if action, ok := p.domainIndex.match(domain); ok {
			if action == "" {
				return ActionDeny
			}
			return action
		}
	} else {
		// Keep compatibility for policies built manually without ParsePolicy/ensureDefaults.
		if action, ok := p.evaluateLinear(domain); ok {
			return action
		}
	}
	if p.DefaultAction == "" {
		return ActionDeny
	}
	return p.DefaultAction
}

func (p *NetworkPolicy) evaluateLinear(domain string) (string, bool) {
	for _, r := range p.Egress {
		if r.targetKind != targetDomain {
			continue
		}
		if r.matchesDomain(domain) {
			if r.Action == "" {
				return ActionDeny, true
			}
			return r.Action, true
		}
	}
	return "", false
}

func ensureDefaults(p *NetworkPolicy) *NetworkPolicy {
	if p == nil {
		return DefaultDenyPolicy()
	}
	if p.DefaultAction == "" {
		p.DefaultAction = ActionDeny
	}
	if p.Egress == nil {
		// The policy API promises an array, and a nil slice becomes null.
		p.Egress = []EgressRule{}
	}
	p.domainIndex = compileDomainIndex(p.Egress)
	return p
}

func normalizePolicy(p *NetworkPolicy) error {
	p.DefaultAction = strings.ToLower(strings.TrimSpace(p.DefaultAction))
	if p.DefaultAction == "" {
		p.DefaultAction = ActionDeny
	}
	if p.DefaultAction != ActionAllow && p.DefaultAction != ActionDeny {
		return fmt.Errorf("unsupported defaultAction %q", p.DefaultAction)
	}

	for i := range p.Egress {
		r := &p.Egress[i]
		r.Action = strings.ToLower(strings.TrimSpace(r.Action))
		if r.Action == "" {
			r.Action = ActionDeny
		}
		if r.Action != ActionAllow && r.Action != ActionDeny {
			return fmt.Errorf("unsupported action %q", r.Action)
		}

		r.Target = strings.TrimSpace(r.Target)
		if err := normalizePorts(r.Ports); err != nil {
			return fmt.Errorf("egress target %q: %w", r.Target, err)
		}

		if r.Target == "" {
			if len(r.Ports) == 0 {
				return fmt.Errorf("egress target cannot be empty")
			}
			// No target: this rule scopes by port alone, across all destinations.
			r.targetKind = targetPortOnly
			continue
		}
		if ip, err := netip.ParseAddr(r.Target); err == nil {
			if ip.Zone() != "" {
				return fmt.Errorf("egress target %q: IPv6 zone identifier is not supported", r.Target)
			}
			r.targetKind = targetIP
			r.ip = ip.Unmap()
			continue
		}
		if prefix, err := netip.ParsePrefix(r.Target); err == nil {
			if prefix.Addr().Zone() != "" {
				return fmt.Errorf("egress target %q: IPv6 zone identifier is not supported", r.Target)
			}
			pfx := prefix.Masked()
			if pfx.Addr().Is4In6() {
				pfx = netip.PrefixFrom(pfx.Addr().Unmap(), pfx.Bits()-96)
			}
			r.targetKind = targetCIDR
			r.prefix = pfx
			continue
		}
		if err := validateDomainTarget(r.Target); err != nil {
			return err
		}
		r.targetKind = targetDomain
		if len(r.Ports) > 0 {
			return fmt.Errorf("egress target %q: ports are not supported for domain targets yet", r.Target)
		}
	}
	return nil
}

func validateDomainTarget(raw string) error {
	_, err := canonicalizeDomainTarget(raw)
	return err
}

// canonicalizeDomainTarget validates a policy domain target and returns its
// canonical lowercase ASCII representation (converting Unicode U-labels via
// non-transitional UTS #46 IDNA ToASCII while preserving ASCII underscore
// service labels and single-label internal hostnames).
func canonicalizeDomainTarget(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("egress target %q: invalid UTF-8", raw)
	}
	cleaned := strings.TrimSpace(raw)
	if hasNonASCIIString(cleaned) {
		cleaned = replaceIDNADots(cleaned)
	}
	if strings.ContainsRune(cleaned, '/') {
		return "", fmt.Errorf("egress target %q: invalid CIDR prefix", raw)
	}
	if strings.ContainsRune(cleaned, '%') {
		return "", fmt.Errorf("egress target %q: IPv6 zone identifier is not supported", raw)
	}
	if strings.ContainsAny(cleaned, ":[]") {
		return "", fmt.Errorf("egress target %q: invalid IP literal or host:port target", raw)
	}

	host := strings.TrimSuffix(cleaned, ".")
	if host == "" || strings.HasSuffix(host, ".") {
		return "", fmt.Errorf("egress target %q: invalid domain name", raw)
	}
	wildcard := false
	if strings.HasPrefix(host, "*.") {
		wildcard = true
		host = strings.TrimPrefix(host, "*.")
		if host == "" {
			return "", fmt.Errorf("egress target %q: invalid wildcard domain", raw)
		}
	}
	if strings.ContainsRune(host, '*') {
		return "", fmt.Errorf("egress target %q: wildcard '*' is only supported as a leading '*.' prefix", raw)
	}

	// Fast path for pure-ASCII targets without Punycode A-labels.
	if !hasNonASCIIString(host) && !containsASCIIFold(host, "xn--") {
		if len(host) > 253 {
			return "", fmt.Errorf("egress target %q: domain exceeds 253 bytes", raw)
		}
		labels := strings.Split(host, ".")
		for _, label := range labels {
			if err := validateASCIIDomainLabel(raw, label, true); err != nil {
				return "", err
			}
		}
		if isAllASCIIDigits(labels[len(labels)-1]) {
			return "", fmt.Errorf("egress target %q: invalid IP address or numeric TLD", raw)
		}
		lower := strings.ToLower(host)
		if wildcard {
			return "*." + lower, nil
		}
		return lower, nil
	}

	rawLabels := strings.Split(host, ".")
	asciiLabels := make([]string, len(rawLabels))
	for i, label := range rawLabels {
		if label == "" {
			return "", fmt.Errorf("egress target %q: invalid domain label %q", raw, label)
		}
		if !hasNonASCIIString(label) && strings.ContainsRune(label, '_') && !strings.HasPrefix(strings.ToLower(label), "xn--") {
			if err := validateASCIIDomainLabel(raw, label, true); err != nil {
				return "", err
			}
			asciiLabels[i] = strings.ToLower(label)
			continue
		}
		asciiLabel, err := policyIDNALookup.ToASCII(label)
		if err != nil || asciiLabel == "" || strings.ContainsRune(asciiLabel, '.') {
			return "", fmt.Errorf("egress target %q: invalid IDNA domain label %q", raw, label)
		}
		if err := validateASCIIDomainLabel(raw, asciiLabel, false); err != nil {
			return "", err
		}
		asciiLabels[i] = asciiLabel
	}
	asciiHost := strings.Join(asciiLabels, ".")
	if len(asciiHost) > 253 {
		return "", fmt.Errorf("egress target %q: domain exceeds 253 bytes", raw)
	}
	if isAllASCIIDigits(asciiLabels[len(asciiLabels)-1]) {
		return "", fmt.Errorf("egress target %q: invalid IP address or numeric TLD", raw)
	}
	if wildcard {
		return "*." + asciiHost, nil
	}
	return asciiHost, nil
}

func validateASCIIDomainLabel(raw, label string, allowUnderscore bool) error {
	if label == "" || len(label) > 63 {
		return fmt.Errorf("egress target %q: invalid domain label %q", raw, label)
	}
	if label[0] == '-' || label[len(label)-1] == '-' {
		return fmt.Errorf("egress target %q: domain label %q cannot start or end with '-'", raw, label)
	}
	for i := 0; i < len(label); i++ {
		ch := label[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || (allowUnderscore && ch == '_') {
			continue
		}
		return fmt.Errorf("egress target %q: invalid character %q in domain", raw, rune(ch))
	}
	return nil
}

func hasNonASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

func containsASCIIFold(s, needleLower string) bool {
	if len(s) < len(needleLower) {
		return false
	}
	return strings.Contains(strings.ToLower(s), needleLower)
}

func replaceIDNADots(s string) string {
	return strings.NewReplacer("\u3002", ".", "\uff0e", ".", "\uff61", ".").Replace(s)
}

// NormalizeDomainQuery normalizes a DNS query or lookup hostname to lowercase
// ASCII (stripping one trailing root dot and converting Unicode IDNA labels to
// Punycode A-labels while keeping pure-ASCII queries allocation-minimal).
func NormalizeDomainQuery(domain string) string {
	if !hasNonASCIIString(domain) {
		return strings.ToLower(strings.TrimSuffix(domain, "."))
	}
	cleaned := strings.TrimSuffix(replaceIDNADots(domain), ".")
	if cleaned == "" {
		return ""
	}
	labels := strings.Split(cleaned, ".")
	for i, label := range labels {
		if label == "" {
			return strings.ToLower(cleaned)
		}
		if !hasNonASCIIString(label) {
			labels[i] = strings.ToLower(label)
			continue
		}
		ascii, err := policyIDNALookup.ToASCII(label)
		if err != nil || ascii == "" {
			return strings.ToLower(cleaned)
		}
		labels[i] = ascii
	}
	return strings.Join(labels, ".")
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// maxPortsPerRule bounds one rule's inline nft dport set size.
const maxPortsPerRule = 256

// normalizePorts validates a rule's Ports list in place: each value must be a
// valid TCP port, the list must not exceed maxPortsPerRule, and it must not
// contain duplicates. An empty list is valid (the rule is simply not
// port-scoped).
func normalizePorts(ports []int) error {
	if len(ports) == 0 {
		return nil
	}
	if len(ports) > maxPortsPerRule {
		return fmt.Errorf("too many ports (%d), max %d per rule", len(ports), maxPortsPerRule)
	}
	seen := make(map[int]struct{}, len(ports))
	for _, port := range ports {
		if port < 1 || port > 65535 {
			return fmt.Errorf("port %d out of range 1-65535", port)
		}
		if _, dup := seen[port]; dup {
			return fmt.Errorf("duplicate port %d", port)
		}
		seen[port] = struct{}{}
	}
	return nil
}

// WithResolverAllow appends allow rules for DNS resolver endpoints (resolv nameservers, explicit upstreams),
// over TCP and UDP and on the given port only: the same address can host other services, which stay subject
// to the policy. Does not change domain-mode egress rules.
func (p *NetworkPolicy) WithResolverAllow(resolvers []netip.AddrPort) *NetworkPolicy {
	if p == nil || len(resolvers) == 0 {
		return p
	}
	out := *p
	n, m := len(p.Egress), len(resolvers)
	if m > math.MaxInt-n {
		panic("policy: egress rule slice capacity overflow")
	}
	out.Egress = make([]EgressRule, n, n+m)
	copy(out.Egress, p.Egress)
	for _, resolver := range resolvers {
		if !resolver.IsValid() {
			continue
		}
		ip := resolver.Addr().Unmap().WithZone("")
		out.Egress = append(out.Egress, EgressRule{
			Action:     ActionAllow,
			Target:     ip.String(),
			Ports:      []int{int(resolver.Port())},
			udp:        true,
			targetKind: targetIP,
			ip:         ip,
		})
	}
	return &out
}

// StaticIPSets buckets static IP/CIDR egress into allow/deny v4/v6 for nft element generation.
func (p *NetworkPolicy) StaticIPSets() (allowV4, allowV6, denyV4, denyV6 []string) {
	if p == nil {
		return
	}
	for _, r := range p.Egress {
		if len(r.Ports) > 0 || len(r.PortRanges) > 0 {
			// Port-scoped IP/CIDR rules are enforced separately via
			// PortScopedRules; including them here would additionally
			// allow/deny the target on every port, defeating the scoping.
			continue
		}
		switch r.targetKind {
		case targetIP:
			addr := r.ip
			target := addr.String()
			if r.Action == ActionAllow {
				if addr.Is4() {
					allowV4 = append(allowV4, target)
				} else if addr.Is6() {
					allowV6 = append(allowV6, target)
				}
			} else {
				if addr.Is4() {
					denyV4 = append(denyV4, target)
				} else if addr.Is6() {
					denyV6 = append(denyV6, target)
				}
			}
		case targetCIDR:
			pfx := r.prefix
			target := pfx.String()
			if r.Action == ActionAllow {
				if pfx.Addr().Is4() {
					allowV4 = append(allowV4, target)
				} else if pfx.Addr().Is6() {
					allowV6 = append(allowV6, target)
				}
			} else {
				if pfx.Addr().Is4() {
					denyV4 = append(denyV4, target)
				} else if pfx.Addr().Is6() {
					denyV6 = append(denyV6, target)
				}
			}
		default:
			continue
		}
	}
	return
}

// PortScopedRule is an egress rule constrained to specific TCP destination
// ports, optionally further constrained to a single IP or CIDR target.
type PortScopedRule struct {
	Action string
	// Target is "" (all IPv4/IPv6 destinations), an IP, or a CIDR.
	Target string
	IsV6   bool
	Ports  []int
	// Ranges is the interval form of Ports (platform port floor rules).
	Ranges []PortRange
	// UDP applies the rule to UDP as well as TCP (DNS resolver endpoints).
	UDP bool
}

// PortScopedRules returns the policy's port-constrained rules split into deny
// and allow buckets, each preserving declaration order. Callers generating
// nftables rules must apply the deny bucket before both the plain (portless)
// deny set and the allow bucket, so a deny rule always wins over any allow
// rule regardless of how each is scoped — the same fail-closed precedence
// StaticIPSets already gives to plain IP/CIDR rules.
func (p *NetworkPolicy) PortScopedRules() (deny, allow []PortScopedRule) {
	if p == nil {
		return nil, nil
	}
	for _, r := range p.Egress {
		if len(r.Ports) == 0 && len(r.PortRanges) == 0 {
			continue
		}
		rule := PortScopedRule{Action: r.Action, Ports: r.Ports, Ranges: r.PortRanges, UDP: r.udp}
		switch r.targetKind {
		case targetIP:
			rule.Target = r.ip.String()
			rule.IsV6 = r.ip.Is6()
		case targetCIDR:
			rule.Target = r.prefix.String()
			rule.IsV6 = r.prefix.Addr().Is6()
		case targetPortOnly:
			// rule.Target stays "": applies to all destinations.
		default:
			// Domain targets never carry ports; normalizePolicy rejects that
			// combination before a policy reaches this point.
			continue
		}
		if r.Action == ActionAllow {
			allow = append(allow, rule)
		} else {
			deny = append(deny, rule)
		}
	}
	return deny, allow
}

func (r *EgressRule) matchesDomain(domain string) bool {
	pattern := normalizeDomainPattern(r.Target)
	domain = NormalizeDomainQuery(domain)

	if pattern == "" {
		return false
	}
	if pattern == domain {
		return true
	}
	if strings.HasPrefix(pattern, "*.") {
		// "*.example.com" matches "a.example.com" but not "example.com"
		suffix := strings.TrimPrefix(pattern, "*")
		return strings.HasSuffix(domain, suffix) && domain != strings.TrimPrefix(pattern, "*.")
	}
	return false
}

// normalizeDomainPattern normalizes a domain target to lowercase ASCII (with
// trailing root dot stripped and Unicode IDNA labels converted to Punycode
// A-labels) so Unicode and ASCII spellings compile to the same DNS wire pattern.
func normalizeDomainPattern(target string) string {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return ""
	}
	if !hasNonASCIIString(trimmed) {
		return strings.ToLower(strings.TrimSuffix(trimmed, "."))
	}
	if canonical, err := canonicalizeDomainTarget(trimmed); err == nil {
		return canonical
	}
	if strings.HasPrefix(trimmed, "*.") {
		return "*." + NormalizeDomainQuery(strings.TrimPrefix(trimmed, "*."))
	}
	return NormalizeDomainQuery(trimmed)
}
