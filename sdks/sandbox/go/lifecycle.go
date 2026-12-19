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

package opensandbox

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// LifecycleClient provides methods for the OpenSandbox Lifecycle API.
type LifecycleClient struct {
	*Client
	cache *EndpointCache
}

// NewLifecycleClient creates a new LifecycleClient.
// baseURL should include the version prefix (e.g. "http://localhost:8080/v1").
func NewLifecycleClient(baseURL, apiKey string, opts ...Option) *LifecycleClient {
	return &LifecycleClient{
		Client: NewClient(baseURL, apiKey, "OPEN-SANDBOX-API-KEY", opts...),
		cache:  NewEndpointCache(0, 0),
	}
}

// NewLifecycleClientWithCache creates a LifecycleClient with custom cache settings.
func NewLifecycleClientWithCache(baseURL, apiKey string, cache *EndpointCache, opts ...Option) *LifecycleClient {
	return &LifecycleClient{
		Client: NewClient(baseURL, apiKey, "OPEN-SANDBOX-API-KEY", opts...),
		cache:  cache,
	}
}

// ListOptions configures filtering and pagination for ListSandboxes.
type ListOptions struct {
	// States filters by lifecycle state. Multiple values use OR logic.
	States []SandboxState
	// Metadata filters by key-value metadata (AND logic).
	Metadata map[string]string
	// Page number (1-based). Zero uses the server default.
	Page int
	// PageSize is the number of items per page. Zero uses the server default.
	PageSize int
}

func setListPagination(params url.Values, page, pageSize int) error {
	if page < 0 {
		return &InvalidArgumentError{Field: "page", Message: "must not be negative"}
	}
	if pageSize < 0 {
		return &InvalidArgumentError{Field: "pageSize", Message: "must not be negative"}
	}
	if page > 0 {
		params.Set("page", strconv.Itoa(page))
	}
	if pageSize > 0 {
		params.Set("pageSize", strconv.Itoa(pageSize))
	}
	return nil
}

// ListSandboxes returns a paginated list of sandboxes with optional filtering.
func (c *LifecycleClient) ListSandboxes(ctx context.Context, opts ListOptions) (*ListSandboxesResponse, error) {
	params := url.Values{}
	if err := setListPagination(params, opts.Page, opts.PageSize); err != nil {
		return nil, err
	}
	for _, s := range opts.States {
		params.Add("state", string(s))
	}
	if len(opts.Metadata) > 0 {
		metaVals := url.Values{}
		for k, v := range opts.Metadata {
			metaVals.Set(k, v)
		}
		params.Set("metadata", metaVals.Encode())
	}
	path := "/sandboxes"
	if encoded := params.Encode(); encoded != "" {
		path += "?" + encoded
	}

	var resp ListSandboxesResponse
	if err := c.doRequest(ctx, "GET", path, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CreateSandbox creates a new sandbox from a container image.
func (c *LifecycleClient) CreateSandbox(ctx context.Context, req CreateSandboxRequest) (*SandboxInfo, error) {
	if req.Lifecycle != nil {
		if err := req.Lifecycle.IdlePolicy.Validate(); err != nil {
			return nil, err
		}
		if err := req.Lifecycle.RenewalPolicy.Validate(); err != nil {
			return nil, err
		}
	}
	var resp SandboxInfo
	if err := c.doRequest(ctx, "POST", "/sandboxes", req, &resp); err != nil {
		return nil, err
	}
	isPoolOnlyWithoutEntrypoint := strings.TrimSpace(req.Extensions["poolRef"]) != "" &&
		req.Image == nil &&
		strings.TrimSpace(req.SnapshotID) == "" &&
		strings.TrimSpace(req.TemplateID) == "" &&
		len(req.Entrypoint) == 0
	if isPoolOnlyWithoutEntrypoint && resp.Entrypoint == nil {
		resp.Entrypoint = []string{}
	}
	return &resp, nil
}

// CreateTemplate declares a new fsb template (golden-image build).
// The build runs asynchronously: the response starts at
// TemplatePhasePending; poll GetTemplate until the phase is Succeeded (or
// Failed). Only Succeeded templates can back template-based sandbox
// creation.
func (c *LifecycleClient) CreateTemplate(ctx context.Context, req CreateTemplateRequest) (*TemplateInfo, error) {
	var resp TemplateInfo
	if err := c.doRequest(ctx, "POST", "/templates", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetTemplate retrieves one template with its latest build status by ID.
func (c *LifecycleClient) GetTemplate(ctx context.Context, templateID string) (*TemplateInfo, error) {
	var resp TemplateInfo
	if err := c.doRequest(ctx, "GET", "/templates/"+url.PathEscape(templateID), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListTemplates returns a paginated list of templates with optional filtering.
func (c *LifecycleClient) ListTemplates(ctx context.Context, opts ListTemplatesOptions) (*ListTemplatesResponse, error) {
	params := url.Values{}
	if err := setListPagination(params, opts.Page, opts.PageSize); err != nil {
		return nil, err
	}
	if len(opts.Metadata) > 0 {
		metaVals := url.Values{}
		for k, v := range opts.Metadata {
			metaVals.Set(k, v)
		}
		params.Set("metadata", metaVals.Encode())
	}
	path := "/templates"
	if encoded := params.Encode(); encoded != "" {
		path += "?" + encoded
	}

	var resp ListTemplatesResponse
	if err := c.doRequest(ctx, "GET", path, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DeleteTemplate deletes a template by ID. Sandboxes already created from the
// template are unaffected.
func (c *LifecycleClient) DeleteTemplate(ctx context.Context, templateID string) error {
	return c.doRequest(ctx, "DELETE", "/templates/"+url.PathEscape(templateID), nil, nil)
}

// GetNetworkPolicy returns the sandbox's egress policy intent from the
// lifecycle control plane. This is the template-backed path for egress
// policy: fsb sandboxes have no sandbox-side egress sidecar.
func (c *LifecycleClient) GetNetworkPolicy(ctx context.Context, sandboxID string) (*PolicyStatusResponse, error) {
	var resp PolicyStatusResponse
	if err := c.doRequest(ctx, "GET", "/sandboxes/"+url.PathEscape(sandboxID)+"/networkpolicy", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ReplaceNetworkPolicy replaces the sandbox's complete egress network policy
// (defaultAction and all rules) through the lifecycle control plane.
func (c *LifecycleClient) ReplaceNetworkPolicy(ctx context.Context, sandboxID string, policy NetworkPolicy) (*PolicyStatusResponse, error) {
	var resp PolicyStatusResponse
	if err := c.doRequest(ctx, "PUT", "/sandboxes/"+url.PathEscape(sandboxID)+"/networkpolicy", policy, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *LifecycleClient) replaceNetworkPolicyWithSecureAccess(ctx context.Context, sandboxID string, policy NetworkPolicy, token string) (*PolicyStatusResponse, error) {
	client := c.Client.cloneWithBaseURL(c.baseURL)
	deleteHeaderFold(client.headers, secureAccessHeader)
	if token != "" {
		if client.headers == nil {
			client.headers = make(map[string]string, 1)
		}
		client.headers[secureAccessHeader] = token
	}
	lifecycle := &LifecycleClient{Client: client, cache: c.cache}
	return lifecycle.ReplaceNetworkPolicy(ctx, sandboxID, policy)
}

// PatchNetworkPolicy replaces matching (case-insensitive target, sorted ports) scopes; first patch rule wins, defaultAction stays.
func (c *LifecycleClient) PatchNetworkPolicy(ctx context.Context, sandboxID string, rules []NetworkRule) (*PolicyStatusResponse, error) {
	return c.PatchNetworkPolicyWithOptions(ctx, sandboxID, rules, PolicyMutationOptions{})
}

// PatchNetworkPolicyWithOptions merges rules into the sandbox's network policy
// with optional mutation parameters such as DropEstablished.
func (c *LifecycleClient) PatchNetworkPolicyWithOptions(ctx context.Context, sandboxID string, rules []NetworkRule, opts PolicyMutationOptions) (*PolicyStatusResponse, error) {
	var resp PolicyStatusResponse
	path := policyMutationPath("/sandboxes/"+url.PathEscape(sandboxID)+"/networkpolicy", opts)
	if err := c.doRequest(ctx, "PATCH", path, rules, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DeleteNetworkPolicyRules matches targets case-insensitively; "" removes port-only rules, misses are ignored, and defaultAction stays.
func (c *LifecycleClient) DeleteNetworkPolicyRules(ctx context.Context, sandboxID string, targets []string) (*PolicyStatusResponse, error) {
	return c.DeleteNetworkPolicyRulesWithOptions(ctx, sandboxID, targets, PolicyMutationOptions{})
}

// DeleteNetworkPolicyRulesWithOptions removes matching rules from the sandbox's
// network policy with optional mutation parameters such as DropEstablished.
func (c *LifecycleClient) DeleteNetworkPolicyRulesWithOptions(ctx context.Context, sandboxID string, targets []string, opts PolicyMutationOptions) (*PolicyStatusResponse, error) {
	var resp PolicyStatusResponse
	path := policyMutationPath("/sandboxes/"+url.PathEscape(sandboxID)+"/networkpolicy", opts)
	if err := c.doRequest(ctx, "DELETE", path, targets, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// vaultPath builds the server-routed Credential Vault path for a sandbox.
func vaultPath(sandboxID, suffix string) string {
	return "/sandboxes/" + url.PathEscape(sandboxID) + "/credential-vault" + suffix
}

// CreateCredentialVault creates the initial server-routed Credential Vault
// revision (create-only: 409 when a vault already exists). Inline credential
// values are write-only and are never returned on any read. This is the
// template-backed path for the vault (OSEP-0022): the server relays to the
// egress-held vault and the relay response is the synchronous ack.
func (c *LifecycleClient) CreateCredentialVault(ctx context.Context, sandboxID string, req CredentialVaultCreateRequest) (*CredentialVaultState, error) {
	var resp CredentialVaultState
	if err := c.doRequest(ctx, "POST", vaultPath(sandboxID, ""), req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetCredentialVault returns the sanitized server-routed Credential Vault
// state. Credential values are never returned on any read surface; readback
// after a lost mutation ack resolves the current revision (retry anchor 412).
func (c *LifecycleClient) GetCredentialVault(ctx context.Context, sandboxID string) (*CredentialVaultState, error) {
	var resp CredentialVaultState
	if err := c.doRequest(ctx, "GET", vaultPath(sandboxID, ""), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// PatchCredentialVault atomically mutates server-routed credentials and
// bindings (delete → replace → add per set; every mentioned name must resolve
// exactly once). expectedRevision, when set, must match the current revision
// (412 otherwise): re-read and retry with the fresh revision.
func (c *LifecycleClient) PatchCredentialVault(ctx context.Context, sandboxID string, req CredentialVaultPatchRequest) (*CredentialVaultState, error) {
	var resp CredentialVaultState
	if err := c.doRequest(ctx, "PATCH", vaultPath(sandboxID, ""), req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DeleteCredentialVault deletes the server-routed Credential Vault; the
// network policy is kept.
func (c *LifecycleClient) DeleteCredentialVault(ctx context.Context, sandboxID string) error {
	return c.doRequest(ctx, "DELETE", vaultPath(sandboxID, ""), nil, nil)
}

// ListCredentialVaultCredentials returns sanitized credential metadata; values
// are never returned.
func (c *LifecycleClient) ListCredentialVaultCredentials(ctx context.Context, sandboxID string) (*CredentialListResponse, error) {
	var resp CredentialListResponse
	if err := c.doRequest(ctx, "GET", vaultPath(sandboxID, "/credentials"), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetCredentialVaultCredential returns sanitized metadata for one credential.
func (c *LifecycleClient) GetCredentialVaultCredential(ctx context.Context, sandboxID, name string) (*CredentialMetadata, error) {
	var resp CredentialMetadata
	if err := c.doRequest(ctx, "GET", vaultPath(sandboxID, "/credentials/"+url.PathEscape(name)), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListCredentialVaultBindings returns sanitized binding metadata.
func (c *LifecycleClient) ListCredentialVaultBindings(ctx context.Context, sandboxID string) (*CredentialBindingListResponse, error) {
	var resp CredentialBindingListResponse
	if err := c.doRequest(ctx, "GET", vaultPath(sandboxID, "/bindings"), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetCredentialVaultBinding returns sanitized metadata for one binding.
func (c *LifecycleClient) GetCredentialVaultBinding(ctx context.Context, sandboxID, name string) (*CredentialBindingMetadata, error) {
	var resp CredentialBindingMetadata
	if err := c.doRequest(ctx, "GET", vaultPath(sandboxID, "/bindings/"+url.PathEscape(name)), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// normalizeSnapshotMode reports snapshots that predate the mode field as full.
func normalizeSnapshotMode(info *SnapshotInfo) {
	if info.Mode == "" {
		info.Mode = SnapshotModeFull
	}
}

// ListSnapshots returns a paginated list of snapshots with optional filtering.
func (c *LifecycleClient) ListSnapshots(ctx context.Context, opts ListSnapshotsOptions) (*ListSnapshotsResponse, error) {
	params := url.Values{}
	if err := setListPagination(params, opts.Page, opts.PageSize); err != nil {
		return nil, err
	}
	if opts.SandboxID != "" {
		params.Set("sandboxId", opts.SandboxID)
	}
	if opts.Name != "" {
		params.Set("name", opts.Name)
	}
	for _, s := range opts.States {
		params.Add("state", string(s))
	}
	path := "/snapshots"
	if encoded := params.Encode(); encoded != "" {
		path += "?" + encoded
	}

	var resp ListSnapshotsResponse
	if err := c.doRequest(ctx, "GET", path, nil, &resp); err != nil {
		return nil, err
	}
	for i := range resp.Items {
		normalizeSnapshotMode(&resp.Items[i])
	}
	return &resp, nil
}

// CreateSnapshot creates a snapshot from the given sandbox.
func (c *LifecycleClient) CreateSnapshot(ctx context.Context, sandboxID string, req CreateSnapshotRequest) (*SnapshotInfo, error) {
	var resp SnapshotInfo
	if err := c.doRequest(ctx, "POST", "/sandboxes/"+url.PathEscape(sandboxID)+"/snapshots", req, &resp); err != nil {
		return nil, err
	}
	normalizeSnapshotMode(&resp)
	return &resp, nil
}

// GetSnapshot retrieves snapshot information by ID.
func (c *LifecycleClient) GetSnapshot(ctx context.Context, id string) (*SnapshotInfo, error) {
	var resp SnapshotInfo
	if err := c.doRequest(ctx, "GET", "/snapshots/"+url.PathEscape(id), nil, &resp); err != nil {
		return nil, err
	}
	normalizeSnapshotMode(&resp)
	return &resp, nil
}

// DeleteSnapshot deletes a snapshot by ID.
func (c *LifecycleClient) DeleteSnapshot(ctx context.Context, id string) error {
	return c.doRequest(ctx, "DELETE", "/snapshots/"+url.PathEscape(id), nil, nil)
}

// GetSandbox retrieves the complete sandbox information by ID.
func (c *LifecycleClient) GetSandbox(ctx context.Context, id string) (*SandboxInfo, error) {
	var resp SandboxInfo
	if err := c.doRequest(ctx, "GET", "/sandboxes/"+url.PathEscape(id), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// PatchSandboxMetadata patches metadata for a sandbox. Non-nil values add or
// replace keys. Nil values delete keys.
func (c *LifecycleClient) PatchSandboxMetadata(ctx context.Context, id string, patch MetadataPatch) (*SandboxInfo, error) {
	var resp SandboxInfo
	if err := c.doRequest(ctx, "PATCH", "/sandboxes/"+url.PathEscape(id)+"/metadata", patch, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DeleteSandbox requests irreversible sandbox termination.
// Returns when deletion is accepted; runtime cleanup may continue afterward.
func (c *LifecycleClient) DeleteSandbox(ctx context.Context, id string) error {
	if err := c.doRequest(ctx, "DELETE", "/sandboxes/"+url.PathEscape(id), nil, nil); err != nil {
		return err
	}
	if c.cache != nil {
		c.cache.Invalidate(id)
	}
	return nil
}

// PauseSandbox pauses a running sandbox while preserving its state.
func (c *LifecycleClient) PauseSandbox(ctx context.Context, id string) error {
	if err := c.doRequest(ctx, "POST", "/sandboxes/"+url.PathEscape(id)+"/pause", nil, nil); err != nil {
		return err
	}
	if c.cache != nil {
		c.cache.Invalidate(id)
	}
	return nil
}

// ResumeSandbox resumes a paused sandbox.
func (c *LifecycleClient) ResumeSandbox(ctx context.Context, id string) error {
	return c.resumeSandbox(ctx, id, nil)
}

// ResumeSandboxWithTimeout sets a new Fast Sandbox lifetime in seconds on resume.
func (c *LifecycleClient) ResumeSandboxWithTimeout(ctx context.Context, id string, timeoutSeconds int) error {
	if timeoutSeconds <= 0 {
		return &InvalidArgumentError{Field: "TimeoutSeconds", Message: "resume lifetime must be positive"}
	}
	return c.resumeSandbox(ctx, id, map[string]int{"timeout": timeoutSeconds})
}

func (c *LifecycleClient) resumeSandbox(ctx context.Context, id string, body any) error {
	if err := c.doRequest(ctx, "POST", "/sandboxes/"+url.PathEscape(id)+"/resume", body, nil); err != nil {
		return err
	}
	if c.cache != nil {
		c.cache.Invalidate(id)
	}
	return nil
}

// RenewExpiration renews the sandbox's absolute expiration time.
// The caller is responsible for computing the desired expiresAt time.
func (c *LifecycleClient) RenewExpiration(ctx context.Context, id string, expiresAt time.Time) (*RenewExpirationResponse, error) {
	req := RenewExpirationRequest{
		ExpiresAt: expiresAt.UTC(),
	}
	var resp RenewExpirationResponse
	if err := c.doRequest(ctx, "POST", "/sandboxes/"+url.PathEscape(id)+"/renew-expiration", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetEndpoint retrieves the public access endpoint for a service running
// on the specified port inside the sandbox. Results are cached with LRU+TTL
// and deduplicated via singleflight. If useServerProxy is non-nil,
// the server proxy query parameter is included.
//
// The useServerProxy option is deprecated: the server-proxied data path is in
// maintenance mode and only receives security fixes and bug fixes. Route
// data-plane traffic through the ingress gateway instead.
func (c *LifecycleClient) GetEndpoint(ctx context.Context, sandboxID string, port int, useServerProxy *bool) (*Endpoint, error) {
	if c.cache == nil {
		return c.getEndpointFromServer(ctx, sandboxID, port, useServerProxy)
	}

	key := endpointCacheKey{
		sandboxID:      sandboxID,
		port:           port,
		useServerProxy: useServerProxy != nil && *useServerProxy,
	}

	// The shared fetch uses the cache's flight context rather than ctx so one
	// caller's deadline doesn't cancel the request for all waiters. It is
	// cancelled once every waiter has left. Each caller's ctx is respected via
	// DoChan select in GetOrFetch.
	return c.cache.GetOrFetch(ctx, key, func(fetchCtx context.Context) (*Endpoint, error) {
		return c.getEndpointFromServer(fetchCtx, sandboxID, port, useServerProxy)
	})
}

func (c *LifecycleClient) getEndpointFromServer(ctx context.Context, sandboxID string, port int, useServerProxy *bool) (*Endpoint, error) {
	path := fmt.Sprintf("/sandboxes/%s/endpoints/%d", url.PathEscape(sandboxID), port)
	params := url.Values{}
	if useServerProxy != nil {
		params.Set("use_server_proxy", strconv.FormatBool(*useServerProxy))
	}
	if encoded := params.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var resp Endpoint
	if err := c.doRequestCapture(ctx, "GET", path, nil, &resp, func(h http.Header) {
		resp.Origin = SandboxOrigin(h.Get(SandboxOriginHeader))
	}); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetSignedEndpoint retrieves a cryptographically signed endpoint URL for a
// sandbox port. The returned endpoint embeds an OSEP-0011 signed route token
// that expires at the given Unix epoch timestamp (seconds).
func (c *LifecycleClient) GetSignedEndpoint(ctx context.Context, sandboxID string, port int, expires int64) (*Endpoint, error) {
	path := fmt.Sprintf("/sandboxes/%s/endpoints/%d?expires=%d", url.PathEscape(sandboxID), port, expires)
	var resp Endpoint
	if err := c.doRequestCapture(ctx, "GET", path, nil, &resp, func(h http.Header) {
		resp.Origin = SandboxOrigin(h.Get(SandboxOriginHeader))
	}); err != nil {
		return nil, err
	}
	return &resp, nil
}
