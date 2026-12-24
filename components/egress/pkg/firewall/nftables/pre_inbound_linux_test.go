// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package nftables

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

// TestPreInboundClientPeer runs only as the client subprocess in a separate
// network namespace so server reply packets traverse the OUTPUT hook without
// hitting loopback accepts.
func TestPreInboundClientPeer(t *testing.T) {
	ready := os.Getenv("OPENSANDBOX_PRE_INBOUND_READY")
	if ready == "" {
		return
	}
	goFile := os.Getenv("OPENSANDBOX_PRE_INBOUND_GO")
	doneFile := os.Getenv("OPENSANDBOX_PRE_INBOUND_DONE")
	target := os.Getenv("OPENSANDBOX_PRE_INBOUND_TARGET")

	require.NoError(t, os.WriteFile(ready, nil, 0o600))
	require.Eventually(t, func() bool { _, err := os.Stat(goFile); return err == nil }, 5*time.Second, 10*time.Millisecond)

	conn, err := net.DialTimeout("tcp4", target, 2*time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = conn.Write([]byte("hello"))
	require.NoError(t, err)

	var buf [5]byte
	_, err = io.ReadFull(conn, buf[:])
	require.NoError(t, err)
	require.Equal(t, "world", string(buf[:]))
	require.NoError(t, os.WriteFile(doneFile, nil, 0o600))
}

func TestNftPreInboundReplySurvivesColdStartDeny(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}

	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	goFile := filepath.Join(dir, "go")
	doneFile := filepath.Join(dir, "done")
	const serverIP = "198.18.0.1"
	const peerIP = "198.18.0.2"
	const listenPort = "44772"

	ln, err := net.Listen("tcp4", net.JoinHostPort("", listenPort))
	require.NoError(t, err)
	defer ln.Close()

	peer := exec.CommandContext(ctx, "unshare", "--net", os.Args[0], "-test.run=^TestPreInboundClientPeer$")
	peer.Env = append(os.Environ(),
		"OPENSANDBOX_PRE_INBOUND_READY="+ready,
		"OPENSANDBOX_PRE_INBOUND_GO="+goFile,
		"OPENSANDBOX_PRE_INBOUND_DONE="+doneFile,
		"OPENSANDBOX_PRE_INBOUND_TARGET="+net.JoinHostPort(serverIP, listenPort),
	)
	peer.Stdout, peer.Stderr = os.Stdout, os.Stderr
	require.NoError(t, peer.Start())
	t.Cleanup(func() { _ = peer.Process.Kill(); _ = peer.Wait() })
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 4*time.Second, 10*time.Millisecond)

	pid := strconv.Itoa(peer.Process.Pid)
	for _, cmd := range [][]string{
		{"ip", "link", "add", "srv0", "type", "veth", "peer", "name", "cli0", "netns", pid},
		{"ip", "addr", "add", serverIP + "/29", "dev", "srv0"},
		{"ip", "link", "set", "srv0", "up"},
		{"nsenter", "-t", pid, "-n", "ip", "addr", "add", peerIP + "/29", "dev", "cli0"},
		{"nsenter", "-t", pid, "-n", "ip", "link", "set", "cli0", "up"},
	} {
		out, err := exec.CommandContext(ctx, cmd[0], cmd[1:]...).CombinedOutput()
		require.NoError(t, err, "%s: %s", cmd, out)
	}

	// Establish the inbound TCP connection before any nftables/conntrack rules exist.
	require.NoError(t, os.WriteFile(goFile, nil, 0o600))
	conn, err := ln.Accept()
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	var req [5]byte
	_, err = io.ReadFull(conn, req[:])
	require.NoError(t, err)
	require.Equal(t, "hello", string(req[:]))

	// Apply nftables with portDeny blocking ephemeral dports and defaultAction: deny.
	m := NewManagerWithOptions(Options{
		BlockDoT:                       true,
		SnapshotPreInboundOnFirstApply: true,
	})
	pol := &policy.NetworkPolicy{
		DefaultAction: policy.ActionDeny,
		Egress: []policy.EgressRule{
			policy.NewPortFloorDenyRule([]policy.PortRange{{Lo: 1024, Hi: 65535}}),
		},
	}
	require.NoError(t, m.ApplyStatic(ctx, pol))

	// Server reply must arrive immediately without waiting for keepalive probes.
	_, err = conn.Write([]byte("world"))
	require.NoError(t, err)
	require.Eventually(t, func() bool { _, err := os.Stat(doneFile); return err == nil }, 2*time.Second, 10*time.Millisecond)

	// New outbound SYN from the server netns to the peer must time out (dropped, not RST).
	c, dialErr := net.DialTimeout("tcp4", net.JoinHostPort(peerIP, "80"), 500*time.Millisecond)
	if c != nil {
		_ = c.Close()
	}
	var opErr *net.OpError
	require.ErrorAs(t, dialErr, &opErr)
	require.True(t, opErr.Timeout(), "new outbound SYN must be dropped by nftables: %v", dialErr)
}
