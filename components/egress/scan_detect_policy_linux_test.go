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

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/internal/scan"
	"github.com/alibaba/opensandbox/egress/internal/sidecar"
	"github.com/alibaba/opensandbox/egress/pkg/config"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/iptables"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/observability/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/observability/scandetection"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	slogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

type fakeScanFence struct{}

func (*fakeScanFence) Present(context.Context) (bool, error) { return false, nil }
func (*fakeScanFence) Ensure(context.Context) error          { return nil }

type fakeScanDNS struct{ active atomic.Bool }

func (d *fakeScanDNS) SetQuarantined(v bool) { d.active.Store(v) }

func TestScanDetectPolicyPeer(t *testing.T) {
	if target := os.Getenv("OSB_SCAN_READY_URL"); target != "" {
		client := &http.Client{Timeout: time.Second, Transport: &http.Transport{}}
		response, err := client.Get(target)
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, 200, response.StatusCode)
		return
	}
	if address := os.Getenv("OSB_SCAN_CONTROL_PROBE"); address != "" {
		c, err := net.DialTimeout("tcp", address, time.Second)
		if os.Getenv("OSB_SCAN_CONTROL_DENY") == "1" {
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
	dir := os.Getenv("OSB_SCAN_DETECT_PEER")
	if dir == "" {
		t.Skip("private namespace fixture helper")
	}
	listener, err := net.Listen("tcp", "0.0.0.0:19090")
	require.NoError(t, err)
	defer listener.Close()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			if r.Header.Get("Proxy-Authorization") == "Bearer local-fixture" {
				_ = os.WriteFile(filepath.Join(dir, "gateway"), []byte(r.Host), 0600)
			}
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var ev map[string]any
		if json.NewDecoder(r.Body).Decode(&ev) == nil && (ev["event"] == "egress.scan_detected" || ev["event"] == "egress.quarantined") {
			_ = os.WriteFile(filepath.Join(dir, "delivered"), []byte("yes"), 0600)
		}
		w.WriteHeader(204)
	})}
	defer server.Close()
	go func() { _ = server.Serve(listener) }()
	conn, err := net.ListenPacket("udp", "0.0.0.0:53")
	require.NoError(t, err)
	dnsServer := &dns.Server{PacketConn: conn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		_ = os.WriteFile(filepath.Join(dir, "dns"), []byte("yes"), 0600)
		answer := new(dns.Msg)
		answer.SetReply(q)
		if q.Question[0].Qtype == dns.TypeA {
			answer.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.ParseIP("198.18.20.2")}}
		}
		_ = w.WriteMsg(answer)
	})}
	defer dnsServer.Shutdown()
	go func() { _ = dnsServer.ActivateAndServe() }()
	fmt.Println("SCAN_DETECT_PEER_READY")
	<-time.After(35 * time.Second)
}

func TestScanDetectPolicyKernelPrivateNS(t *testing.T) {
	if os.Getenv("OPENSANDBOX_NFT_TEST") != "1" {
		t.Skip("requires opt-in private network namespace")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	current, err := os.Readlink("/proc/self/ns/net")
	require.NoError(t, err)
	if parent := os.Getenv("OSB_SCAN_DETECT_PARENT"); parent == "" {
		cmd := exec.CommandContext(ctx, "unshare", "--net", os.Args[0], "-test.run=^TestScanDetectPolicyKernelPrivateNS$", "-test.v", "-test.timeout=30s")
		cmd.Env = append(os.Environ(), "OSB_SCAN_DETECT_PARENT="+current)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		t.Logf("%s", out)
		return
	} else {
		require.NotEqual(t, parent, current)
	}
	dir := t.TempDir()
	peer := exec.CommandContext(ctx, "unshare", "--net", os.Args[0], "-test.run=^TestScanDetectPolicyPeer$", "-test.v", "-test.timeout=35s")
	peer.Env = append(os.Environ(), "OSB_SCAN_DETECT_PEER="+dir)
	stdout, err := peer.StdoutPipe()
	require.NoError(t, err)
	peer.Stderr = os.Stderr
	require.NoError(t, peer.Start())
	defer func() { _ = peer.Process.Kill(); _ = peer.Wait() }()
	scanner := bufio.NewScanner(stdout)
	ready := false
	for scanner.Scan() {
		if scanner.Text() == "SCAN_DETECT_PEER_READY" {
			ready = true
			break
		}
	}
	require.True(t, ready, "peer did not start")
	peerNS, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/net", peer.Process.Pid))
	require.NoError(t, err)
	require.NotEqual(t, current, peerNS)
	run := func(command string, args ...string) {
		out, err := exec.CommandContext(ctx, command, args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	run("ip", "link", "set", "lo", "up")
	run("ip", "link", "add", "scan0", "type", "veth", "peer", "name", "scan1")
	run("ip", "link", "set", "scan1", "netns", strconv.Itoa(peer.Process.Pid))
	run("ip", "addr", "add", "198.18.20.1/24", "dev", "scan0")
	run("ip", "link", "set", "scan0", "up")
	peerIP := func(args ...string) {
		run("nsenter", append([]string{"--target", strconv.Itoa(peer.Process.Pid), "--net", "ip"}, args...)...)
	}
	peerIP("addr", "add", "198.18.20.2/24", "dev", "scan1")
	peerIP("link", "set", "scan1", "up")
	peerIP("link", "set", "lo", "up")
	if mode := os.Getenv("OSB_SCAN_MAIN_MODE"); mode != "" {
		scanForwardMainFixture(t, ctx, mode, dir, peer.Process.Pid, current)
		return
	}
	t.Setenv(constants.EnvScanDetection, "detect")
	t.Setenv(constants.EnvDNSUpstream, "198.18.20.2:53")
	t.Setenv("OTEL_METRICS_EXPORTER", "none")
	original := log.Logger
	defer func() { log.Logger = original }()
	for _, tc := range []struct {
		name, mode            string
		dns, webhook, deliver bool
	}{
		{"allowed", "dns+nft", true, true, true},
		{"http denied", "dns+nft", true, false, false},
		{"dns denied", "dns+nft", false, true, false},
		{"forward marked only", "forward", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvEgressMode, tc.mode)
			for _, name := range []string{"dns", "delivered"} {
				_ = os.Remove(filepath.Join(dir, name))
			}
			rules := `{"defaultAction":"deny"}`
			// Port-scoped policy rules cover TCP only. Allowing the resolver
			// IP admits UDP DNS; a specific TCP deny still blocks notification.
			if tc.dns {
				rules = `{"defaultAction":"deny","egress":[{"action":"allow","target":"198.18.20.2"}]}`
				if !tc.webhook {
					rules = `{"defaultAction":"deny","egress":[{"action":"allow","target":"198.18.20.2"},{"action":"deny","target":"198.18.20.2","ports":[19090]}]}`
				}
			} else if tc.webhook {
				rules = `{"defaultAction":"deny","egress":[{"action":"allow","target":"198.18.20.2","ports":[19090]}]}`
			}
			parsed, err := policy.ParsePolicy(rules)
			require.NoError(t, err)
			mgr := nftables.NewManagerWithOptions(nftables.Options{ControlTraffic: len(config.ScanControlMarksFromEnv()) > 0})
			require.NoError(t, mgr.ApplyStatic(ctx, parsed))
			if tc.mode == "forward" {
				require.NoError(t, iptables.SetupForwardRedirect(15001))
			}
			// Ordinary business traffic follows exactly the same policy, including
			// in forward mode where only the trusted control socket avoids capture.
			dialCtx, stop := context.WithTimeout(ctx, 150*time.Millisecond)
			business, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", "198.18.20.2:19090")
			stop()
			if tc.webhook {
				require.NoError(t, err)
				business.Close()
			} else {
				require.Error(t, err)
			}
			logfile := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "-")+".log")
			logger := slogger.MustNew(slogger.Config{Level: "info", OutputPaths: []string{logfile}})
			log.Logger = logger
			cfg := scan.Config{Mode: "detect", Detector: scandetection.DefaultConfig(), Webhook: "http://notify.invalid:19090"}
			cfg.Detector.CanaryCIDRHits = 1
			scanRt, err := scan.NewRuntime(ctx, cfg, &fakeScanFence{})
			require.NoError(t, err)
			require.NoError(t, scanRt.ConfigureDNS())
			attempt, stop := context.WithTimeout(ctx, time.Second)
			scanRt.Start(attempt, &fakeScanDNS{})
			scanRt.Observe(droptelemetry.Packet{DstIP: netip.MustParseAddr("169.254.169.254"), DstPort: 443, Proto: "tcp"})
			<-scanRt.Done()
			stop()
			scanRt.Close()
			_ = logger.Sync()
			data, err := os.ReadFile(logfile)
			require.NoError(t, err)
			require.Contains(t, string(data), `"opensandbox.event":"egress.scan_detected"`)
			require.False(t, scanRt.Active())
			_, err = os.Stat(filepath.Join(dir, "delivered"))
			require.Equal(t, tc.deliver, err == nil)
			_, err = os.Stat(filepath.Join(dir, "dns"))
			require.Equal(t, tc.dns || tc.mode == "forward", err == nil)
			t.Logf("local_event=egress.scan_detected delivery=%t dns_allowed=%t ordinary_business_allowed=%t", tc.deliver, tc.dns || tc.mode == "forward", tc.webhook)
			log.Logger = original
		})
	}
	t.Run("configured quarantine control lifecycle", func(t *testing.T) {
		t.Setenv(constants.EnvEgressMode, "dns+nft")
		t.Setenv(constants.EnvScanDetection, "quarantine")
		t.Setenv(droptelemetry.EnvMode, "sample")
		t.Setenv(constants.EnvEgressHTTPAddr, ":18443")
		t.Setenv("OPENSANDBOX_EGRESS_QUARANTINE_ALLOW_INGRESS_PORTS", "19090")
		cfg, err := scan.ConfigFromEnv("", "dns+nft", os.LookupEnv)
		require.NoError(t, err)
		cfg.Detector.CanaryCIDRHits = 1
		for _, port := range cfg.Ingress {
			listener, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
			require.NoError(t, err)
			defer listener.Close()
			go func() {
				for {
					c, err := listener.Accept()
					if err != nil {
						return
					}
					go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
				}
			}()
		}
		scanRt, err := scan.NewRuntime(ctx, cfg, nil)
		require.NoError(t, err)
		scanRt.Start(ctx, &fakeScanDNS{})
		defer scanRt.Close()
		scanRt.Observe(droptelemetry.Packet{DstIP: netip.MustParseAddr("169.254.169.254"), DstPort: 443, Proto: "tcp"})
		<-scanRt.Done()
		require.True(t, scanRt.Active())
		check := func() {
			for _, port := range []int{18443, 19090, 18081} {
				probe := exec.CommandContext(ctx, "nsenter", "--target", strconv.Itoa(peer.Process.Pid), "--net", os.Args[0], "-test.run=^TestScanDetectPolicyPeer$")
				probe.Env = append(os.Environ(), fmt.Sprintf("OSB_SCAN_CONTROL_PROBE=198.18.20.1:%d", port))
				if port == 18081 {
					probe.Env = append(probe.Env, "OSB_SCAN_CONTROL_DENY=1")
				}
				out, err := probe.CombinedOutput()
				require.NoError(t, err, "configured ingress %d: %s", port, out)
			}
		}
		apply := func(rt *scan.Runtime) *nftables.Manager {
			manager, err := sidecar.CreateNftManager("dns+nft", nil, nil, rt.ControlReplyPorts())
			require.NoError(t, err)
			allow, err := policy.ParsePolicy(`{"defaultAction":"allow"}`)
			require.NoError(t, err)
			require.NoError(t, manager.ApplyStatic(ctx, allow))
			_, err = manager.ApplyStaticComputingEstablishedDrops(ctx, allow, policy.DefaultDenyPolicy())
			require.NoError(t, err)
			return manager
		}
		manager := apply(scanRt)
		check()
		require.NoError(t, manager.ApplyStatic(ctx, policy.DefaultDenyPolicy()))
		check()
		restored, err := scan.NewRuntime(ctx, cfg, nil)
		require.NoError(t, err)
		restoredDNS := &fakeScanDNS{}
		restored.Start(ctx, restoredDNS)
		defer restored.Close()
		require.True(t, restoredDNS.active.Load())
		require.True(t, restored.Active())
		apply(restored)
		check()
		denied, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		defer cancel()
		business, err := (&net.Dialer{}).DialContext(denied, "tcp", "198.18.20.2:19090")
		if business != nil {
			business.Close()
		}
		require.Error(t, err)
		t.Log("configured API=18443 forensic=19090 replies survive CatchAll, replacement and restored startup; other connections denied")
	})

}

func TestScanForwardMainProcess(t *testing.T) {
	if os.Getenv("OSB_SCAN_MAIN_PROCESS") != "1" {
		return
	}
	current, err := os.Readlink("/proc/self/ns/net")
	require.NoError(t, err)
	require.Equal(t, os.Getenv("OSB_SCAN_MAIN_PRIVATE_NS"), current)
	require.NotEqual(t, os.Getenv("OSB_SCAN_DETECT_PARENT"), current)
	main()
}

func TestScanForwardMainKernelPrivateNS(t *testing.T) {
	if os.Getenv("OPENSANDBOX_NFT_TEST") != "1" {
		t.Skip("requires opt-in private network namespace")
	}
	current, err := os.Readlink("/proc/self/ns/net")
	require.NoError(t, err)
	for _, mode := range []string{"off", "detect", "quarantine"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "unshare", "--net", os.Args[0], "-test.run=^TestScanDetectPolicyKernelPrivateNS$", "-test.v", "-test.timeout=30s")
			cmd.Env = append(os.Environ(), "OSB_SCAN_DETECT_PARENT="+current, "OSB_SCAN_MAIN_MODE="+mode)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			t.Logf("%s", out)
		})
	}
}

func scanForwardMainFixture(t *testing.T, ctx context.Context, mode, dir string, peerPID int, ns string) {
	t.Helper()
	logfile := filepath.Join(dir, "main.log")
	output, err := os.Create(logfile)
	require.NoError(t, err)
	defer output.Close()
	defer func() {
		if t.Failed() {
			data, _ := os.ReadFile(logfile)
			t.Logf("main output: %s", data)
		}
	}()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestScanForwardMainProcess$", "-test.timeout=25s")
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "OPENSANDBOX_EGRESS_") && !strings.HasPrefix(entry, "DROP_") && !strings.HasPrefix(entry, "OTEL_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "OSB_SCAN_MAIN_PROCESS=1", "OSB_SCAN_MAIN_PRIVATE_NS="+ns, constants.EnvEgressMode+"=forward", constants.EnvScanDetection+"="+mode, constants.EnvUpstreamProxy+"=http://198.18.20.2:19090", constants.EnvUpstreamProxyAuth+"=Bearer local-fixture", constants.EnvEgressHTTPAddr+"=:18443", constants.EnvDNSUpstream+"=198.18.20.2:53", "OPENSANDBOX_EGRESS_REDIRECT_BACKEND=nft", "OTEL_METRICS_EXPORTER=none", droptelemetry.EnvMode+"=sample", constants.EnvSandboxID+"=cdfix-forward-fixture", "OPENSANDBOX_EGRESS_SCAN_CANARY_CIDRS=198.18.20.0/24", "OPENSANDBOX_EGRESS_SCAN_CANARY_CIDR_HITS=1", "OPENSANDBOX_EGRESS_QUARANTINE_WEBHOOK=http://198.18.20.2:19090")
	cmd.Stdout = output
	cmd.Stderr = output
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}()
	client := &http.Client{Timeout: 300 * time.Millisecond, Transport: &http.Transport{}}
	ready := "/scan/ready/" + mode
	if mode == "off" {
		ready = "/healthz"
	}
	checkReady := func() bool {
		response, err := client.Get("http://127.0.0.1:18443" + ready)
		if err != nil {
			return false
		}
		response.Body.Close()
		return response.StatusCode == 200
	}
	require.Eventually(t, checkReady, 8*time.Second, 30*time.Millisecond)
	rules, err := exec.CommandContext(ctx, "nft", "list", "table", "inet", "opensandbox").CombinedOutput()
	require.NoError(t, err)
	require.Contains(t, string(rules), "policy drop")
	redirect, err := exec.CommandContext(ctx, "nft", "list", "table", "ip", "opensandbox_forward_redirect").CombinedOutput()
	require.NoError(t, err)
	require.Contains(t, string(redirect), fmt.Sprintf("redirect to :%d", constants.DefaultForwarderPort))
	require.Equal(t, mode != "off", strings.Contains(string(redirect), "0x00000010"))
	if mode == "off" {
		response, err := client.Get("http://127.0.0.1:18443/scan/ready/detect")
		require.NoError(t, err)
		response.Body.Close()
		require.Equal(t, 404, response.StatusCode)
	}
	c, err := net.DialTimeout("tcp", "198.18.20.2:19091", time.Second)
	require.NoError(t, err)
	_ = c.SetDeadline(time.Now().Add(time.Second))
	_, _ = c.Write([]byte("normal denied request"))
	_, err = c.Read(make([]byte, 1))
	c.Close()
	require.Error(t, err)
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(dir, "gateway")); return err == nil }, time.Second, 10*time.Millisecond)
	if mode != "off" {
		udp, err := net.Dial("udp", "198.18.20.2:19092")
		require.NoError(t, err)
		defer udp.Close()
		require.Eventually(t, func() bool {
			_, _ = udp.Write([]byte("synthetic denied sample"))
			_, err := os.Stat(filepath.Join(dir, "delivered"))
			return err == nil
		}, 5*time.Second, 100*time.Millisecond)
		require.True(t, checkReady(), "readiness must survive configured quarantine")
		probe := exec.CommandContext(ctx, "nsenter", "--target", strconv.Itoa(peerPID), "--net", os.Args[0], "-test.run=^TestScanDetectPolicyPeer$")
		probe.Env = append(os.Environ(), "OSB_SCAN_READY_URL=http://198.18.20.1:18443"+ready)
		out, err := probe.CombinedOutput()
		require.NoError(t, err, "API control path: %s", out)
	}
	_, err = exec.CommandContext(ctx, "nft", "list", "table", "inet", "opensandbox_containment").CombinedOutput()
	require.Equal(t, mode == "quarantine", err == nil)
	t.Logf("actual main forward+%s: readiness/capture/gateway denial verified; scoped scan checks=%t", mode, mode != "off")
}
