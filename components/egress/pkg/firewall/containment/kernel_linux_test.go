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

package containment

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/quarantine"
	"github.com/alibaba/opensandbox/egress/pkg/forwarder"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

func scanEcho(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
	}
}

func TestContainmentPeer(t *testing.T) {
	if address := os.Getenv("OSB_SCAN_PEER_PROBE"); address != "" {
		network := "tcp"
		if os.Getenv("OSB_SCAN_PEER_UDP") == "1" {
			network = "udp"
		}
		c, err := net.DialTimeout(network, address, 400*time.Millisecond)
		if network == "udp" {
			require.NoError(t, err)
			defer c.Close()
			require.NoError(t, c.SetDeadline(time.Now().Add(400*time.Millisecond)))
			_, err = c.Write([]byte("denied UDP"))
			require.NoError(t, err)
			_, err = c.Read(make([]byte, 8))
			require.Error(t, err)
			return
		}
		if os.Getenv("OSB_SCAN_EXPECT_DENY") == "1" {
			require.Error(t, err)
			if c != nil {
				c.Close()
			}
			return
		}
		require.NoError(t, err)
		defer c.Close()
		require.NoError(t, c.SetDeadline(time.Now().Add(time.Second)))
		_, err = c.Write([]byte("ok"))
		require.NoError(t, err)
		data := make([]byte, 2)
		_, err = io.ReadFull(c, data)
		require.NoError(t, err)
		require.Equal(t, "ok", string(data))
		return
	}
	ready := os.Getenv("OSB_SCAN_PEER_READY")
	if ready == "" {
		return
	}
	current, err := os.Readlink("/proc/self/ns/net")
	require.NoError(t, err)
	require.NotEmpty(t, os.Getenv("OSB_SCAN_PEER_PARENT_NS"))
	require.NotEqual(t, os.Getenv("OSB_SCAN_PEER_PARENT_NS"), current)
	if os.Getenv("OSB_SCAN_IPV6") == "1" {
		enablePrivateIPv6(t)
	}
	for _, port := range []string{"15431", "15433"} {
		l, err := net.Listen("tcp", ":"+port)
		require.NoError(t, err)
		defer l.Close()
		go scanEcho(l)
	}
	require.NoError(t, os.WriteFile(ready, nil, 0600))
	<-t.Context().Done()
}

func TestContainmentKernelPrivateNS(t *testing.T)     { scanKernel(t, false) }
func TestContainmentIPv6KernelPrivateNS(t *testing.T) { scanKernel(t, true) }

func scanKernel(t *testing.T, ipv6 bool) {
	if os.Getenv("OPENSANDBOX_NFT_TEST") != "1" {
		t.Skip("requires opt-in private network namespace")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if os.Getenv("OSB_SCAN_PRIVATE_NS") != "1" {
		cmd := exec.CommandContext(ctx, "unshare", "--net", os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v", "-test.timeout=45s")
		original, err := os.Readlink("/proc/self/ns/net")
		require.NoError(t, err)
		cmd.Env = append(os.Environ(), "OSB_SCAN_PRIVATE_NS=1", "OSB_SCAN_PARENT_NS="+original)
		out, err := cmd.CombinedOutput()
		if err != nil && strings.Contains(string(out), "unshare failed: Operation not permitted") {
			t.Skipf("private netns unavailable: %s", out)
		}
		if strings.Contains(string(out), "IPV6_UNAVAILABLE:") {
			t.Skipf("%s", out)
		}
		require.NoError(t, err, "%s", out)
		t.Logf("%s", out)
		return
	}
	current, err := os.Readlink("/proc/self/ns/net")
	require.NoError(t, err)
	require.NotEmpty(t, os.Getenv("OSB_SCAN_PARENT_NS"))
	require.NotEqual(t, os.Getenv("OSB_SCAN_PARENT_NS"), current, "test must be inside a new netns")
	if ipv6 {
		enablePrivateIPv6(t)
	}
	run := func(args ...string) {
		out, err := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput()
		require.NoError(t, err, "%v: %s", args, out)
	}
	run("ip", "link", "set", "lo", "up")
	ready := filepath.Join(t.TempDir(), "scan-peer-ready")
	peer := exec.CommandContext(ctx, "unshare", "--net", os.Args[0], "-test.run=^TestContainmentPeer$", "-test.timeout=45s")
	peer.Env = append(os.Environ(), "OSB_SCAN_PEER_READY="+ready, "OSB_SCAN_PEER_PARENT_NS="+current)
	if ipv6 {
		peer.Env = append(peer.Env, "OSB_SCAN_IPV6=1")
	}
	peer.Stdout, peer.Stderr = os.Stdout, os.Stderr
	require.NoError(t, peer.Start())
	defer func() { peer.Process.Kill(); peer.Wait() }()
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 3*time.Second, 10*time.Millisecond)
	pid := strconv.Itoa(peer.Process.Pid)
	run("ip", "link", "add", "scan0", "type", "veth", "peer", "name", "origin0", "netns", pid)
	for _, addr := range []string{"198.18.0.1/29", "198.18.0.3/29"} {
		run("ip", "addr", "add", addr, "dev", "scan0")
	}
	run("ip", "link", "set", "scan0", "up")
	run("nsenter", "-t", pid, "-n", "ip", "addr", "add", "198.18.0.2/29", "dev", "origin0")
	run("nsenter", "-t", pid, "-n", "ip", "link", "set", "origin0", "up")
	if ipv6 {
		out, err := exec.CommandContext(ctx, "ip", "-6", "addr", "add", "2001:db8:30::1/64", "dev", "scan0", "nodad").CombinedOutput()
		if err != nil && strings.Contains(string(out), "Operation not supported") {
			t.Skipf("IPV6_UNAVAILABLE: %s", out)
		}
		require.NoError(t, err, "%s", out)
		run("nsenter", "-t", pid, "-n", "ip", "-6", "addr", "add", "2001:db8:30::2/64", "dev", "origin0", "nodad")
	}
	echo := func(c net.Conn) {
		require.NoError(t, c.SetDeadline(time.Now().Add(time.Second)))
		_, err := c.Write([]byte("ok"))
		require.NoError(t, err)
		data := make([]byte, 2)
		_, err = io.ReadFull(c, data)
		require.NoError(t, err)
	}
	established, err := net.DialTimeout("tcp", "198.18.0.2:15431", time.Second)
	require.NoError(t, err)
	defer established.Close()
	echo(established)
	if ipv6 {
		warm, err := net.DialTimeout("tcp", "[2001:db8:30::2]:15431", time.Second)
		require.NoError(t, err)
		echo(warm)
		warm.Close()
	}
	for _, port := range []string{"18080", "19090", "18081"} {
		l, err := net.Listen("tcp", net.JoinHostPort("198.18.0.1", port))
		require.NoError(t, err)
		defer l.Close()
		go scanEcho(l)
	}
	f, err := New([]uint16{18080, 19090}, func(c context.Context, script string, args ...string) ([]byte, error) {
		out, err := Run(c, script, args...)
		if len(args) > 0 && args[0] == "-nn" {
			t.Logf("NFT_READBACK: %s", out)
		}
		return out, err
	})
	require.NoError(t, err)
	require.NoError(t, f.Ensure(ctx))
	probe := exec.CommandContext(ctx, "setpriv", "--bounding-set=-net_admin,-net_raw", os.Args[0], "-test.run=^TestContainmentMarkPermission$")
	probe.Env = append(os.Environ(), "OSB_SCAN_UNPRIVILEGED=1")
	out, err := probe.CombinedOutput()
	require.NoError(t, err, "workload SO_MARK permission: %s", out)
	// The final default-deny policy must not drop either trusted control mark.
	options := nftables.Options{ControlTraffic: true, ContainmentIngressPorts: []uint16{18080, 19090}}
	manager := nftables.NewManagerWithOptions(options)
	allow, err := policy.ParsePolicy(`{"defaultAction":"allow"}`)
	require.NoError(t, err)
	require.NoError(t, manager.ApplyStatic(ctx, allow))
	_, err = manager.ApplyStaticComputingEstablishedDrops(ctx, allow, policy.DefaultDenyPolicy())
	require.NoError(t, err)
	require.NoError(t, established.SetDeadline(time.Now().Add(350*time.Millisecond)))
	_, _ = established.Write([]byte("blocked"))
	_, err = established.Read(make([]byte, 1))
	require.Error(t, err, "established workload session must be cut off")
	addresses := []string{"198.18.0.2:15431"}
	if ipv6 {
		addresses = append(addresses, "[2001:db8:30::2]:15431")
	}
	for _, address := range addresses {
		c, err := net.DialTimeout("tcp", address, 350*time.Millisecond)
		require.Error(t, err)
		if c != nil {
			c.Close()
		}
		for _, mark := range []int{Mark, 8} {
			dialer := &net.Dialer{Timeout: time.Second, Control: forwarder.MarkControl(mark)}
			c, err = dialer.DialContext(ctx, "tcp", address)
			require.NoError(t, err)
			echo(c)
			c.Close()
		}
	}
	var c net.Conn
	if ipv6 {
		// Neighbour cache expiry must not strand IPv6 control traffic.
		run("ip", "-6", "neigh", "flush", "dev", "scan0")
		c, err = (&net.Dialer{Timeout: 2 * time.Second, Control: forwarder.MarkControl(Mark)}).DialContext(ctx, "tcp", "[2001:db8:30::2]:15431")
		require.NoError(t, err)
		echo(c)
		c.Close()
	}
	checkIngress := func(strict bool) {
		for _, port := range []int{18080, 19090, 18081} {
			probe := exec.CommandContext(ctx, "nsenter", "-t", pid, "-n", os.Args[0], "-test.run=^TestContainmentPeer$")
			probe.Env = append(os.Environ(), fmt.Sprintf("OSB_SCAN_PEER_PROBE=198.18.0.1:%d", port))
			if port == 18081 || strict {
				probe.Env = append(probe.Env, "OSB_SCAN_EXPECT_DENY=1")
			}
			out, err := probe.CombinedOutput()
			require.NoError(t, err, "ingress %d: %s", port, out)
		}
	}
	checkIngress(false)
	udp, err := net.ListenPacket("udp", ":18080")
	require.NoError(t, err)
	defer udp.Close()
	var udpReceived atomic.Int32
	go func() {
		data := make([]byte, 32)
		for {
			n, addr, err := udp.ReadFrom(data)
			if err != nil {
				return
			}
			udpReceived.Add(1)
			_, _ = udp.WriteTo(data[:n], addr)
		}
	}()
	probe = exec.CommandContext(ctx, "nsenter", "-t", pid, "-n", os.Args[0], "-test.run=^TestContainmentPeer$")
	probe.Env = append(os.Environ(), "OSB_SCAN_PEER_PROBE=198.18.0.1:18080", "OSB_SCAN_PEER_UDP=1")
	out, err = probe.CombinedOutput()
	require.NoError(t, err, "UDP control-port rejection: %s", out)
	require.Zero(t, udpReceived.Load(), "wrong protocol must not reach the inbound service")

	forged := &net.Dialer{Timeout: 350 * time.Millisecond, LocalAddr: &net.TCPAddr{IP: net.ParseIP("198.18.0.3"), Port: 18080}}
	c, err = forged.DialContext(ctx, "tcp", "198.18.0.2:15431")
	require.Error(t, err)
	var denied net.Error
	require.ErrorAs(t, err, &denied)
	require.True(t, denied.Timeout(), "source-port negative must reach packet filtering, not fail local bind: %v", err)
	if c != nil {
		c.Close()
	}
	restored, err := New([]uint16{18080, 19090}, nil)
	require.NoError(t, err)
	present, err := restored.Present(ctx)
	require.NoError(t, err)
	require.True(t, present)
	// A normal policy replacement must preserve the separate table.
	require.NoError(t, manager.ApplyStatic(ctx, policy.DefaultDenyPolicy()))
	checkIngress(false)
	// Reconstruct the ordinary policy manager as startup does, using the same
	// trusted ports; neither table may broaden unrelated connection state.
	restarted := nftables.NewManagerWithOptions(options)
	require.NoError(t, restarted.ApplyStatic(ctx, allow))
	_, err = restarted.ApplyStaticComputingEstablishedDrops(ctx, allow, policy.DefaultDenyPolicy())
	require.NoError(t, err)
	checkIngress(false)
	require.NoError(t, quarantine.NewFence().Ensure(ctx))
	checkIngress(true)
	present, err = restored.Present(ctx)
	require.NoError(t, err)
	require.True(t, present)
}

func enablePrivateIPv6(t *testing.T) {
	t.Helper()
	for _, scope := range []string{"all", "default", "lo"} {
		path := "/proc/sys/net/ipv6/conf/" + scope + "/disable_ipv6"
		if _, err := os.Stat(path); os.IsNotExist(err) {
			t.Skip("IPV6_UNAVAILABLE: IPv6 sysctls absent in private netns")
		}
		require.NoError(t, os.WriteFile(path, []byte("0"), 0600))
	}
}

func TestContainmentMarkPermission(t *testing.T) {
	if os.Getenv("OSB_SCAN_UNPRIVILEGED") != "1" {
		return
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	require.NoError(t, err)
	defer syscall.Close(fd)
	require.ErrorIs(t, syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_MARK, Mark), syscall.EPERM)
}
