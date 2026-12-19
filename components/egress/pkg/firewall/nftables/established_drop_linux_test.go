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

package nftables

import (
	"context"
	"net"
	"net/netip"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestNftEstablishedDropKernelRuleOrder loads a tightened policy with
// dropEstablished into a real kernel table and checks rule order in the
// loaded chain, which script-string assertions cannot prove.
func TestNftEstablishedDropKernelRuleOrder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}
	m := NewManagerWithOptions(Options{})
	oldPol := mustPolicy(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"203.0.113.10"},
		{"action":"allow","target":"198.51.100.0/24"},
		{"action":"allow","target":"cdn.example.com"}]}`)
	newPol := mustPolicy(t, `{"defaultAction":"deny","egress":[
		{"action":"deny","target":"198.51.100.7"},
		{"action":"allow","target":"198.51.100.0/24"},
		{"action":"allow","target":"cdn.example.com"}]}`)
	require.NoError(t, m.ApplyStatic(ctx, oldPol))
	require.NoError(t, m.AddResolvedDomain(ctx, "cdn.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.20"), TTL: time.Minute}}))

	_, err := m.ApplyStaticComputingEstablishedDrops(ctx, oldPol, newPol)
	require.NoError(t, err)
	// The shared-CDN case: an allowed domain re-resolves to the denied IP.
	require.NoError(t, m.AddResolvedDomain(ctx, "cdn.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("198.51.100.7"), TTL: time.Minute}}))

	out, err := exec.CommandContext(ctx, "nft", "list", "chain", "inet", tableName, chainName).CombinedOutput()
	require.NoError(t, err, "%s", out)
	var rules []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "table ") || strings.HasPrefix(line, "chain ") ||
			strings.HasPrefix(line, "type ") || line == "}" {
			continue
		}
		rules = append(rules, line)
	}
	index := func(rule string) int {
		t.Helper()
		for i, r := range rules {
			if r == rule {
				return i
			}
		}
		require.Failf(t, "rule not loaded", "%q not in kernel chain:\n%s", rule, out)
		return -1
	}

	denyDrop := index("ip daddr 198.51.100.7 ct direction original ct state established,related drop")
	removedDrop := index("ip daddr 203.0.113.10 ct direction original ct state established,related drop")
	dynAccept := index("ip daddr @dyn_allow_v4 ct state established,related accept")
	staticAccept := index("ip daddr @allow_v4 ct state established,related accept")
	blanket := index("ct state established,related accept")

	require.Less(t, index("meta mark 0x00000001 accept"), denyDrop, "infra accepts stay ahead of teardown")
	require.Less(t, denyDrop, dynAccept, "explicit deny must precede DNS-learned established accept")
	require.Less(t, denyDrop, staticAccept)
	require.Less(t, dynAccept, removedDrop, "DNS-learned accept must be able to unpin a removed-allow drop")
	require.Less(t, staticAccept, removedDrop)
	require.Less(t, removedDrop, blanket, "teardown must precede the blanket established accept")
}

func TestNftOrdinaryPortDenyPreservesLiveDNSStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}

	const host, port, domain = "198.18.0.2", "18080", "cdn.example.com"
	const lateHost = "203.0.113.20"
	startWithdrawalEchoPeer(t, ctx, port)
	m := NewManagerWithOptions(Options{})
	wide := mustPolicy(t, `{"defaultAction":"allow","egress":[]}`)
	domainOnly := mustPolicy(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"cdn.example.com"}]}`)
	denyPort := mustPolicy(t, `{"defaultAction":"deny","egress":[
		{"action":"deny","target":"198.18.0.2","ports":[18080]},
		{"action":"deny","target":"203.0.113.20","ports":[18080]},
		{"action":"allow","target":"cdn.example.com"}]}`)

	require.NoError(t, m.ApplyStatic(ctx, wide))
	_, err := m.ApplyStaticComputingEstablishedDrops(ctx, wide, domainOnly)
	require.NoError(t, err)
	require.NoError(t, m.AddResolvedDomain(ctx, domain, []ResolvedIP{{
		Addr: netip.MustParseAddr(host),
		TTL:  time.Minute,
	}}))
	stream := openWithdrawalStream(t, host, port)

	require.NoError(t, m.ApplyStatic(ctx, denyPort))
	require.NoError(t, withdrawalEcho(stream, 2), "ordinary deny must preserve a live established keep")

	fresh, err := net.DialTimeout("tcp4", net.JoinHostPort(host, port), time.Second)
	if fresh != nil {
		require.NoError(t, fresh.Close())
	}
	var opErr *net.OpError
	require.ErrorAs(t, err, &opErr)
	require.True(t, opErr.Timeout(), "fresh connection should be filtered: %v", err)

	require.NoError(t, m.AddResolvedDomain(ctx, domain, []ResolvedIP{{
		Addr: netip.MustParseAddr(lateHost),
		TTL:  time.Minute,
	}}))
	require.NoError(t, m.ApplyStatic(ctx, denyPort))
	require.NoError(t, withdrawalEcho(stream, 3), "same-policy reapply must preserve the live stream")

	element := func(set, key string) ([]byte, error) {
		return exec.CommandContext(ctx, "nft", "get", "element", "inet", tableName, set, "{", key, "}").CombinedOutput()
	}
	out, err := element(wholeDNSKeepSets[0].tcp, lateHost)
	require.NoError(t, err, "%s", out)
	_, verdict, ok := strings.Cut(string(out), " : jump ")
	require.True(t, ok, "%s", out)
	group := strings.Trim(strings.Fields(verdict)[0], "\"},")
	out, err = exec.CommandContext(ctx, "nft", "list", "chain", "inet", tableName, group).CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "tcp dport @"+group+"_ports accept")
	out, err = element(group+"_ports", "443")
	require.NoError(t, err, "%s", out)
	out, err = element(group+"_ports", port)
	require.Error(t, err)
	require.Contains(t, string(out), "No such file or directory", "late group must exclude the denied port")
}
