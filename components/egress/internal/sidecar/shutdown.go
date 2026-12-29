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
	"net/http"
	"net/netip"
	"os"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/observability/events"
)

func waitForShutdown(ctx context.Context, proxy *dnsproxy.Proxy, policySrv *http.Server, _ []netip.Addr, _ nftApplier, mitm *mitmTransparent, broadcaster *events.Broadcaster, _ ...*policyServer) {
	<-ctx.Done()
	log.Infof("received shutdown signal; beginning graceful shutdown (retaining kernel enforcement)")

	// Keep DNS and enforcement alive while accepted notifications finish.
	if broadcaster != nil {
		drainCtx, cancel := context.WithTimeout(context.Background(), constants.DefaultWebhookDrainTimeout)
		if err := broadcaster.Shutdown(drainCtx); err != nil {
			log.Warnf("[webhook] drain timed out; remaining deliveries cancelled: %v", err)
		}
		cancel()
	}

	policyShutdownCtx, policyCancel := context.WithTimeout(context.Background(), constants.DefaultPolicyShutdownTimeout)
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
		mitm.shutdown(constants.DefaultMitmShutdownTimeout)
	}

	// Intentionally retain DNS redirect, transparent MITM redirect, and nftables
	// rules on exit so co-terminating workload containers remain fail-closed for
	// the rest of the Pod termination grace window (matching forward and
	// fast-sandbox profiles). An in-place sidecar restart idempotently replaces
	// these rules during startup.
	log.Infof("egress shutdown complete (kernel enforcement retained)")
	_ = os.Stderr.Sync()
}
