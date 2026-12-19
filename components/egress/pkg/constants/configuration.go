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

package constants

import "time"

// Egress deployment profiles.
const (
	ProfileSidecar = "sidecar"
	// ProfileFastSandbox: one egress control plane serving N sandboxes sharing one
	// host/network domain (fast-sandbox Fastlet Pod).
	ProfileFastSandbox = "fast-sandbox"
)

// Egress enforcement modes.
const (
	PolicyDnsOnly = "dns"
	PolicyDnsNft  = "dns+nft"
	// PolicyForward (OSEP-0030) relays all outbound TCP to the upstream
	// gateway via CONNECT. Parsed strictly by config.IsForwardMode, never by
	// config.ParseEgressMode, so it cannot fall back to dns-only.
	PolicyForward = "forward"
)

// Mitmproxy transparent intercept port constants.
const (
	// MitmproxyBasePorts: always-intercepted dports; extras cannot remove these.
	MitmproxyBasePorts = "80,443"
	// IptablesMultiportMax is the iptables multiport module hard cap.
	IptablesMultiportMax = 15
)

// Default addresses, ports, capacities, and timeouts.
const (
	DefaultEgressServerAddr      = ":18080"
	DefaultFastSandboxServerAddr = "127.0.0.1:18080"
	DefaultDNSProxyPort          = 15353
	DefaultDNSProxyListenAddr    = "127.0.0.1:15353"
	DefaultMitmproxyPort         = 18081
	DefaultForwarderPort         = 18082

	ResolvNameserverCap             = 10
	DefaultMaxEgressRules           = 4096
	MaxPolicyBodyBytes              = 1 << 20
	DefaultDNSUpstreamTimeoutSec    = 2
	DefaultDNSUpstreamProbeInterval = 10 * time.Second

	// Credential header resolver client defaults (OSEP-0025).
	DefaultCredentialResolverTimeoutSeconds = 2
	DefaultCredentialResolverMaxConcurrency = 32

	// OSEP-0023 live admission defaults (experimental sidecar only).
	DefaultRevisionTLSCapacity         = 1024
	DefaultRevisionRequestCapacity     = 4096
	DefaultRevisionDrainTimeoutSeconds = 30
	DefaultRevisionMaxSnapshotSize     = 8 << 20

	// OSEP-0023 Fast Sandbox credential-bound admission budgets. The process
	// budget is sized from the measured 158-166 KB of egress memory per held
	// decrypted connection: 32768 connections stay within an 8 GiB egress
	// container with headroom for the process and other connection state.
	DefaultFSBTLSCapacity        = 32
	DefaultFSBProcessTLSCapacity = 32768

	// Graceful shutdown budgets.
	DefaultWebhookDrainTimeout   = 5 * time.Second
	DefaultPolicyShutdownTimeout = 5 * time.Second
	DefaultMitmShutdownTimeout   = 5 * time.Second

	// Drop telemetry defaults.
	DefaultDropTelemetryNFLOGGroup uint16 = 3085
	DefaultDropTelemetryRate              = "20/second"
	DefaultDropTelemetryBurst      uint32 = 40
	DefaultDropTelemetryPoll              = 15 * time.Second
)
