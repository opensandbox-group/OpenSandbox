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
	"strings"
)

// GetEgressPolicy retrieves the current egress network policy.
//
// Template-backed sandboxes have no sandbox-side egress sidecar: the policy
// is read from the lifecycle control plane instead.
func (s *Sandbox) GetEgressPolicy(ctx context.Context) (*PolicyStatusResponse, error) {
	if s.templateBacked() {
		return s.lifecycle.GetNetworkPolicy(ctx, s.id)
	}
	if err := s.resolveEgress(ctx); err != nil {
		return nil, err
	}
	return s.egress.GetPolicy(ctx)
}

// ReplaceEgressPolicy replaces the sandbox's complete egress network policy
// (defaultAction and all rules) through the lifecycle control plane.
func (s *Sandbox) ReplaceEgressPolicy(ctx context.Context, policy NetworkPolicy) (*PolicyStatusResponse, error) {
	if !s.templateBacked() && s.config != nil {
		useProxy := s.config.UseServerProxy
		endpoint, err := s.lifecycle.GetEndpoint(ctx, s.id, DefaultEgressPort, &useProxy)
		if err != nil {
			return nil, err
		}
		for name, token := range endpoint.Headers {
			if strings.EqualFold(name, secureAccessHeader) {
				return s.lifecycle.replaceNetworkPolicyWithSecureAccess(ctx, s.id, policy, token)
			}
		}
	}
	return s.lifecycle.ReplaceNetworkPolicy(ctx, s.id, policy)
}

// PatchEgressRules merges network rules into the current egress policy.
//
// Template-backed sandboxes have no sandbox-side egress sidecar: the rules
// are merged through the lifecycle control plane instead.
func (s *Sandbox) PatchEgressRules(ctx context.Context, rules []NetworkRule) (*PolicyStatusResponse, error) {
	return s.PatchEgressRulesWithOptions(ctx, rules, PolicyMutationOptions{})
}

// PatchEgressRulesWithOptions merges network rules into the current egress
// policy with optional mutation parameters such as DropEstablished.
//
// Template-backed sandboxes route through the lifecycle control plane, where
// Fsb ignores DropEstablished.
func (s *Sandbox) PatchEgressRulesWithOptions(ctx context.Context, rules []NetworkRule, opts PolicyMutationOptions) (*PolicyStatusResponse, error) {
	if s.templateBacked() {
		return s.lifecycle.PatchNetworkPolicyWithOptions(ctx, s.id, rules, opts)
	}
	if err := s.resolveEgress(ctx); err != nil {
		return nil, err
	}
	return s.egress.PatchPolicyWithOptions(ctx, rules, opts)
}

// DeleteEgressRules removes egress rules matching the given targets from the
// current egress policy. Targets not present in the policy are silently ignored.
//
// Template-backed sandboxes have no sandbox-side egress sidecar: the rules
// are removed through the lifecycle control plane instead.
func (s *Sandbox) DeleteEgressRules(ctx context.Context, targets []string) (*PolicyStatusResponse, error) {
	return s.DeleteEgressRulesWithOptions(ctx, targets, PolicyMutationOptions{})
}

// DeleteEgressRulesWithOptions removes egress rules matching the given targets
// with optional mutation parameters such as DropEstablished.
//
// Template-backed sandboxes route through the lifecycle control plane, where
// Fsb ignores DropEstablished.
func (s *Sandbox) DeleteEgressRulesWithOptions(ctx context.Context, targets []string, opts PolicyMutationOptions) (*PolicyStatusResponse, error) {
	if s.templateBacked() {
		return s.lifecycle.DeleteNetworkPolicyRulesWithOptions(ctx, s.id, targets, opts)
	}
	if err := s.resolveEgress(ctx); err != nil {
		return nil, err
	}
	return s.egress.DeletePolicyWithOptions(ctx, targets, opts)
}

// CredentialVault returns the sandbox-scoped egress client used for direct
// sidecar Credential Vault operations.
//
// Template-backed sandboxes have no sandbox-side egress sidecar, so this
// method fails for them: use the sandbox-level Credential Vault methods
// (CreateCredentialVault and friends), which route through the lifecycle
// control plane instead.
func (s *Sandbox) CredentialVault(ctx context.Context) (*EgressClient, error) {
	if s.templateBacked() {
		return nil, fmt.Errorf("opensandbox: the sidecar credential vault client is not available for template-backed sandboxes: use the server-routed Credential Vault methods instead")
	}
	if err := s.resolveEgress(ctx); err != nil {
		return nil, err
	}
	return s.egress, nil
}

// CreateCredentialVault creates the initial sandbox-local Credential Vault.
func (s *Sandbox) CreateCredentialVault(ctx context.Context, req CredentialVaultCreateRequest) (*CredentialVaultState, error) {
	if s.templateBacked() {
		return s.lifecycle.CreateCredentialVault(ctx, s.id, req)
	}
	client, err := s.CredentialVault(ctx)
	if err != nil {
		return nil, err
	}
	return client.CreateCredentialVault(ctx, req)
}

// GetCredentialVault returns sanitized Credential Vault state.
func (s *Sandbox) GetCredentialVault(ctx context.Context) (*CredentialVaultState, error) {
	if s.templateBacked() {
		return s.lifecycle.GetCredentialVault(ctx, s.id)
	}
	client, err := s.CredentialVault(ctx)
	if err != nil {
		return nil, err
	}
	return client.GetCredentialVault(ctx)
}

// PatchCredentialVault atomically mutates sandbox-local credentials and
// bindings.
func (s *Sandbox) PatchCredentialVault(ctx context.Context, req CredentialVaultPatchRequest) (*CredentialVaultState, error) {
	if s.templateBacked() {
		return s.lifecycle.PatchCredentialVault(ctx, s.id, req)
	}
	client, err := s.CredentialVault(ctx)
	if err != nil {
		return nil, err
	}
	return client.PatchCredentialVault(ctx, req)
}

// DeleteCredentialVault deletes the sandbox-local Credential Vault.
func (s *Sandbox) DeleteCredentialVault(ctx context.Context) error {
	if s.templateBacked() {
		return s.lifecycle.DeleteCredentialVault(ctx, s.id)
	}
	client, err := s.CredentialVault(ctx)
	if err != nil {
		return err
	}
	return client.DeleteCredentialVault(ctx)
}

// ListCredentialVaultCredentials returns sanitized credential metadata.
func (s *Sandbox) ListCredentialVaultCredentials(ctx context.Context) (*CredentialListResponse, error) {
	if s.templateBacked() {
		return s.lifecycle.ListCredentialVaultCredentials(ctx, s.id)
	}
	client, err := s.CredentialVault(ctx)
	if err != nil {
		return nil, err
	}
	return client.ListCredentialVaultCredentials(ctx)
}

// GetCredentialVaultCredential returns sanitized metadata for one credential.
func (s *Sandbox) GetCredentialVaultCredential(ctx context.Context, name string) (*CredentialMetadata, error) {
	if s.templateBacked() {
		return s.lifecycle.GetCredentialVaultCredential(ctx, s.id, name)
	}
	client, err := s.CredentialVault(ctx)
	if err != nil {
		return nil, err
	}
	return client.GetCredentialVaultCredential(ctx, name)
}

// ListCredentialVaultBindings returns sanitized binding metadata.
func (s *Sandbox) ListCredentialVaultBindings(ctx context.Context) (*CredentialBindingListResponse, error) {
	if s.templateBacked() {
		return s.lifecycle.ListCredentialVaultBindings(ctx, s.id)
	}
	client, err := s.CredentialVault(ctx)
	if err != nil {
		return nil, err
	}
	return client.ListCredentialVaultBindings(ctx)
}

// GetCredentialVaultBinding returns sanitized metadata for one binding.
func (s *Sandbox) GetCredentialVaultBinding(ctx context.Context, name string) (*CredentialBindingMetadata, error) {
	if s.templateBacked() {
		return s.lifecycle.GetCredentialVaultBinding(ctx, s.id, name)
	}
	client, err := s.CredentialVault(ctx)
	if err != nil {
		return nil, err
	}
	return client.GetCredentialVaultBinding(ctx, name)
}
