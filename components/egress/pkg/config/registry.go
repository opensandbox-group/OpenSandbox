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

package config

import "github.com/alibaba/opensandbox/egress/pkg/constants"

// EnvSpec documents a single environment variable in the centralized egress
// configuration table.
type EnvSpec struct {
	Key         string
	Category    string
	Type        string
	Default     string
	Sensitive   bool
	Description string
}

// AllEnvSpecs returns the authoritative configuration table for all operator-
// and platform-configured egress environment variables.
func AllEnvSpecs() []EnvSpec {
	return []EnvSpec{
		// Core / Server / Identity
		{Key: constants.EnvEgressProfile, Category: "core", Type: "string", Default: constants.ProfileSidecar, Description: "Deployment profile: sidecar or fast-sandbox"},
		{Key: constants.EnvEgressMode, Category: "core", Type: "string", Default: constants.PolicyDnsOnly, Description: "Enforcement mode: dns, dns+nft, or forward"},
		{Key: constants.EnvEgressHTTPAddr, Category: "core", Type: "addr", Default: constants.DefaultEgressServerAddr, Description: "Control-plane HTTP listen address"},
		{Key: constants.EnvEgressToken, Category: "core", Type: "string", Sensitive: true, Description: "Bearer auth token for egress policy API"},
		{Key: constants.EnvEgressLogLevel, Category: "core", Type: "string", Default: "info", Description: "Log level (debug, info, warn, error)"},
		{Key: constants.EnvSandboxID, Category: "identity", Type: "string", Description: "Sandbox identifier attached to telemetry and forward-mode headers"},
		{Key: constants.EnvSandboxNamespace, Category: "identity", Type: "string", Description: "Sandbox namespace header in forward mode"},
		{Key: constants.EnvTenantName, Category: "identity", Type: "string", Description: "Tenant name header in forward mode"},
		{Key: constants.EnvHostIP, Category: "identity", Type: "ip", Description: "Node/host IP used for sandbox.host.local DNS and OTLP fallback"},

		// Policy
		{Key: constants.EnvEgressRules, Category: "policy", Type: "json", Description: "Initial network policy JSON payload"},
		{Key: constants.EnvEgressPolicyFile, Category: "policy", Type: "path", Description: "Sidecar persistent policy file path"},
		{Key: constants.EnvMaxEgressRules, Category: "policy", Type: "int", Default: "4096", Description: "Maximum egress rules per policy (0 disables cap)"},
		{Key: constants.EnvEgressPolicyDir, Category: "policy", Type: "path", Description: "Fast Sandbox per-subject persistent policy directory"},
		{Key: constants.EnvEgressVaultDir, Category: "policy", Type: "path", Description: "Fast Sandbox per-subject persistent vault directory"},
		{Key: constants.EnvEgressVaultKeyringFile, Category: "vault", Type: "path", Description: "Fast Sandbox credential vault at-rest encryption keyring JSON file"},

		// DNS & Firewall
		{Key: constants.EnvDNSUpstream, Category: "dns", Type: "csv(ip[:port])", Description: "Comma-separated literal upstream DNS resolvers"},
		{Key: constants.EnvDNSUpstreamTimeout, Category: "dns", Type: "seconds", Default: "2", Description: "DNS upstream exchange timeout in seconds"},
		{Key: constants.EnvDNSUpstreamProbe, Category: "dns", Type: "fqdn", Description: "Probe FQDN for upstream DNS health checks"},
		{Key: constants.EnvDNSUpstreamProbeIntervalSec, Category: "dns", Type: "seconds", Default: "10", Description: "Interval between upstream DNS health probes"},
		{Key: constants.EnvNameserverExempt, Category: "dns", Type: "csv(ip)", Description: "Nameserver IPs dialed without SO_MARK bypass"},
		{Key: constants.EnvBlockDoH443, Category: "firewall", Type: "bool", Default: "false", Description: "Block TCP/UDP 443 to DoH resolvers"},
		{Key: constants.EnvDoHBlocklist, Category: "firewall", Type: "csv(ip/cidr)", Description: "Comma-separated DoH resolver IPs/CIDRs"},
		{Key: constants.EnvRedirectBackend, Category: "firewall", Type: "string", Default: "auto", Description: "Redirect backend: auto, iptables, or nft"},

		// MITM & Upstream Proxy
		{Key: constants.EnvMitmproxyTransparent, Category: "mitm", Type: "bool", Default: "false", Description: "Enable transparent mitmdump interception"},
		{Key: constants.EnvMitmproxyPort, Category: "mitm", Type: "port", Default: "18081", Description: "Transparent mitmdump listen port"},
		{Key: constants.EnvMitmproxyScript, Category: "mitm", Type: "csv(path)", Description: "Additional mitmproxy Python addon scripts"},
		{Key: constants.EnvMitmproxyUpstreamTrustDir, Category: "mitm", Type: "path", Description: "Trusted CA directory for mitmproxy upstream TLS"},
		{Key: constants.EnvMitmproxyUpstreamExtraCA, Category: "mitm", Type: "path", Description: "Extra PEM CA file trusted by mitmproxy and forwarder"},
		{Key: constants.EnvMitmproxySslInsecure, Category: "mitm", Type: "bool", Default: "false", Description: "Disable mitmproxy upstream TLS verification"},
		{Key: constants.EnvMitmproxyExtraPorts, Category: "mitm", Type: "csv(port)", Description: "Extra TCP ports intercepted alongside 80,443"},
		{Key: constants.EnvMitmproxyPassthroughHosts, Category: "mitm", Type: "json/csv", Description: "Static TLS/443 passthrough host selectors (live revision only)"},
		{Key: constants.EnvMitmCaSeedDir, Category: "mitm", Type: "path", Description: "Read-only seed directory holding pool-pinned MITM CA keypair"},
		{Key: constants.EnvUpstreamProxy, Category: "upstream_proxy", Type: "url", Description: "Chained upstream proxy endpoint (http/https)"},
		{Key: constants.EnvUpstreamProxyAuth, Category: "upstream_proxy", Type: "string", Sensitive: true, Description: "Proxy-Authorization header value for upstream proxy"},

		// Live Revision & Fast Sandbox Interception
		{Key: constants.EnvExperimentalRevisionRuntime, Category: "revision", Type: "bool", Default: "false", Description: "Enable OSEP-0023 per-mitmdump live revision runtime"},
		{Key: constants.EnvFSBInterceptionMode, Category: "fastsandbox", Type: "string", Default: "credential-bound", Description: "Fast Sandbox interception mode: credential-bound or all"},
		{Key: constants.EnvExperimentalFSBTLSAdmission, Category: "fastsandbox", Type: "bool", Default: "false", Description: "Legacy alias for Fast Sandbox credential-bound TLS admission"},
		{Key: constants.EnvFSBTLSCapacity, Category: "fastsandbox", Type: "int", Default: "32", Description: "Per-subject decrypted TLS connection budget"},
		{Key: constants.EnvFSBProcessTLSCapacity, Category: "fastsandbox", Type: "int", Default: "32768", Description: "Shared process decrypted TLS connection budget"},
		{Key: constants.EnvRevisionTLSCapacity, Category: "revision", Type: "int", Default: "1024", Description: "Sidecar live revision decrypted TLS capacity"},
		{Key: constants.EnvRevisionRequestCapacity, Category: "revision", Type: "int", Default: "4096", Description: "Sidecar live revision admitted request capacity"},
		{Key: constants.EnvRevisionDrainTimeoutSeconds, Category: "revision", Type: "seconds", Default: "30", Description: "Credential transition drain timeout in seconds"},

		// Credential Vault & Resolver
		{Key: constants.EnvCredentialProxySocket, Category: "vault", Type: "path", Default: constants.DefaultCredentialProxySocket, Description: "Unix domain socket for active credential vault API"},
		{Key: constants.EnvCredentialVaultRequireTLS, Category: "vault", Type: "bool", Default: "false", Description: "Require HTTPS for credential vault writes"},
		{Key: constants.EnvCredentialVaultTrustedProxyCIDRs, Category: "vault", Type: "csv(cidr)", Description: "Trusted reverse proxy CIDRs for X-Forwarded-Proto"},
		{Key: constants.EnvCredentialVaultRequireScopedMatch, Category: "vault", Type: "bool", Default: "false", Description: "Require scoped credential rule matching"},
		{Key: constants.EnvCredentialResolverTimeout, Category: "vault", Type: "seconds", Default: "2", Description: "Credential header resolver HTTP timeout in seconds"},
		{Key: constants.EnvCredentialResolverMaxConcurrency, Category: "vault", Type: "int", Default: "32", Description: "Max concurrent credential header resolver requests"},
		{Key: constants.EnvCredentialResolverSigningKeyDir, Category: "vault", Type: "path", Description: "Read-only directory holding ES512 signing.key and kid"},

		// Observability, Drop Telemetry, Webhook, Scan Detection
		{Key: constants.EnvEgressMetricsExtraAttrs, Category: "observability", Type: "csv(k=v)", Description: "Extra OTel metric/log attributes"},
		{Key: constants.EnvBlockedWebhook, Category: "observability", Type: "url", Description: "Webhook URL notified on denied DNS hostnames"},
		{Key: constants.EnvDropTelemetry, Category: "observability", Type: "string", Default: "off", Description: "Drop telemetry mode: off, counter, or sample"},
		{Key: constants.EnvDropLogRate, Category: "observability", Type: "rate", Default: constants.DefaultDropTelemetryRate, Description: "Drop sample rate limit (e.g. 20/second)"},
		{Key: constants.EnvDropCounterPoll, Category: "observability", Type: "duration", Default: "15s", Description: "Drop counter polling interval"},
		{Key: constants.EnvScanDetection, Category: "scan", Type: "string", Default: "off", Description: "Legacy scan detection mode: off, detect, or quarantine"},
		{Key: constants.EnvScanConfig, Category: "scan", Type: "json", Description: "Authoritative JSON scan detection and quarantine configuration"},
		{Key: constants.EnvScanCanaryCIDRs, Category: "scan", Type: "csv(cidr)", Description: "Legacy scan canary CIDR list"},
		{Key: constants.EnvScanCanaryPorts, Category: "scan", Type: "csv(port)", Description: "Legacy scan canary port list"},
		{Key: constants.EnvScanCanaryCIDRHits, Category: "scan", Type: "int", Description: "Legacy canary CIDR hit threshold"},
		{Key: constants.EnvScanCanaryPortHosts, Category: "scan", Type: "int", Description: "Legacy canary port distinct-host threshold"},
		{Key: constants.EnvScanPortFanout, Category: "scan", Type: "int", Description: "Legacy distinct-port fanout threshold"},
		{Key: constants.EnvScanIPFanout, Category: "scan", Type: "int", Description: "Legacy distinct-IP fanout threshold"},
		{Key: constants.EnvQuarantineAllowIngressPorts, Category: "scan", Type: "csv(port)", Description: "Legacy ingress TCP ports exempted from scan containment"},
		{Key: constants.EnvQuarantineWebhook, Category: "scan", Type: "url", Description: "Legacy webhook URL notified on scan detection/quarantine"},
	}
}
