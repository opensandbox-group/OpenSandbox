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
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/containment"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/events"
	"github.com/alibaba/opensandbox/egress/pkg/forwarder"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/scandetection"
	"github.com/alibaba/opensandbox/egress/pkg/telemetry"
	slogger "github.com/alibaba/opensandbox/internal/logger"
	inttelemetry "github.com/alibaba/opensandbox/internal/telemetry"
	"github.com/miekg/dns"
)

type scanConfiguration struct {
	mode     string
	detector scandetection.Config
	ingress  []uint16
	webhook  string
}

type scanConfigPayload struct {
	Mode              string    `json:"mode"`
	CanaryCIDRs       *[]string `json:"canary_cidrs,omitempty"`
	CanaryPorts       *[]int    `json:"canary_ports,omitempty"`
	CanaryCIDRHits    *int      `json:"canary_cidr_hits,omitempty"`
	CanaryPortHosts   *int      `json:"canary_port_hosts,omitempty"`
	PortFanout        *int      `json:"port_fanout,omitempty"`
	IPFanout          *int      `json:"ip_fanout,omitempty"`
	AllowIngressPorts []int     `json:"allow_ingress_ports,omitempty"`
	Webhook           string    `json:"webhook,omitempty"`
}

func parseScanConfigJSON(raw string) (scanConfigPayload, error) {
	var payload *scanConfigPayload
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&payload); err != nil {
		return scanConfigPayload{}, err
	}
	if payload == nil {
		return scanConfigPayload{}, fmt.Errorf("%s must be a JSON object", constants.EnvScanConfig)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return scanConfigPayload{}, fmt.Errorf("unexpected trailing data in %s", constants.EnvScanConfig)
	}
	return *payload, nil
}

func validateScanPortInts(ports []int) ([]uint16, error) {
	result := make([]uint16, 0, len(ports))
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("invalid scan port")
		}
		result = append(result, uint16(p))
	}
	return result, nil
}

func scanConfigForStartup(profile, rawMode string, lookup func(string) (string, bool)) (scanConfiguration, error) {
	mode, _ := constants.ParseEgressMode(rawMode)
	if constants.IsForwardMode(rawMode) {
		mode = constants.PolicyForward
	}
	return scanConfigFromEnv(profile, mode, lookup)
}

func scanConfigFromEnv(profile, mode string, lookup func(string) (string, bool)) (scanConfiguration, error) {
	c := scanConfiguration{mode: "off", detector: scandetection.DefaultConfig()}
	get := func(k string) string { v, _ := lookup(k); return strings.TrimSpace(v) }
	var jsonPayload *scanConfigPayload
	if rawJSON := get(constants.EnvScanConfig); rawJSON != "" {
		// Authoritative when set: never fall back to or merge with legacy flat env vars.
		parsed, err := parseScanConfigJSON(rawJSON)
		if err != nil {
			return c, fmt.Errorf("invalid %s: %w", constants.EnvScanConfig, err)
		}
		jsonPayload = &parsed
		c.mode = strings.TrimSpace(parsed.Mode)
		if c.mode == "" {
			return c, fmt.Errorf("%s requires explicit mode", constants.EnvScanConfig)
		}
	} else if v := get(constants.EnvScanDetection); v != "" {
		c.mode = v
	}
	if c.mode == "off" {
		return c, nil
	}
	if c.mode != "detect" && c.mode != "quarantine" {
		return c, fmt.Errorf("invalid scan mode")
	}
	if profile != constants.ProfileFastSandbox && !constants.ModeUsesNft(mode) && mode != constants.PolicyForward {
		return c, fmt.Errorf("scan detection requires an nft-enabled profile")
	}
	drop, err := droptelemetry.Parse(get)
	if err != nil || drop.Mode != droptelemetry.Sample {
		return c, fmt.Errorf("scan detection requires DROP_TELEMETRY=sample")
	}
	parsePorts := func(raw string) ([]uint16, error) {
		var result []uint16
		for _, v := range strings.Split(raw, ",") {
			if strings.TrimSpace(v) == "" {
				continue
			}
			n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 16)
			if err != nil || n == 0 {
				return nil, fmt.Errorf("invalid scan port")
			}
			result = append(result, uint16(n))
		}
		return result, nil
	}
	if jsonPayload != nil {
		if jsonPayload.CanaryCIDRs != nil {
			c.detector.CanaryCIDRs = make([]netip.Prefix, 0, len(*jsonPayload.CanaryCIDRs))
			for _, v := range *jsonPayload.CanaryCIDRs {
				p, err := netip.ParsePrefix(strings.TrimSpace(v))
				if err != nil {
					return c, err
				}
				c.detector.CanaryCIDRs = append(c.detector.CanaryCIDRs, p)
			}
		}
		if jsonPayload.CanaryPorts != nil {
			c.detector.CanaryPorts, err = validateScanPortInts(*jsonPayload.CanaryPorts)
			if err != nil {
				return c, err
			}
		}
		if jsonPayload.CanaryCIDRHits != nil {
			c.detector.CanaryCIDRHits = *jsonPayload.CanaryCIDRHits
		}
		if jsonPayload.CanaryPortHosts != nil {
			c.detector.CanaryPortHosts = *jsonPayload.CanaryPortHosts
		}
		if jsonPayload.PortFanout != nil {
			c.detector.PortFanout = *jsonPayload.PortFanout
		}
		if jsonPayload.IPFanout != nil {
			c.detector.IPFanout = *jsonPayload.IPFanout
		}
		c.ingress, err = validateScanPortInts(jsonPayload.AllowIngressPorts)
		if err != nil {
			return c, err
		}
		c.webhook = strings.TrimSpace(jsonPayload.Webhook)
	} else {
		if raw, ok := lookup("OPENSANDBOX_EGRESS_SCAN_CANARY_CIDRS"); ok {
			c.detector.CanaryCIDRs = nil
			for _, v := range strings.Split(raw, ",") {
				if strings.TrimSpace(v) == "" {
					continue
				}
				p, err := netip.ParsePrefix(strings.TrimSpace(v))
				if err != nil {
					return c, err
				}
				c.detector.CanaryCIDRs = append(c.detector.CanaryCIDRs, p)
			}
		}
		if raw, ok := lookup("OPENSANDBOX_EGRESS_SCAN_CANARY_PORTS"); ok {
			c.detector.CanaryPorts, err = parsePorts(raw)
			if err != nil {
				return c, err
			}
		}
		for _, v := range []struct {
			name   string
			target *int
		}{
			{"CANARY_CIDR_HITS", &c.detector.CanaryCIDRHits}, {"CANARY_PORT_HOSTS", &c.detector.CanaryPortHosts}, {"PORT_FANOUT", &c.detector.PortFanout}, {"IP_FANOUT", &c.detector.IPFanout},
		} {
			if raw := get("OPENSANDBOX_EGRESS_SCAN_" + v.name); raw != "" {
				n, err := strconv.Atoi(raw)
				if err != nil {
					return c, err
				}
				*v.target = n
			}
		}
		c.ingress, err = parsePorts(get("OPENSANDBOX_EGRESS_QUARANTINE_ALLOW_INGRESS_PORTS"))
		if err != nil {
			return c, err
		}
		c.webhook = get("OPENSANDBOX_EGRESS_QUARANTINE_WEBHOOK")
	}
	if _, err := scandetection.New(c.detector); err != nil {
		return c, err
	}
	if profile == constants.ProfileFastSandbox {
		if c.mode == "quarantine" && get(constants.EnvEgressPolicyDir) == "" {
			return c, fmt.Errorf("subject quarantine requires POLICY_DIR")
		}
		if len(c.ingress) != 0 {
			return c, fmt.Errorf("subject quarantine has no ingress exceptions")
		}
	} else {
		_, port, err := net.SplitHostPort(envValue(get, constants.EnvEgressHTTPAddr, constants.DefaultEgressServerAddr))
		if err != nil {
			return c, err
		}
		ports, err := parsePorts(port)
		if err != nil || len(ports) != 1 {
			return c, fmt.Errorf("invalid egress API port")
		}
		c.ingress = append(c.ingress, ports[0])
		if _, err := containment.New(c.ingress, nil); err != nil {
			return c, err
		}
	}
	if c.webhook != "" {
		if _, err := events.NewScanWebhook(c.webhook, nil); err != nil {
			return c, err
		}
	}
	return c, nil
}
func envValue(get func(string) string, key, fallback string) string {
	if v := get(key); v != "" {
		return v
	}
	return fallback
}

type scanFence interface {
	Present(context.Context) (bool, error)
	Ensure(context.Context) error
}
type quarantineDNS interface{ SetQuarantined(bool) }
type scanRuntime struct {
	webhookDial   func(context.Context, string, string) (net.Conn, error)
	telemetryDial func(context.Context, string, string) (net.Conn, error)
	cfg           scanConfiguration
	detector      *scandetection.Detector
	fence         scanFence
	active        atomic.Bool
	started       atomic.Bool
	samples       chan scandetection.Detection
	cancel        context.CancelFunc
	done          chan struct{}
	startOnce     sync.Once
}

func newScanRuntime(ctx context.Context, c scanConfiguration, f scanFence) (*scanRuntime, error) {
	if c.mode == "off" {
		return nil, nil
	}
	var err error
	if f == nil {
		f, err = containment.New(c.ingress, nil)
		if err != nil {
			return nil, err
		}
	}
	d, err := scandetection.New(c.detector)
	if err != nil {
		return nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	present, err := f.Present(probeCtx)
	if err != nil {
		return nil, err
	}
	s := &scanRuntime{cfg: c, detector: d, fence: f, samples: make(chan scandetection.Detection, 1), done: make(chan struct{})}
	s.active.Store(present)
	telemetry.SetQuarantineActive(present)
	if present {
		log.Logger.With(slogger.Field{Key: "opensandbox.event", Value: "egress.quarantine_restored"}, slogger.Field{Key: "quarantine_active", Value: true}, slogger.Field{Key: "sandbox_id", Value: os.Getenv(constants.EnvSandboxID)}, slogger.Field{Key: "profile", Value: "sidecar"}).Warnf("restored persistent sidecar containment")
	}
	return s, nil
}

func (s *scanRuntime) observe(p droptelemetry.Packet) {
	if s == nil || !s.started.Load() || s.active.Load() {
		return
	}
	if ev := s.detector.Observe(time.Now(), p); ev != nil {
		select {
		case s.samples <- *ev:
		default:
		}
	}
}

func (s *scanRuntime) start(ctx context.Context, dns quarantineDNS) {
	if s == nil {
		return
	}
	s.startOnce.Do(func() {
		dns.SetQuarantined(s.active.Load())
		workerCtx, cancel := context.WithCancel(ctx)
		s.cancel = cancel
		s.started.Store(true)
		go func() {
			defer close(s.done)
			select {
			case <-workerCtx.Done():
				return
			case ev := <-s.samples:
				if s.cfg.mode == "quarantine" {
					dns.SetQuarantined(true)
					for {
						applyCtx, stop := context.WithTimeout(workerCtx, 5*time.Second)
						err := s.fence.Ensure(applyCtx)
						stop()
						if err == nil {
							break
						}
						log.Errorf("sidecar containment unconfirmed; retrying: %v", err)
						timer := time.NewTimer(time.Second)
						select {
						case <-workerCtx.Done():
							timer.Stop()
							return
						case <-timer.C:
						}
					}
					s.active.Store(true)
					telemetry.SetQuarantineActive(true)
					telemetry.RecordQuarantine(string(ev.Trigger))
				}
				s.publish(workerCtx, ev)
			}
		}()
	})
}

func (s *scanRuntime) publish(ctx context.Context, ev scandetection.Detection) {
	event := "egress.scan_detected"
	if s.cfg.mode == "quarantine" {
		event = "egress.quarantined"
	}
	evidence := make([]string, 0, len(ev.Evidence))
	for _, ep := range ev.Evidence {
		evidence = append(evidence, ep.String())
	}
	id := os.Getenv(constants.EnvSandboxID)
	log.Logger.With(slogger.Field{Key: "opensandbox.event", Value: event}, slogger.Field{Key: "sandbox_id", Value: id}, slogger.Field{Key: "profile", Value: "sidecar"}, slogger.Field{Key: "trigger", Value: string(ev.Trigger)}, slogger.Field{Key: "evidence", Value: evidence}, slogger.Field{Key: "quarantine_active", Value: s.active.Load()}).Warnf("sidecar scan detection")
	if s.cfg.webhook != "" {
		if s.webhookDial == nil {
			log.Errorf("scan notification dialer is not initialized")
			return
		}
		send, err := events.NewScanWebhook(s.cfg.webhook, s.webhookDial)
		if err != nil {
			log.Errorf("scan notification configuration: %v", err)
			return
		}
		send(ctx, events.ScanEvent{Event: event, SandboxID: id, Profile: "sidecar", Trigger: string(ev.Trigger), Evidence: evidence, Timestamp: ev.Timestamp})
	}
}

func (s *scanRuntime) close() {
	if s != nil && s.cancel != nil {
		s.cancel()
		<-s.done
	}
}

// A separate path makes old component images fail readiness instead of silently
// accepting a server-side scan switch they do not implement.
func registerScanReadiness(mux *http.ServeMux, health http.HandlerFunc) {
	mode := constants.ScanDetectionMode(os.LookupEnv)
	if mode == "detect" || mode == "quarantine" {
		mux.HandleFunc("/scan/ready/"+mode, health)
	}
}

// Control DNS is pinned to the egress-only resolver snapshot, and webhook host
// lookups never consult workload-writable hosts files or the loopback DNS proxy.
func scanControlDNS(destination, hostsPath, resolvPath string, control func(string, string, syscall.RawConn) error) (func(context.Context, string, string) (net.Conn, error), error) {
	servers, err := dnsproxy.DiscoverUpstreamsFrom(resolvPath)
	if err != nil {
		return nil, err
	}
	socket := &net.Dialer{Timeout: 5 * time.Second, Control: control}
	u, err := url.Parse(destination)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	literalHost := strings.ReplaceAll(host, "%25", "%")
	expectedPort := u.Port()
	if expectedPort == "" {
		expectedPort = "80"
		if u.Scheme == "https" {
			expectedPort = "443"
		}
	}
	pinned := dnsproxy.HostsFileIPs(host, hostsPath)
	if ip, err := netip.ParseAddr(literalHost); err == nil {
		pinned = []netip.Addr{ip}
	}
	names := dnsproxy.ExpandInfraDomainNames(host, resolvPath)
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		requested, port, err := net.SplitHostPort(address)
		if err != nil || !strings.EqualFold(strings.TrimSuffix(requested, "."), strings.TrimSuffix(host, ".")) || port != expectedPort {
			return nil, fmt.Errorf("unexpected sidecar control destination")
		}
		ips := append([]netip.Addr(nil), pinned...)
		if len(ips) == 0 {
			for _, name := range names {
				for _, server := range servers {
					for _, qtype := range []uint16{dns.TypeA, dns.TypeAAAA} {
						query := new(dns.Msg)
						query.SetQuestion(dns.Fqdn(name), qtype)
						client := &dns.Client{Dialer: socket, Timeout: 5 * time.Second}
						answer, _, err := client.ExchangeContext(ctx, query, server)
						if err == nil && answer.Truncated {
							client.Net = "tcp"
							answer, _, err = client.ExchangeContext(ctx, query, server)
						}
						if err != nil || answer.Rcode != dns.RcodeSuccess {
							continue
						}
						for _, rr := range answer.Answer {
							var ip net.IP
							switch a := rr.(type) {
							case *dns.A:
								ip = a.A
							case *dns.AAAA:
								ip = a.AAAA
							}
							if parsed, ok := netip.AddrFromSlice(ip); ok && len(ips) < 16 {
								unmapped := parsed.Unmap()
								if !unmapped.IsUnspecified() && !unmapped.IsMulticast() {
									ips = append(ips, unmapped)
								}
							}
						}
					}
					if len(ips) > 0 {
						break
					}
				}
				if len(ips) > 0 {
					break
				}
			}
		}
		var last error = fmt.Errorf("sidecar control destination has no address")
		for _, ip := range ips {
			c, err := socket.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return c, nil
			}
			last = err
		}
		return nil, last
	}
	return dial, nil
}

func (s *scanRuntime) configureDNS() error {
	if s == nil {
		return nil
	}
	hosts := preferSnapshotFile(forwardSnapshotHostsPath, "/etc/hosts")
	resolv := preferSnapshotFile(forwardSnapshotResolvPath, "/etc/resolv.conf")
	var webhookControl, telemetryControl func(string, string, syscall.RawConn) error
	if len(constants.ScanControlMarks()) > 0 {
		webhookControl = forwarder.MarkControl(containment.Mark)
		telemetryControl = forwarder.MarkControl(constants.TelemetryMarkValue)
	}
	var err error
	if s.cfg.webhook != "" {
		s.webhookDial, err = scanControlDNS(s.cfg.webhook, hosts, resolv, webhookControl)
		if err != nil {
			return err
		}
	}
	if !inttelemetry.MetricsDisabled() {
		if endpoint := inttelemetry.MetricsDialEndpoint(); endpoint != "" {
			s.telemetryDial, err = scanControlDNS(endpoint, hosts, resolv, telemetryControl)
		}
	}
	return err
}

func (s *scanRuntime) telemetryDialer() func(context.Context, string, string) (net.Conn, error) {
	if s == nil {
		return nil
	}
	return s.telemetryDial
}

func (s *scanRuntime) controlReplyPorts() []uint16 {
	if s == nil || s.cfg.mode != "quarantine" {
		return nil
	}
	return append([]uint16(nil), s.cfg.ingress...)
}

// All-mode interception has no Subject lifecycle receiver to confirm transport
// revocation. Disabled MITM needs no receiver; retain its existing validation.
func validateSubjectScanInterception(profile string, c scanConfiguration, mode fastSandboxInterceptionMode, transparent bool) error {
	if profile == constants.ProfileFastSandbox && c.mode == "quarantine" && transparent && !mode.installReceiver {
		return fmt.Errorf("Fast Sandbox quarantine with transparent MITM requires credential-bound interception; use detect with all interception")
	}
	return nil
}
