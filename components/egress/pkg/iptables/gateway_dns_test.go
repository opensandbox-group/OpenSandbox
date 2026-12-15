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

package iptables

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	egresslog "github.com/alibaba/opensandbox/egress/pkg/log"
	internallogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGatewayDNSInitScriptExactIPv4IPv6Set(t *testing.T) {
	v4, v6, err := normalizeGatewayAddresses([]netip.Addr{
		netip.MustParseAddr("10.0.0.10"),
		netip.MustParseAddr("10.0.0.1"),
		netip.MustParseAddr("::ffff:10.0.0.1"),
		netip.MustParseAddr("fd00::1"),
		netip.MustParseAddr("10.0.0.10"),
	})
	require.NoError(t, err)
	assert.Len(t, v4, 2)
	assert.Len(t, v6, 1)

	script, err := gatewayDNSInitScript(v4, v6, 15353)
	require.NoError(t, err)
	assert.NotContains(t, script, "delete table", "persistent table init must never delete the table or cycle the NAT hook")
	assert.Contains(t, script, "add table inet "+gatewayDNSNftTable)
	assert.Contains(t, script, "add set inet "+gatewayDNSNftTable+" "+gatewayDNSV4Set+" { type ipv4_addr; }")
	assert.Contains(t, script, "add set inet "+gatewayDNSNftTable+" "+gatewayDNSV6Set+" { type ipv6_addr; }")
	assert.Contains(t, script, "add chain inet "+gatewayDNSNftTable+" gw { type nat hook prerouting priority dstnat; }")
	assert.Equal(t, 4, strings.Count(script, "add rule "), "static set-backed rules cover IPv4/IPv6 UDP/TCP")
	assert.Contains(t, script, "ip daddr @"+gatewayDNSV4Set+" udp dport 53 redirect to :15353")
	assert.Contains(t, script, "ip daddr @"+gatewayDNSV4Set+" tcp dport 53 redirect to :15353")
	assert.Contains(t, script, "ip6 daddr @"+gatewayDNSV6Set+" udp dport 53 redirect to :15353")
	assert.Contains(t, script, "ip6 daddr @"+gatewayDNSV6Set+" tcp dport 53 redirect to :15353")
	assert.Contains(t, script, "add element inet "+gatewayDNSNftTable+" "+gatewayDNSV4Set+" { 10.0.0.1, 10.0.0.10 }")
	assert.Contains(t, script, "add element inet "+gatewayDNSNftTable+" "+gatewayDNSV6Set+" { fd00::1 }")
	assert.NotContains(t, script, "::ffff:10.0.0.1", "mapped IPv4 must normalize to IPv4")
}

func TestGatewayDNSRedirectValidation(t *testing.T) {
	_, _, err := normalizeGatewayAddresses([]netip.Addr{{}})
	assert.Error(t, err)
	_, err = gatewayDNSInitScript(nil, nil, 0)
	assert.Error(t, err)
	var ctrl gatewayDNSController
	r := redirectRunner{runNft: func(context.Context, string) ([]byte, error) { return nil, nil }}
	assert.Error(t, ctrl.replace(context.Background(), r, nil, 0))
}

func TestGatewayDNSControllerUsesSetOnlyFastPathAfterEnsure(t *testing.T) {
	var ctrl gatewayDNSController
	var scripts []string
	r := redirectRunner{runNft: func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	}}

	require.NoError(t, ctrl.ensure(context.Background(), r, 15353))
	require.Len(t, scripts, 1)
	assert.Contains(t, scripts[0], "add chain inet "+gatewayDNSNftTable+" gw")
	assert.NotContains(t, scripts[0], "flush set", "startup ensure must preserve surviving gateway sets across restarts")
	assert.NotContains(t, scripts[0], "add element")

	require.NoError(t, ctrl.replace(context.Background(), r, []netip.Addr{netip.MustParseAddr("10.0.0.1")}, 15353))
	require.Len(t, scripts, 2)
	assert.NotContains(t, scripts[1], "add table")
	assert.NotContains(t, scripts[1], "add chain")
	assert.Contains(t, scripts[1], "flush set inet "+gatewayDNSNftTable+" "+gatewayDNSV4Set)
	assert.Contains(t, scripts[1], "add element inet "+gatewayDNSNftTable+" "+gatewayDNSV4Set+" { 10.0.0.1 }")

	require.NoError(t, ctrl.replace(context.Background(), r, nil, 15353))
	require.Len(t, scripts, 3)
	assert.NotContains(t, scripts[2], "delete table")
	assert.Contains(t, scripts[2], "flush set inet "+gatewayDNSNftTable+" "+gatewayDNSV4Set)
	assert.NotContains(t, scripts[2], "add element")

	require.NoError(t, ctrl.replace(context.Background(), r, []netip.Addr{netip.MustParseAddr("10.0.0.1")}, 15353))
	require.Len(t, scripts, 4)
	assert.NotContains(t, scripts[3], "add chain")
	assert.Contains(t, scripts[3], "add element inet "+gatewayDNSNftTable+" "+gatewayDNSV4Set+" { 10.0.0.1 }")
}

func TestGatewayDNSControllerSelfHealsWhenTableExternallyDeleted(t *testing.T) {
	var ctrl gatewayDNSController
	var scripts []string
	r := redirectRunner{runNft: func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		if len(scripts) == 2 {
			return []byte("Error: No such file or directory\n" + script), errors.New("exit status 1")
		}
		return nil, nil
	}}

	require.NoError(t, ctrl.ensure(context.Background(), r, 15353))
	require.NoError(t, ctrl.replace(context.Background(), r, []netip.Addr{netip.MustParseAddr("10.0.0.1")}, 15353))
	require.Len(t, scripts, 3)
	assert.NotContains(t, scripts[1], "add table", "fast path runs first")
	assert.Contains(t, scripts[2], "add table inet "+gatewayDNSNftTable, "ENOENT triggers full idempotent init")
	assert.Contains(t, scripts[2], "add element inet "+gatewayDNSNftTable+" "+gatewayDNSV4Set+" { 10.0.0.1 }")

	require.NoError(t, ctrl.replace(context.Background(), r, []netip.Addr{netip.MustParseAddr("10.0.0.2")}, 15353))
	require.Len(t, scripts, 4)
	assert.NotContains(t, scripts[3], "add table")
}

func TestGatewayDNSControllerPreservesCallerDeadlineAcrossSelfHeal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var ctrl gatewayDNSController
	ctrl.readyPort = 15353
	var seen []context.Context
	r := redirectRunner{runNft: func(got context.Context, script string) ([]byte, error) {
		seen = append(seen, got)
		if len(seen) == 1 {
			return []byte("Error: No such file or directory\n" + script), errors.New("exit status 1")
		}
		return nil, nil
	}}

	err := ctrl.replace(ctx, r, []netip.Addr{netip.MustParseAddr("10.0.0.1")}, 15353)
	require.NoError(t, err)
	require.Len(t, seen, 2)
	wantDeadline, wantOK := ctx.Deadline()
	for _, got := range seen {
		gotDeadline, gotOK := got.Deadline()
		assert.True(t, gotOK)
		assert.Equal(t, wantOK, gotOK)
		assert.Equal(t, wantDeadline, gotDeadline)
		assert.Equal(t, ctx.Done(), got.Done(), "the original operation context is reused")
	}
}

func TestGatewayDNSControllerDoesNotRetryAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var ctrl gatewayDNSController
	ctrl.readyPort = 15353
	calls := 0
	r := redirectRunner{runNft: func(_ context.Context, script string) ([]byte, error) {
		calls++
		cancel()
		return []byte("Error: No such file or directory\n" + script), errors.New("exit status 1")
	}}

	err := ctrl.replace(ctx, r, []netip.Addr{netip.MustParseAddr("10.0.0.1")}, 15353)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, calls, "cancellation must not trigger self-heal retry")
}

type captureGatewayDNSLogger struct {
	internallogger.Logger
	messages []string
}

func (l *captureGatewayDNSLogger) Infof(template string, args ...any) {
	l.messages = append(l.messages, fmt.Sprintf(template, args...))
}

func TestReplaceGatewayDNSRedirectsLogsUniqueGatewayCount(t *testing.T) {
	previous := egresslog.Logger
	capture := &captureGatewayDNSLogger{}
	egresslog.Logger = capture
	t.Cleanup(func() { egresslog.Logger = previous })

	var ctrl gatewayDNSController
	r := redirectRunner{runNft: func(context.Context, string) ([]byte, error) { return nil, nil }}
	inputs := []netip.Addr{
		netip.MustParseAddr("10.0.0.10"),
		netip.MustParseAddr("10.0.0.1"),
		netip.MustParseAddr("::ffff:10.0.0.1"),
		netip.MustParseAddr("fd00::1"),
		netip.MustParseAddr("10.0.0.10"),
	}
	require.NoError(t, ctrl.replace(context.Background(), r, inputs, 15353))
	require.Equal(t, []string{"gateway DNS redirects replaced (3 unique gateway(s) -> :15353)"}, capture.messages)
}

func TestRemoveGatewayDNSRedirectsTreatsMissingTableAsSuccess(t *testing.T) {
	var ctrl gatewayDNSController
	ctrl.readyPort = 15353
	calls := 0
	r := redirectRunner{runNft: func(_ context.Context, script string) ([]byte, error) {
		calls++
		assert.Equal(t, "delete table inet "+gatewayDNSNftTable+"\n", script)
		return []byte("Error: No such file or directory\n" + script), errors.New("exit status 1")
	}}

	require.NoError(t, ctrl.remove(context.Background(), r))
	assert.Equal(t, 1, calls)
	assert.Equal(t, 0, ctrl.readyPort)
}

func TestReplaceGatewayDNSRedirectsPropagatesFailures(t *testing.T) {
	t.Run("non-missing error", func(t *testing.T) {
		var ctrl gatewayDNSController
		ctrl.readyPort = 15353
		calls := 0
		r := redirectRunner{runNft: func(_ context.Context, _ string) ([]byte, error) {
			calls++
			return []byte("syntax error"), errors.New("exit status 1")
		}}
		assert.Error(t, ctrl.replace(context.Background(), r, []netip.Addr{netip.MustParseAddr("10.0.0.1")}, 15353))
		assert.Equal(t, 1, calls)
		assert.Equal(t, 0, ctrl.readyPort)
	})
	t.Run("failed self-heal init", func(t *testing.T) {
		var ctrl gatewayDNSController
		ctrl.readyPort = 15353
		calls := 0
		r := redirectRunner{runNft: func(_ context.Context, script string) ([]byte, error) {
			calls++
			if calls == 1 {
				return []byte("Error: No such file or directory\n" + script), errors.New("exit status 1")
			}
			return []byte("nft busy"), errors.New("exit status 1")
		}}
		err := ctrl.replace(context.Background(), r, []netip.Addr{netip.MustParseAddr("10.0.0.1")}, 15353)
		assert.ErrorContains(t, err, "nft busy")
		assert.Equal(t, 2, calls)
		assert.Equal(t, 0, ctrl.readyPort)
	})
}
