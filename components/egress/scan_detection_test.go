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

package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/events"
	"github.com/alibaba/opensandbox/egress/pkg/scandetection"
	inttelemetry "github.com/alibaba/opensandbox/internal/telemetry"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func scanLookup(values map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := values[k]; return v, ok }
}

func TestScanConfiguration(t *testing.T) {
	c, err := scanConfigFromEnv("", constants.PolicyDnsOnly, scanLookup(nil))
	require.NoError(t, err)
	require.Equal(t, "off", c.mode)
	for _, mode := range []string{"dns+nft", "forward"} {
		c, err = scanConfigFromEnv("", mode, scanLookup(map[string]string{constants.EnvScanDetection: "quarantine", droptelemetry.EnvMode: "sample"}))
		require.NoError(t, err)
		require.Equal(t, []uint16{18080}, c.ingress)
	}
	for _, v := range []map[string]string{
		{constants.EnvScanDetection: "invalid"},
		{constants.EnvScanDetection: "detect"},
		{constants.EnvScanDetection: "detect", droptelemetry.EnvMode: "sample", "OPENSANDBOX_EGRESS_SCAN_IP_FANOUT": "0"},
		{constants.EnvScanDetection: "detect", droptelemetry.EnvMode: "sample", "OPENSANDBOX_EGRESS_SCAN_CANARY_CIDRS": "bad"},
		{constants.EnvScanDetection: "detect", droptelemetry.EnvMode: "sample", "OPENSANDBOX_EGRESS_QUARANTINE_WEBHOOK": "file:///tmp/x"},
		{constants.EnvScanDetection: "detect", droptelemetry.EnvMode: "sample", "OPENSANDBOX_EGRESS_QUARANTINE_ALLOW_INGRESS_PORTS": "0"},
	} {
		_, err = scanConfigFromEnv("", "dns+nft", scanLookup(v))
		require.Error(t, err)
	}
	_, err = scanConfigFromEnv("", "dns", scanLookup(map[string]string{constants.EnvScanDetection: "detect", droptelemetry.EnvMode: "sample"}))
	require.Error(t, err)
	c, err = scanConfigFromEnv("", "dns+nft", scanLookup(map[string]string{constants.EnvScanDetection: "detect", droptelemetry.EnvMode: "sample", "OPENSANDBOX_EGRESS_SCAN_CANARY_CIDRS": "", "OPENSANDBOX_EGRESS_SCAN_CANARY_PORTS": ""}))
	require.NoError(t, err)
	require.Empty(t, c.detector.CanaryCIDRs)
	require.Empty(t, c.detector.CanaryPorts)
}

func TestScanConfigurationJSON(t *testing.T) {
	defaults := scandetection.DefaultConfig()
	for _, mode := range []string{"dns+nft", "forward"} {
		c, err := scanConfigFromEnv("", mode, scanLookup(map[string]string{
			constants.EnvScanConfig: `{"mode":"quarantine"}`,
			droptelemetry.EnvMode:   "sample",
		}))
		require.NoError(t, err)
		require.Equal(t, "quarantine", c.mode)
		require.Equal(t, defaults, c.detector)
		require.Equal(t, []uint16{18080}, c.ingress)
	}

	// Explicit empty slices disable canaries; omitted fields retain defaults.
	c, err := scanConfigFromEnv("", "dns+nft", scanLookup(map[string]string{
		constants.EnvScanConfig: `{"mode":"detect","canary_cidrs":[],"canary_ports":[]}`,
		droptelemetry.EnvMode:   "sample",
	}))
	require.NoError(t, err)
	require.Empty(t, c.detector.CanaryCIDRs)
	require.Empty(t, c.detector.CanaryPorts)
	require.Equal(t, defaults.CanaryCIDRHits, c.detector.CanaryCIDRHits)

	// Full JSON config overrides thresholds, canaries, ingress ports, and webhook,
	// and ignores legacy flat env vars when EnvScanConfig is set.
	c, err = scanConfigFromEnv("", "dns+nft", scanLookup(map[string]string{
		constants.EnvScanConfig:                 `{"mode":"quarantine","canary_cidrs":["10.0.0.0/8"],"canary_ports":[2222],"canary_cidr_hits":7,"canary_port_hosts":4,"port_fanout":20,"ip_fanout":40,"allow_ingress_ports":[19090],"webhook":"https://soc.internal.example/hook"}`,
		constants.EnvScanDetection:              "detect",
		"OPENSANDBOX_EGRESS_SCAN_IP_FANOUT":     "999",
		"OPENSANDBOX_EGRESS_QUARANTINE_WEBHOOK": "https://legacy.invalid/hook",
		droptelemetry.EnvMode:                   "sample",
		constants.EnvEgressHTTPAddr:             ":18443",
	}))
	require.NoError(t, err)
	require.Equal(t, "quarantine", c.mode)
	require.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, c.detector.CanaryCIDRs)
	require.Equal(t, []uint16{2222}, c.detector.CanaryPorts)
	require.Equal(t, 7, c.detector.CanaryCIDRHits)
	require.Equal(t, 4, c.detector.CanaryPortHosts)
	require.Equal(t, 20, c.detector.PortFanout)
	require.Equal(t, 40, c.detector.IPFanout)
	require.Equal(t, []uint16{19090, 18443}, c.ingress)
	require.Equal(t, "https://soc.internal.example/hook", c.webhook)

	// JSON mode="off" takes precedence over legacy EnvScanDetection.
	c, err = scanConfigFromEnv("", "dns+nft", scanLookup(map[string]string{
		constants.EnvScanConfig:    `{"mode":"off"}`,
		constants.EnvScanDetection: "quarantine",
	}))
	require.NoError(t, err)
	require.Equal(t, "off", c.mode)

	// Fail closed on malformed JSON, null, missing mode, unknown fields, trailing data, or invalid values.
	for _, v := range []map[string]string{
		{constants.EnvScanConfig: `{invalid`, constants.EnvScanDetection: "detect", droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `null`, constants.EnvScanDetection: "quarantine", droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `{}`, constants.EnvScanDetection: "quarantine", droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `{"canary_cidrs":[]}`, constants.EnvScanDetection: "quarantine", droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `[]`, droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `{"mode":"detect","unknown":true}`, droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `{"mode":"detect"} trailing`, droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `{"mode":"invalid"}`, droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `{"mode":"detect"}`},
		{constants.EnvScanConfig: `{"mode":"detect","canary_cidrs":[""]}`, droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `{"mode":"detect","canary_cidrs":["bad"]}`, droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `{"mode":"detect","canary_ports":[0]}`, droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `{"mode":"detect","canary_ports":[65536]}`, droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `{"mode":"detect","ip_fanout":0}`, droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `{"mode":"detect","allow_ingress_ports":[0]}`, droptelemetry.EnvMode: "sample"},
		{constants.EnvScanConfig: `{"mode":"detect","webhook":"file:///tmp/x"}`, droptelemetry.EnvMode: "sample"},
	} {
		_, err = scanConfigFromEnv("", "dns+nft", scanLookup(v))
		require.Error(t, err, "expected error for %v", v)
	}
}

func TestScanDetectionModeResolution(t *testing.T) {
	require.Equal(t, "", constants.ScanDetectionMode(scanLookup(nil)))
	require.Equal(t, "detect", constants.ScanDetectionMode(scanLookup(map[string]string{
		constants.EnvScanDetection: "detect",
	})))
	require.Equal(t, "quarantine", constants.ScanDetectionMode(scanLookup(map[string]string{
		constants.EnvScanConfig:    `{"mode":"quarantine"}`,
		constants.EnvScanDetection: "detect",
	})))
	// Malformed or null JSON must not silently fall back to legacy EnvScanDetection.
	require.Equal(t, "", constants.ScanDetectionMode(scanLookup(map[string]string{
		constants.EnvScanConfig:    `{bad`,
		constants.EnvScanDetection: "quarantine",
	})))
	require.Equal(t, "", constants.ScanDetectionMode(scanLookup(map[string]string{
		constants.EnvScanConfig:    `null`,
		constants.EnvScanDetection: "quarantine",
	})))
}

type fakeScanFence struct {
	present bool
	err     error
	calls   atomic.Int32
}

func (f *fakeScanFence) Present(context.Context) (bool, error) { return f.present, f.err }
func (f *fakeScanFence) Ensure(context.Context) error          { f.calls.Add(1); return f.err }

type fakeScanDNS struct{ active atomic.Bool }

func (d *fakeScanDNS) SetQuarantined(v bool) { d.active.Store(v) }

func TestScanRuntimeRecoveryAndEligibility(t *testing.T) {
	c := scanConfiguration{mode: "quarantine", detector: scandetection.DefaultConfig()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &fakeScanFence{present: true}
	s, err := newScanRuntime(ctx, c, f)
	require.NoError(t, err)
	dns := &fakeScanDNS{}
	s.start(ctx, dns)
	defer s.close()
	require.True(t, dns.active.Load())
	require.True(t, s.active.Load())
	for i := 0; i < 10; i++ {
		s.observe(droptelemetry.Packet{DstIP: netip.MustParseAddr("169.254.169.254"), DstPort: 443, Proto: "tcp"})
	}
	require.Empty(t, s.samples)
	require.Zero(t, f.calls.Load())
	_, err = newScanRuntime(ctx, c, &fakeScanFence{err: errors.New("unknown")})
	require.Error(t, err)
	off, err := newScanRuntime(ctx, scanConfiguration{mode: "off"}, f)
	require.NoError(t, err)
	require.Nil(t, off)
}

func TestScanRuntimeDetectAndQuarantine(t *testing.T) {
	for _, mode := range []string{"detect", "quarantine"} {
		t.Run(mode, func(t *testing.T) {
			c := scanConfiguration{mode: mode, detector: scandetection.DefaultConfig()}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := &fakeScanFence{}
			s, err := newScanRuntime(ctx, c, f)
			require.NoError(t, err)
			dns := &fakeScanDNS{}
			s.start(ctx, dns)
			defer s.close()
			for i := 0; i < 5; i++ {
				s.observe(droptelemetry.Packet{DstIP: netip.MustParseAddr("169.254.169.254"), DstPort: 443, Proto: "tcp"})
			}
			select {
			case <-s.done:
			case <-time.After(time.Second):
				t.Fatal("scan worker did not finish")
			}
			require.Equal(t, mode == "quarantine", s.active.Load())
			require.Equal(t, mode == "quarantine", dns.active.Load())
			if mode == "quarantine" {
				require.EqualValues(t, 1, f.calls.Load())
			} else {
				require.Zero(t, f.calls.Load())
			}
		})
	}
}

func TestScanRuntimeFailedContainmentCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := &fakeScanFence{}
	s, err := newScanRuntime(ctx, scanConfiguration{mode: "quarantine", detector: scandetection.DefaultConfig()}, f)
	require.NoError(t, err)
	f.err = errors.New("not confirmed")
	dns := &fakeScanDNS{}
	s.start(ctx, dns)
	s.samples <- scandetection.Detection{Trigger: scandetection.TriggerCanaryCIDR}
	require.Eventually(t, func() bool { return f.calls.Load() > 0 }, time.Second, time.Millisecond)
	require.False(t, s.active.Load())
	require.True(t, dns.active.Load())
	cancel()
	s.close()
}

func TestScanControlDNSUsesSnapshotsAndMarkedSockets(t *testing.T) {
	var queries atomic.Int32
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	dnsServer := &dns.Server{PacketConn: conn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		queries.Add(1)
		assert.Equal(t, "notify.invalid.", q.Question[0].Name)
		reply := new(dns.Msg)
		reply.SetReply(q)
		if q.Question[0].Qtype == dns.TypeA {
			reply.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.ParseIP("127.0.0.1")}}
		}
		_ = w.WriteMsg(reply)
	})}
	go func() { _ = dnsServer.ActivateAndServe() }()
	defer dnsServer.Shutdown()
	t.Setenv(constants.EnvDNSUpstream, conn.LocalAddr().String())
	var delivered atomic.Int32
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { delivered.Add(1); w.WriteHeader(204) }))
	defer httpServer.Close()
	_, port, err := net.SplitHostPort(httpServer.Listener.Addr().String())
	require.NoError(t, err)
	dir := t.TempDir()
	hosts := filepath.Join(dir, "hosts")
	resolv := filepath.Join(dir, "resolv.conf")
	require.NoError(t, os.WriteFile(resolv, []byte("nameserver 127.0.0.1\nsearch test.invalid\noptions ndots:5\n"), 0600))
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "http://notify.invalid.:"+port)
	for _, pinned := range []bool{true, false} {
		content := ""
		if pinned {
			content = "127.0.0.1 notify.invalid\n"
		}
		require.NoError(t, os.WriteFile(hosts, []byte(content), 0600))
		var socketCalls atomic.Int32
		control := func(string, string, syscall.RawConn) error { socketCalls.Add(1); return nil }
		dial, err := scanControlDNS(inttelemetry.MetricsDialEndpoint(), hosts, resolv, control)
		require.NoError(t, err)
		_, err = dial(context.Background(), "tcp", "notify.invalid:1")
		require.Error(t, err, "the endpoint port is pinned as well as its hostname")
		_, err = dial(context.Background(), "tcp", "unrelated.invalid:"+port)
		require.Error(t, err)
		require.Zero(t, socketCalls.Load(), "unexpected endpoints must fail before controlled DNS or TCP")
		// Mutating the source hosts file after startup must not redirect the pinned host.
		require.NoError(t, os.WriteFile(hosts, []byte("203.0.113.9 notify.invalid\n"), 0600))
		send, err := events.NewScanWebhook("http://notify.invalid:"+port, dial)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		send(ctx, events.ScanEvent{Event: "egress.scan_detected"})
		cancel()
		require.Positive(t, socketCalls.Load())
		if pinned {
			require.Zero(t, queries.Load())
		} else {
			require.Positive(t, queries.Load())
			require.GreaterOrEqual(t, socketCalls.Load(), int32(2), "DNS and HTTP both use the controlled dialer")
		}
	}
	require.EqualValues(t, 2, delivered.Load())
}

func TestScanReadinessIsModeSpecific(t *testing.T) {
	t.Setenv(constants.EnvScanConfig, "")
	for _, mode := range []string{"off", "detect", "quarantine"} {
		t.Setenv(constants.EnvScanDetection, mode)
		for _, m := range []string{"detect", "quarantine"} {
			w := httptest.NewRecorder()
			forwardHTTPHandler(func() error { return nil }).ServeHTTP(w, httptest.NewRequest("GET", "/scan/ready/"+m, nil))
			want := 404
			if m == mode {
				want = 200
			}
			require.Equal(t, want, w.Code)
		}
	}

	// EnvScanConfig JSON also drives readiness and overrides legacy EnvScanDetection.
	t.Setenv(constants.EnvScanDetection, "detect")
	for _, mode := range []string{"off", "detect", "quarantine"} {
		t.Setenv(constants.EnvScanConfig, `{"mode":"`+mode+`"}`)
		for _, m := range []string{"detect", "quarantine"} {
			w := httptest.NewRecorder()
			forwardHTTPHandler(func() error { return nil }).ServeHTTP(w, httptest.NewRequest("GET", "/scan/ready/"+m, nil))
			want := 404
			if m == mode {
				want = 200
			}
			require.Equal(t, want, w.Code)
		}
	}
}

func TestScanControlDNSDoesNotReplaceDefaultResolver(t *testing.T) {
	original := net.DefaultResolver
	var ordinaryDNS atomic.Int32
	sentinel := &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		ordinaryDNS.Add(1)
		return nil, errors.New("test DNS blocked")
	}}
	net.DefaultResolver = sentinel
	defer func() { net.DefaultResolver = original }()
	t.Setenv(constants.EnvDNSUpstream, "127.0.0.53:53")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "http://[fe80::1%25eth0]:4318")
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_METRICS_EXPORTER", "")
	s := &scanRuntime{cfg: scanConfiguration{webhook: "https://notify.invalid:443"}}
	require.NoError(t, s.configureDNS())
	require.Same(t, sentinel, net.DefaultResolver)
	require.NotNil(t, s.telemetryDialer())
	require.NotNil(t, s.webhookDial)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := (&net.Dialer{}).DialContext(ctx, "tcp", "ordinary.invalid:80")
	require.Error(t, err)
	require.Positive(t, ordinaryDNS.Load(), "ordinary clients retain the ordinary resolver")
}

func TestScanControlTrustBoundary(t *testing.T) {
	t.Setenv(constants.EnvScanConfig, "")
	for _, policyMode := range []string{"dns+nft", "forward"} {
		t.Setenv(constants.EnvEgressMode, policyMode)
		for _, mode := range []string{"off", "detect", "quarantine"} {
			t.Setenv(constants.EnvScanDetection, mode)
			trusted := mode == "quarantine" || mode == "detect" && policyMode == "forward"
			require.Equal(t, trusted, len(constants.ScanControlMarks()) > 0)
			options, err := parseNftOptions(nil)
			require.NoError(t, err)
			require.Equal(t, trusted, options.ControlTraffic, "policy=%s scan=%s", policyMode, mode)
		}
	}

	// EnvScanConfig JSON also drives ScanControlMarks and overrides legacy EnvScanDetection.
	t.Setenv(constants.EnvScanDetection, "quarantine")
	for _, policyMode := range []string{"dns+nft", "forward"} {
		t.Setenv(constants.EnvEgressMode, policyMode)
		for _, mode := range []string{"off", "detect", "quarantine"} {
			t.Setenv(constants.EnvScanConfig, `{"mode":"`+mode+`"}`)
			trusted := mode == "quarantine" || mode == "detect" && policyMode == "forward"
			require.Equal(t, trusted, len(constants.ScanControlMarks()) > 0)
			options, err := parseNftOptions(nil)
			require.NoError(t, err)
			require.Equal(t, trusted, options.ControlTraffic, "json policy=%s scan=%s", policyMode, mode)
		}
	}
}

func TestScanControlReplyPortsAreQuarantineOnly(t *testing.T) {
	var absent *scanRuntime
	require.Nil(t, absent.controlReplyPorts())
	for _, mode := range []string{"off", "detect", "quarantine"} {
		cfg, err := scanConfigFromEnv("", "dns+nft", scanLookup(map[string]string{constants.EnvScanDetection: mode, droptelemetry.EnvMode: "sample", constants.EnvEgressHTTPAddr: ":18443", "OPENSANDBOX_EGRESS_QUARANTINE_ALLOW_INGRESS_PORTS": "19090"}))
		require.NoError(t, err)
		scan := &scanRuntime{cfg: cfg}
		if mode != "quarantine" {
			require.Nil(t, scan.controlReplyPorts())
			continue
		}
		ports := scan.controlReplyPorts()
		require.Equal(t, []uint16{19090, 18443}, ports)
		ports[0] = 1
		require.Equal(t, uint16(19090), scan.controlReplyPorts()[0])
	}
}

func TestScanStartupModeSelection(t *testing.T) {
	for _, mode := range []string{"off", "detect", "quarantine"} {
		lookup := scanLookup(map[string]string{constants.EnvScanDetection: mode, droptelemetry.EnvMode: "sample"})
		for _, raw := range []string{"forward", " FORWARD ", "dns+nft"} {
			cfg, err := scanConfigForStartup("", raw, lookup)
			require.NoError(t, err)
			require.Equal(t, mode, cfg.mode)
		}
		for _, raw := range []string{"dns+forward", "forward+unknown", "unknown"} {
			_, err := scanConfigForStartup("", raw, lookup)
			if mode == "off" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		}
	}
}

func TestScanMixedForwardMainProcess(t *testing.T) {
	if os.Getenv("OSB_SCAN_MIXED_MAIN") == "1" {
		main()
	}
}

func TestScanMixedForwardMainRejected(t *testing.T) {
	t.Setenv(constants.EnvScanConfig, "")
	for _, scan := range []string{"off", "detect", "quarantine"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestScanMixedForwardMainProcess$")
		cmd.Env = append(os.Environ(), "OSB_SCAN_MIXED_MAIN=1", constants.EnvEgressMode+"=dns+forward", constants.EnvScanDetection+"="+scan, droptelemetry.EnvMode+"=sample")
		output, err := cmd.CombinedOutput()
		require.Error(t, err, "%s", output)
		require.NotContains(t, string(output), "forward mode ready")
		if scan == "off" {
			require.Contains(t, string(output), "forward cannot be combined")
		}
	}
}

func TestSubjectScanInterceptionCompatibility(t *testing.T) {
	for _, profile := range []string{"", constants.ProfileFastSandbox} {
		for _, scanMode := range []string{"off", "detect", "quarantine"} {
			for _, receiver := range []bool{false, true} {
				for _, transparent := range []bool{false, true} {
					err := validateSubjectScanInterception(profile, scanConfiguration{mode: scanMode}, fastSandboxInterceptionMode{installReceiver: receiver, credentialBound: receiver}, transparent)
					wantError := profile == constants.ProfileFastSandbox && scanMode == "quarantine" && !receiver && transparent
					if wantError {
						require.Error(t, err)
					} else {
						require.NoError(t, err)
					}
				}
			}
		}
	}
}
