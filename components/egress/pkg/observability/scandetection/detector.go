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

// Package scandetection detects scan patterns in parsed NFLOG drop samples.
// It performs no I/O; callers own sandbox identity, eligibility, and enforcement.
package scandetection

import (
	"fmt"
	"net/netip"
	"sync"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/observability/droptelemetry"
)

const (
	windowSeconds  = 10
	evidenceLimit  = 16
	maxThreshold   = 4096
	maxCanaryCIDRs = 64
	maxCanaryPorts = 256
)

type Trigger string

const (
	TriggerCanaryCIDR Trigger = "canary_cidr"
	TriggerCanaryPort Trigger = "canary_port"
	TriggerPortFanout Trigger = "port_fanout"
	TriggerIPFanout   Trigger = "ip_fanout"
)

// Config is explicit trusted configuration. All thresholds must be in [1,4096].
// At most 64 CIDRs and 256 ports are accepted; empty lists disable their canaries.
type Config struct {
	CanaryCIDRs     []netip.Prefix
	CanaryPorts     []uint16
	CanaryCIDRHits  int
	CanaryPortHosts int
	PortFanout      int
	IPFanout        int
}

func DefaultConfig() Config {
	return Config{
		CanaryCIDRs: []netip.Prefix{
			netip.MustParsePrefix("169.254.169.254/32"),
			netip.MustParsePrefix("fd00:ec2::254/128"),
		},
		CanaryPorts:     []uint16{22, 2375, 2376, 2379, 6443, 10250},
		CanaryCIDRHits:  5,
		CanaryPortHosts: 3,
		PortFanout:      16,
		IPFanout:        32,
	}
}

// Detection contains at most 16 unique destination endpoints, ordered oldest
// to newest among the retained evidence. Timestamp is the supplied sample time.
type Detection struct {
	Trigger   Trigger
	Evidence  []netip.AddrPort
	Timestamp time.Time
}

type bucket struct {
	valid    bool
	second   int64
	hits     int
	ips      map[netip.Addr]struct{}
	ports    map[uint16]struct{}
	canaries map[netip.Addr]struct{}
	evidence []netip.AddrPort
}

// Detector belongs to one sandbox lifecycle and emits at most one Detection.
// A new instance starts a new detection lifecycle. Methods are safe for concurrent
// callers, but callers should supply samples in observation-time order.
type Detector struct {
	mu       sync.Mutex
	config   Config
	canaries map[uint16]struct{}
	buckets  [windowSeconds]bucket
	ips      map[netip.Addr]int
	ports    map[uint16]int
	hosts    map[netip.Addr]int
	hits     int
	last     time.Time
	started  bool
	detected bool
}

func New(c Config) (*Detector, error) {
	for _, threshold := range []struct {
		name  string
		value int
	}{
		{"CanaryCIDRHits", c.CanaryCIDRHits},
		{"CanaryPortHosts", c.CanaryPortHosts},
		{"PortFanout", c.PortFanout},
		{"IPFanout", c.IPFanout},
	} {
		if threshold.value < 1 || threshold.value > maxThreshold {
			return nil, fmt.Errorf("%s must be in [1,%d]", threshold.name, maxThreshold)
		}
	}
	if len(c.CanaryCIDRs) > maxCanaryCIDRs || len(c.CanaryPorts) > maxCanaryPorts {
		return nil, fmt.Errorf("at most %d canary CIDRs and %d canary ports are supported", maxCanaryCIDRs, maxCanaryPorts)
	}
	c.CanaryCIDRs = append([]netip.Prefix(nil), c.CanaryCIDRs...)
	for i, prefix := range c.CanaryCIDRs {
		if !prefix.IsValid() {
			return nil, fmt.Errorf("invalid canary CIDR at index %d", i)
		}
		if prefix.Addr().Is4In6() {
			if prefix.Bits() < 96 {
				return nil, fmt.Errorf("mapped IPv4 canary CIDR at index %d extends outside IPv4", i)
			}
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		c.CanaryCIDRs[i] = prefix.Masked()
	}
	canaries := make(map[uint16]struct{}, len(c.CanaryPorts))
	for _, port := range c.CanaryPorts {
		if port == 0 {
			return nil, fmt.Errorf("canary ports must be in [1,65535]")
		}
		canaries[port] = struct{}{}
	}
	// Retain no alias of either caller-owned configuration slice.
	c.CanaryPorts = nil
	return &Detector{
		config: c, canaries: canaries,
		ips: make(map[netip.Addr]int), ports: make(map[uint16]int), hosts: make(map[netip.Addr]int),
	}, nil
}

// Observe accepts only TCP/UDP samples with valid, unzoned destination IPs.
// Time is supplied by the caller, never read from the environment or wall clock.
// The window contains the current UTC second and the previous nine seconds:
// a bucket expires exactly at its start + 10s (9-10s retention per sample).
// Samples older than the last accepted timestamp are ignored. Repeated samples
// count toward CIDR hits, but distinct IP/port counts and evidence are deduplicated.
func (d *Detector) Observe(at time.Time, p droptelemetry.Packet) *Detection {
	if (p.Proto != "tcp" && p.Proto != "udp") || !p.DstIP.IsValid() || p.DstIP.Zone() != "" {
		return nil
	}
	at = at.UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.detected || (d.started && at.Before(d.last)) {
		return nil
	}
	d.last, d.started = at, true
	second := at.Unix()
	for i := range d.buckets {
		b := &d.buckets[i]
		// Unsigned subtraction also handles pre-epoch times and large jumps
		// without overflowing a signed duration or second difference.
		if b.valid && second >= b.second && uint64(second)-uint64(b.second) >= windowSeconds {
			d.hits -= b.hits
			expire(b.ips, d.ips)
			expire(b.ports, d.ports)
			expire(b.canaries, d.hosts)
			*b = bucket{}
		}
	}
	index := (second%windowSeconds + windowSeconds) % windowSeconds
	b := &d.buckets[index]
	if !b.valid {
		*b = bucket{
			valid: true, second: second,
			ips: make(map[netip.Addr]struct{}), ports: make(map[uint16]struct{}), canaries: make(map[netip.Addr]struct{}),
		}
	}
	ip := p.DstIP.Unmap()
	remember(b.ips, d.ips, ip, d.config.IPFanout)
	remember(b.ports, d.ports, p.DstPort, d.config.PortFanout)
	if _, ok := d.canaries[p.DstPort]; ok {
		remember(b.canaries, d.hosts, ip, d.config.CanaryPortHosts)
	}
	for _, prefix := range d.config.CanaryCIDRs {
		if prefix.Contains(ip) {
			if b.hits < d.config.CanaryCIDRHits {
				b.hits++
				d.hits++
			}
			break // Overlapping CIDRs still represent one sample.
		}
	}
	b.evidence = retainEvidence(b.evidence, netip.AddrPortFrom(ip, p.DstPort))
	var trigger Trigger
	switch {
	case d.hits >= d.config.CanaryCIDRHits:
		trigger = TriggerCanaryCIDR
	case len(d.hosts) >= d.config.CanaryPortHosts:
		trigger = TriggerCanaryPort
	case len(d.ports) >= d.config.PortFanout:
		trigger = TriggerPortFanout
	case len(d.ips) >= d.config.IPFanout:
		trigger = TriggerIPFanout
	default:
		return nil
	}
	d.detected = true
	return &Detection{Trigger: trigger, Evidence: d.evidence(second), Timestamp: at}
}

// Bucket membership and global reference counts never exceed the threshold;
// reaching it emits the instance's only event, so tracking more cannot help.
func remember[K comparable](members map[K]struct{}, refs map[K]int, key K, limit int) {
	if _, ok := members[key]; ok {
		return
	}
	if _, ok := refs[key]; !ok && len(refs) >= limit {
		return
	}
	members[key] = struct{}{}
	refs[key]++
}

func expire[K comparable](members map[K]struct{}, refs map[K]int) {
	for key := range members {
		refs[key]--
		if refs[key] == 0 {
			delete(refs, key)
		}
	}
}

func retainEvidence(evidence []netip.AddrPort, endpoint netip.AddrPort) []netip.AddrPort {
	for i, existing := range evidence {
		if existing == endpoint {
			copy(evidence[i:], evidence[i+1:])
			evidence[len(evidence)-1] = endpoint
			return evidence
		}
	}
	if len(evidence) == evidenceLimit {
		copy(evidence, evidence[1:])
		evidence[len(evidence)-1] = endpoint
		return evidence
	}
	return append(evidence, endpoint)
}

func (d *Detector) evidence(second int64) []netip.AddrPort {
	result := make([]netip.AddrPort, 0, evidenceLimit)
	seen := make(map[netip.AddrPort]struct{}, evidenceLimit)
	for offset := int64(0); offset < windowSeconds && len(result) < evidenceLimit; offset++ {
		// Walk the ring instead of map iteration to make evidence deterministic.
		index := ((second%windowSeconds-offset)%windowSeconds + windowSeconds) % windowSeconds
		b := &d.buckets[index]
		for i := len(b.evidence) - 1; i >= 0 && len(result) < evidenceLimit; i-- {
			ep := b.evidence[i]
			if _, ok := seen[ep]; !ok {
				seen[ep] = struct{}{}
				result = append(result, ep)
			}
		}
	}
	for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
		result[i], result[j] = result[j], result[i]
	}
	return result
}
