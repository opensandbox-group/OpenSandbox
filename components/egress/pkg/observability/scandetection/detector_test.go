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

package scandetection

import (
	"math/rand"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/observability/droptelemetry"
	"github.com/stretchr/testify/require"
)

var epoch = time.Unix(1700000000, 0).UTC()

func sample(ip string, port uint16) droptelemetry.Packet {
	return droptelemetry.Packet{SrcIP: netip.MustParseAddr("10.0.0.2"), DstIP: netip.MustParseAddr(ip), DstPort: port, Proto: "tcp"}
}

func highThresholds() Config {
	return Config{CanaryCIDRHits: maxThreshold, CanaryPortHosts: maxThreshold, PortFanout: maxThreshold, IPFanout: maxThreshold}
}

func detector(t *testing.T, c Config) *Detector {
	t.Helper()
	d, err := New(c)
	require.NoError(t, err)
	return d
}

func TestDefaultConfig(t *testing.T) {
	c := DefaultConfig()
	require.Equal(t, []netip.Prefix{netip.MustParsePrefix("169.254.169.254/32"), netip.MustParsePrefix("fd00:ec2::254/128")}, c.CanaryCIDRs)
	require.Equal(t, []uint16{22, 2375, 2376, 2379, 6443, 10250}, c.CanaryPorts)
	require.Equal(t, [4]int{5, 3, 16, 32}, [4]int{c.CanaryCIDRHits, c.CanaryPortHosts, c.PortFanout, c.IPFanout})
	c.CanaryCIDRs[0] = netip.Prefix{}
	c.CanaryPorts[0] = 0
	_, err := New(DefaultConfig())
	require.NoError(t, err, "default slices must be independent")
}

func TestConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Config)
	}{
		{"zero CIDR hits", func(c *Config) { c.CanaryCIDRHits = 0 }},
		{"negative hosts", func(c *Config) { c.CanaryPortHosts = -1 }},
		{"zero ports", func(c *Config) { c.PortFanout = 0 }},
		{"zero IPs", func(c *Config) { c.IPFanout = 0 }},
		{"large CIDR hits", func(c *Config) { c.CanaryCIDRHits = maxThreshold + 1 }},
		{"large hosts", func(c *Config) { c.CanaryPortHosts = maxThreshold + 1 }},
		{"large ports", func(c *Config) { c.PortFanout = maxThreshold + 1 }},
		{"large IPs", func(c *Config) { c.IPFanout = maxThreshold + 1 }},
		{"invalid CIDR", func(c *Config) { c.CanaryCIDRs = []netip.Prefix{{}} }},
		{"too many CIDRs", func(c *Config) { c.CanaryCIDRs = make([]netip.Prefix, maxCanaryCIDRs+1) }},
		{"too many ports", func(c *Config) { c.CanaryPorts = make([]uint16, maxCanaryPorts+1) }},
		{"zero canary port", func(c *Config) { c.CanaryPorts = []uint16{0} }},
		{"mapped broad prefix", func(c *Config) { c.CanaryCIDRs = []netip.Prefix{netip.MustParsePrefix("::ffff:192.0.2.1/95")} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig()
			tc.edit(&c)
			_, err := New(c)
			require.Error(t, err)
		})
	}
	c := highThresholds()
	c.CanaryCIDRs = make([]netip.Prefix, maxCanaryCIDRs)
	for i := range c.CanaryCIDRs {
		c.CanaryCIDRs[i] = netip.MustParsePrefix("192.0.2.0/24")
	}
	c.CanaryPorts = make([]uint16, maxCanaryPorts)
	for i := range c.CanaryPorts {
		c.CanaryPorts[i] = uint16(i + 1)
	}
	detector(t, c)
}

func TestDefaultTriggerThresholds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger Trigger
		n       int
		packet  func(int) droptelemetry.Packet
	}{
		{"IPv4 CIDR", TriggerCanaryCIDR, 5, func(int) droptelemetry.Packet { return sample("169.254.169.254", 443) }},
		{"IPv6 CIDR", TriggerCanaryCIDR, 5, func(int) droptelemetry.Packet { return sample("fd00:ec2::254", 443) }},
		{"canary hosts", TriggerCanaryPort, 3, func(i int) droptelemetry.Packet {
			p := sample("192.0.2.1", 22)
			p.DstIP = netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)})
			return p
		}},
		{"vertical fanout", TriggerPortFanout, 16, func(i int) droptelemetry.Packet { return sample("192.0.2.1", uint16(20000+i)) }},
		{"horizontal fanout", TriggerIPFanout, 32, func(i int) droptelemetry.Packet {
			p := sample("192.0.2.1", 443)
			p.DstIP = netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)})
			return p
		}},
	} {
		for _, proto := range []string{"tcp", "udp"} {
			t.Run(tc.name+"/"+proto, func(t *testing.T) {
				d := detector(t, DefaultConfig())
				for i := 0; i < tc.n; i++ {
					p := tc.packet(i)
					p.Proto = proto
					ev := d.Observe(epoch, p)
					if i < tc.n-1 {
						require.Nil(t, ev, "sample %d", i+1)
					} else {
						require.NotNil(t, ev)
						require.Equal(t, tc.trigger, ev.Trigger)
						require.Equal(t, epoch, ev.Timestamp)
						require.Contains(t, ev.Evidence, netip.AddrPortFrom(p.DstIP, p.DstPort))
					}
				}
				require.Nil(t, d.Observe(epoch.Add(time.Second), tc.packet(0)), "emit only once")
			})
		}
	}
}

func TestCanaryPortRequiresDistinctHosts(t *testing.T) {
	d := detector(t, DefaultConfig())
	for i := 0; i < 1000; i++ {
		p := sample("192.0.2.1", DefaultConfig().CanaryPorts[i%6])
		if i%2 == 0 {
			p.DstIP = netip.MustParseAddr("::ffff:192.0.2.1")
			p.Proto = "udp"
		}
		require.Nil(t, d.Observe(epoch, p))
	}
	require.Len(t, d.hosts, 1)
	require.Nil(t, d.Observe(epoch, sample("192.0.2.2", 22)))
	// A host reached only on a non-canary port does not count as a canary host.
	require.Nil(t, d.Observe(epoch, sample("192.0.2.3", 443)))
	require.Equal(t, TriggerCanaryPort, d.Observe(epoch, sample("192.0.2.3", 6443)).Trigger)
}

func TestDistinctPortsIgnoreProtocolAndSource(t *testing.T) {
	c := highThresholds()
	c.PortFanout = 2
	d := detector(t, c)
	p := sample("192.0.2.1", 443)
	require.Nil(t, d.Observe(epoch, p))
	p.Proto, p.SrcIP = "udp", netip.MustParseAddr("10.0.0.3")
	require.Nil(t, d.Observe(epoch, p))
	require.Equal(t, TriggerPortFanout, d.Observe(epoch, sample("192.0.2.1", 444)).Trigger)
}

func TestCIDRNormalizationAndOwnership(t *testing.T) {
	c := highThresholds()
	c.CanaryCIDRHits, c.CanaryPortHosts = 2, 2
	c.CanaryCIDRs = []netip.Prefix{netip.MustParsePrefix("::ffff:192.0.2.7/120"), netip.MustParsePrefix("192.0.2.0/24")}
	c.CanaryPorts = []uint16{22}
	d := detector(t, c)
	c.CanaryCIDRs[0], c.CanaryCIDRs[1] = netip.MustParsePrefix("203.0.113.0/24"), netip.Prefix{}
	c.CanaryPorts[0] = 443
	require.Nil(t, d.Observe(epoch, sample("::ffff:192.0.2.8", 443)), "overlapping CIDRs count one hit")
	ev := d.Observe(epoch, sample("192.0.2.9", 443))
	require.NotNil(t, ev)
	require.Equal(t, TriggerCanaryCIDR, ev.Trigger)
	require.Equal(t, []netip.AddrPort{netip.MustParseAddrPort("192.0.2.8:443"), netip.MustParseAddrPort("192.0.2.9:443")}, ev.Evidence)

	c = cWithCanaryPorts()
	d = detector(t, c)
	c.CanaryPorts[0] = 443
	require.Nil(t, d.Observe(epoch, sample("203.0.113.1", 22)))
	require.Equal(t, TriggerCanaryPort, d.Observe(epoch, sample("203.0.113.2", 22)).Trigger)
}

func cWithCanaryPorts() Config {
	c := highThresholds()
	c.CanaryPorts, c.CanaryPortHosts = []uint16{22}, 2
	return c
}

func TestTriggerPrecedence(t *testing.T) {
	for _, tc := range []struct {
		cidrs   bool
		canary  bool
		trigger Trigger
	}{
		{true, true, TriggerCanaryCIDR},
		{false, true, TriggerCanaryPort},
		{false, false, TriggerPortFanout},
	} {
		c := Config{CanaryCIDRHits: 1, CanaryPortHosts: 1, PortFanout: 1, IPFanout: 1}
		if tc.cidrs {
			c.CanaryCIDRs = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
		}
		if tc.canary {
			c.CanaryPorts = []uint16{22}
		}
		require.Equal(t, tc.trigger, detector(t, c).Observe(epoch, sample("192.0.2.1", 22)).Trigger)
	}
}

func TestSecondBucketExpirationBoundary(t *testing.T) {
	c := highThresholds()
	c.CanaryCIDRs, c.CanaryCIDRHits = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, 3
	d := detector(t, c)
	p := sample("192.0.2.1", 443)
	require.Nil(t, d.Observe(epoch.Add(900*time.Millisecond), p))
	require.Nil(t, d.Observe(epoch.Add(10*time.Second-time.Nanosecond), p))
	require.Equal(t, 2, d.hits)
	require.Nil(t, d.Observe(epoch.Add(10*time.Second), p), "oldest bucket expires at its start + 10s")
	require.Equal(t, 2, d.hits)
	require.Equal(t, TriggerCanaryCIDR, d.Observe(epoch.Add(10*time.Second), p).Trigger)
}

func TestDistinctExpirationRetainsOtherBucketReferences(t *testing.T) {
	for _, overlap := range []bool{false, true} {
		d := detector(t, cWithCanaryHosts(3))
		require.Nil(t, d.Observe(epoch, sample("192.0.2.1", 22)))
		if overlap {
			require.Nil(t, d.Observe(epoch.Add(time.Second), sample("192.0.2.1", 22)))
		}
		require.Nil(t, d.Observe(epoch.Add(9*time.Second), sample("192.0.2.2", 22)))
		ev := d.Observe(epoch.Add(10*time.Second), sample("192.0.2.3", 22))
		if overlap {
			require.NotNil(t, ev, "IP retained by second bucket must still count")
			require.Equal(t, TriggerCanaryPort, ev.Trigger)
		} else {
			require.Nil(t, ev, "IP loses its final reference when first bucket expires")
			require.NotContains(t, d.ips, netip.MustParseAddr("192.0.2.1"))
			require.NotContains(t, d.hosts, netip.MustParseAddr("192.0.2.1"))
			require.Equal(t, TriggerCanaryPort, d.Observe(epoch.Add(11*time.Second), sample("192.0.2.4", 22)).Trigger)
		}
	}
}

func cWithCanaryHosts(n int) Config {
	c := cWithCanaryPorts()
	c.CanaryPortHosts = n
	return c
}

func TestPortExpirationAndEvidence(t *testing.T) {
	c := highThresholds()
	c.PortFanout = 3
	d := detector(t, c)
	require.Nil(t, d.Observe(epoch, sample("192.0.2.1", 100)))
	require.Nil(t, d.Observe(epoch.Add(9*time.Second), sample("192.0.2.1", 101)))
	require.Nil(t, d.Observe(epoch.Add(10*time.Second), sample("192.0.2.1", 102)))
	require.NotContains(t, d.ports, uint16(100))
	ev := d.Observe(epoch.Add(10*time.Second), sample("192.0.2.1", 103))
	require.Equal(t, TriggerPortFanout, ev.Trigger)
	require.Equal(t, []netip.AddrPort{
		netip.MustParseAddrPort("192.0.2.1:101"), netip.MustParseAddrPort("192.0.2.1:102"), netip.MustParseAddrPort("192.0.2.1:103"),
	}, ev.Evidence)
}

func TestClockOrderingAndLargeJumps(t *testing.T) {
	c := highThresholds()
	c.IPFanout = 2
	d := detector(t, c)
	require.Nil(t, d.Observe(epoch.Add(500*time.Millisecond), sample("192.0.2.1", 443)))
	require.Nil(t, d.Observe(epoch.Add(499*time.Millisecond), sample("192.0.2.2", 443)), "discard subsecond rollback")
	require.Nil(t, d.Observe(epoch.Add(-time.Hour), sample("192.0.2.2", 443)), "discard older bucket")
	require.Len(t, d.ips, 1)
	require.Nil(t, d.Observe(epoch.Add(1000000*time.Second), sample("192.0.2.2", 443)), "large jump expires every bucket")
	require.Len(t, d.ips, 1)
	require.Equal(t, TriggerIPFanout, d.Observe(epoch.Add(1000000*time.Second), sample("192.0.2.3", 443)).Trigger)
}

func TestPreEpochAndZeroTime(t *testing.T) {
	for _, at := range []time.Time{time.Unix(-11, 0), time.Time{}} {
		c := highThresholds()
		c.IPFanout = 2
		d := detector(t, c)
		require.Nil(t, d.Observe(at, sample("192.0.2.1", 443)))
		require.Nil(t, d.Observe(at.Add(10*time.Second), sample("192.0.2.2", 443)))
		require.Equal(t, TriggerIPFanout, d.Observe(at.Add(10*time.Second), sample("192.0.2.3", 443)).Trigger)
	}
}

func TestInvalidSamplesDoNotAdvanceClock(t *testing.T) {
	for _, p := range []droptelemetry.Packet{
		{DstIP: netip.MustParseAddr("192.0.2.1"), Proto: "icmp"},
		{DstIP: netip.MustParseAddr("192.0.2.1"), Proto: "TCP"},
		{Proto: "tcp"},
		{DstIP: netip.MustParseAddr("fe80::1%eth0"), Proto: "udp"},
	} {
		c := highThresholds()
		c.IPFanout = 1
		d := detector(t, c)
		require.Nil(t, d.Observe(epoch.Add(time.Hour), p))
		require.False(t, d.started)
		require.Equal(t, TriggerIPFanout, d.Observe(epoch, sample("192.0.2.1", 0)).Trigger)
	}
}

func TestBoundedStateAndEvidence(t *testing.T) {
	c := cWithCanaryHosts(64)
	c.IPFanout, c.PortFanout = 64, 64
	d := detector(t, c)
	for second := 0; second < 40; second++ {
		for i := 1; i < 64; i++ {
			p := sample("192.0.2.1", 22)
			p.DstIP = netip.AddrFrom4([4]byte{192, 0, 2, byte(i)})
			require.Nil(t, d.Observe(epoch.Add(time.Duration(second)*time.Second), p))
		}
		require.Len(t, d.ips, 63)
		require.Len(t, d.hosts, 63)
		require.Len(t, d.ports, 1)
		for _, b := range d.buckets {
			require.LessOrEqual(t, len(b.ips), 64)
			require.LessOrEqual(t, len(b.canaries), 64)
			require.LessOrEqual(t, len(b.ports), 64)
			require.LessOrEqual(t, len(b.evidence), evidenceLimit)
		}
	}
	ev := d.Observe(epoch.Add(39*time.Second), sample("192.0.2.64", 22))
	require.Equal(t, TriggerCanaryPort, ev.Trigger)
	require.Len(t, ev.Evidence, evidenceLimit)
	require.Equal(t, netip.MustParseAddrPort("192.0.2.64:22"), ev.Evidence[evidenceLimit-1])
	for i := 0; i < 10000; i++ {
		p := sample("192.0.2.1", uint16(i))
		p.DstIP = netip.AddrFrom4([4]byte{203, 0, byte(i / 256), byte(i % 256)})
		require.Nil(t, d.Observe(epoch.Add(time.Hour), p))
	}
	require.Len(t, d.ips, 64, "latched detector must not retain more input")
	require.Len(t, d.ports, 1)
}

func TestEvidenceRecencyDeduplicationAndOwnership(t *testing.T) {
	c := highThresholds()
	c.PortFanout = 21
	d := detector(t, c)
	for i := 1; i <= 20; i++ {
		require.Nil(t, d.Observe(epoch.Add(time.Duration((i-1)/10)*time.Second), sample("2001:db8::1", uint16(20000+i))))
	}
	require.Nil(t, d.Observe(epoch.Add(time.Second), sample("2001:db8::1", 20001)))
	ev := d.Observe(epoch.Add(time.Second), sample("2001:db8::1", 20021))
	require.NotNil(t, ev)
	require.Len(t, ev.Evidence, evidenceLimit)
	want := make([]netip.AddrPort, 0, evidenceLimit)
	for i := 7; i <= 20; i++ {
		want = append(want, netip.AddrPortFrom(netip.MustParseAddr("2001:db8::1"), uint16(20000+i)))
	}
	want = append(want, netip.MustParseAddrPort("[2001:db8::1]:20001"), netip.MustParseAddrPort("[2001:db8::1]:20021"))
	require.Equal(t, want, ev.Evidence)
	ev.Evidence[0] = netip.AddrPort{}
	require.Equal(t, want, d.evidence(epoch.Add(time.Second).Unix()), "event owns its evidence slice")
}

func TestConcurrentObservationEmitsOnce(t *testing.T) {
	c := highThresholds()
	c.IPFanout = 16
	d := detector(t, c)
	var wg sync.WaitGroup
	var events atomic.Int32
	for i := 1; i <= 64; i++ {
		wg.Go(func() {
			p := sample("192.0.2.1", 443)
			p.DstIP = netip.AddrFrom4([4]byte{192, 0, 2, byte(i)})
			if d.Observe(epoch, p) != nil {
				events.Add(1)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, events.Load())
	require.Len(t, d.ips, 16)
}

// The reference model rescans retained samples instead of maintaining buckets
// or reference counts, to check expiry and distinct counting independently.
func TestAgainstSampleHistoryModel(t *testing.T) {
	rng := rand.New(rand.NewSource(3085))
	for trial := 0; trial < 100; trial++ {
		c := DefaultConfig()
		c.CanaryCIDRHits = 2 + rng.Intn(6)
		c.CanaryPortHosts = 2 + rng.Intn(6)
		c.PortFanout = 2 + rng.Intn(6)
		c.IPFanout = 2 + rng.Intn(6)
		d := detector(t, c)
		var history []struct {
			at time.Time
			p  droptelemetry.Packet
		}
		at := epoch
		for step := 0; step < 64; step++ {
			at = at.Add(time.Duration(rng.Intn(7)) * 500 * time.Millisecond)
			if step%13 == 0 {
				at = at.Add(12 * time.Second)
			}
			p := sample("192.0.2.1", []uint16{22, 443, 2000, 2001, 2002, 2003, 6443}[rng.Intn(7)])
			switch host := rng.Intn(10); host {
			case 0:
				p.DstIP = netip.MustParseAddr("169.254.169.254")
			case 1:
				p.DstIP = netip.MustParseAddr("fd00:ec2::254")
			default:
				p.DstIP = netip.AddrFrom4([4]byte{192, 0, 2, byte(host)})
			}
			if rng.Intn(2) == 0 {
				p.Proto = "udp"
			}
			history = append(history, struct {
				at time.Time
				p  droptelemetry.Packet
			}{at, p})
			ips, canaries := map[netip.Addr]bool{}, map[netip.Addr]bool{}
			ports := map[uint16]bool{}
			hits := 0
			for _, s := range history {
				if s.at.Unix() <= at.Unix()-10 {
					continue
				}
				ips[s.p.DstIP], ports[s.p.DstPort] = true, true
				for _, port := range c.CanaryPorts {
					if port == s.p.DstPort {
						canaries[s.p.DstIP] = true
					}
				}
				for _, prefix := range c.CanaryCIDRs {
					if prefix.Contains(s.p.DstIP) {
						hits++
						break
					}
				}
			}
			var want Trigger
			switch {
			case hits >= c.CanaryCIDRHits:
				want = TriggerCanaryCIDR
			case len(canaries) >= c.CanaryPortHosts:
				want = TriggerCanaryPort
			case len(ports) >= c.PortFanout:
				want = TriggerPortFanout
			case len(ips) >= c.IPFanout:
				want = TriggerIPFanout
			}
			ev := d.Observe(at, p)
			if want == "" {
				require.Nil(t, ev, "trial=%d step=%d", trial, step)
			} else {
				require.NotNil(t, ev, "trial=%d step=%d", trial, step)
				require.Equal(t, want, ev.Trigger, "trial=%d step=%d", trial, step)
				break
			}
		}
	}
}
