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

package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/egress/internal/shared"
	"github.com/alibaba/opensandbox/egress/pkg/config"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/containment"
	"github.com/alibaba/opensandbox/egress/pkg/forwarder"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/observability/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/observability/events"
	"github.com/alibaba/opensandbox/egress/pkg/observability/scandetection"
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
	slogger "github.com/alibaba/opensandbox/internal/logger"
	inttelemetry "github.com/alibaba/opensandbox/internal/telemetry"
	"github.com/miekg/dns"
)

type Config struct {
	Mode     string
	Detector scandetection.Config
	Ingress  []uint16
	Webhook  string

	perSubject bool // Fast Sandbox shares one network namespace across bindings.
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

func ConfigForStartup(profile, rawMode string, lookup func(string) (string, bool)) (Config, error) {
	mode, _ := config.ParseEgressMode(rawMode)
	if config.IsForwardMode(rawMode) {
		mode = constants.PolicyForward
	}
	return ConfigFromEnv(profile, mode, lookup)
}

func ConfigFromEnv(profile, mode string, lookup func(string) (string, bool)) (Config, error) {
	c := Config{Mode: "off", Detector: scandetection.DefaultConfig()}
	get := func(k string) string { v, _ := lookup(k); return strings.TrimSpace(v) }
	var jsonPayload *scanConfigPayload
	if rawJSON := get(constants.EnvScanConfig); rawJSON != "" {
		// Authoritative when set: never fall back to or merge with legacy flat env vars.
		parsed, err := parseScanConfigJSON(rawJSON)
		if err != nil {
			return c, fmt.Errorf("invalid %s: %w", constants.EnvScanConfig, err)
		}
		jsonPayload = &parsed
		c.Mode = strings.TrimSpace(parsed.Mode)
		if c.Mode == "" {
			return c, fmt.Errorf("%s requires explicit mode", constants.EnvScanConfig)
		}
	} else if v := get(constants.EnvScanDetection); v != "" {
		c.Mode = v
	}
	if c.Mode == "off" {
		return c, nil
	}
	if c.Mode != "detect" && c.Mode != "quarantine" {
		return c, fmt.Errorf("invalid scan mode")
	}
	c.perSubject = profile == constants.ProfileFastSandbox
	if !c.perSubject && !config.ModeUsesNft(mode) && mode != constants.PolicyForward {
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
			c.Detector.CanaryCIDRs = make([]netip.Prefix, 0, len(*jsonPayload.CanaryCIDRs))
			for _, v := range *jsonPayload.CanaryCIDRs {
				p, err := netip.ParsePrefix(strings.TrimSpace(v))
				if err != nil {
					return c, err
				}
				c.Detector.CanaryCIDRs = append(c.Detector.CanaryCIDRs, p)
			}
		}
		if jsonPayload.CanaryPorts != nil {
			c.Detector.CanaryPorts, err = validateScanPortInts(*jsonPayload.CanaryPorts)
			if err != nil {
				return c, err
			}
		}
		if jsonPayload.CanaryCIDRHits != nil {
			c.Detector.CanaryCIDRHits = *jsonPayload.CanaryCIDRHits
		}
		if jsonPayload.CanaryPortHosts != nil {
			c.Detector.CanaryPortHosts = *jsonPayload.CanaryPortHosts
		}
		if jsonPayload.PortFanout != nil {
			c.Detector.PortFanout = *jsonPayload.PortFanout
		}
		if jsonPayload.IPFanout != nil {
			c.Detector.IPFanout = *jsonPayload.IPFanout
		}
		c.Ingress, err = validateScanPortInts(jsonPayload.AllowIngressPorts)
		if err != nil {
			return c, err
		}
		c.Webhook = strings.TrimSpace(jsonPayload.Webhook)
	} else {
		if raw, ok := lookup(constants.EnvScanCanaryCIDRs); ok {
			c.Detector.CanaryCIDRs = nil
			for _, v := range strings.Split(raw, ",") {
				if strings.TrimSpace(v) == "" {
					continue
				}
				p, err := netip.ParsePrefix(strings.TrimSpace(v))
				if err != nil {
					return c, err
				}
				c.Detector.CanaryCIDRs = append(c.Detector.CanaryCIDRs, p)
			}
		}
		if raw, ok := lookup(constants.EnvScanCanaryPorts); ok {
			c.Detector.CanaryPorts, err = parsePorts(raw)
			if err != nil {
				return c, err
			}
		}
		for _, v := range []struct {
			envKey string
			target *int
		}{
			{constants.EnvScanCanaryCIDRHits, &c.Detector.CanaryCIDRHits},
			{constants.EnvScanCanaryPortHosts, &c.Detector.CanaryPortHosts},
			{constants.EnvScanPortFanout, &c.Detector.PortFanout},
			{constants.EnvScanIPFanout, &c.Detector.IPFanout},
		} {
			if raw := get(v.envKey); raw != "" {
				n, err := strconv.Atoi(raw)
				if err != nil {
					return c, err
				}
				*v.target = n
			}
		}
		c.Ingress, err = parsePorts(get(constants.EnvQuarantineAllowIngressPorts))
		if err != nil {
			return c, err
		}
		c.Webhook = get(constants.EnvQuarantineWebhook)
	}
	if _, err := scandetection.New(c.Detector); err != nil {
		return c, err
	}
	if c.perSubject {
		if c.Mode == "quarantine" && get(constants.EnvEgressPolicyDir) == "" {
			return c, fmt.Errorf("subject quarantine requires POLICY_DIR")
		}
		if len(c.Ingress) != 0 {
			return c, fmt.Errorf("subject quarantine has no ingress exceptions")
		}
		return c.validateWebhook()
	}
	_, port, err := net.SplitHostPort(envValue(get, constants.EnvEgressHTTPAddr, constants.DefaultEgressServerAddr))
	if err != nil {
		return c, err
	}
	ports, err := parsePorts(port)
	if err != nil || len(ports) != 1 {
		return c, fmt.Errorf("invalid egress API port")
	}
	c.Ingress = append(c.Ingress, ports[0])
	if _, err := containment.New(c.Ingress, nil); err != nil {
		return c, err
	}
	return c.validateWebhook()
}

func (c Config) validateWebhook() (Config, error) {
	if c.Webhook != "" {
		if _, err := events.NewScanWebhook(c.Webhook, nil); err != nil {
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

type Fence interface {
	Present(context.Context) (bool, error)
	Ensure(context.Context) error
}

type QuarantineDNS interface{ SetQuarantined(bool) }

type Runtime struct {
	webhookDial   func(context.Context, string, string) (net.Conn, error)
	telemetryDial func(context.Context, string, string) (net.Conn, error)
	cfg           Config
	detector      *scandetection.Detector
	fence         Fence
	active        atomic.Bool
	started       atomic.Bool
	samples       chan scandetection.Detection
	cancel        context.CancelFunc
	done          chan struct{}
	startOnce     sync.Once
}

func NewRuntime(ctx context.Context, c Config, f Fence) (*Runtime, error) {
	if c.Mode == "off" || c.perSubject {
		return nil, nil
	}
	var err error
	if f == nil {
		f, err = containment.New(c.Ingress, nil)
		if err != nil {
			return nil, err
		}
	}
	d, err := scandetection.New(c.Detector)
	if err != nil {
		return nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	present, err := f.Present(probeCtx)
	if err != nil {
		return nil, err
	}
	s := &Runtime{cfg: c, detector: d, fence: f, samples: make(chan scandetection.Detection, 1), done: make(chan struct{})}
	s.active.Store(present)
	telemetry.SetQuarantineActive(present)
	if present {
		log.Logger.With(slogger.Field{Key: "opensandbox.event", Value: "egress.quarantine_restored"}, slogger.Field{Key: "quarantine_active", Value: true}, slogger.Field{Key: "sandbox_id", Value: config.EnvRaw(constants.EnvSandboxID)}, slogger.Field{Key: "profile", Value: "sidecar"}).Warnf("restored persistent sidecar containment")
	}
	return s, nil
}

func (s *Runtime) Active() bool {
	return s != nil && s.active.Load()
}

func (s *Runtime) Done() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.done
}

func (s *Runtime) PendingSamples() int {
	if s == nil {
		return 0
	}
	return len(s.samples)
}

func (s *Runtime) SetWebhookDial(dial func(context.Context, string, string) (net.Conn, error)) {
	if s != nil {
		s.webhookDial = dial
	}
}

func (s *Runtime) Observe(p droptelemetry.Packet) {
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

func (s *Runtime) Start(ctx context.Context, dns QuarantineDNS) {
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
				if s.cfg.Mode == "quarantine" {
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

// Event uses the same evidence and event names for sidecar and per-Subject scans.
func (c Config) Event(ev scandetection.Detection, profile, sandboxID, subjectID string) events.ScanEvent {
	event := "egress.scan_detected"
	if c.Mode == "quarantine" {
		event = "egress.quarantined"
	}
	evidence := make([]string, 0, len(ev.Evidence))
	for _, ep := range ev.Evidence {
		evidence = append(evidence, ep.String())
	}
	return events.ScanEvent{Event: event, SandboxID: sandboxID, SubjectID: subjectID, Profile: profile, Trigger: string(ev.Trigger), Evidence: evidence, Timestamp: ev.Timestamp}
}

func (s *Runtime) publish(ctx context.Context, ev scandetection.Detection) {
	notice := s.cfg.Event(ev, constants.ProfileSidecar, config.EnvRaw(constants.EnvSandboxID), "")
	log.Logger.With(slogger.Field{Key: "opensandbox.event", Value: notice.Event}, slogger.Field{Key: "sandbox_id", Value: notice.SandboxID}, slogger.Field{Key: "profile", Value: notice.Profile}, slogger.Field{Key: "trigger", Value: notice.Trigger}, slogger.Field{Key: "evidence", Value: notice.Evidence}, slogger.Field{Key: "quarantine_active", Value: s.active.Load()}).Warnf("sidecar scan detection")
	if s.cfg.Webhook != "" {
		if s.webhookDial == nil {
			log.Errorf("scan notification dialer is not initialized")
			return
		}
		send, err := events.NewScanWebhook(s.cfg.Webhook, s.webhookDial)
		if err != nil {
			log.Errorf("scan notification configuration: %v", err)
			return
		}
		send(ctx, notice)
	}
}

func (s *Runtime) Close() {
	if s != nil && s.cancel != nil {
		s.cancel()
		<-s.done
	}
}

// RegisterReadiness exposes a dedicated readiness route when scan detection is
// active so older component images fail readiness instead of silently ignoring it.
func RegisterReadiness(mux *http.ServeMux, health http.HandlerFunc) {
	mode := config.ScanDetectionMode(config.EnvLookup)
	if mode == "detect" || mode == "quarantine" {
		mux.HandleFunc("/scan/ready/"+mode, health)
	}
}

// ControlDNS pins control lookups to the egress-only resolver snapshot, never
// consulting workload-writable hosts files or the loopback DNS proxy.
func ControlDNS(destination, hostsPath, resolvPath string, control func(string, string, syscall.RawConn) error) (func(context.Context, string, string) (net.Conn, error), error) {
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

func (s *Runtime) ConfigureDNS() error {
	if s == nil {
		return nil
	}
	hosts := shared.PreferSnapshotFile(constants.ForwardSnapshotHostsPath, constants.SystemHostsPath)
	resolv := shared.PreferSnapshotFile(constants.ForwardSnapshotResolvPath, constants.SystemResolvPath)
	var webhookControl, telemetryControl func(string, string, syscall.RawConn) error
	if len(config.ScanControlMarksFromEnv()) > 0 {
		webhookControl = forwarder.MarkControl(containment.Mark)
		telemetryControl = forwarder.MarkControl(constants.TelemetryMarkValue)
	}
	var err error
	if s.cfg.Webhook != "" {
		s.webhookDial, err = ControlDNS(s.cfg.Webhook, hosts, resolv, webhookControl)
		if err != nil {
			return err
		}
	}
	if !inttelemetry.MetricsDisabled() {
		if endpoint := inttelemetry.MetricsDialEndpoint(); endpoint != "" {
			s.telemetryDial, err = ControlDNS(endpoint, hosts, resolv, telemetryControl)
		}
	}
	return err
}

func (s *Runtime) TelemetryDialer() func(context.Context, string, string) (net.Conn, error) {
	if s == nil {
		return nil
	}
	return s.telemetryDial
}

func (s *Runtime) ControlReplyPorts() []uint16 {
	if s == nil || s.cfg.Mode != "quarantine" {
		return nil
	}
	return append([]uint16(nil), s.cfg.Ingress...)
}
