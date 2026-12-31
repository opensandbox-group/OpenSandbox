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

import (
	"os"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
)

// Config holds the centralized startup configuration snapshot loaded from
// environment variables. Higher-level profile entrypoints load it once via
// LoadFromEnv (or Load in tests) and pass typed sub-configs downward.
type Config struct {
	Profile          string
	RawMode          string
	LogLevel         string
	HTTPAddr         string
	FastSandboxAddr  string
	Token            string
	SandboxID        string
	SandboxNamespace string
	TenantName       string
	HostIP           string

	Policy        PolicyConfig
	DNS           DNSConfig
	MITM          MITMConfig
	UpstreamProxy UpstreamProxyConfig
	Revision      RevisionConfig
	FastSandbox   FastSandboxConfig
	Vault         VaultConfig
	Observability ObservabilityConfig
	Scan          ScanEnvConfig
}

type PolicyConfig struct {
	RulesEnv   string
	PolicyFile string
	PolicyDir  string
	MaxRules   int
}

type DNSConfig struct {
	Upstream         string
	UpstreamTimeout  int
	ProbeDomain      string
	ProbeIntervalSec int
	NameserverExempt string
	BlockDoH443      bool
	DoHBlocklist     string
	RedirectBackend  string
}

type MITMConfig struct {
	Transparent      bool
	TransparentSet   bool
	Port             int
	ScriptPaths      []string
	UpstreamTrustDir string
	UpstreamExtraCA  string
	SSLInsecure      bool
	ExtraPorts       string
	PassthroughHosts string
	PassthroughSet   bool
	CASeedDir        string
}

type UpstreamProxyConfig struct {
	URL  string
	Auth string
}

type RevisionConfig struct {
	Experimental        bool
	ExperimentalSet     bool
	TLSCapacity         int
	RequestCapacity     int
	DrainTimeoutSeconds int
}

type FastSandboxConfig struct {
	InterceptionMode            string
	InterceptionModeSet         bool
	ExperimentalTLSAdmission    bool
	ExperimentalTLSAdmissionSet bool
	TLSCapacity                 int
	ProcessTLSCapacity          int
	VaultDir                    string
	VaultKeyringFile            string
	PolicyDir                   string
}

type VaultConfig struct {
	ProxySocket            string
	RequireTLS             bool
	TrustedProxyCIDRs      []string
	RequireScopedMatch     bool
	ResolverTimeout        int
	ResolverMaxConcurrency int
	ResolverSigningKeyDir  string
}

type ObservabilityConfig struct {
	MetricsExtraAttrs string
	BlockedWebhook    string
	DropTelemetryMode string
	DropLogRate       string
	DropCounterPoll   string
}

type ScanEnvConfig struct {
	ConfigJSON    string
	DetectionMode string
}

// Load reads the complete egress configuration snapshot using lookup (default os.LookupEnv).
// Semantic validation of profile/mode combinations remains explicit so callers
// can fail closed with profile-specific diagnostics.
func Load(lookup LookupFunc) Config {
	lookup = defaultLookup(lookup)

	rawMitmTransparent, mitmTransparentSet := lookup(constants.EnvMitmproxyTransparent)
	rawPassthrough, passthroughSet := lookup(constants.EnvMitmproxyPassthroughHosts)
	rawRevExp, revExpSet := lookup(constants.EnvExperimentalRevisionRuntime)
	rawFSBMode, fsbModeSet := lookup(constants.EnvFSBInterceptionMode)
	rawFSBTLS, fsbTLSSet := lookup(constants.EnvExperimentalFSBTLSAdmission)

	policyDir := Get(lookup, constants.EnvEgressPolicyDir)
	vaultDir := Get(lookup, constants.EnvEgressVaultDir)
	vaultKeyringFile := Get(lookup, constants.EnvEgressVaultKeyringFile)

	return Config{
		Profile:          Get(lookup, constants.EnvEgressProfile),
		RawMode:          Raw(lookup, constants.EnvEgressMode),
		LogLevel:         String(lookup, constants.EnvEgressLogLevel, "info"),
		HTTPAddr:         String(lookup, constants.EnvEgressHTTPAddr, constants.DefaultEgressServerAddr),
		FastSandboxAddr:  String(lookup, constants.EnvEgressHTTPAddr, constants.DefaultFastSandboxServerAddr),
		Token:            Raw(lookup, constants.EnvEgressToken),
		SandboxID:        Get(lookup, constants.EnvSandboxID),
		SandboxNamespace: Get(lookup, constants.EnvSandboxNamespace),
		TenantName:       Get(lookup, constants.EnvTenantName),
		HostIP:           Get(lookup, constants.EnvHostIP),

		Policy: PolicyConfig{
			RulesEnv:   Raw(lookup, constants.EnvEgressRules),
			PolicyFile: Get(lookup, constants.EnvEgressPolicyFile),
			PolicyDir:  policyDir,
			MaxRules:   MaxEgressRules(lookup),
		},
		DNS: DNSConfig{
			Upstream:         Get(lookup, constants.EnvDNSUpstream),
			UpstreamTimeout:  Int(lookup, constants.EnvDNSUpstreamTimeout, constants.DefaultDNSUpstreamTimeoutSec),
			ProbeDomain:      Get(lookup, constants.EnvDNSUpstreamProbe),
			ProbeIntervalSec: Int(lookup, constants.EnvDNSUpstreamProbeIntervalSec, int(constants.DefaultDNSUpstreamProbeInterval.Seconds())),
			NameserverExempt: Get(lookup, constants.EnvNameserverExempt),
			BlockDoH443:      Bool(lookup, constants.EnvBlockDoH443),
			DoHBlocklist:     Get(lookup, constants.EnvDoHBlocklist),
			RedirectBackend:  strings.ToLower(Get(lookup, constants.EnvRedirectBackend)),
		},
		MITM: MITMConfig{
			Transparent:      IsTruthy(rawMitmTransparent),
			TransparentSet:   mitmTransparentSet,
			Port:             IntRange(lookup, constants.EnvMitmproxyPort, constants.DefaultMitmproxyPort, 1, 65535),
			ScriptPaths:      CSV(lookup, constants.EnvMitmproxyScript),
			UpstreamTrustDir: Get(lookup, constants.EnvMitmproxyUpstreamTrustDir),
			UpstreamExtraCA:  Get(lookup, constants.EnvMitmproxyUpstreamExtraCA),
			SSLInsecure:      Bool(lookup, constants.EnvMitmproxySslInsecure),
			ExtraPorts:       Get(lookup, constants.EnvMitmproxyExtraPorts),
			PassthroughHosts: strings.TrimSpace(rawPassthrough),
			PassthroughSet:   passthroughSet,
			CASeedDir:        Get(lookup, constants.EnvMitmCaSeedDir),
		},
		UpstreamProxy: UpstreamProxyConfig{
			URL:  Get(lookup, constants.EnvUpstreamProxy),
			Auth: Raw(lookup, constants.EnvUpstreamProxyAuth),
		},
		Revision: RevisionConfig{
			Experimental:        IsTruthy(rawRevExp),
			ExperimentalSet:     revExpSet,
			TLSCapacity:         IntRange(lookup, constants.EnvRevisionTLSCapacity, constants.DefaultRevisionTLSCapacity, 1, 65536),
			RequestCapacity:     IntRange(lookup, constants.EnvRevisionRequestCapacity, constants.DefaultRevisionRequestCapacity, 1, 262144),
			DrainTimeoutSeconds: IntRange(lookup, constants.EnvRevisionDrainTimeoutSeconds, constants.DefaultRevisionDrainTimeoutSeconds, 1, 300),
		},
		FastSandbox: FastSandboxConfig{
			InterceptionMode:            rawFSBMode,
			InterceptionModeSet:         fsbModeSet,
			ExperimentalTLSAdmission:    IsTruthy(rawFSBTLS),
			ExperimentalTLSAdmissionSet: fsbTLSSet,
			TLSCapacity:                 IntRange(lookup, constants.EnvFSBTLSCapacity, constants.DefaultFSBTLSCapacity, 1, 65536),
			ProcessTLSCapacity:          IntRange(lookup, constants.EnvFSBProcessTLSCapacity, constants.DefaultFSBProcessTLSCapacity, 1, 262144),
			VaultDir:                    vaultDir,
			VaultKeyringFile:            vaultKeyringFile,
			PolicyDir:                   policyDir,
		},
		Vault: VaultConfig{
			ProxySocket:            String(lookup, constants.EnvCredentialProxySocket, constants.DefaultCredentialProxySocket),
			RequireTLS:             Bool(lookup, constants.EnvCredentialVaultRequireTLS),
			TrustedProxyCIDRs:      CSV(lookup, constants.EnvCredentialVaultTrustedProxyCIDRs),
			RequireScopedMatch:     Bool(lookup, constants.EnvCredentialVaultRequireScopedMatch),
			ResolverTimeout:        IntRange(lookup, constants.EnvCredentialResolverTimeout, constants.DefaultCredentialResolverTimeoutSeconds, 1, 120),
			ResolverMaxConcurrency: IntRange(lookup, constants.EnvCredentialResolverMaxConcurrency, constants.DefaultCredentialResolverMaxConcurrency, 1, 1024),
			ResolverSigningKeyDir:  Get(lookup, constants.EnvCredentialResolverSigningKeyDir),
		},
		Observability: ObservabilityConfig{
			MetricsExtraAttrs: Get(lookup, constants.EnvEgressMetricsExtraAttrs),
			BlockedWebhook:    Get(lookup, constants.EnvBlockedWebhook),
			DropTelemetryMode: Get(lookup, constants.EnvDropTelemetry),
			DropLogRate:       Get(lookup, constants.EnvDropLogRate),
			DropCounterPoll:   Get(lookup, constants.EnvDropCounterPoll),
		},
		Scan: ScanEnvConfig{
			ConfigJSON:    Get(lookup, constants.EnvScanConfig),
			DetectionMode: Get(lookup, constants.EnvScanDetection),
		},
	}
}

// LoadFromEnv loads the egress configuration from the current process environment.
func LoadFromEnv() Config {
	return Load(os.LookupEnv)
}
