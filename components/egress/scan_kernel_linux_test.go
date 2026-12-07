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
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/events"
	"github.com/alibaba/opensandbox/egress/pkg/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/scandetection"
	"github.com/stretchr/testify/require"
)

func TestScanDetectionKernelPrivateNS(t *testing.T) {
	if os.Getenv("OPENSANDBOX_NFT_TEST") != "1" {
		t.Skip("requires opt-in private network namespace")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	current, err := os.Readlink("/proc/self/ns/net")
	require.NoError(t, err)
	if parent := os.Getenv("OSB_SCAN_RUNTIME_PARENT_NS"); parent == "" {
		cmd := exec.CommandContext(ctx, "unshare", "--net", os.Args[0], "-test.run=^TestScanDetectionKernelPrivateNS$", "-test.v", "-test.timeout=30s")
		cmd.Env = append(os.Environ(), "OSB_SCAN_RUNTIME_PARENT_NS="+current)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		t.Logf("%s", out)
		return
	} else {
		require.NotEqual(t, parent, current)
	}
	for _, args := range [][]string{{"link", "set", "lo", "up"}, {"link", "add", "sample0", "type", "dummy"}, {"addr", "add", "198.18.10.1/24", "dev", "sample0"}, {"link", "set", "sample0", "up"}} {
		out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	t.Setenv(constants.EnvScanDetection, "quarantine")
	t.Setenv(constants.EnvSandboxID, "scan-kernel-fixture")
	t.Setenv(constants.EnvDNSUpstream, "127.0.0.53:53")
	t.Setenv(droptelemetry.EnvMode, "sample")
	t.Setenv(droptelemetry.EnvRate, "1000/second")
	delivered := make(chan events.ScanEvent, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev events.ScanEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			w.WriteHeader(400)
			return
		}
		select {
		case delivered <- ev:
		default:
		}
		w.WriteHeader(204)
	}))
	defer server.Close()
	cfg := scanConfiguration{mode: "quarantine", detector: scandetection.DefaultConfig(), ingress: []uint16{18080}, webhook: server.URL}
	cfg.detector.CanaryCIDRs = []netip.Prefix{netip.MustParsePrefix("198.18.10.0/24")}
	cfg.detector.CanaryPorts = nil
	scan, err := newScanRuntime(ctx, cfg, nil)
	require.NoError(t, err)
	require.NoError(t, scan.configureDNS())
	dns := &fakeScanDNS{}
	scan.start(ctx, dns)
	defer scan.close()
	// Bind/probe before installing sample rules, with no host module changes.
	rt, stop, err := startDropTelemetry(ctx, nftables.TableName, nftables.RunDropProbe, nil, scan.observe)
	require.NoError(t, err)
	defer stop()
	mgr := nftables.NewManagerWithOptions(nftables.Options{DropTelemetry: rt, ControlTraffic: true})
	require.NoError(t, mgr.ApplyStatic(ctx, policy.DefaultDenyPolicy()))
	for i := 0; i < 8 && !scan.active.Load(); i++ {
		c, err := net.DialTimeout("tcp", "198.18.10.2:12345", 150*time.Millisecond)
		require.Error(t, err)
		if c != nil {
			c.Close()
		}
		udp, err := net.Dial("udp", "198.18.10.2:12346")
		require.NoError(t, err)
		_, _ = udp.Write([]byte("denied probe"))
		udp.Close()
	}
	select {
	case ev := <-delivered:
		require.Equal(t, "egress.quarantined", ev.Event)
		require.Equal(t, "canary_cidr", ev.Trigger)
		require.Equal(t, "sidecar", ev.Profile)
		require.Equal(t, "scan-kernel-fixture", ev.SandboxID)
		require.Contains(t, ev.Evidence, "198.18.10.2:12345")
		require.Contains(t, ev.Evidence, "198.18.10.2:12346")
		require.LessOrEqual(t, len(ev.Evidence), 16)
	case <-time.After(5 * time.Second):
		t.Fatal("NFLOG -> detector -> containment -> webhook did not complete (check NFLOG capability)")
	}
	require.True(t, scan.active.Load())
	require.True(t, dns.active.Load())
	restored, err := newScanRuntime(ctx, cfg, nil)
	require.NoError(t, err)
	restoredDNS := &fakeScanDNS{}
	restored.start(ctx, restoredDNS)
	defer restored.close()
	require.True(t, restoredDNS.active.Load())
	restored.observe(droptelemetry.Packet{DstIP: netip.MustParseAddr("198.18.10.2"), DstPort: 12345, Proto: "tcp"})
	require.Empty(t, restored.samples)
	require.Empty(t, delivered)
	out, err := exec.CommandContext(ctx, "nft", "list", "table", "inet", "opensandbox_containment").CombinedOutput()
	require.NoError(t, err)
	require.True(t, strings.Contains(string(out), "priority mangle") || strings.Contains(string(out), "priority -150"), fmt.Sprint(out))
}
