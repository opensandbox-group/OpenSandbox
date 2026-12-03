// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"net/netip"
	"slices"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

type tcpSpans []policy.PortRange // sorted, disjoint, immutable once published

var allTCP = tcpSpans{{Lo: 1, Hi: 65535}}

func tcpRuleSpans(ports []int, ranges []policy.PortRange) tcpSpans {
	if len(ports) == 0 && len(ranges) == 0 {
		return allTCP
	}
	// Already normalized range-only rules (including the operator floor) can be borrowed.
	if len(ports) == 0 {
		for i := 1; i < len(ranges); i++ {
			if ranges[i].Lo <= ranges[i-1].Hi+1 {
				return mergeTCP(slices.Clone(ranges))
			}
		}
		return ranges
	}
	out := make(tcpSpans, 0, len(ports)+len(ranges))
	out = append(out, ranges...)
	for _, port := range ports {
		out = append(out, policy.PortRange{Lo: port, Hi: port})
	}
	return mergeTCP(out)
}

func mergeTCP(spans tcpSpans) tcpSpans {
	slices.SortFunc(spans, func(a, b policy.PortRange) int { return a.Lo - b.Lo })
	out := spans[:0]
	for _, r := range spans {
		if n := len(out); n != 0 && r.Lo <= out[n-1].Hi+1 {
			out[n-1].Hi = max(out[n-1].Hi, r.Hi)
		} else {
			out = append(out, r)
		}
	}
	return out
}

func (a tcpSpans) union(b tcpSpans) tcpSpans {
	switch {
	case len(a) == 0 || b.coversBounds(a):
		return b
	case len(b) == 0 || a.coversBounds(b) || slices.Equal(a, b):
		return a
	}
	// A dense union may coalesce to just a few spans.
	out := make(tcpSpans, 0, min(len(a)+len(b), 16))
	for len(a)+len(b) != 0 {
		var span policy.PortRange
		if len(b) == 0 || len(a) != 0 && a[0].Lo <= b[0].Lo {
			span, a = a[0], a[1:]
		} else {
			span, b = b[0], b[1:]
		}
		if n := len(out); n != 0 && span.Lo <= out[n-1].Hi+1 {
			out[n-1].Hi = max(out[n-1].Hi, span.Hi)
		} else {
			out = append(out, span)
		}
	}
	return out
}

func (a tcpSpans) coversBounds(b tcpSpans) bool {
	return len(a) == 1 && len(b) != 0 && a[0].Lo <= b[0].Lo && a[0].Hi >= b[len(b)-1].Hi
}

// Skip unrelated ranges when comparing a local exception to a large floor.
func (s tcpSpans) from(port int) tcpSpans {
	if len(s) == 0 || s[0].Hi >= port {
		return s
	}
	i, _ := slices.BinarySearchFunc(s, port, func(r policy.PortRange, p int) int { return r.Hi - p })
	return s[i:]
}

func (a tcpSpans) intersect(b tcpSpans) tcpSpans {
	if a.coversBounds(b) {
		return b
	}
	if b.coversBounds(a) || slices.Equal(a, b) {
		return a
	}
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	b = b.from(a[0].Lo)
	if len(b) == 0 {
		return nil
	}
	a = a.from(b[0].Lo)
	var out tcpSpans
	for i, j := 0, 0; i < len(a) && j < len(b); {
		x, y := a[i], b[j]
		if lo, hi := max(x.Lo, y.Lo), min(x.Hi, y.Hi); lo <= hi {
			out = append(out, policy.PortRange{Lo: lo, Hi: hi})
		}
		if x.Hi <= y.Hi {
			i++
		} else {
			j++
		}
	}
	return out
}

func (a tcpSpans) subtract(b tcpSpans) tcpSpans {
	if len(a) == 0 || len(b) == 0 {
		return a
	}
	if b.coversBounds(a) || slices.Equal(a, b) {
		return nil
	}
	b = b.from(a[0].Lo)
	var out tcpSpans
	j, changed := 0, false
	for i, r := range a {
		for j < len(b) && b[j].Hi < r.Lo {
			j++
		}
		if j == len(b) || b[j].Lo > r.Hi {
			if changed {
				out = append(out, r)
			}
			continue
		}
		if !changed {
			out, changed = append(out, a[:i]...), true
		}
		for j < len(b) && b[j].Lo <= r.Hi {
			if b[j].Lo > r.Lo {
				out = append(out, policy.PortRange{Lo: r.Lo, Hi: b[j].Lo - 1})
			}
			r.Lo = b[j].Hi + 1
			if r.Lo > r.Hi {
				break
			}
			j++
		}
		if r.Lo <= r.Hi {
			out = append(out, r)
		}
	}
	if !changed {
		return a
	}
	return out
}

// subtractCoverage removes three independent, sorted sets without merging
// them or allocating intermediate gaps another set would cover.
func (a tcpSpans) subtractCoverage(prior, kept, denied tcpSpans) tcpSpans {
	if len(a) == 0 {
		return a
	}
	limit := a[len(a)-1].Hi
	active := make([]tcpSpans, 0, 3)
	for _, covered := range [...]tcpSpans{prior, kept, denied} {
		covered = covered.from(a[0].Lo)
		if len(covered) == 0 || covered[0].Lo > limit {
			continue
		}
		if covered.coversBounds(a) {
			return nil
		}
		active = append(active, covered)
	}
	switch len(active) {
	case 0:
		return a
	case 1:
		return a.subtract(active[0])
	}

	var out tcpSpans
	changed := false
	for i, window := range a {
		for window.Lo <= window.Hi {
			// Find the first blocker that intersects the remaining window.
			hit := policy.PortRange{Lo: window.Hi + 1}
			for j, spans := range active {
				for len(spans) != 0 && spans[0].Hi < window.Lo {
					spans = spans[1:]
				}
				active[j] = spans
				if len(spans) != 0 && spans[0].Lo < hit.Lo {
					hit = spans[0]
				}
			}
			if hit.Lo > window.Hi {
				break
			}
			if !changed {
				out, changed = append(out, a[:i]...), true
			}
			if window.Lo < hit.Lo {
				out = append(out, policy.PortRange{Lo: window.Lo, Hi: hit.Lo - 1})
			}
			window.Lo = hit.Hi + 1
		}
		if changed && window.Lo <= window.Hi {
			out = append(out, window)
		}
	}
	if !changed {
		return a
	}
	return out
}

type tcpOverlap [2]tcpSpans

// Reuse one owned intersection per plan, keyed by both immutable deny
// vectors and the requested windows. Subtraction never returns this buffer.
type tcpDenyPair struct {
	inputs         tcpOverlap
	window, common tcpSpans
}

func (p *tcpDenyPair) subtract(a, prior, kept tcpSpans, denied tcpOverlap) tcpSpans {
	first, second := denied[0], denied[1]
	switch {
	case len(a) == 0 || prior.coversAll(a) || kept.coversAll(a):
		return nil
	case len(first) == 0 || second.coversBounds(first) || first.sameStorage(second) || a.coversBounds(first) && slices.Equal(first, second):
		return a.subtractCoverage(prior, kept, first)
	case len(second) == 0 || first.coversBounds(second):
		return a.subtractCoverage(prior, kept, second)
	}
	if !p.window.sameStorage(a) || !p.inputs[0].sameStorage(first) || !p.inputs[1].sameStorage(second) {
		p.window, p.inputs, p.common = a, denied, p.common[:0]
		for _, window := range a {
			first, second = first.from(window.Lo), second.from(window.Lo)
			for len(first) != 0 && len(second) != 0 {
				x, y := first[0], second[0]
				lo, hi := max(window.Lo, x.Lo, y.Lo), min(window.Hi, x.Hi, y.Hi)
				if lo <= hi {
					p.common = append(p.common, policy.PortRange{Lo: lo, Hi: hi})
				}
				if hi == window.Hi || lo > window.Hi {
					break // A blocker may continue in the next window.
				}
				if x.Hi <= y.Hi {
					first = first[1:]
				} else {
					second = second[1:]
				}
			}
		}
	}
	return a.subtractCoverage(prior, kept, p.common)
}

func (a tcpSpans) sameStorage(b tcpSpans) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

func (a tcpSpans) coversAll(b tcpSpans) bool {
	for _, span := range b {
		a = a.from(span.Lo)
		if len(a) == 0 || a[0].Lo > span.Lo || a[0].Hi < span.Hi {
			return false
		}
	}
	return true
}

func (a tcpSpans) contains(port int) bool {
	i, _ := slices.BinarySearchFunc(a, port, func(r policy.PortRange, p int) int { return r.Hi - p })
	return i < len(a) && a[i].Lo <= port
}

func tcpPrefix(target string) netip.Prefix {
	return teardownSelectorFor(target).prefix
}

type hostSpans struct {
	spans tcpSpans
	merge bool
}

func (group *hostSpans) add(spans tcpSpans) {
	switch {
	case len(group.spans) == 0 || spans.coversBounds(allTCP):
		// Borrow a single rule; append must allocate before we normalize.
		*group = hostSpans{spans: slices.Clip(spans)}
	case !group.merge && group.spans.coversBounds(spans):
		return
	default:
		group.spans = append(group.spans, spans...)
		group.merge = true
	}
}

func (group *hostSpans) normalized() tcpSpans {
	if group.merge {
		group.spans = mergeTCP(group.spans)
		group.merge = false
	}
	return group.spans
}
