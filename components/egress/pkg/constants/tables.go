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

// Centralized nftables table names owned by egress components.
const (
	NftTableSidecar         = "opensandbox"
	NftTableFastSandbox     = "opensandbox-fast-sandbox"
	NftTableQuarantine      = "opensandbox_quarantine"
	NftTableContainment     = "opensandbox_containment"
	NftTableDNSRedirect     = "opensandbox_dns_redirect"
	NftTableMitmRedirect    = "opensandbox_mitm_redirect"
	NftTableForwardRedirect = "opensandbox_forward_redirect"
	NftTableGatewayDNS      = "opensandbox_gateway_dns"
	NftTableGatewayMitm     = "opensandbox_gateway_mitm"
)

// Timed DNS lease sets in NftTableSidecar.
const (
	NftSetDynamicAllowV4   = "dyn_allow_v4"
	NftSetDynamicAllowV6   = "dyn_allow_v6"
	NftSetUpstreamProxyV4  = "upstream_proxy_v4"
	NftSetUpstreamProxyV6  = "upstream_proxy_v6"
	NftSetTelemetryV4      = "telemetry_v4"
	NftSetTelemetryV6      = "telemetry_v6"
	NftSetBlockedWebhookV4 = "blocked_webhook_v4"
	NftSetBlockedWebhookV6 = "blocked_webhook_v6"
)
