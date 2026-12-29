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

package shared

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/observability/events"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

type BlockedWebhookIPAdder interface {
	AddBlockedWebhookIPs(context.Context, []nftables.ResolvedIP) error
}

// ParseBlockedWebhookEndpoint validates OPENSANDBOX_EGRESS_DENY_WEBHOOK and
// builds its mark-scoped nftables endpoint seeded from literal IP or static
// snapshot /etc/hosts entries.
func ParseBlockedWebhookEndpoint(rawURL, hostsPath string) (*nftables.UpstreamProxyEndpoint, string, bool, error) {
	u, port, err := events.ValidateWebhookURL(rawURL)
	if err != nil {
		return nil, "", false, err
	}
	host := u.Hostname()
	literalHost := strings.ReplaceAll(host, "%25", "%")
	ep := &nftables.UpstreamProxyEndpoint{
		Port: port,
		Mark: constants.BlockedWebhookMarkValue,
	}
	if ip, err := netip.ParseAddr(literalHost); err == nil {
		ep.IPs = []netip.Addr{ip.Unmap()}
		return ep, host, true, nil
	}
	ep.IPs = dnsproxy.HostsFileIPs(host, hostsPath)
	return ep, host, false, nil
}

// NewBlockedWebhookSubscriber builds a deny-webhook subscriber that resolves
// its target hostname in-process via proxy.ResolveInfra (bypassing the
// redirected loopback DNS listener, sandbox policy evaluation, and
// BlockedEvent recursion) and feeds dynamic IPs into the mark-scoped nftables
// allow set before dialing.
func NewBlockedWebhookSubscriber(
	rawURL, hostsPath, resolvPath string,
	proxy *dnsproxy.Proxy,
	nftMgr any,
	control func(string, string, syscall.RawConn) error,
) (*events.WebhookSubscriber, error) {
	return NewBlockedWebhookSubscriberWithDial(rawURL, hostsPath, resolvPath, proxy, nftMgr, control, nil)
}

func NewBlockedWebhookSubscriberWithDial(
	rawURL, hostsPath, resolvPath string,
	proxy *dnsproxy.Proxy,
	nftMgr any,
	control func(string, string, syscall.RawConn) error,
	rawDial func(context.Context, string, string) (net.Conn, error),
) (*events.WebhookSubscriber, error) {
	ep, host, isLiteral, err := ParseBlockedWebhookEndpoint(rawURL, hostsPath)
	if err != nil {
		return nil, err
	}
	if proxy == nil && !isLiteral && len(ep.IPs) == 0 {
		return nil, errors.New("dns proxy required for hostname webhook resolution")
	}

	expectedHost := strings.TrimSuffix(host, ".")
	expectedPort := strconv.Itoa(ep.Port)

	var resolveHost func(context.Context, string) ([]netip.Addr, error)
	if isLiteral {
		pinned := append([]netip.Addr(nil), ep.IPs...)
		resolveHost = func(context.Context, string) ([]netip.Addr, error) {
			return pinned, nil
		}
	} else {
		queryNames := dnsproxy.ExpandInfraDomainNames(host, resolvPath)
		var onResolved func(context.Context, string, []nftables.ResolvedIP) error
		if adder, ok := nftMgr.(BlockedWebhookIPAdder); ok && adder != nil {
			onResolved = func(addCtx context.Context, domain string, ips []nftables.ResolvedIP) error {
				if err := adder.AddBlockedWebhookIPs(addCtx, ips); err != nil && !errors.Is(err, nftables.ErrQuiesced) {
					log.Warnf("denied hostname webhook: nft update for %q failed: %v", domain, err)
					return err
				}
				return nil
			}
		}
		var resolveDomain func(context.Context, string) ([]nftables.ResolvedIP, error)
		if proxy != nil {
			resolveDomain = proxy.ResolveInfra
		}
		resolveHost = NewForwardHostResolver(ep.IPs, queryNames, resolveDomain, onResolved)
	}

	dialer := &net.Dialer{Timeout: 5 * time.Second, Control: control}
	if rawDial == nil {
		rawDial = dialer.DialContext
	}
	dialContext := func(ctx context.Context, network, address string) (net.Conn, error) {
		requestedHost, port, err := net.SplitHostPort(address)
		if err != nil || !strings.EqualFold(strings.TrimSuffix(requestedHost, "."), expectedHost) || port != expectedPort {
			return nil, fmt.Errorf("unexpected blocked webhook destination %q", address)
		}
		ips, err := resolveHost(ctx, host)
		if err != nil {
			return nil, err
		}
		var lastErr error = errors.New("blocked webhook destination has no address")
		for _, ip := range ips {
			conn, dialErr := rawDial(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
	return events.NewControlledWebhookSubscriber(rawURL, dialContext)
}

// ConfigureDNSExtras loads outbound log-skip patterns from logSkipPath and,
// when blockWebhookURL is non-empty, wires a blocked-hostname webhook
// broadcaster onto proxy. The returned close func is always non-nil on success;
// the broadcaster is nil when blockWebhookURL is empty.
func ConfigureDNSExtras(
	ctx context.Context,
	proxy *dnsproxy.Proxy,
	logSkipPath, blockWebhookURL, hostsPath, resolvPath string,
	nftMgr any,
	dialControl func(string, string, syscall.RawConn) error,
) (*events.Broadcaster, func(), error) {
	logSkipPatterns, err := policy.LoadLogSkipFileFrom(logSkipPath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load outbound log skip file: %w", err)
	}
	if len(logSkipPatterns) > 0 {
		proxy.SetLogSkip(logSkipPatterns)
		log.Infof("loaded %d outbound log skip pattern(s) from %s", len(logSkipPatterns), logSkipPath)
	}
	trimmedWebhook := strings.TrimSpace(blockWebhookURL)
	if trimmedWebhook == "" {
		return nil, func() {}, nil
	}
	webhookSub, err := NewBlockedWebhookSubscriber(
		trimmedWebhook,
		hostsPath,
		resolvPath,
		proxy,
		nftMgr,
		dialControl,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid %s: %w", constants.EnvBlockedWebhook, err)
	}
	blockedBroadcaster := events.NewBroadcaster(context.WithoutCancel(ctx), events.BroadcasterConfig{QueueSize: 256})
	blockedBroadcaster.AddSubscriber(webhookSub)
	proxy.SetBlockedBroadcaster(blockedBroadcaster)
	log.Infof("denied hostname webhook enabled")
	return blockedBroadcaster, blockedBroadcaster.Close, nil
}
