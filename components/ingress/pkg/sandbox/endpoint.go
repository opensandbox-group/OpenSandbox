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

package sandbox

import (
	"net/http"
	"strings"
	"time"
)

// EndpointInfo is the single lookup result used by ingress routing.
type EndpointInfo struct {
	// Endpoint is the resolved upstream endpoint (IP/FQDN) for this sandbox.
	Endpoint string

	// UpstreamURL is a complete provider-supplied route including scheme,
	// authority, and optional base path. Empty selects the legacy Endpoint+port
	// behavior used by Kubernetes providers.
	UpstreamURL string

	// UpstreamHeaders are injected only after caller-supplied values with the
	// same names have been removed. Consumers must treat this map as read-only;
	// provider cache entries may share it with returned EndpointInfo copies.
	UpstreamHeaders http.Header

	// ExpiresAt bounds provider caches for short-lived upstream credentials.
	ExpiresAt time.Time

	// SecureAccessToken is the trimmed annotation opensandbox.io/secure-access-token value
	// (or derived static token for Fast Sandbox). Empty means no pre-populated token.
	SecureAccessToken string

	// SecureAccessRequired explicitly marks sandboxes that require secure access
	// verification even when static token derivation happens at request check time.
	SecureAccessRequired bool

	// SecureAccessKeyID identifies the signing key used to derive the static token
	// for stateless secure-access endpoints.
	SecureAccessKeyID string

	// SandboxNamespace is the Kubernetes namespace of the resolved CR.
	SandboxNamespace string

	// SandboxName is the Kubernetes metadata.name of the resolved CR.
	SandboxName string

	// SandboxUID is the immutable sandbox CR UID.
	SandboxUID string

	// FromCache reports whether this endpoint was served from a local provider
	// cache rather than a fresh control-plane lookup.
	FromCache bool
}

func (i EndpointInfo) AccessVerificationRequired() bool {
	return i.SecureAccessRequired || strings.TrimSpace(i.SecureAccessToken) != ""
}
