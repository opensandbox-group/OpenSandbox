// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/observability/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

func TestBuildRulesetWithPreInboundEmpty(t *testing.T) {
	script, err := buildRulesetWithPreInbound(policy.DefaultDenyPolicy(), Options{BlockDoT: true}, EstablishedDrops{}, nil, 0)
	require.NoError(t, err)
	require.NotContains(t, script, preInboundV4Set)
	require.NotContains(t, script, preInboundV6Set)
	require.NotContains(t, script, "ct state new,invalid")
}

func TestBuildRulesetWithPreInboundOrderingAndFamilies(t *testing.T) {
	pol := mustPolicy(t, `{
		"defaultAction": "deny",
		"egress": [
			{"action": "deny", "ports": [1024, 65535]},
			{"action": "deny", "target": "203.0.113.10"}
		]
	}`)
	tuples := []preInboundTuple{
		{remote: netip.MustParseAddr("10.0.0.1"), localPort: 44772, remotePort: 54321},
		{remote: netip.MustParseAddr("::ffff:10.0.0.2"), localPort: 44772, remotePort: 54322},
		{remote: netip.MustParseAddr("2001:db8::1"), localPort: 44772, remotePort: 54323},
	}

	script, err := buildRulesetWithPreInbound(pol, Options{BlockDoT: true}, EstablishedDrops{}, tuples, preInboundTimeoutS)
	require.NoError(t, err)

	require.Contains(t, script, "add set inet opensandbox pre_inbound_v4 { type ipv4_addr . inet_service . inet_service; timeout 60s; }")
	require.Contains(t, script, "add set inet opensandbox pre_inbound_v6 { type ipv6_addr . inet_service . inet_service; timeout 60s; }")
	require.Contains(t, script, "add element inet opensandbox pre_inbound_v4 { 10.0.0.1 . 44772 . 54321, 10.0.0.2 . 44772 . 54322 }")
	require.Contains(t, script, "add element inet opensandbox pre_inbound_v6 { 2001:db8::1 . 44772 . 54323 }")

	establishedIdx := strings.Index(script, "add rule inet opensandbox egress ct state established,related accept")
	preV4Rule := "add rule inet opensandbox egress ip daddr . tcp sport . tcp dport @pre_inbound_v4 ct state new,invalid tcp flags & ack == ack accept"
	preV6Rule := "add rule inet opensandbox egress ip6 daddr . tcp sport . tcp dport @pre_inbound_v6 ct state new,invalid tcp flags & ack == ack accept"
	preV4Idx := strings.Index(script, preV4Rule)
	preV6Idx := strings.Index(script, preV6Rule)
	dotDenyIdx := strings.Index(script, "add rule inet opensandbox egress tcp dport 853 drop")
	portDenyIdx := strings.Index(script, "tcp dport { 1024, 65535 } drop")

	require.Greater(t, establishedIdx, 0)
	require.Greater(t, preV4Idx, establishedIdx)
	require.Greater(t, preV6Idx, establishedIdx)
	require.Less(t, preV4Idx, dotDenyIdx)
	require.Less(t, preV6Idx, dotDenyIdx)
	require.Less(t, preV4Idx, portDenyIdx)

	// Drop telemetry must accept the script without misclassifying accept rules.
	_, err = droptelemetry.Instrument(script, tableName, droptelemetry.Config{Mode: droptelemetry.Counter}, dropReason)
	require.NoError(t, err)
}

func TestManagerPreInboundOneShotAndMissingTableRetry(t *testing.T) {
	var scripts []string
	firstCall := true
	r := func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		if firstCall {
			firstCall = false
			return nil, errors.New("Error: Could not process rule: No such file or directory: delete table inet opensandbox")
		}
		return nil, nil
	}

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	listCalls := 0
	m := NewManagerWithRunnerAndOptions(r, Options{
		BlockDoT:                       true,
		SnapshotPreInboundOnFirstApply: true,
	})
	m.tracker.now = func() time.Time { return now }
	m.listPreInbound = func(context.Context) ([]preInboundTuple, error) {
		listCalls++
		return []preInboundTuple{{remote: netip.MustParseAddr("10.0.0.1"), localPort: 44772, remotePort: 54321}}, nil
	}

	require.NoError(t, m.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))
	require.Equal(t, 1, listCalls)
	require.Len(t, scripts, 2)
	require.Contains(t, scripts[0], "@pre_inbound_v4")
	require.Contains(t, scripts[1], "@pre_inbound_v4", "missing-table retry must retain the pre-inbound snapshot")
	require.Contains(t, scripts[1], "timeout 60s;")
	require.NotContains(t, scripts[1], "delete table inet opensandbox")

	// A rebuild before expiry carries the tuples with remaining TTL without re-scanning /proc.
	now = now.Add(20 * time.Second)
	require.NoError(t, m.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))
	require.Equal(t, 1, listCalls, "subsequent ApplyStatic calls must not re-scan /proc")
	require.Len(t, scripts, 3)
	require.Contains(t, scripts[2], "timeout 40s;")
	require.Contains(t, scripts[2], "@pre_inbound_v4")

	// Once expired, subsequent rebuilds omit the temporary set and rules entirely.
	now = now.Add(40 * time.Second)
	require.NoError(t, m.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))
	require.Equal(t, 1, listCalls)
	require.Len(t, scripts, 4)
	require.NotContains(t, scripts[3], "pre_inbound_v4")
}

func TestManagerPreInboundDisabledByDefaultAndRetriesOnSnapshotError(t *testing.T) {
	listCalls := 0
	var scripts []string
	r := func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	}

	disabled := NewManagerWithRunner(r)
	disabled.listPreInbound = func(context.Context) ([]preInboundTuple, error) {
		listCalls++
		return nil, nil
	}
	require.NoError(t, disabled.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))
	require.Zero(t, listCalls)

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	enabled := NewManagerWithRunnerAndOptions(r, Options{SnapshotPreInboundOnFirstApply: true})
	enabled.tracker.now = func() time.Time { return now }
	enabled.listPreInbound = func(context.Context) ([]preInboundTuple, error) {
		listCalls++
		if listCalls == 1 {
			return nil, errors.New("proc unavailable")
		}
		return []preInboundTuple{{remote: netip.MustParseAddr("10.0.0.1"), localPort: 44772, remotePort: 54321}}, nil
	}
	require.NoError(t, enabled.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))
	require.Equal(t, 1, listCalls)
	require.NotContains(t, scripts[len(scripts)-1], "pre_inbound_")

	// Transient snapshot failure must not permanently disable the mechanism.
	require.NoError(t, enabled.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))
	require.Equal(t, 2, listCalls)
	require.Contains(t, scripts[len(scripts)-1], "@pre_inbound_v4")
	require.Contains(t, scripts[len(scripts)-1], "timeout 60s;")

	// Once a snapshot succeeds, subsequent applies do not re-scan /proc.
	require.NoError(t, enabled.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))
	require.Equal(t, 2, listCalls)
}
