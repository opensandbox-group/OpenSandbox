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

// HTTP headers used across egress APIs, forward-mode CONNECT, credential
// resolvers, and Fast Sandbox handler relays.
const (
	EgressAuthTokenHeader         = "OPENSANDBOX-EGRESS-AUTH"
	EgressActionsSandboxUIDHeader = "X-Sandbox-Uid"
	EgressVaultIncarnationHeader  = "X-Fast-Sandbox-Incarnation"
	ActiveVaultSubjectHeader      = "X-OpenSandbox-Subject"

	HeaderSandboxID        = "OpenSandbox-Sandbox-Id"
	HeaderSandboxNamespace = "OpenSandbox-Sandbox-Namespace"
	HeaderTenantName       = "OpenSandbox-Tenant-Name"
	EgressCredentialHeader = "OpenSandbox-Egress-Credential"
)

// Sandbox Actions Handler protocol (fast-sandbox) and handler-relay paths.
const (
	ActionsAPIVersion   = "sandbox.fast.io/actions/v1"
	ActionsStatusPath   = "/_fastlet/v1/actions/status"
	ActionsDispatchPath = "/_fastlet/v1/actions"

	HookRuntimeReady   = "sandbox.runtime-ready"
	HookDataPlaneReady = "sandbox.data-plane-ready"

	VaultRelayPathPrefix  = "/vault/"
	PolicyRelayPathPrefix = "/policy/"
)
