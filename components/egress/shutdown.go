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
	"net/http"
	"net/netip"
	"os"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/events"
	"github.com/alibaba/opensandbox/egress/pkg/iptables"
	"github.com/alibaba/opensandbox/egress/pkg/log"
)

const (
	defaultWebhookDrainTimeout   = 5 * time.Second
	defaultPolicyShutdownTimeout = 5 * time.Second
	defaultNftTeardownTimeout    = 5 * time.Second
	defaultMitmShutdownTimeout   = 5 * time.Second
)

func waitForShutdown(ctx context.Context, proxy *dnsproxy.Proxy, policySrv *http.Server, exemptDst []netip.Addr, applier nftApplier, mitm *mitmTransparent, broadcaster *events.Broadcaster, meshCompat bool, owners ...*policyServer) {
	<-ctx.Done()
	log.Infof("received shutdown signal; beginning graceful shutdown")
	// Retain ordinary enforcement for the experimental runtime owner even on
	// normal shutdown. Recovery can still arise during drain or session cleanup;
	// a check-then-delete sequence could otherwise widen an unknown packet state.
	// This does not install a normal-shutdown fence or promise restart safety.
	retainEnforcement := len(owners) > 0 && owners[0] != nil && owners[0].quarantine != nil

	// Keep DNS and enforcement alive while accepted notifications finish.
	if broadcaster != nil {
		drainCtx, cancel := context.WithTimeout(context.Background(), defaultWebhookDrainTimeout)
		if err := broadcaster.Shutdown(drainCtx); err != nil {
			log.Warnf("[webhook] drain timed out; remaining deliveries cancelled: %v", err)
		}
		cancel()
	}

	policyShutdownCtx, policyCancel := context.WithTimeout(context.Background(), defaultPolicyShutdownTimeout)
	defer policyCancel()

	if policySrv != nil {
		if err := policySrv.Shutdown(policyShutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Errorf("policy server shutdown error: %v", err)
		}
	}

	proxy.SetOnResolved(nil)

	if err := proxy.Shutdown(); err != nil {
		log.Errorf("dns proxy shutdown error: %v", err)
	}

	if mitm != nil {
		// Under mesh compat the transparent redirect was never installed in the
		// stock position; it lives in the mesh chain removed below.
		if !retainEnforcement && !meshCompat {
			iptables.RemoveTransparentHTTP(mitm.port, mitm.uid, mitm.dports)
		}
		mitm.shutdown(defaultMitmShutdownTimeout)
	}
	if retainEnforcement {
		log.Infof("experimental runtime shutdown: retaining enforcement; no restart/recovery guarantee")
		return
	}
	// Remove whichever redirect set was installed: mesh compat relocates both
	// the DNS and transparent redirects into the -101 mesh chain, so only that
	// table exists; otherwise the stock-position installs do.
	if meshCompat {
		iptables.RemoveMeshCompat()
	} else {
		iptables.RemoveRedirect(15353, exemptDst)
	}

	if applier != nil {
		nftCtx, nftCancel := context.WithTimeout(context.Background(), defaultNftTeardownTimeout)
		defer nftCancel()
		if err := applier.RemoveEnforcement(nftCtx); err != nil {
			log.Errorf("nftables teardown error: %v", err)
		}
	}

	log.Infof("egress shutdown complete")
	_ = os.Stderr.Sync()
}
