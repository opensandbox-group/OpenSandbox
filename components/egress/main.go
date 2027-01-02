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
	"os/signal"
	"syscall"

	_ "github.com/alibaba/opensandbox/egress/hooks"
	_ "github.com/alibaba/opensandbox/internal/safego"
	_ "go.uber.org/automaxprocs/maxprocs"

	"github.com/alibaba/opensandbox/egress/internal/fastsandbox"
	"github.com/alibaba/opensandbox/egress/internal/forward"
	"github.com/alibaba/opensandbox/egress/internal/scan"
	"github.com/alibaba/opensandbox/egress/internal/shared"
	"github.com/alibaba/opensandbox/egress/internal/sidecar"
	"github.com/alibaba/opensandbox/egress/pkg/config"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/observability/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
	slogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/internal/safego"
	"github.com/alibaba/opensandbox/internal/version"
)

func main() {
	version.EchoVersion("OpenSandbox Egress")

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	cfg := config.LoadFromEnv()
	log.PurgeStaleFailureMarker()

	if _, err := droptelemetry.Parse(config.EnvRaw); err != nil {
		log.ConfigFatalf("drop telemetry configuration: %v", err)
	}
	ctx = withLogger(ctx, cfg.LogLevel)
	defer log.Logger.Sync()

	profile, err := config.ParseEgressProfile(cfg.Profile)
	if err != nil {
		log.ConfigFatalf("invalid %s: %v", constants.EnvEgressProfile, err)
	}

	// Forward mode (OSEP-0030) is parsed strictly and dispatched before ParseEgressMode.
	scanCfg, scanErr := scan.ConfigForStartup(profile, cfg.RawMode, config.EnvLookup)
	if scanErr != nil {
		log.ConfigFatalf("scan configuration: %v", scanErr)
	}
	scanRt, scanErr := scan.NewRuntime(ctx, scanCfg, nil)
	if scanErr != nil {
		log.Fatalf("scan recovery: %v", scanErr)
	}
	defer scanRt.Close()
	if err := scanRt.ConfigureDNS(); err != nil {
		log.Fatalf("scan control DNS: %v", err)
	}

	if config.IsForwardMode(cfg.RawMode) {
		fm, err := forward.FromEnv(profile)
		if err != nil {
			log.ConfigFatalf("invalid forward mode configuration: %v", err)
		}
		forward.Run(ctx, cfg, fm, scanRt)
		return
	}
	if config.ContainsForwardToken(cfg.RawMode) {
		log.ConfigFatalf("invalid %s=%q: forward cannot be combined with other mode tokens", constants.EnvEgressMode, cfg.RawMode)
	}

	fsbMode, err := fastsandbox.RevisionRuntimeStartup(profile)
	if err != nil {
		log.ConfigFatalf("invalid live revision runtime configuration: %v", err)
	}
	mode, err := config.ParseEgressMode(cfg.RawMode)
	if err != nil {
		log.ConfigFatalf("invalid %s: %v", constants.EnvEgressMode, err)
	}
	if err := fastsandbox.ValidateSubjectScanInterception(profile, scanCfg, fsbMode, cfg.MITM.Transparent); err != nil {
		log.Fatalf("subject scan configuration: %v", err)
	}
	fastsandbox.SetStartupInterceptionMode(&fsbMode)
	if fsbMode.DeprecatedAlias() {
		log.Warnf("%s and %s are deprecated for Fast Sandbox TLS admission; use %s=credential-bound", constants.EnvExperimentalRevisionRuntime, constants.EnvExperimentalFSBTLSAdmission, constants.EnvFSBInterceptionMode)
	}
	if cfg.MITM.PassthroughSet && (profile == constants.ProfileFastSandbox || !cfg.Revision.Experimental) {
		log.ConfigFatalf("invalid %s configuration: requires sidecar live revision runtime", constants.EnvMitmproxyPassthroughHosts)
	}

	upstreamSpec, err := shared.UpstreamProxySpecForProfile(profile)
	if err != nil {
		log.ConfigFatalf("invalid upstream proxy configuration: %v", err)
	}

	if profile == constants.ProfileFastSandbox {
		fastsandbox.Run(ctx, cfg, upstreamSpec, fsbMode, scanCfg)
		return
	}

	sidecar.Run(ctx, cfg, mode, upstreamSpec, scanRt)
}

func withLogger(ctx context.Context, level string) context.Context {
	cfg := slogger.Config{Level: level}
	base := slogger.MustNew(cfg)
	if extra := telemetry.EgressLogFields(); len(extra) > 0 {
		base = base.With(extra...)
	}
	logger := base.Named("opensandbox.egress")
	safego.InitPanicLogger(ctx, logger)
	return log.WithLogger(ctx, logger)
}
