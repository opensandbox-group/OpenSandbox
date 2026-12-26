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
	"net/netip"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

func TestResolvedIPRenewalExtendsKernelExpiry(t *testing.T) {
	switch os.Getenv("OPENSANDBOX_NFT_TEST") {
	case "1":
		command := exec.Command("unshare", "--net", os.Args[0], "-test.run=^TestResolvedIPRenewalExtendsKernelExpiry$", "-test.v")
		command.Env = append(os.Environ(), "OPENSANDBOX_NFT_TEST=netns")
		output, err := command.CombinedOutput()
		require.NoError(t, err, "%s", output)
		t.Logf("%s", output)
		return
	case "netns":
	default:
		t.Skip("set OPENSANDBOX_NFT_TEST=1 to run with nft and permission to create a network namespace")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a := NewApplier(nil)
	s := subject.FromSandboxUID("renewal")
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("renewal", "10.0.0.5")))
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyPolicy(ctx, s, pol))
	addresses := []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")}
	resolve := func(ttl time.Duration) {
		ips := make([]nftables.ResolvedIP, 0, len(addresses))
		for _, address := range addresses {
			ips = append(ips, nftables.ResolvedIP{Addr: address, TTL: ttl})
		}
		require.NoError(t, a.AddResolvedIPs(ctx, s, "example.com", ips))
	}
	resolve(0)                 // clamped to the 60s minimum
	resolve(300 * time.Second) // clamped to 360s

	expires := make(map[string]int)
	for _, family := range []string{"v4", "v6"} {
		snapshot, err := exec.CommandContext(ctx, "nft", "-j", "list", "set", "inet", TableName, dynSetName(s, family)).CombinedOutput()
		require.NoError(t, err, "%s", snapshot)
		var ruleset struct {
			Nftables []struct {
				Set *struct {
					Elements []struct {
						Element struct {
							Address string `json:"val"`
							Expires int    `json:"expires"`
						} `json:"elem"`
					} `json:"elem"`
				} `json:"set"`
			} `json:"nftables"`
		}
		require.NoError(t, json.Unmarshal(snapshot, &ruleset))
		for _, entry := range ruleset.Nftables {
			if entry.Set != nil {
				for _, element := range entry.Set.Elements {
					expires[element.Element.Address] = element.Element.Expires
				}
			}
		}
	}
	for _, address := range addresses {
		require.Greater(t, expires[address.String()], 120, "renewal must extend kernel expiry for %s", address)
	}
}

func TestNetlinkFastPathMitmKernelPrivateNS(t *testing.T) {
	switch os.Getenv("OPENSANDBOX_NFT_TEST") {
	case "1":
		command := exec.Command("unshare", "--net", os.Args[0], "-test.run=^TestNetlinkFastPathMitmKernelPrivateNS$", "-test.v")
		command.Env = append(os.Environ(), "OPENSANDBOX_NFT_TEST=netns")
		output, err := command.CombinedOutput()
		require.NoError(t, err, "%s", output)
		t.Logf("%s", output)
		return
	case "netns":
	default:
		t.Skip("set OPENSANDBOX_NFT_TEST=1 to run with nft and permission to create a network namespace")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a := NewApplier(nil, Options{MitmRedirectPort: 18081})
	require.NoError(t, a.ApplyReset(ctx))

	s := subject.FromSandboxUID("nl-mitm")
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("nl-mitm", "10.0.0.5")))
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"10.99.0.0/24"},{"action":"allow","target":"2001:db8::/64"},{"action":"deny","target":"192.0.2.1"}]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyPolicy(ctx, s, pol))

	out, err := exec.CommandContext(ctx, "nft", "-n", "list", "table", "inet", TableName).CombinedOutput()
	require.NoError(t, err, "%s", out)
	text := string(out)
	require.Contains(t, text, "ct original ip daddr @"+denySetName(s, "v4")+" drop")
	require.Contains(t, text, "ct original ip6 daddr @"+denySetName(s, "v6")+" drop")
	require.Contains(t, text, "10.99.0.0/24")
	require.Contains(t, text, "2001:db8::/64")
	require.Contains(t, text, "192.0.2.1")

	// Verify both multi-chunk direct netlink (>16 KiB) and CLI fallback (>64 KiB)
	// preserve every deny CIDR in the kernel set without silent truncation.
	for _, count := range []int{350, 1050} {
		rules := make([]policy.EgressRule, 0, count)
		for i := 0; i < count; i++ {
			rules = append(rules, policy.EgressRule{
				Action: policy.ActionDeny,
				Target: fmt.Sprintf("2001:db8:%x::/64", i*2),
			})
		}
		rawPol, err := json.Marshal(&policy.NetworkPolicy{
			DefaultAction: policy.ActionAllow,
			Egress:        rules,
		})
		require.NoError(t, err)
		largePol, err := policy.ParsePolicy(string(rawPol))
		require.NoError(t, err)
		require.NoError(t, a.ApplyPolicy(ctx, s, largePol))

		snapshot, err := exec.CommandContext(ctx, "nft", "-j", "list", "set", "inet", TableName, denySetName(s, "v6")).CombinedOutput()
		require.NoError(t, err, "%s", snapshot)
		var parsed struct {
			Nftables []struct {
				Set *struct {
					Elem []json.RawMessage `json:"elem"`
				} `json:"set"`
			} `json:"nftables"`
		}
		require.NoError(t, json.Unmarshal(snapshot, &parsed))
		gotCount := 0
		for _, entry := range parsed.Nftables {
			if entry.Set != nil {
				gotCount += len(entry.Set.Elem)
			}
		}
		require.Equal(t, count, gotCount, "all %d IPv6 deny CIDRs must be present in kernel set", count)
	}

	require.NoError(t, a.Remove(ctx, s))
}
