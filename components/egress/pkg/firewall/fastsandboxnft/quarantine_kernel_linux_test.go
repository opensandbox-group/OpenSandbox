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

//go:build linux

package fastsandboxnft

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

// Helpers exchange only ordinary echo traffic with fixed private endpoints.
func TestSubjectQuarantinePeer(t *testing.T) {
	ready := os.Getenv("OSB_Q_PEER_READY")
	if ready == "" {
		return
	}
	for _, network := range []string{"tcp4", "tcp6"} {
		l, err := net.Listen(network, ":15550")
		if err != nil && network == "tcp6" {
			t.Log("IPv6 peer unavailable")
			continue
		}
		require.NoError(t, err)
		defer l.Close()
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
			}
		}()
	}
	require.NoError(t, os.WriteFile(ready, nil, 0600))
	<-t.Context().Done()
}
func TestSubjectQuarantineProbe(t *testing.T) {
	addr := os.Getenv("OSB_Q_PROBE")
	if addr == "" {
		return
	}
	network := "tcp"
	if os.Getenv("OSB_Q_UDP") == "1" {
		network = "udp"
	}
	c, err := net.DialTimeout(network, addr, 400*time.Millisecond)
	if err == nil {
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(400 * time.Millisecond))
		_, err = c.Write([]byte("echo"))
		if err == nil {
			b := make([]byte, 4)
			_, err = io.ReadFull(c, b)
			if err == nil && string(b) != "echo" {
				err = fmt.Errorf("wrong echo")
			}
		}
	}
	if os.Getenv("OSB_Q_EXPECT") == "allow" {
		require.NoError(t, err)
	} else {
		require.Error(t, err)
	}
}

// Read the kernel-installed verdicts even on IPv4-only runners: inet chains
// must enforce quarantine without any early accept for either address family.
func checkKernelQuarantineVerdicts(t *testing.T, ctx context.Context) {
	t.Helper()
	for _, chain := range []string{"quarantine_in", "quarantine_fwd", "quarantine_out"} {
		data, err := exec.CommandContext(ctx, "nft", "-j", "list", "chain", "inet", TableName, chain).Output()
		require.NoError(t, err)
		var result struct {
			Nftables []struct {
				Rule *struct{ Expr []map[string]json.RawMessage }
			}
		}
		require.NoError(t, json.Unmarshal(data, &result))
		rules := 0
		for _, item := range result.Nftables {
			if item.Rule == nil {
				continue
			}
			rules++
			require.NotEmpty(t, item.Rule.Expr)
			for _, expr := range item.Rule.Expr {
				require.NotContains(t, expr, "accept", chain)
			}
			require.Contains(t, item.Rule.Expr[len(item.Rule.Expr)-1], "drop", chain)
		}
		require.Equal(t, 4, rules, chain)
	}
}

func TestSubjectQuarantineKernelPrivateNS(t *testing.T) {
	switch os.Getenv("OPENSANDBOX_NFT_TEST") {
	case "1":
		c := exec.Command("unshare", "--net", os.Args[0], "-test.run=^TestSubjectQuarantineKernelPrivateNS$", "-test.v", "-test.timeout=120s")
		c.Env = append(os.Environ(), "OPENSANDBOX_NFT_TEST=netns")
		out, err := c.CombinedOutput()
		require.NoError(t, err, "%s", out)
		t.Logf("%s", out)
		return
	case "netns":
	default:
		t.Skip("set OPENSANDBOX_NFT_TEST=1; all nft, routes and peers run inside private netns")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 110*time.Second)
	defer cancel()
	run := func(args ...string) {
		out, err := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput()
		require.NoError(t, err, "%v: %s", args, out)
	}
	run("ip", "link", "set", "lo", "up")
	run("sysctl", "-w", "net.ipv4.ip_forward=1")
	_, ipv6Err := os.Stat("/proc/sys/net/ipv6/conf/all/forwarding")
	hasIPv6 := ipv6Err == nil
	families := []bool{false}
	if hasIPv6 {
		run("sysctl", "-w", "net.ipv6.conf.all.forwarding=1")
		families = append(families, true)
	} else {
		require.ErrorIs(t, ipv6Err, os.ErrNotExist)
		t.Log("IPv6 packet cases not run: private netns lacks an IPv6 stack")
	}
	pids := make([]string, 3)
	for i := range pids {
		ready := filepath.Join(t.TempDir(), "ready")
		c := exec.CommandContext(ctx, "unshare", "--net", os.Args[0], "-test.run=^TestSubjectQuarantinePeer$", "-test.timeout=110s")
		c.Env = append(os.Environ(), "OSB_Q_PEER_READY="+ready)
		out := new(strings.Builder)
		c.Stdout = out
		c.Stderr = out
		require.NoError(t, c.Start())
		t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
		require.Eventually(t, func() bool { _, e := os.Stat(ready); return e == nil }, 3*time.Second, 10*time.Millisecond)
		pids[i] = strconv.Itoa(c.Process.Pid)
		host, peer := fmt.Sprintf("p%d", i+1), fmt.Sprintf("s%d", i+1)
		run("ip", "link", "add", host, "type", "veth", "peer", "name", peer, "netns", pids[i])
		run("ip", "addr", "add", fmt.Sprintf("198.18.%d.1/24", i+1), "dev", host)
		if hasIPv6 {
			run("ip", "-6", "addr", "add", fmt.Sprintf("fd33:%d::1/64", i+1), "dev", host, "nodad")
		}
		run("ip", "link", "set", host, "up")
		prefix := []string{"nsenter", "-t", pids[i], "-n"}
		run(append(prefix, "ip", "link", "set", "lo", "up")...)
		run(append(prefix, "ip", "addr", "add", fmt.Sprintf("198.18.%d.2/24", i+1), "dev", peer)...)
		if hasIPv6 {
			run(append(prefix, "ip", "-6", "addr", "add", fmt.Sprintf("fd33:%d::2/64", i+1), "dev", peer, "nodad")...)
		}
		run(append(prefix, "ip", "link", "set", peer, "up")...)
		run(append(prefix, "ip", "route", "add", "default", "via", fmt.Sprintf("198.18.%d.1", i+1))...)
		if hasIPv6 {
			run(append(prefix, "ip", "-6", "route", "add", "default", "via", fmt.Sprintf("fd33:%d::1", i+1))...)
		}
	}
	// Real gateway DNS DNAT exists with MITM off too.
	_, err := DefaultRunner(ctx, "add table inet osb_q_dns\nadd chain inet osb_q_dns pre { type nat hook prerouting priority -100; }\nadd rule inet osb_q_dns pre udp dport 53 redirect to :15353\nadd rule inet osb_q_dns pre tcp dport 18081 redirect to :18000\n")
	require.NoError(t, err)
	for _, network := range []string{"tcp4", "tcp6"} {
		if network == "tcp6" && !hasIPv6 {
			continue
		}
		l, err := net.Listen(network, ":15551")
		require.NoError(t, err)
		defer l.Close()
		go func() {
			for {
				c, e := l.Accept()
				if e != nil {
					return
				}
				go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
			}
		}()
	}
	for _, network := range []string{"tcp4", "tcp6"} {
		if network == "tcp6" && !hasIPv6 {
			continue
		}
		l, err := net.Listen(network, ":18000")
		require.NoError(t, err)
		defer l.Close()
		go func() {
			for {
				c, e := l.Accept()
				if e != nil {
					return
				}
				go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
			}
		}()
	}
	for _, network := range []string{"udp4", "udp6"} {
		if network == "udp6" && !hasIPv6 {
			continue
		}
		l, err := net.ListenPacket(network, ":15353")
		require.NoError(t, err)
		defer l.Close()
		go func() {
			b := make([]byte, 64)
			for {
				n, a, e := l.ReadFrom(b)
				if e != nil {
					return
				}
				_, _ = l.WriteTo(b[:n], a)
			}
		}()
	}
	probe := func(pid, address string, udp, allow bool) {
		args := []string{}
		if pid != "" {
			args = append(args, "nsenter", "-t", pid, "-n")
		}
		args = append(args, os.Args[0], "-test.run=^TestSubjectQuarantineProbe$", "-test.timeout=3s")
		c := exec.CommandContext(ctx, args[0], args[1:]...)
		expect := "block"
		if allow {
			expect = "allow"
		}
		c.Env = append(os.Environ(), "OSB_Q_PROBE="+address, "OSB_Q_EXPECT="+expect)
		if udp {
			c.Env = append(c.Env, "OSB_Q_UDP=1")
		}
		out, err := c.CombinedOutput()
		require.NoError(t, err, "%s allow=%v: %s", address, allow, out)
	}
	for _, mitm := range []int{0, 18000} {
		for _, v6 := range families {
			t.Run(fmt.Sprintf("MITM=%d/IPv6=%v", mitm, v6), func(t *testing.T) {
				ip := func(i int, end int) string {
					if v6 {
						return fmt.Sprintf("fd33:%d::%d", i, end)
					}
					return fmt.Sprintf("198.18.%d.%d", i, end)
				}
				a := NewApplier(nil, Options{SubjectQuarantine: true, MitmRedirectPort: mitm})
				require.NoError(t, a.ApplyReset(ctx))
				subjects := []subject.Subject{"s-one", "s-neighbor"}
				for i, s := range subjects {
					att := actionhandler.NetworkAttachment{IP: netip.MustParseAddr(ip(i+1, 2)), Gateway: netip.MustParseAddr(ip(i+1, 1))}
					require.NoError(t, a.ApplyDenyFirst(ctx, s, att))
					require.NoError(t, a.ApplyPolicy(ctx, s, &policy.NetworkPolicy{DefaultAction: policy.ActionAllow}))
				}
				check := func(i int, allow bool) {
					probe("", net.JoinHostPort(ip(i+1, 2), "15550"), false, allow)      // Pod OUTPUT and reply INPUT
					probe(pids[i], net.JoinHostPort(ip(i+1, 1), "15551"), false, allow) // local INPUT
					probe(pids[i], net.JoinHostPort(ip(i+1, 1), "53"), true, allow)     // gateway DNS, DNAT INPUT
					probe(pids[i], net.JoinHostPort(ip(3, 2), "15550"), false, allow)   // FORWARD
					if mitm != 0 {
						// Only the redirected Pod listener on port 18000 can answer.
						probe(pids[i], net.JoinHostPort(ip(3, 2), "18081"), false, allow)
					}
				}
				check(0, true)
				check(1, true)
				established, err := net.DialTimeout("tcp", net.JoinHostPort(ip(1, 2), "15550"), time.Second)
				require.NoError(t, err)
				defer established.Close()
				_, err = established.Write([]byte("old"))
				require.NoError(t, err)
				b := make([]byte, 3)
				_, err = io.ReadFull(established, b)
				require.NoError(t, err)
				require.NoError(t, a.Quarantine(ctx, subjects[0]))
				require.NoError(t, a.Quarantine(ctx, subjects[0]))
				checkKernelQuarantineVerdicts(t, ctx)
				_ = established.SetDeadline(time.Now().Add(300 * time.Millisecond))
				_, _ = established.Write([]byte("old"))
				_, err = io.ReadFull(established, b)
				require.Error(t, err)
				check(0, false)
				check(1, true)
				require.NoError(t, a.RemoveKeepingQuarantine(ctx, subjects[0]))
				probe(pids[0], net.JoinHostPort(ip(1, 1), "53"), true, false)
				// Reset is the real restart entry point: restored isolation precedes replay.
				a = NewApplier(nil, Options{SubjectQuarantine: true, MitmRedirectPort: mitm, Quarantined: map[subject.Subject]netip.Addr{subjects[0]: netip.MustParseAddr(ip(1, 2))}})
				require.NoError(t, a.ApplyReset(ctx))
				probe(pids[0], net.JoinHostPort(ip(1, 1), "53"), true, false)
				require.NoError(t, a.Remove(ctx, subjects[0]))
				for i, s := range subjects {
					att := actionhandler.NetworkAttachment{IP: netip.MustParseAddr(ip(i+1, 2)), Gateway: netip.MustParseAddr(ip(i+1, 1))}
					require.NoError(t, a.ApplyDenyFirst(ctx, s, att))
					require.NoError(t, a.ApplyPolicy(ctx, s, &policy.NetworkPolicy{DefaultAction: policy.ActionAllow}))
				}
				check(0, true)
				check(1, true)
			})
		}
	}
}
