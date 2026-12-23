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

package sidecar

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/alibaba/opensandbox/egress/internal/shared"
	"github.com/alibaba/opensandbox/egress/pkg/config"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/mitmproxy"
	"github.com/alibaba/opensandbox/egress/pkg/observability/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

// CreateNftManager builds the sidecar nftables manager when mode uses nft.
func CreateNftManager(mode string, upstream *mitmproxy.UpstreamProxySpec, drop *droptelemetry.Runtime, controlReplyPorts ...[]uint16) (*nftables.Manager, error) {
	applier, err := createNftManager(mode, upstream, drop, controlReplyPorts...)
	if err != nil || applier == nil {
		return nil, err
	}
	return applier.(*nftables.Manager), nil
}

// createNftManager is non-nil only when mode includes the nft token (e.g. dns+nft).
func createNftManager(mode string, upstream *mitmproxy.UpstreamProxySpec, drop *droptelemetry.Runtime, controlReplyPorts ...[]uint16) (nftApplier, error) {
	if !config.ModeUsesNft(mode) {
		return nil, nil
	}
	opts, err := parseNftOptions(upstream)
	if err != nil {
		return nil, err
	}
	opts.DropTelemetry = drop
	if len(controlReplyPorts) > 0 {
		opts.ContainmentIngressPorts = controlReplyPorts[0]
	}
	return nftables.NewManagerWithOptions(opts), nil
}

// setupNft: apply static policy to nft, then wire allowed DNS answers to AddResolvedDomain (dynamic allow sets).
// nameserverIPs and always-deny/allow follow the same merge rules as the policy API (MergeAlwaysOverlay + WithExtraAllowIPs).
func setupNft(ctx context.Context, nftMgr nftApplier, initialPolicy *policy.NetworkPolicy, proxy *dnsproxy.Proxy, nameserverIPs []netip.Addr, alwaysDeny, alwaysAllow []policy.EgressRule) {
	if nftMgr == nil {
		log.Warnf("nftables disabled (dns-only mode)")
		return
	}

	log.Infof("applying nftables static policy (dns+nft mode) with %d nameserver IP(s) merged into allow set", len(nameserverIPs))
	merged := policy.MergeAlwaysOverlay(initialPolicy, alwaysDeny, alwaysAllow)
	policyWithNS := merged.WithExtraAllowIPs(nameserverIPs)
	if err := nftMgr.ApplyStatic(ctx, policyWithNS); err != nil {
		// ApplyStatic recorded the failure, but Fatalf calls os.Exit and the periodic
		// reader would never export it, nor would main's deferred shutdown run. Flush
		// first, so the one sample explaining why the sidecar died actually leaves.
		flushCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if flushErr := telemetry.ForceFlush(flushCtx); flushErr != nil {
			log.Warnf("failed to flush telemetry before exit: %v", flushErr)
		}
		cancel()
		log.Fatalf("nftables static apply failed: %v", err)
	}
	log.Infof("nftables static policy applied (table inet opensandbox); DNS-resolved IPs will be added to dynamic allow sets")
	proxy.SetOnResolved(func(domain string, ips []nftables.ResolvedIP) error {
		addCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := nftMgr.AddResolvedDomain(addCtx, domain, ips)
		if err != nil && !errors.Is(err, nftables.ErrQuiesced) {
			log.Warnf("[dns] record resolved domain %q failed: %v", domain, err)
		}
		return err
	})
	nftMgr.StartConnectionRefresh(ctx)
	nftMgr.StartDomainRefresh(ctx, proxy.ResolveDomain)
}

func parseNftOptions(upstream *mitmproxy.UpstreamProxySpec) (nftables.Options, error) {
	opts := nftables.Options{
		BlockDoT:                       true,
		ControlTraffic:                 len(config.ScanControlMarksFromEnv()) > 0,
		QuiesceOnApplyFailure:          config.EnvBool(constants.EnvExperimentalRevisionRuntime),
		SnapshotPreInboundOnFirstApply: true,
	}
	if config.EnvBool(constants.EnvBlockDoH443) {
		opts.BlockDoH443 = true
	}
	if raw := config.EnvGet(constants.EnvDoHBlocklist); raw != "" {
		opts.DoHBlocklistV4, opts.DoHBlocklistV6 = config.ParseDoHBlocklist(raw, func(entry string) {
			log.Warnf("ignoring invalid DoH blocklist entry: %s", entry)
		})
	}
	if upstream != nil {
		uid, _, _, err := mitmproxy.LookupUser(mitmproxy.RunAsUser)
		if err != nil {
			return opts, fmt.Errorf("lookup user %q for upstream proxy nft scope: %w", mitmproxy.RunAsUser, err)
		}
		ep := &nftables.UpstreamProxyEndpoint{Port: upstream.Port, UID: uid}
		if ip, err := netip.ParseAddr(upstream.Host); err == nil {
			ep.IPs = []netip.Addr{ip.Unmap()}
		}
		opts.UpstreamProxy = ep
	}
	if rawWebhook := config.EnvGet(constants.EnvBlockedWebhook); rawWebhook != "" {
		ep, _, _, err := shared.ParseBlockedWebhookEndpoint(rawWebhook, shared.PreferSnapshotFile(constants.ForwardSnapshotHostsPath, "/etc/hosts"))
		if err != nil {
			return opts, fmt.Errorf("%s: %w", constants.EnvBlockedWebhook, err)
		}
		opts.BlockedWebhook = ep
	}
	return opts, nil
}
