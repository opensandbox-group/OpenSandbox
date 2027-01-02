// Copyright 2025 The OpenSandbox Authors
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
	"context"
	"errors"
)

type ProviderType string

const (
	ProviderTypeBatchSandbox     ProviderType = "batchsandbox"
	ProviderTypeAgentSandbox     ProviderType = "agent-sandbox"
	ProviderTypeOpenKruiseAgents ProviderType = "openkruise-agents"
	// ProviderTypeFastSandbox selects FastPath-backed routing without a Kubernetes provider.
	ProviderTypeFastSandbox ProviderType = "fast-sandbox"

	// sandboxNameIndex indexes sandbox resources by metadata.name.
	sandboxNameIndex = "sandbox-name"

	// AnnotationAccessToken marks a legacy sandbox that carries a plaintext static token.
	AnnotationAccessToken = "opensandbox.io/secure-access-token"
	// AnnotationSecureAccess stores stateless secure-access metadata ("v1:<key_id>") on sandbox CRs.
	AnnotationSecureAccess = "opensandbox.io/secure-access"
)

func (t ProviderType) String() string { return string(t) }

var (
	// ErrSandboxNotFound indicates the sandbox resource does not exist
	ErrSandboxNotFound = errors.New("sandbox not found")

	// ErrSandboxNotReady indicates the sandbox exists but is not ready
	// This includes: not enough ready replicas, missing endpoints, invalid configuration
	ErrSandboxNotReady = errors.New("sandbox not ready")

	// ErrResolutionUnavailable indicates transient control-plane RPC failure during route resolution.
	ErrResolutionUnavailable = errors.New("sandbox route resolution temporarily unavailable")

	// ErrTargetUnsupported indicates that a route handle exists but traffic to
	// the requested target is not implemented by this provider.
	ErrTargetUnsupported = errors.New("sandbox target not supported")
)

// RouteKind identifies the backend selected by the verified ingress route format.
type RouteKind uint8

const (
	// RouteKindLegacy is the zero value so existing target construction keeps
	// selecting the configured Kubernetes provider.
	RouteKindLegacy RouteKind = iota
	// RouteKindFastSandbox selects FastPath-backed endpoint resolution.
	RouteKindFastSandbox
)

type EndpointTarget struct {
	RouteKind RouteKind
	Namespace string
	SandboxID string
	Port      int
}

// Provider defines the interface for sandbox resource providers
// Implementations include BatchSandboxProvider, AgentSandboxProvider, etc.
type Provider interface {
	// ResolveEndpoint retrieves the complete upstream route for one target.
	// Kubernetes providers answer from their informer cache. The Fast Sandbox provider
	// may perform a bounded FastPath RPC and cache the resulting short-lived route.
	ResolveEndpoint(ctx context.Context, target EndpointTarget) (*EndpointInfo, error)

	// Start prepares the provider; informer-backed providers wait for cache sync.
	// Must be called before using ResolveEndpoint.
	Start(ctx context.Context) error
}

// EndpointInvalidator retires expiring or assignment-fenced routes after authenticated stale-route feedback.
type EndpointInvalidator interface {
	Invalidate(target EndpointTarget)
}

// ConditionalEndpointInvalidator retires a route only when the cache still
// contains the endpoint observed by the failed request.
type ConditionalEndpointInvalidator interface {
	InvalidateIfCurrent(target EndpointTarget, expected EndpointInfo)
}

// AuthenticatedRouteProvider marks providers that reject legacy unsigned
// ingress routes and require a verified tenant-scoped handle.
type AuthenticatedRouteProvider interface {
	RequiresAuthenticatedRouteScope()
}

// ProviderFactory creates a Provider instance based on the provider type
type ProviderFactory interface {
	CreateProvider(providerType ProviderType) (Provider, error)
}
