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

// Environment variable names consumed by the egress control plane and its
// subpackages. All runtime parsing and defaults live in pkg/config.
const (
	// Core profile, enforcement mode, HTTP API, logging, and workload identity.
	EnvEgressProfile    = "OPENSANDBOX_EGRESS_PROFILE"
	EnvEgressMode       = "OPENSANDBOX_EGRESS_MODE"
	EnvEgressHTTPAddr   = "OPENSANDBOX_EGRESS_HTTP_ADDR"
	EnvEgressToken      = "OPENSANDBOX_EGRESS_TOKEN"
	EnvEgressLogLevel   = "OPENSANDBOX_EGRESS_LOG_LEVEL"
	EnvSandboxID        = "OPENSANDBOX_EGRESS_SANDBOX_ID"
	EnvSandboxNamespace = "OPENSANDBOX_EGRESS_SANDBOX_NAMESPACE"
	EnvTenantName       = "OPENSANDBOX_EGRESS_TENANT_NAME"
	EnvHostIP           = "HOST_IP"

	// Policy source, limits, and fast-sandbox persistence directories.
	EnvEgressRules            = "OPENSANDBOX_EGRESS_RULES"
	EnvEgressPolicyFile       = "OPENSANDBOX_EGRESS_POLICY_FILE"
	EnvMaxEgressRules         = "OPENSANDBOX_EGRESS_MAX_RULES"
	EnvEgressPolicyDir        = "OPENSANDBOX_EGRESS_POLICY_DIR"
	EnvEgressVaultDir         = "OPENSANDBOX_EGRESS_VAULT_DIR"
	EnvEgressVaultKeyringFile = "OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE"

	// DNS upstreams, probing, DoH blocking, and packet redirection backend.
	EnvDNSUpstream                 = "OPENSANDBOX_EGRESS_DNS_UPSTREAM"
	EnvDNSUpstreamTimeout          = "OPENSANDBOX_EGRESS_DNS_UPSTREAM_TIMEOUT"
	EnvDNSUpstreamProbe            = "OPENSANDBOX_EGRESS_DNS_UPSTREAM_PROBE"
	EnvDNSUpstreamProbeIntervalSec = "OPENSANDBOX_EGRESS_DNS_UPSTREAM_PROBE_INTERVAL_SEC"
	EnvNameserverExempt            = "OPENSANDBOX_EGRESS_NAMESERVER_EXEMPT"
	EnvBlockDoH443                 = "OPENSANDBOX_EGRESS_BLOCK_DOH_443"
	EnvDoHBlocklist                = "OPENSANDBOX_EGRESS_DOH_BLOCKLIST"
	EnvRedirectBackend             = "OPENSANDBOX_EGRESS_REDIRECT_BACKEND"

	// Transparent MITM proxy and chained upstream proxy.
	EnvMitmproxyTransparent      = "OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT"
	EnvMitmproxyPort             = "OPENSANDBOX_EGRESS_MITMPROXY_PORT"
	EnvMitmproxyScript           = "OPENSANDBOX_EGRESS_MITMPROXY_SCRIPT"
	EnvMitmproxyUpstreamTrustDir = "OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_TRUST_DIR"
	EnvMitmproxyUpstreamExtraCA  = "OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA"
	EnvMitmproxySslInsecure      = "OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE"
	EnvMitmproxyExtraPorts       = "OPENSANDBOX_EGRESS_MITMPROXY_EXTRA_PORTS"
	EnvMitmproxyPassthroughHosts = "OPENSANDBOX_EGRESS_MITMPROXY_PASSTHROUGH_HOSTS"
	EnvMitmCaSeedDir             = "OPENSANDBOX_EGRESS_MITM_CA_SEED_DIR"
	EnvUpstreamProxy             = "OPENSANDBOX_EGRESS_UPSTREAM_PROXY"
	EnvUpstreamProxyAuth         = "OPENSANDBOX_EGRESS_UPSTREAM_PROXY_AUTH"

	// Live revision runtime and Fast Sandbox interception gates/budgets (OSEP-0023).
	EnvExperimentalRevisionRuntime = "OPENSANDBOX_EGRESS_EXPERIMENTAL_REVISION_RUNTIME"
	EnvFSBInterceptionMode         = "OPENSANDBOX_EGRESS_FSB_INTERCEPTION_MODE"
	EnvExperimentalFSBTLSAdmission = "OPENSANDBOX_EGRESS_EXPERIMENTAL_FSB_TLS_ADMISSION"
	EnvFSBTLSCapacity              = "OPENSANDBOX_EGRESS_FSB_TLS_CAPACITY"
	EnvFSBProcessTLSCapacity       = "OPENSANDBOX_EGRESS_FSB_PROCESS_TLS_CAPACITY"
	EnvRevisionTLSCapacity         = "OPENSANDBOX_EGRESS_REVISION_TLS_CAPACITY"
	EnvRevisionRequestCapacity     = "OPENSANDBOX_EGRESS_REVISION_REQUEST_CAPACITY"
	EnvRevisionDrainTimeoutSeconds = "OPENSANDBOX_EGRESS_REVISION_DRAIN_TIMEOUT_SECONDS"

	// Internal child-process handoff variables for revision IPC (never operator-configured).
	EnvRevisionIPCSocket            = "OPENSANDBOX_EGRESS_REVISION_IPC_SOCKET"
	EnvRevisionIPCToken             = "OPENSANDBOX_EGRESS_REVISION_IPC_TOKEN"
	EnvRevisionIPCControlGeneration = "OPENSANDBOX_EGRESS_REVISION_CONTROL_GENERATION"
	EnvRevisionIPCSubjectGeneration = "OPENSANDBOX_EGRESS_REVISION_SUBJECT_GENERATION"
	EnvRevisionIPCMaxSnapshotBytes  = "OPENSANDBOX_EGRESS_REVISION_MAX_SNAPSHOT_BYTES"
	EnvSubjectRevisionPrefix        = "OPENSANDBOX_EGRESS_SUBJECT_REVISION_"

	// Credential Vault and header resolver (OSEP-0025).
	EnvCredentialProxySocket             = "OPENSANDBOX_CREDENTIAL_PROXY_SOCKET"
	EnvCredentialVaultRequireTLS         = "OPENSANDBOX_EGRESS_CREDENTIAL_VAULT_REQUIRE_TLS"
	EnvCredentialVaultTrustedProxyCIDRs  = "OPENSANDBOX_EGRESS_CREDENTIAL_VAULT_TRUSTED_PROXY_CIDRS"
	EnvCredentialVaultRequireScopedMatch = "OPENSANDBOX_EGRESS_CREDENTIAL_VAULT_REQUIRE_SCOPED_MATCH"
	EnvCredentialResolverTimeout         = "OPENSANDBOX_EGRESS_CREDENTIAL_RESOLVER_TIMEOUT"
	EnvCredentialResolverMaxConcurrency  = "OPENSANDBOX_EGRESS_CREDENTIAL_RESOLVER_MAX_CONCURRENCY"
	EnvCredentialResolverIsolation       = "OPENSANDBOX_EGRESS_CREDENTIAL_RESOLVER_ISOLATION"
	EnvCredentialResolverSigningKeyDir   = "OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR"

	// Observability, drop telemetry, webhook notifications, and scan detection.
	EnvEgressMetricsExtraAttrs     = "OPENSANDBOX_EGRESS_METRICS_EXTRA_ATTRS"
	EnvBlockedWebhook              = "OPENSANDBOX_EGRESS_DENY_WEBHOOK"
	EnvDropTelemetry               = "OPENSANDBOX_EGRESS_DROP_TELEMETRY"
	EnvDropLogRate                 = "OPENSANDBOX_EGRESS_DROP_LOG_RATE"
	EnvDropCounterPoll             = "OPENSANDBOX_EGRESS_DROP_COUNTER_POLL"
	EnvScanDetection               = "OPENSANDBOX_EGRESS_SCAN_DETECTION"
	EnvScanConfig                  = "OPENSANDBOX_EGRESS_SCAN_CONFIG"
	EnvScanCanaryCIDRs             = "OPENSANDBOX_EGRESS_SCAN_CANARY_CIDRS"
	EnvScanCanaryPorts             = "OPENSANDBOX_EGRESS_SCAN_CANARY_PORTS"
	EnvScanCanaryCIDRHits          = "OPENSANDBOX_EGRESS_SCAN_CANARY_CIDR_HITS"
	EnvScanCanaryPortHosts         = "OPENSANDBOX_EGRESS_SCAN_CANARY_PORT_HOSTS"
	EnvScanPortFanout              = "OPENSANDBOX_EGRESS_SCAN_PORT_FANOUT"
	EnvScanIPFanout                = "OPENSANDBOX_EGRESS_SCAN_IP_FANOUT"
	EnvQuarantineAllowIngressPorts = "OPENSANDBOX_EGRESS_QUARANTINE_ALLOW_INGRESS_PORTS"
	EnvQuarantineWebhook           = "OPENSANDBOX_EGRESS_QUARANTINE_WEBHOOK"
)
