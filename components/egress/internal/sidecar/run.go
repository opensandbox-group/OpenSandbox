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
	"net/netip"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/egress/internal/scan"
	"github.com/alibaba/opensandbox/egress/internal/shared"
	"github.com/alibaba/opensandbox/egress/pkg/config"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/iptables"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/forwarder"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/mitmproxy"
	"github.com/alibaba/opensandbox/egress/pkg/observability/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/startup"
)

// Run executes the standard single-sandbox sidecar profile.
func Run(ctx context.Context, cfg config.Config, mode string, upstreamSpec *mitmproxy.UpstreamProxySpec, scanRt *scan.Runtime) {
	quarantineOwner, err := newRevisionQuarantine()
	if err != nil {
		log.Fatalf("experimental runtime containment: %v", err)
	}
	if quarantineOwner != nil {
		defer quarantineOwner.target.Close()
	}

	// Erase any stale mitmproxy CA or terminal failure marker left on the shared volume by a previous egress generation.
	log.PurgeStaleFailureMarker()
	mitmproxy.PurgeStaleExportedCA()

	// Reject unsupported experimental storage before policy loading or network setup.
	if cfg.Revision.Experimental && cfg.Policy.PolicyFile != "" {
		if _, err := policy.NewAtomicPolicyFile(cfg.Policy.PolicyFile); err != nil {
			log.ConfigFatalf("invalid experimental policy storage: %v", err)
		}
	}
	if cfg.MITM.Transparent {
		if _, err := config.BuildMitmproxyPortList(cfg.MITM.ExtraPorts); err != nil {
			log.ConfigFatalf("%s: %v", constants.EnvMitmproxyExtraPorts, err)
		}
	}

	var dialControl func(string, string, syscall.RawConn) error
	if len(config.ScanControlMarksFromEnv()) > 0 {
		dialControl = forwarder.MarkControl(constants.TelemetryMarkValue)
	}
	otelShutdown, err := telemetry.InitWithDialControl(ctx, dialControl, scanRt.TelemetryDialer())
	if err != nil {
		log.Warnf("OpenTelemetry metrics disabled (continuing without OTLP): %v", err)
		otelShutdown = nil
	}
	if otelShutdown != nil {
		defer func() {
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutdownCancel()
			_ = otelShutdown(shutdownCtx)
		}()
	}

	initialRules, _, err := policy.LoadInitialPolicyDetailed(cfg.Policy.PolicyFile, constants.EnvEgressRules)
	if err != nil {
		log.ConfigFatalf("failed to load initial egress policy: %v", err)
	}
	shared.LogEgressLoaded(initialRules)

	alwaysLoader := policy.NewAlwaysRuleLoader(time.Minute)
	alwaysDeny, alwaysAllow, _, err := alwaysLoader.RefreshIfDue(time.Now())
	if err != nil {
		log.ConfigFatalf("failed to load always allow/deny rule files: %v", err)
	}
	alwaysAllow = shared.WithTelemetryAllow(alwaysAllow)

	resolvPath := shared.PreferSnapshotFile(constants.ForwardSnapshotResolvPath, "/etc/resolv.conf")
	resolvers := shared.AllowResolvers()
	log.Infof("enforcement mode: %s", mode)

	var dropRuntime *droptelemetry.Runtime
	if config.ModeUsesNft(mode) {
		var closeDrop func()
		dropRuntime, closeDrop, err = shared.StartDropTelemetry(ctx, nftables.TableName, nftables.RunDropProbe, nil, scanRt.Observe)
		if err != nil {
			log.Fatalf("drop telemetry configuration: %v", err)
		}
		defer closeDrop()
	}
	nftMgr, err := createNftManager(mode, upstreamSpec, dropRuntime, scanRt.ControlReplyPorts())
	if err != nil {
		log.ConfigFatalf("nftables options: %v", err)
	}
	proxy, err := dnsproxy.NewWithResolvPath(initialRules, "", alwaysDeny, alwaysAllow, resolvPath)
	if err != nil {
		log.Fatalf("failed to init dns proxy: %v", err)
	}
	if upstreamSpec != nil {
		if _, err := netip.ParseAddr(upstreamSpec.Host); err != nil {
			host := upstreamSpec.Host
			proxy.SetInfraDomain(host, func(domain string, ips []nftables.ResolvedIP) {
				if nftMgr == nil {
					return
				}
				addCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := nftMgr.AddUpstreamProxyIPs(addCtx, ips); err != nil && !errors.Is(err, nftables.ErrQuiesced) {
					log.Warnf("upstream proxy: nft update for %q failed: %v", domain, err)
				}
			})
			log.Infof("upstream proxy: registered infra DNS domain %q (uid-scoped nft only)", host)
		}
	}
	var webhookDialControl func(string, string, syscall.RawConn) error
	if nftMgr != nil || cfg.MITM.Transparent {
		webhookDialControl = forwarder.MarkControl(constants.BlockedWebhookMarkValue)
	}
	blockedBroadcaster, closeDNSExtras, err := shared.ConfigureDNSExtras(
		ctx,
		proxy,
		constants.LogSkipFilePath,
		cfg.Observability.BlockedWebhook,
		shared.PreferSnapshotFile(constants.ForwardSnapshotHostsPath, "/etc/hosts"),
		resolvPath,
		nftMgr,
		webhookDialControl,
	)
	if err != nil {
		log.Fatalf("%v", err)
	}
	defer closeDNSExtras()

	scanRt.Start(ctx, proxy)
	if err := proxy.Start(ctx); err != nil {
		log.Fatalf("failed to start dns proxy: %v", err)
	}
	log.Infof("dns proxy started on %s", constants.DefaultDNSProxyListenAddr)

	exemptDst := dnsproxy.ParseNameserverExemptList()
	if len(exemptDst) > 0 {
		log.Infof("nameserver exempt list: %v (proxy upstream in this list will not set SO_MARK)", exemptDst)
	}
	if err := iptables.SetupRedirect(constants.DefaultDNSProxyPort, exemptDst); err != nil {
		log.Fatalf("failed to install iptables redirect: %v", err)
	}
	log.Infof("iptables redirect configured (OUTPUT 53 -> %d) with SO_MARK bypass for proxy upstream traffic", constants.DefaultDNSProxyPort)

	setupNft(ctx, nftMgr, initialRules, proxy, resolvers, alwaysDeny, alwaysAllow)

	httpAddr := cfg.HTTPAddr
	mitmGate := mitmproxy.NewHealthGate()
	policySrv, policyHandler, err := startPolicyServerWithLoader(proxy, nftMgr, mode, httpAddr, cfg.Token, resolvers, cfg.Policy.PolicyFile, alwaysDeny, alwaysAllow, alwaysLoader, mitmGate, quarantineOwner)
	if err != nil {
		log.Fatalf("failed to start policy server: %v", err)
	}
	log.Infof("policy server listening on %s (POST /policy)", httpAddr)

	mitm, err := startMitmproxyTransparentIfEnabled(ctx, policyHandler)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			waitForShutdown(ctx, proxy, policySrv, exemptDst, nftMgr, mitm, blockedBroadcaster, policyHandler)
			return
		}
		log.Fatalf("mitmproxy transparent: %v", err)
	}
	if !cfg.Revision.Experimental {
		mitmGate.MarkStackReady()
	}
	if cfg.Revision.Experimental && mitm != nil {
		policyHandler.setRevisionMitm(mitm)
	}
	if mitm != nil {
		mitm.watchMitmproxy(ctx, mitmGate)
	}

	if err := startup.RunPost(ctx); err != nil {
		log.Errorf("startup hooks (post) error: %v", err)
	}

	waitForShutdown(ctx, proxy, policySrv, exemptDst, nftMgr, mitm, blockedBroadcaster, policyHandler)
}
