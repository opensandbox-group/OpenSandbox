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

// Standard runtime filesystem paths, Unix socket defaults, script locations,
// and rule files owned by egress.
const (
	OpenSandboxRootDir             = "/opt/opensandbox"
	DefaultEgressFailureMarkerPath = "/opt/opensandbox/state/egress.failed"

	DefaultCredentialProxySocket = "/run/opensandbox/credential-proxy/active.sock"
	DefaultRevisionSessionParent = "/run/opensandbox/egress-revisions"

	SystemHostsPath           = "/etc/hosts"
	SystemResolvPath          = "/etc/resolv.conf"
	ForwardSnapshotHostsPath  = "/run/opensandbox-egress/hosts"
	ForwardSnapshotResolvPath = "/run/opensandbox-egress/resolv.conf"

	AlwaysDenyFilePath     = "/var/egress/rules/deny.always"
	AlwaysAllowFilePath    = "/var/egress/rules/allow.always"
	ReachablePortsFilePath = "/var/egress/rules/reachable.ports.cap"
	LogSkipFilePath        = "/var/egress/rules/log_skip.always"

	MitmproxyRunAsUser                 = "mitmproxy"
	MitmproxyConfigPath                = "/var/lib/mitmproxy/.mitmproxy/config.yaml"
	MitmproxySystemScriptPath          = "/var/egress/mitmscripts/system.py"
	MitmproxySubjectRevisionScriptPath = "/var/egress/mitmscripts/subject_runtime.py"
	MitmproxyUpstreamProxyScriptPath   = "/var/egress/mitmscripts/upstream_proxy.py"

	CredentialResolverSigningKeyFile = "signing.key"
	CredentialResolverSigningKidFile = "kid"

	SandboxHostLocalDomain = "sandbox.host.local"
)
