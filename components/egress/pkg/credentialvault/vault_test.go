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

package credentialvault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/passthrough"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	slogger "github.com/alibaba/opensandbox/internal/logger"
)

type countingCredentialSource struct {
	resolves *atomic.Int32
}

func (s *countingCredentialSource) Type() string { return "counting" }

func (s *countingCredentialSource) Resolve(_ context.Context) (string, error) {
	s.resolves.Add(1)
	return "resolved-secret", nil
}

func mustMarshal(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return data
}

func testCredentialPolicy(t *testing.T, raw string) *policy.NetworkPolicy {
	t.Helper()
	pol, err := policy.ParsePolicy(raw)
	require.NoError(t, err)
	return pol
}

func testCredentialVaultRequest() CreateRequest {
	return CreateRequest{
		Credentials: []Credential{
			{
				Name:   "gitlab-token",
				Source: mustMarshal(map[string]string{"type": "inline", "value": "secret-token"}),
			},
		},
		Bindings: []Binding{
			{
				Name: "gitlab-api",
				Match: Match{
					Hosts:   []string{"code.example.com"},
					Methods: []string{"GET"},
					Paths:   []string{"/api/v8/*"},
				},
				Auth: Auth{
					Type:       "apiKey",
					Name:       "PRIVATE-TOKEN",
					Credential: "gitlab-token",
				},
			},
		},
	}
}

func TestCredentialVaultCreateSanitizesAndRendersActiveSnapshot(t *testing.T) {
	store := NewStore(nil, func() bool { return true })
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)

	state, err := store.Create(testCredentialVaultRequest(), pol)
	require.NoError(t, err)
	require.Equal(t, int64(1), state.Revision)
	require.Equal(t, []Metadata{{Name: "gitlab-token", SourceType: "inline", Revision: 1}}, state.Credentials)
	require.Equal(t, "apiKey", state.Bindings[0].Auth.Type)
	require.Equal(t, "Private-Token", state.Bindings[0].Auth.Name)

	payload, err := store.ActiveSnapshot()
	require.NoError(t, err)
	require.Equal(t, int64(1), payload.Revision)
	require.Equal(t, []InjectionHeader{{Name: "Private-Token", Value: "secret-token"}}, payload.Bindings[0].Headers)
	require.Contains(t, payload.Redactions, "secret-token")
}

func TestCredentialVaultPatchRevisionConflict(t *testing.T) {
	for _, prepare := range []bool{false, true} {
		t.Run(fmt.Sprintf("prepare=%t", prepare), func(t *testing.T) {
			store := NewStore(nil, func() bool { return true })
			pol := testCredentialPolicy(t, `{"defaultAction":"deny"}`)
			initial, err := store.Create(CreateRequest{}, pol)
			require.NoError(t, err)
			patch := func(req MutationRequest) error {
				if prepare {
					candidate, err := store.PreparePatch(req, pol)
					if candidate != nil {
						candidate.Discard()
					}
					return err
				}
				_, err := store.Patch(req, pol)
				return err
			}
			stale := initial.Revision + 1
			err = patch(MutationRequest{ExpectedRevision: &stale})
			require.ErrorIs(t, err, ErrRevisionConflict)
			response := httptest.NewRecorder()
			WriteError(response, fmt.Errorf("wrapped: %w", err))
			require.Equal(t, http.StatusConflict, response.Code)

			err = patch(MutationRequest{ExpectedRevision: &initial.Revision,
				Credentials: &CredentialMutationSet{Delete: []string{"expectedRevision"}}})
			require.Error(t, err)
			require.Contains(t, err.Error(), "expectedRevision")
			require.NotErrorIs(t, err, ErrRevisionConflict)
			response = httptest.NewRecorder()
			WriteError(response, err)
			require.Equal(t, http.StatusBadRequest, response.Code)
			state, err := store.Sanitized()
			require.NoError(t, err)
			require.Equal(t, initial, state)
		})
	}
}

func TestCredentialVaultWriteErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{"conflict-without-expectedRevision-text", fmt.Errorf("wrapped: %w", ErrRevisionConflict), http.StatusConflict},
		{"validation-with-expectedRevision-text", errors.New("invalid name expectedRevision"), http.StatusBadRequest},
		{"invalid", errors.New("invalid credential"), http.StatusBadRequest},
		{"not-found", fmt.Errorf("wrapped: %w", ErrNotFound), http.StatusNotFound},
		{"exists", fmt.Errorf("wrapped: %w", ErrExists), http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			WriteError(response, tc.err)
			require.Equal(t, tc.code, response.Code)
		})
	}
}

func TestCredentialVaultActiveSnapshotIfChanged(t *testing.T) {
	store := NewStore(nil, func() bool { return true })
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
	_, err := store.Create(testCredentialVaultRequest(), pol)
	require.NoError(t, err)

	snapshot, tag, changed, err := store.ActiveSnapshotIfChanged(context.Background(), "")
	require.NoError(t, err)
	require.True(t, changed)
	require.NotEmpty(t, tag)
	require.Equal(t, int64(1), snapshot.Revision)
	require.Contains(t, snapshot.Redactions, "secret-token")

	snapshot, unchangedTag, changed, err := store.ActiveSnapshotIfChanged(context.Background(), tag)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, tag, unchangedTag)
	require.Equal(t, int64(1), snapshot.Revision)
	require.Empty(t, snapshot.Bindings)
	require.Empty(t, snapshot.Redactions)

	_, err = store.Patch(MutationRequest{
		Credentials: &CredentialMutationSet{Replace: []Credential{{
			Name:   "gitlab-token",
			Source: mustMarshal(map[string]string{"type": "inline", "value": "new-secret-token"}),
		}}},
	}, pol)
	require.NoError(t, err)

	snapshot, updatedTag, changed, err := store.ActiveSnapshotIfChanged(context.Background(), tag)
	require.NoError(t, err)
	require.True(t, changed)
	require.NotEqual(t, tag, updatedTag)
	require.Equal(t, int64(2), snapshot.Revision)
	require.Contains(t, snapshot.Redactions, "new-secret-token")
}

func TestCredentialVaultUnchangedRevisionDoesNotResolveCredentialSources(t *testing.T) {
	var resolves atomic.Int32
	registry := NewSourceRegistry()
	registry.Register("counting", func(_ json.RawMessage) (CredentialSource, error) {
		return &countingCredentialSource{resolves: &resolves}, nil
	})
	store := NewStoreWithRegistry(nil, func() bool { return true }, registry)
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
	req := testCredentialVaultRequest()
	req.Credentials[0].Source = json.RawMessage(`{"type":"counting"}`)
	_, err := store.Create(req, pol)
	require.NoError(t, err)

	_, tag, changed, err := store.ActiveSnapshotIfChanged(context.Background(), "")
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int32(1), resolves.Load())

	_, unchangedTag, changed, err := store.ActiveSnapshotIfChanged(context.Background(), tag)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, tag, unchangedTag)
	require.Equal(t, int32(1), resolves.Load(), "304 path must not render credential material")
}

func TestCredentialVaultActiveTagChangesWhenRevisionResetsAfterRecreate(t *testing.T) {
	store := NewStore(nil, func() bool { return true })
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
	_, err := store.Create(testCredentialVaultRequest(), pol)
	require.NoError(t, err)
	first, firstTag, changed, err := store.ActiveSnapshotIfChanged(context.Background(), "")
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(1), first.Revision)

	require.NoError(t, store.Delete())
	recreated := testCredentialVaultRequest()
	recreated.Credentials[0].Source = mustMarshal(map[string]string{
		"type": "inline", "value": "recreated-secret",
	})
	_, err = store.Create(recreated, pol)
	require.NoError(t, err)

	second, secondTag, changed, err := store.ActiveSnapshotIfChanged(context.Background(), firstTag)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(1), second.Revision)
	require.NotEqual(t, firstTag, secondTag)
	require.Contains(t, second.Redactions, "recreated-secret")
}

func TestCredentialVaultRendersScopedSubstitutions(t *testing.T) {
	store := NewStore(nil, func() bool { return true })
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)

	state, err := store.Create(CreateRequest{
		Credentials: []Credential{
			{
				Name:   "client-secret",
				Source: mustMarshal(map[string]string{"type": "inline", "value": `real "clé"&value😀`}),
			},
		},
		Bindings: []Binding{
			{
				Name: "token-request",
				Match: Match{
					Hosts:   []string{"code.example.com"},
					Methods: []string{"POST"},
					Paths:   []string{"/oauth/token"},
				},
				Auth: Auth{
					Type: "passthrough",
					Substitutions: []Substitution{
						{
							Credential:  "client-secret",
							Placeholder: "__client_secret__",
							In:          []string{"body", "query", "path", "body"},
						},
					},
				},
			},
		},
	}, pol)
	require.NoError(t, err)
	require.Equal(t, "passthrough", state.Bindings[0].Auth.Type)
	require.NotContains(t, string(mustMarshal(state)), "__client_secret__")
	require.NotContains(t, string(mustMarshal(state)), `real "secret"+value`)

	payload, err := store.ActiveSnapshot()
	require.NoError(t, err)
	require.Equal(t, int64(1), payload.Revision)
	require.Empty(t, payload.Bindings[0].Headers)
	require.Equal(t, &[]InjectionSubstitution{
		{
			Placeholder: "__client_secret__",
			Value:       `real "clé"&value😀`,
			In:          []string{"body", "query", "path"},
		},
	}, payload.Bindings[0].Substitutions)
	require.Contains(t, payload.Redactions, "__client_secret__")
	require.Contains(t, payload.Redactions, `real "clé"&value😀`)
	require.Contains(t, payload.Redactions, "real%20%22cl%C3%A9%22%26value%F0%9F%98%80")
	require.Contains(t, payload.Redactions, "real%20%22cl%c3%a9%22%26value%f0%9f%98%80")
	require.Contains(t, payload.Redactions, "real+%22cl%C3%A9%22%26value%F0%9F%98%80")
	require.Contains(t, payload.Redactions, "real+%22cl%c3%a9%22%26value%f0%9f%98%80")
	require.Contains(t, payload.Redactions, `real \"clé\"\u0026value😀`)
	require.Contains(t, payload.Redactions, `real \"cl\u00e9\"&value\ud83d\ude00`)
}

func TestCredentialVaultAllowsDefaultAllowPolicyForCompatibility(t *testing.T) {
	store := NewStore(nil, func() bool { return true })
	pol := testCredentialPolicy(t, `{"defaultAction":"allow","egress":[]}`)

	state, err := store.Create(testCredentialVaultRequest(), pol)
	require.NoError(t, err)
	require.Len(t, state.Bindings, 1)
}

func TestCredentialVaultScopedMatchEnforcementRejectsImplicitMethodOrPath(t *testing.T) {
	t.Setenv(constants.EnvCredentialVaultRequireScopedMatch, "true")
	store := NewStore(nil, func() bool { return true })
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)

	req := testCredentialVaultRequest()
	req.Bindings[0].Match.Methods = nil
	_, err := store.Create(req, pol)
	require.ErrorContains(t, err, "match.methods must be explicit")

	req = testCredentialVaultRequest()
	req.Bindings[0].Match.Paths = nil
	_, err = store.Create(req, pol)
	require.ErrorContains(t, err, "match.paths must be explicit")

	req = testCredentialVaultRequest()
	req.Bindings[0].Match.Paths = []string{"/*"}
	_, err = store.Create(req, pol)
	require.ErrorContains(t, err, "match.paths must not contain /*")

	state, err := store.Create(testCredentialVaultRequest(), pol)
	require.NoError(t, err)
	require.Equal(t, []string{"GET"}, state.Bindings[0].Match.Methods)
	require.Equal(t, []string{"/api/v8/*"}, state.Bindings[0].Match.Paths)
}

func TestCredentialVaultScopedMatchEnforcementAppliesToPatch(t *testing.T) {
	t.Setenv(constants.EnvCredentialVaultRequireScopedMatch, "true")
	store := NewStore(nil, func() bool { return true })
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
	_, err := store.Create(testCredentialVaultRequest(), pol)
	require.NoError(t, err)

	wideBinding := testCredentialVaultRequest().Bindings[0]
	wideBinding.Name = "wide-binding"
	wideBinding.Match.Methods = nil
	wideBinding.Match.Paths = nil
	_, err = store.Patch(MutationRequest{
		Bindings: &BindingMutationSet{Add: []Binding{wideBinding}},
	}, pol)
	require.ErrorContains(t, err, "match.methods must be explicit")

	state, err := store.Sanitized()
	require.NoError(t, err)
	require.Equal(t, int64(1), state.Revision)
	require.Len(t, state.Bindings, 1)
}

func TestCredentialVaultKeepsCompatibilityDefaultsWhenScopedMatchEnforcementIsOff(t *testing.T) {
	t.Setenv(constants.EnvCredentialVaultRequireScopedMatch, "")
	store := NewStore(nil, func() bool { return true })
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
	req := testCredentialVaultRequest()
	req.Bindings[0].Match.Methods = nil
	req.Bindings[0].Match.Paths = nil

	state, err := store.Create(req, pol)
	require.NoError(t, err)
	require.Equal(t, []string{"GET", "POST", "PUT", "PATCH", "DELETE"}, state.Bindings[0].Match.Methods)
	require.Equal(t, []string{"/*"}, state.Bindings[0].Match.Paths)
}

type scopeWarningLogger struct {
	slogger.Logger
	warnings []string
}

func (l *scopeWarningLogger) Warnf(format string, args ...any) {
	l.warnings = append(l.warnings, fmt.Sprintf(format, args...))
}

func setupScopeWarningTest(t *testing.T) (*Store, *policy.NetworkPolicy, *scopeWarningLogger) {
	t.Helper()
	t.Setenv(constants.EnvCredentialVaultRequireScopedMatch, "false")
	logger := &scopeWarningLogger{Logger: log.Logger}
	log.Logger = logger
	t.Cleanup(func() { log.Logger = logger.Logger })
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
	return NewSubjectStore(), pol, logger
}

func TestCredentialVaultScopeWarnings(t *testing.T) {
	store, pol, logger := setupScopeWarningTest(t)
	req := testCredentialVaultRequest()
	req.Bindings[0].Match.Methods = nil
	_, err := store.Create(req, pol)
	require.NoError(t, err)
	require.Len(t, logger.warnings, 1)
	require.Contains(t, logger.warnings[0], "implicit methods=1, implicit paths=0, explicit /*=0")

	// A patch checks only submitted bindings, including both add and replace.
	replacement := testCredentialVaultRequest().Bindings[0]
	replacement.Match.Paths = []string{}
	added := testCredentialVaultRequest().Bindings[0]
	added.Name = "other-binding"
	added.Match.Methods = []string{"POST"}
	added.Match.Paths = []string{"/private/*", " /* "}
	patch := MutationRequest{Bindings: &BindingMutationSet{Add: []Binding{added}, Replace: []Binding{replacement}}}
	_, err = store.Patch(patch, pol)
	require.NoError(t, err)
	require.Len(t, logger.warnings, 2)
	require.Contains(t, logger.warnings[1], "implicit methods=0, implicit paths=1, explicit /*=1")
	for _, warning := range logger.warnings {
		require.Contains(t, warning, constants.EnvCredentialVaultRequireScopedMatch)
		for _, private := range []string{"gitlab", "other-binding", "code.example.com", "/private/", "/api/v8/", "secret-token"} {
			require.NotContains(t, warning, private)
		}
	}

	_, err = store.Patch(patch, pol)
	require.Error(t, err, "duplicate add")
	_, err = store.Patch(MutationRequest{Credentials: &CredentialMutationSet{Replace: req.Credentials}}, pol)
	require.NoError(t, err)
	_, _, err = store.Replace(ReplaceRequest{CreateRequest: testCredentialVaultRequest()}, pol)
	require.NoError(t, err)
	require.NoError(t, store.Reload(4, req, pol))
	t.Setenv(constants.EnvCredentialVaultRequireScopedMatch, "true")
	_, err = NewSubjectStore().Create(req, pol)
	require.ErrorContains(t, err, "match.methods must be explicit")
	require.Len(t, logger.warnings, 2)
}

func TestCredentialVaultScopeWarningsOnReplace(t *testing.T) {
	store, pol, logger := setupScopeWarningTest(t)
	req := ReplaceRequest{CreateRequest: testCredentialVaultRequest()}
	req.Bindings[0].Match.Paths = []string{"/*"}
	_, _, err := store.Replace(req, pol)
	require.NoError(t, err)
	require.Len(t, logger.warnings, 1)
	require.Contains(t, logger.warnings[0], "explicit /*=1")

	candidate, err := store.PrepareReplace(req, pol)
	require.NoError(t, err)
	// Counts must reflect the prepared input even if the caller reuses its request.
	req.Bindings[0].Match.Paths[0] = "/v1/*"
	_, err = candidate.ActiveSnapshot(t.Context())
	require.NoError(t, err)
	require.Len(t, logger.warnings, 1)
	_, err = store.CommitCandidate(candidate)
	require.NoError(t, err)
	require.Len(t, logger.warnings, 2)
	require.Equal(t, logger.warnings[0], logger.warnings[1])
}

func TestCredentialVaultScopeWarningsOnlyOnCommit(t *testing.T) {
	store, pol, logger := setupScopeWarningTest(t)
	req := testCredentialVaultRequest()
	req.Bindings[0].Match.Paths = nil
	create, err := store.PrepareCreate(req, pol)
	require.NoError(t, err)
	_, err = create.ActiveSnapshot(t.Context())
	require.NoError(t, err)
	require.Empty(t, logger.warnings)
	_, err = store.CommitCandidate(create)
	require.NoError(t, err)
	require.Len(t, logger.warnings, 1)

	patch, err := store.PreparePatch(MutationRequest{Bindings: &BindingMutationSet{Replace: req.Bindings}}, pol)
	require.NoError(t, err)
	_, err = patch.ActiveSnapshot(t.Context())
	require.NoError(t, err)
	replace, err := store.PrepareReplace(ReplaceRequest{CreateRequest: req}, pol)
	require.NoError(t, err)
	_, err = replace.ActiveSnapshot(t.Context())
	require.NoError(t, err)
	require.Len(t, logger.warnings, 1)
	_, err = store.CommitCandidate(patch)
	require.NoError(t, err)
	_, err = store.CommitCandidate(replace)
	require.ErrorIs(t, err, ErrStaleCandidate)
	require.Len(t, logger.warnings, 2)
}

func TestCredentialVaultDefaultAllowRespectsExplicitDenyRule(t *testing.T) {
	store := NewStore(nil, func() bool { return true })
	pol := testCredentialPolicy(t, `{"defaultAction":"allow","egress":[{"action":"deny","target":"code.example.com"}]}`)

	_, err := store.Create(testCredentialVaultRequest(), pol)
	require.ErrorContains(t, err, "not allowed by egress policy")
}

func TestCredentialVaultRejectsReservedAndDuplicateHeaderNamesCaseInsensitively(t *testing.T) {
	_, err := normalizeBinding(Binding{
		Name:  "bad",
		Match: Match{Hosts: []string{"code.example.com"}},
		Auth: Auth{
			Type:       "apiKey",
			Name:       "Content-Length",
			Credential: "token",
		},
	})
	require.ErrorContains(t, err, "reserved credential header name")

	_, err = normalizeBinding(Binding{
		Name:  "dupe",
		Match: Match{Hosts: []string{"code.example.com"}},
		Auth: Auth{
			Type: "customHeaders",
			Headers: []CustomHeaderEntry{
				{Name: "X-Access-Token", Credential: "a"},
				{Name: "x-access-token", Credential: "b"},
			},
		},
	})
	require.ErrorContains(t, err, "duplicate custom header name")
}

func TestCredentialVaultRejectsInvalidSubstitution(t *testing.T) {
	_, err := normalizeBinding(Binding{
		Name:  "bad-substitution-surface",
		Match: Match{Hosts: []string{"code.example.com"}},
		Auth: Auth{
			Type: "passthrough",
			Substitutions: []Substitution{
				{Credential: "token", Placeholder: "__token__", In: []string{"cookie"}},
			},
		},
	})
	require.ErrorContains(t, err, "unsupported target surface")

	_, err = normalizeBinding(Binding{
		Name:  "bad-substitution-placeholder",
		Match: Match{Hosts: []string{"code.example.com"}},
		Auth: Auth{
			Type: "passthrough",
			Substitutions: []Substitution{
				{Credential: "token", Placeholder: " ", In: []string{"body"}},
			},
		},
	})
	require.ErrorContains(t, err, "requires placeholder")
}

func TestCredentialVaultPreservesSubstitutionPlaceholderWhitespace(t *testing.T) {
	binding, err := normalizeBinding(Binding{
		Name:  "literal-placeholder",
		Match: Match{Hosts: []string{"code.example.com"}},
		Auth: Auth{
			Type: "passthrough",
			Substitutions: []Substitution{
				{Credential: "token", Placeholder: " __token__ ", In: []string{" Body ", "body"}},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, " __token__ ", binding.Auth.Substitutions[0].Placeholder)
	require.Equal(t, []string{"body"}, binding.Auth.Substitutions[0].In)
}

func TestCredentialVaultRejectsDuplicateSubstitutionPlaceholderSurface(t *testing.T) {
	_, err := normalizeBinding(Binding{
		Name:  "duplicate-placeholder-surface",
		Match: Match{Hosts: []string{"code.example.com"}},
		Auth: Auth{
			Type: "passthrough",
			Substitutions: []Substitution{
				{Credential: "primary", Placeholder: "__token__", In: []string{"body"}},
				{Credential: "secondary", Placeholder: "__token__", In: []string{"query", "body"}},
			},
		},
	})
	require.ErrorContains(t, err, `duplicates placeholder "__token__" on body surface`)
}

func TestCredentialVaultRejectsPassthroughIgnoredFields(t *testing.T) {
	for _, tc := range []struct {
		name string
		auth Auth
		want string
	}{
		{
			name: "credential",
			auth: Auth{Type: "passthrough", Credential: "api-token"},
			want: "does not accept credential",
		},
		{
			name: "name",
			auth: Auth{Type: "passthrough", Name: "X-Token"},
			want: "does not accept name",
		},
		{
			name: "headers",
			auth: Auth{
				Type:    "passthrough",
				Headers: []CustomHeaderEntry{{Name: "X-Token", Credential: "api-token"}},
			},
			want: "does not accept headers",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := normalizeBinding(Binding{
				Name:  "bad-passthrough",
				Match: Match{Hosts: []string{"code.example.com"}},
				Auth:  tc.auth,
			})
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestCredentialVaultRejectsNonFQDNBindingHosts(t *testing.T) {
	for _, host := range []string{
		"api.example.com:443",
		"api_example.com",
		"localhost",
		"*.localhost",
		"*.example.com:443",
	} {
		_, err := normalizeBinding(Binding{
			Name:  "bad-host",
			Match: Match{Hosts: []string{host}},
			Auth: Auth{
				Type:       "bearer",
				Credential: "token",
			},
		})
		require.Error(t, err, host)
	}
}

func TestCredentialVaultRejectsNonStandardPorts(t *testing.T) {
	for _, tc := range []struct {
		ports   []int
		wantErr bool
	}{
		{[]int{8080}, true},
		{[]int{443, 8080}, true},
		{[]int{80, 443}, false},
		{[]int{443}, false},
		{[]int{80}, false},
		{nil, false},
	} {
		_, err := normalizeBinding(Binding{
			Name:  "test",
			Match: Match{Hosts: []string{"api.example.com"}, Ports: tc.ports},
			Auth:  Auth{Type: "bearer", Credential: "token"},
		})
		if tc.wantErr {
			require.ErrorContains(t, err, "unsupported port", "ports=%v", tc.ports)
		} else {
			require.NoError(t, err, "ports=%v", tc.ports)
		}
	}
}

func TestCredentialVaultPatchRejectsDeletingReferencedCredential(t *testing.T) {
	store := NewStore(nil, func() bool { return true })
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
	_, err := store.Create(testCredentialVaultRequest(), pol)
	require.NoError(t, err)

	_, err = store.Patch(MutationRequest{
		Credentials: &CredentialMutationSet{Delete: []string{"gitlab-token"}},
	}, pol)
	require.ErrorContains(t, err, "references unknown credential")

	state, err := store.Patch(MutationRequest{
		Bindings:    &BindingMutationSet{Delete: []string{"gitlab-api"}},
		Credentials: &CredentialMutationSet{Delete: []string{"gitlab-token"}},
	}, pol)
	require.NoError(t, err)
	require.Empty(t, state.Credentials)
	require.Empty(t, state.Bindings)
}

func TestCredentialVaultRejectsUnknownSubstitutionCredential(t *testing.T) {
	store := NewStore(nil, func() bool { return true })
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)

	_, err := store.Create(CreateRequest{
		Credentials: nil,
		Bindings: []Binding{
			{
				Name:  "missing-substitution-credential",
				Match: Match{Hosts: []string{"code.example.com"}},
				Auth: Auth{
					Type: "passthrough",
					Substitutions: []Substitution{
						{Credential: "missing", Placeholder: "__missing__", In: []string{"body"}},
					},
				},
			},
		},
	}, pol)
	require.ErrorContains(t, err, "references unknown credential")
}

func parsedIgnoreHosts(t *testing.T, config string) []string {
	t.Helper()
	hosts, err := parseMitmproxyIgnoreHosts(config)
	require.NoError(t, err)
	return hosts
}

func TestParseMitmproxyIgnoreHosts(t *testing.T) {
	require.Equal(t, []string{`^example\.com$`, `.*\.internal$`}, parsedIgnoreHosts(t, `
mode:
  - transparent
ignore_hosts:
  - '^example\.com$'
  - ".*\\.internal$"
listen_host: 127.0.0.1
`))

	require.Equal(t, []string{`^example\.com$`, `.*\.internal$`}, parsedIgnoreHosts(t, `
ignore_hosts: ['^example\.com$', ".*\\.internal$"]
`))

	require.Nil(t, parsedIgnoreHosts(t, "ignore_hosts: []"))
}

func TestParseMitmproxyIgnoreHostsTrailingComments(t *testing.T) {
	require.Equal(t, []string{`^bank\.example\.com:443$`, `.*\.internal$`}, parsedIgnoreHosts(t, `
ignore_hosts:
  - '^bank\.example\.com:443$'  # pinned certificate
  - .*\.internal$ # internal services
`))

	require.Equal(t, []string{`^bank\.example\.com$`}, parsedIgnoreHosts(t, `
ignore_hosts: ['^bank\.example\.com$'] # TLS pass-through
`))
}

func TestCompiledIgnoreHostsMatchesCommentedEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("ignore_hosts:\n  - '^api\\.example\\.com$'  # pinned\n"), 0o600))

	compiled := compiledIgnoreHosts(path)
	require.Len(t, compiled, 1)
	require.True(t, compiled[0].MatchString("api.example.com"))
}

func captureIgnoreHostsWarnings(t *testing.T) *scopeWarningLogger {
	t.Helper()
	logger := &scopeWarningLogger{Logger: log.Logger}
	log.Logger = logger
	t.Cleanup(func() { log.Logger = logger.Logger })
	return logger
}

func writeIgnoreHostsConfig(t *testing.T, config string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	return path
}

func requireIgnoreHostsMatch(t *testing.T, compiled []*regexp.Regexp, host string) {
	t.Helper()
	for _, re := range compiled {
		if re.MatchString(host) {
			return
		}
	}
	t.Fatalf("no ignore_hosts pattern matches %q (patterns: %v)", host, compiled)
}

func TestCompiledIgnoreHostsKeepsEntriesWhenYAMLDecodeFails(t *testing.T) {
	for name, config := range map[string]string{
		"unrelated invalid escape": `ignore_hosts:
  - '^bank\.example\.com$'
ssl_verify_upstream_trusted_confdir: "C:\certs"
`,
		"duplicate unrelated key": `listen_host: 127.0.0.1
ignore_hosts:
  - '^bank\.example\.com$'
listen_host: 127.0.0.1
`,
	} {
		t.Run(name, func(t *testing.T) {
			logger := captureIgnoreHostsWarnings(t)
			path := writeIgnoreHostsConfig(t, config)

			requireIgnoreHostsMatch(t, compiledIgnoreHosts(path), "bank.example.com")
			require.Len(t, logger.warnings, 1)
			require.Contains(t, logger.warnings[0], path)
			require.Contains(t, logger.warnings[0], "line by line")
		})
	}
}

func TestCompiledIgnoreHostsDuplicateIgnoreHostsKeyKeepsAllEntries(t *testing.T) {
	captureIgnoreHostsWarnings(t)
	path := writeIgnoreHostsConfig(t, `ignore_hosts:
  - '^first\.example\.com$'
ignore_hosts: ['^second\.example\.com$']
`)

	compiled := compiledIgnoreHosts(path)
	requireIgnoreHostsMatch(t, compiled, "first.example.com")
	requireIgnoreHostsMatch(t, compiled, "second.example.com")
}

func TestCompiledIgnoreHostsYAML12Directive(t *testing.T) {
	logger := captureIgnoreHostsWarnings(t)
	path := writeIgnoreHostsConfig(t, "%YAML 1.2\n---\nignore_hosts: ['^bank\\.example\\.com$'] # pinned certificate\n")

	requireIgnoreHostsMatch(t, compiledIgnoreHosts(path), "bank.example.com")
	require.Empty(t, logger.warnings)
}

func TestCompiledIgnoreHostsWarnsWhenConfigUnreadable(t *testing.T) {
	logger := captureIgnoreHostsWarnings(t)
	path := t.TempDir() // a directory: stat succeeds, read fails

	require.Empty(t, compiledIgnoreHosts(path))
	require.Len(t, logger.warnings, 1)
	require.Contains(t, logger.warnings[0], path)
}

func testExchangeCredential(name string) Credential {
	return Credential{
		Name:   name,
		Source: mustMarshal(map[string]string{"type": "exchange", "endpoint": "unix:///run/spi/" + name + ".sock"}),
	}
}

func testExchangeVaultRequest() CreateRequest {
	return CreateRequest{
		Credentials: []Credential{testExchangeCredential("spi-signer")},
		Bindings: []Binding{
			{
				Name: "internal-api",
				Match: Match{
					Hosts:   []string{"api.internal.example.com"},
					Methods: []string{"GET"},
					Paths:   []string{"/*"},
				},
				Auth: Auth{Credential: "spi-signer"},
			},
		},
	}
}

func testExchangePolicy(t *testing.T) *policy.NetworkPolicy {
	return testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"api.internal.example.com"}]}`)
}

func testResolverReadyStore() *Store {
	store := NewStore(nil, func() bool { return true })
	store.SetResolverConfig(ResolverConfig{TimeoutConfigured: true, SigningKeyReady: true})
	return store
}

func TestCredentialVaultTypelessExchangeAuthSanitizesAndRendersMarker(t *testing.T) {
	store := testResolverReadyStore()
	state, err := store.Create(testExchangeVaultRequest(), testExchangePolicy(t))
	require.NoError(t, err)
	require.Equal(t, []Metadata{{Name: "spi-signer", SourceType: "exchange", Revision: 1}}, state.Credentials)
	require.Equal(t, AuthMetadata{Credential: "spi-signer"}, state.Bindings[0].Auth)
	require.NotContains(t, string(mustMarshal(state)), "unix:///run/spi/spi-signer.sock")

	snapshot, err := store.ActiveSnapshot()
	require.NoError(t, err)
	require.Len(t, snapshot.Bindings, 1)
	require.Empty(t, snapshot.Bindings[0].Headers)
	require.Empty(t, *snapshot.Bindings[0].Substitutions)
	require.Equal(t, &ExchangeRef{Credential: "spi-signer"}, snapshot.Bindings[0].Exchange)
	require.Empty(t, snapshot.Redactions)
	require.JSONEq(t, `{
		"revision": 1,
		"bindings": [{
			"name": "internal-api",
			"match": {"schemes": ["https"], "hosts": ["api.internal.example.com"], "methods": ["GET"], "paths": ["/*"]},
			"headers": [],
			"substitutions": [],
			"exchange": {"credential": "spi-signer"}
		}]
	}`, string(mustMarshal(snapshot)))
}

func TestCredentialVaultExchangeMarkerSnapshotSurvivesPrepareCommitClone(t *testing.T) {
	// The relay write path serves the snapshot pinned by CommitCandidate —
	// a clone. Degrading the marker's empty arrays to null would fail the
	// addon parser closed; passthrough pins the pre-existing null bytes.
	store := testResolverReadyStore()
	request := testExchangeVaultRequest()
	request.Bindings = append(request.Bindings, Binding{
		Name:  "passthrough-api",
		Match: Match{Hosts: []string{"plain.internal.example.com"}, Methods: []string{"GET"}, Paths: []string{"/other/*"}},
		Auth:  Auth{Type: "passthrough"},
	})
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"api.internal.example.com"},
		{"action":"allow","target":"plain.internal.example.com"}
	]}`)
	candidate, err := store.PrepareCreate(request, pol)
	require.NoError(t, err)
	_, err = candidate.ActiveSnapshot(context.Background())
	require.NoError(t, err)
	_, err = store.CommitCandidate(candidate)
	require.NoError(t, err)

	served, err := store.ActiveSnapshot()
	require.NoError(t, err)
	encoded := string(mustMarshal(served))
	require.Contains(t, encoded, `"headers":[],"substitutions":[],"exchange":{"credential":"spi-signer"}`)
	require.Contains(t, encoded, `"headers":null`)
	require.NotContains(t, encoded, `"exchange":null`)

	bindings := map[string]ActiveBinding{}
	for _, binding := range served.Bindings {
		bindings[binding.Name] = binding
	}
	require.NotNil(t, bindings["internal-api"].Headers)
	require.Empty(t, bindings["internal-api"].Headers)
	require.NotNil(t, bindings["internal-api"].Substitutions)
	require.Empty(t, *bindings["internal-api"].Substitutions)

	// The conditional-lookup path serves the same pinned clone.
	conditional, _, changed, err := store.ActiveSnapshotIfChanged(context.Background(), "")
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, served, conditional)
}

func TestCredentialVaultTypelessAuthRejectsExtraFields(t *testing.T) {
	base := testExchangeVaultRequest()
	tests := []struct {
		name string
		auth Auth
	}{
		{"missing credential", Auth{}},
		{"blank credential", Auth{Credential: "   "}},
		{"with name", Auth{Credential: "spi-signer", Name: "x-signature"}},
		{"with headers", Auth{Credential: "spi-signer", Headers: []CustomHeaderEntry{{Name: "x-a", Credential: "spi-signer"}}}},
		{"with substitutions", Auth{Credential: "spi-signer", Substitutions: []Substitution{{Credential: "spi-signer", Placeholder: "__t__", In: []string{"header"}}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := testResolverReadyStore()
			request := base
			request.Bindings[0].Auth = tc.auth
			_, err := store.Create(request, testExchangePolicy(t))
			require.Error(t, err)
			response := httptest.NewRecorder()
			WriteError(response, err)
			require.Equal(t, http.StatusBadRequest, response.Code)
			require.NotContains(t, response.Body.String(), "unsupported auth type")
		})
	}
}

func TestCredentialVaultCrossLockRejectsMixedSourceReferences(t *testing.T) {
	tests := []struct {
		name   string
		auth   Auth
		unwant string
	}{
		{
			name:   "bearer references exchange",
			auth:   Auth{Type: "bearer", Credential: "spi-signer"},
			unwant: "only the typeless auth form may use exchange credentials",
		},
		{
			name:   "apiKey references exchange",
			auth:   Auth{Type: "apiKey", Name: "x-token", Credential: "spi-signer"},
			unwant: "only the typeless auth form may use exchange credentials",
		},
		{
			name:   "customHeaders references exchange",
			auth:   Auth{Type: "customHeaders", Headers: []CustomHeaderEntry{{Name: "x-token", Credential: "spi-signer"}}},
			unwant: "only the typeless auth form may use exchange credentials",
		},
		{
			name:   "typeless references inline",
			auth:   Auth{Credential: "gitlab-token"},
			unwant: "requires an exchange credential",
		},
		{
			name:   "substitution references exchange",
			auth:   Auth{Type: "passthrough", Substitutions: []Substitution{{Credential: "spi-signer", Placeholder: "__t__", In: []string{"header"}}}},
			unwant: "substitution cannot reference the exchange credential",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := testResolverReadyStore()
			request := CreateRequest{
				Credentials: []Credential{
					{Name: "gitlab-token", Source: mustMarshal(map[string]string{"type": "inline", "value": "secret-token"})},
					testExchangeCredential("spi-signer"),
				},
				Bindings: []Binding{{
					Name:  "mixed",
					Match: Match{Hosts: []string{"api.internal.example.com"}},
					Auth:  tc.auth,
				}},
			}
			_, err := store.Create(request, testExchangePolicy(t))
			require.ErrorContains(t, err, tc.unwant)
			_, err = store.PrepareCreate(request, testExchangePolicy(t))
			require.Error(t, err)
		})
	}
}

func TestCredentialVaultMixedInlineAndExchangeBindingsAreValid(t *testing.T) {
	store := testResolverReadyStore()
	request := testExchangeVaultRequest()
	request.Credentials = append(request.Credentials,
		Credential{Name: "gitlab-token", Source: mustMarshal(map[string]string{"type": "inline", "value": "secret-token"})},
	)
	request.Bindings = append(request.Bindings, Binding{
		Name:  "gitlab-api",
		Match: Match{Hosts: []string{"code.example.com"}, Methods: []string{"GET"}, Paths: []string{"/api/*"}},
		Auth:  Auth{Type: "apiKey", Name: "private-token", Credential: "gitlab-token"},
	})
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"api.internal.example.com"},
		{"action":"allow","target":"code.example.com"}
	]}`)
	state, err := store.Create(request, pol)
	require.NoError(t, err)
	require.Len(t, state.Credentials, 2)
	require.Len(t, state.Bindings, 2)

	snapshot, err := store.ActiveSnapshot()
	require.NoError(t, err)
	byName := map[string]ActiveBinding{}
	for _, binding := range snapshot.Bindings {
		byName[binding.Name] = binding
	}
	require.Nil(t, byName["gitlab-api"].Exchange)
	require.Equal(t, &ExchangeRef{Credential: "spi-signer"}, byName["internal-api"].Exchange)
	require.Equal(t, "secret-token", byName["gitlab-api"].Headers[0].Value)
	require.Contains(t, snapshot.Redactions, "secret-token")
}

func TestCredentialVaultExchangeRequiresResolverConfiguration(t *testing.T) {
	store := NewStore(nil, func() bool { return true })
	store.SetResolverConfig(ResolverConfig{})
	_, err := store.Create(testExchangeVaultRequest(), testExchangePolicy(t))
	require.ErrorContains(t, err, "credential resolver operator configuration")
	_, err = store.PrepareReplace(ReplaceRequest{CreateRequest: testExchangeVaultRequest()}, testExchangePolicy(t))
	require.Error(t, err)

	store = NewStore(nil, func() bool { return true })
	store.SetResolverConfig(ResolverConfig{TimeoutConfigured: true})
	_, err = store.Create(testExchangeVaultRequest(), testExchangePolicy(t))
	require.NoError(t, err)
}

func TestCredentialVaultExchangeGateCoversUnreferencedCredentials(t *testing.T) {
	store := NewStore(nil, func() bool { return true })
	request := CreateRequest{Credentials: []Credential{testExchangeCredential("unused-exchange")}}
	_, err := store.Create(request, testExchangePolicy(t))
	require.ErrorContains(t, err, "credential resolver operator configuration")

	store.SetResolverConfig(ResolverConfig{TimeoutConfigured: true})
	_, err = store.Create(request, testExchangePolicy(t))
	require.NoError(t, err)
}

func TestCredentialVaultLiveRevisionRuntimeExchangeAdmission(t *testing.T) {
	for _, operation := range []string{"create", "prepare", "patch", "prepare patch"} {
		for _, timeout := range []string{"5", "", "invalid", "not injected"} {
			t.Run(operation+"/timeout="+timeout, func(t *testing.T) {
				t.Setenv(constants.EnvCredentialResolverTimeout, timeout)
				store := NewLiveStore(nil, func() bool { return true }, passthrough.Config{})
				config, configErr := ResolverConfigFromEnv()
				if timeout == "invalid" {
					require.Error(t, configErr)
				}
				if timeout == "not injected" {
					config = ResolverConfig{}
				}
				store.SetResolverConfig(config)
				pol := testExchangePolicy(t)
				request := testExchangeVaultRequest()
				if strings.Contains(operation, "patch") {
					_, err := store.Create(CreateRequest{}, pol)
					require.NoError(t, err)
				}
				before, beforeErr := store.Sanitized()
				patch := MutationRequest{Credentials: &CredentialMutationSet{Add: request.Credentials}, Bindings: &BindingMutationSet{Add: request.Bindings}}
				var candidate *MutationCandidate
				var err error
				switch operation {
				case "create":
					_, err = store.Create(request, pol)
				case "prepare":
					candidate, err = store.PrepareCreate(request, pol)
				case "patch":
					_, err = store.Patch(patch, pol)
				case "prepare patch":
					candidate, err = store.PreparePatch(patch, pol)
				}
				if !config.Ready() {
					require.ErrorContains(t, err, "credential resolver operator configuration")
					require.Nil(t, candidate)
					after, afterErr := store.Sanitized()
					require.Equal(t, beforeErr, afterErr)
					require.Equal(t, before, after)
					return
				}
				require.NoError(t, err)
				if candidate != nil {
					after, afterErr := store.Sanitized()
					require.Equal(t, beforeErr, afterErr)
					require.Equal(t, before, after)
					_, err = candidate.ActiveSnapshot(context.Background())
					require.NoError(t, err)
					_, err = store.CommitCandidate(candidate)
					require.NoError(t, err)
				}
				snapshot, err := store.ActiveSnapshot()
				require.NoError(t, err)
				require.Equal(t, &ExchangeRef{Credential: "spi-signer"}, snapshot.Bindings[0].Exchange)
			})
		}
	}
	t.Run("static passthrough conflict", func(t *testing.T) {
		config, err := passthrough.Parse(`["api.internal.example.com"]`, true)
		require.NoError(t, err)
		store := NewLiveStore(nil, func() bool { return true }, config)
		store.SetResolverConfig(ResolverConfig{TimeoutConfigured: true})
		_, err = store.Create(testExchangeVaultRequest(), testExchangePolicy(t))
		require.ErrorContains(t, err, "overlaps static passthrough")
		_, err = store.PrepareCreate(testExchangeVaultRequest(), testExchangePolicy(t))
		require.ErrorContains(t, err, "overlaps static passthrough")
		_, err = store.Sanitized()
		require.ErrorIs(t, err, ErrNotFound)
	})
	t.Run("inline without resolver", func(t *testing.T) {
		store := NewLiveStore(nil, func() bool { return true }, passthrough.Config{})
		pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
		_, err := store.Create(testCredentialVaultRequest(), pol)
		require.NoError(t, err)
	})
}

func TestCredentialVaultExchangeReloadRequiresNoResolverListener(t *testing.T) {
	// Reload runs factory validation and gates only — never dials the resolver.
	store := testResolverReadyStore()
	require.NoError(t, store.Reload(4, testExchangeVaultRequest(), testExchangePolicy(t)))
	snapshot, err := store.ActiveSnapshot()
	require.NoError(t, err)
	require.Equal(t, int64(4), snapshot.Revision)
	require.Equal(t, &ExchangeRef{Credential: "spi-signer"}, snapshot.Bindings[0].Exchange)

	closed := NewStore(nil, func() bool { return true })
	err = closed.Reload(4, testExchangeVaultRequest(), testExchangePolicy(t))
	require.ErrorContains(t, err, "credential resolver operator configuration")
}

func TestCredentialVaultExchangeVaultFileV1RoundTrip(t *testing.T) {
	body := VaultFileBody{
		Credentials: []Credential{testExchangeCredential("spi-signer")},
		Bindings:    testExchangeVaultRequest().Bindings,
	}
	encoded, err := EncodeVaultFile("incarnation-1", "attachment-1", 2, body)
	require.NoError(t, err)
	_, decoded, err := DecodeVaultFile(encoded)
	require.NoError(t, err)
	require.JSONEq(t, string(mustMarshal(body.Credentials[0].Source)), string(decoded.Credentials[0].Source))
	require.Equal(t, Auth{Credential: "spi-signer"}, decoded.Bindings[0].Auth)

	store := testResolverReadyStore()
	require.NoError(t, store.Reload(2, CreateRequest(decoded), testExchangePolicy(t)))
	snapshot, err := store.ActiveSnapshot()
	require.NoError(t, err)
	require.Equal(t, &ExchangeRef{Credential: "spi-signer"}, snapshot.Bindings[0].Exchange)
}

func TestRenderInjectionHeadersRejectsTypelessDefense(t *testing.T) {
	credentials := map[string]record{
		"spi-signer": {Name: "spi-signer", SourceType: "exchange", Source: &exchangeSource{endpoint: "unix:///run/spi.sock"}},
	}
	headers, redactions, err := renderInjectionHeaders(context.Background(), Auth{Credential: "spi-signer"}, credentials)
	require.ErrorContains(t, err, "cannot be rendered as static injection headers")
	require.Nil(t, headers)
	require.Nil(t, redactions)
}

func TestCredentialVaultAdditiveBindingsAllowDisjointSurfaces(t *testing.T) {
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"*.internal.example.com"},
		{"action":"allow","target":"internal.example.com"}
	]}`)

	t.Run("wildcard exchange plus exact static apiKey", func(t *testing.T) {
		store := testResolverReadyStore()
		req := CreateRequest{
			Credentials: []Credential{
				testExchangeCredential("workload-id"),
				{Name: "callback-token", Source: mustMarshal(map[string]string{"type": "inline", "value": "cb-secret"})},
			},
			Bindings: []Binding{
				{
					Name:  "platform-exchange",
					Match: Match{Hosts: []string{"*.internal.example.com"}, Methods: []string{"GET", "POST"}, Paths: []string{"/*"}},
					Auth:  Auth{Credential: "workload-id"},
				},
				{
					Name:  "callback-static",
					Match: Match{Hosts: []string{"api.internal.example.com"}, Methods: []string{"POST"}, Paths: []string{"/v1/callbacks/*"}},
					Auth:  Auth{Type: "apiKey", Name: "X-Runtime-Credential", Credential: "callback-token"},
				},
			},
		}
		state, err := store.Create(req, pol)
		require.NoError(t, err)
		require.Len(t, state.Bindings, 2)

		// Patching in a second exact static binding with a disjoint header also succeeds.
		patched, err := store.Patch(MutationRequest{
			Credentials: &CredentialMutationSet{
				Add: []Credential{{Name: "git-token", Source: mustMarshal(map[string]string{"type": "inline", "value": "git-secret"})}},
			},
			Bindings: &BindingMutationSet{
				Add: []Binding{{
					Name:  "git-static",
					Match: Match{Hosts: []string{"git.internal.example.com"}, Methods: []string{"GET"}, Paths: []string{"/*"}},
					Auth:  Auth{Type: "apiKey", Name: "Private-Token", Credential: "git-token"},
				}},
			},
		}, pol)
		require.NoError(t, err)
		require.Len(t, patched.Bindings, 3)
	})

	t.Run("exact exchange plus exact static and multiple exchange bindings", func(t *testing.T) {
		store := testResolverReadyStore()
		req := CreateRequest{
			Credentials: []Credential{
				testExchangeCredential("workload-id"),
				testExchangeCredential("service-signer"),
				{Name: "callback-token", Source: mustMarshal(map[string]string{"type": "inline", "value": "cb-secret"})},
			},
			Bindings: []Binding{
				{
					Name:  "platform-exchange",
					Match: Match{Hosts: []string{"*.internal.example.com"}},
					Auth:  Auth{Credential: "workload-id"},
				},
				{
					Name:  "service-exchange",
					Match: Match{Hosts: []string{"api.internal.example.com"}},
					Auth:  Auth{Credential: "service-signer"},
				},
				{
					Name:  "service-static",
					Match: Match{Hosts: []string{"api.internal.example.com"}},
					Auth:  Auth{Type: "apiKey", Name: "X-Runtime-Credential", Credential: "callback-token"},
				},
			},
		}
		state, err := store.Create(req, pol)
		require.NoError(t, err)
		require.Len(t, state.Bindings, 3)
	})

	t.Run("overlapping static bindings with disjoint headers and substitution surfaces", func(t *testing.T) {
		store := NewStore(nil, func() bool { return true })
		req := CreateRequest{
			Credentials: []Credential{
				{Name: "org-key", Source: mustMarshal(map[string]string{"type": "inline", "value": "org-secret"})},
				{Name: "api-key", Source: mustMarshal(map[string]string{"type": "inline", "value": "api-secret"})},
				{Name: "body-key", Source: mustMarshal(map[string]string{"type": "inline", "value": "body-secret"})},
				{Name: "query-key", Source: mustMarshal(map[string]string{"type": "inline", "value": "query-secret"})},
			},
			Bindings: []Binding{
				{
					Name:  "org-layer",
					Match: Match{Hosts: []string{"*.internal.example.com"}},
					Auth:  Auth{Type: "apiKey", Name: "X-Org-Token", Credential: "org-key"},
				},
				{
					Name:  "api-layer",
					Match: Match{Hosts: []string{"api.internal.example.com"}},
					Auth: Auth{
						Type:       "bearer",
						Credential: "api-key",
						Substitutions: []Substitution{
							{Credential: "query-key", Placeholder: "__q__", In: []string{"query"}},
						},
					},
				},
				{
					Name:  "body-layer",
					Match: Match{Hosts: []string{"api.internal.example.com"}},
					Auth: Auth{
						Type: "passthrough",
						Substitutions: []Substitution{
							{Credential: "body-key", Placeholder: "__b__", In: []string{"body"}},
						},
					},
				},
			},
		}
		state, err := store.Create(req, pol)
		require.NoError(t, err)
		require.Len(t, state.Bindings, 3)
	})

	t.Run("wildcard does not overlap apex host even with same header", func(t *testing.T) {
		store := NewStore(nil, func() bool { return true })
		req := CreateRequest{
			Credentials: []Credential{
				{Name: "a", Source: mustMarshal(map[string]string{"type": "inline", "value": "va"})},
				{Name: "b", Source: mustMarshal(map[string]string{"type": "inline", "value": "vb"})},
			},
			Bindings: []Binding{
				{
					Name:  "wildcard",
					Match: Match{Hosts: []string{"*.internal.example.com"}},
					Auth:  Auth{Type: "bearer", Credential: "a"},
				},
				{
					Name:  "apex",
					Match: Match{Hosts: []string{"internal.example.com"}},
					Auth:  Auth{Type: "bearer", Credential: "b"},
				},
			},
		}
		state, err := store.Create(req, pol)
		require.NoError(t, err)
		require.Len(t, state.Bindings, 2)
	})
}

func TestCredentialVaultAdditiveBindingsRejectOverlappingSurfaces(t *testing.T) {
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"*.internal.example.com"}
	]}`)
	creds := []Credential{
		{Name: "tok-a", Source: mustMarshal(map[string]string{"type": "inline", "value": "secret-a"})},
		{Name: "tok-b", Source: mustMarshal(map[string]string{"type": "inline", "value": "secret-b"})},
	}

	cases := []struct {
		name     string
		bindings []Binding
		want     []string
	}{
		{
			name: "exact same host bearer vs basic authorization collision",
			bindings: []Binding{
				{Name: "a", Match: Match{Hosts: []string{"api.internal.example.com"}}, Auth: Auth{Type: "bearer", Credential: "tok-a"}},
				{Name: "b", Match: Match{Hosts: []string{"api.internal.example.com"}}, Auth: Auth{Type: "basic", Credential: "tok-b"}},
			},
			want: []string{`"a"`, `"b"`, "can match the same request", `"Authorization"`},
		},
		{
			name: "exact same host case-insensitive customHeaders vs apiKey collision",
			bindings: []Binding{
				{Name: "a", Match: Match{Hosts: []string{"api.internal.example.com"}}, Auth: Auth{Type: "apiKey", Name: "X-Runtime-Token", Credential: "tok-a"}},
				{Name: "b", Match: Match{Hosts: []string{"api.internal.example.com"}}, Auth: Auth{Type: "customHeaders", Headers: []CustomHeaderEntry{{Name: "x-runtime-token", Credential: "tok-b"}}}},
			},
			want: []string{`"a"`, `"b"`, "can match the same request", "X-Runtime-Token"},
		},
		{
			name: "wildcard and exact host same header collision",
			bindings: []Binding{
				{Name: "wild", Match: Match{Hosts: []string{"*.internal.example.com"}}, Auth: Auth{Type: "bearer", Credential: "tok-a"}},
				{Name: "exact", Match: Match{Hosts: []string{"api.internal.example.com"}}, Auth: Auth{Type: "bearer", Credential: "tok-b"}},
			},
			want: []string{`"exact"`, `"wild"`, "can match the same request", `"Authorization"`},
		},
		{
			name: "overlapping wildcards same header collision",
			bindings: []Binding{
				{Name: "outer", Match: Match{Hosts: []string{"*.internal.example.com"}}, Auth: Auth{Type: "apiKey", Name: "X-Org", Credential: "tok-a"}},
				{Name: "inner", Match: Match{Hosts: []string{"*.sub.internal.example.com"}}, Auth: Auth{Type: "apiKey", Name: "X-Org", Credential: "tok-b"}},
			},
			want: []string{`"inner"`, `"outer"`, "can match the same request", `"X-Org"`},
		},
		{
			name: "overlapping substitution surface on same host",
			bindings: []Binding{
				{
					Name:  "a",
					Match: Match{Hosts: []string{"api.internal.example.com"}},
					Auth:  Auth{Type: "passthrough", Substitutions: []Substitution{{Credential: "tok-a", Placeholder: "__a__", In: []string{"body"}}}},
				},
				{
					Name:  "b",
					Match: Match{Hosts: []string{"api.internal.example.com"}},
					Auth:  Auth{Type: "passthrough", Substitutions: []Substitution{{Credential: "tok-b", Placeholder: "__b__", In: []string{"body"}}}},
				},
			},
			want: []string{`"a"`, `"b"`, "can match the same request", `"body"`},
		},
		{
			name: "wildcard and exact overlapping substitution surface",
			bindings: []Binding{
				{
					Name:  "wild",
					Match: Match{Hosts: []string{"*.internal.example.com"}},
					Auth:  Auth{Type: "passthrough", Substitutions: []Substitution{{Credential: "tok-a", Placeholder: "__a__", In: []string{"query"}}}},
				},
				{
					Name:  "exact",
					Match: Match{Hosts: []string{"api.internal.example.com"}},
					Auth:  Auth{Type: "passthrough", Substitutions: []Substitution{{Credential: "tok-b", Placeholder: "__b__", In: []string{"query"}}}},
				},
			},
			want: []string{`"exact"`, `"wild"`, "can match the same request", `"query"`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := NewStore(nil, func() bool { return true })
			_, err := store.Create(CreateRequest{Credentials: creds, Bindings: tc.bindings}, pol)
			require.Error(t, err)
			for _, fragment := range tc.want {
				require.Contains(t, err.Error(), fragment)
			}
		})
	}
}

func TestCreateRejectsControlCharactersInNamesAndMatchFields(t *testing.T) {
	pol := &policy.NetworkPolicy{
		DefaultAction: policy.ActionDeny,
		Egress:        []policy.EgressRule{{Action: policy.ActionAllow, Target: "api.example.com"}},
	}
	validCred := Credential{Name: "tok", Source: json.RawMessage(`{"type":"inline","value":"secret"}`)}
	validBinding := Binding{
		Name:  "api",
		Match: Match{Hosts: []string{"api.example.com"}, Methods: []string{"GET"}, Paths: []string{"/*"}},
		Auth:  Auth{Type: "bearer", Credential: "tok"},
	}

	cases := []struct {
		name string
		req  CreateRequest
		want string
	}{
		{
			name: "binding name newline",
			req: CreateRequest{
				Credentials: []Credential{validCred},
				Bindings: []Binding{{
					Name:  "x\ncredential proxy: forged subject=s-other",
					Match: validBinding.Match,
					Auth:  validBinding.Auth,
				}},
			},
			want: "binding name cannot contain control characters",
		},
		{
			name: "binding name carriage return",
			req: CreateRequest{
				Credentials: []Credential{validCred},
				Bindings: []Binding{{
					Name:  "x\ry",
					Match: validBinding.Match,
					Auth:  validBinding.Auth,
				}},
			},
			want: "binding name cannot contain control characters",
		},
		{
			name: "binding name unicode line separator",
			req: CreateRequest{
				Credentials: []Credential{validCred},
				Bindings: []Binding{{
					Name:  "x\u2028y",
					Match: validBinding.Match,
					Auth:  validBinding.Auth,
				}},
			},
			want: "binding name cannot contain control characters",
		},
		{
			name: "credential name ansi escape",
			req: CreateRequest{
				Credentials: []Credential{{Name: "tok\x1b[31m", Source: validCred.Source}},
				Bindings: []Binding{{
					Name:  "api",
					Match: validBinding.Match,
					Auth:  Auth{Type: "bearer", Credential: "tok\x1b[31m"},
				}},
			},
			want: "credential name cannot contain control characters",
		},
		{
			name: "credential name slash",
			req: CreateRequest{
				Credentials: []Credential{{Name: "org/token", Source: validCred.Source}},
				Bindings: []Binding{{
					Name:  "api",
					Match: validBinding.Match,
					Auth:  Auth{Type: "bearer", Credential: "org/token"},
				}},
			},
			want: "credential name cannot contain '/'",
		},
		{
			name: "binding name slash",
			req: CreateRequest{
				Credentials: []Credential{validCred},
				Bindings: []Binding{{
					Name:  "org/api",
					Match: validBinding.Match,
					Auth:  validBinding.Auth,
				}},
			},
			want: "binding name cannot contain '/'",
		},
		{
			name: "binding host invalid punycode",
			req: CreateRequest{
				Credentials: []Credential{validCred},
				Bindings: []Binding{{
					Name:  "api",
					Match: Match{Hosts: []string{"xn--.example.com"}},
					Auth:  validBinding.Auth,
				}},
			},
			want: "must be an FQDN",
		},
		{
			name: "match method control char",
			req: CreateRequest{
				Credentials: []Credential{validCred},
				Bindings: []Binding{{
					Name:  "api",
					Match: Match{Hosts: []string{"api.example.com"}, Methods: []string{"GET\nPOST"}, Paths: []string{"/*"}},
					Auth:  validBinding.Auth,
				}},
			},
			want: "method cannot contain control characters",
		},
		{
			name: "match path control char",
			req: CreateRequest{
				Credentials: []Credential{validCred},
				Bindings: []Binding{{
					Name:  "api",
					Match: Match{Hosts: []string{"api.example.com"}, Methods: []string{"GET"}, Paths: []string{"/v1\n/forged"}},
					Auth:  validBinding.Auth,
				}},
			},
			want: "path pattern cannot contain control characters",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := NewStore(nil, func() bool { return true })
			_, err := store.Create(tc.req, pol)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestCredentialVaultDefenseInDepthControlsAndDeadCombinations(t *testing.T) {
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"api.example.com"}]}`)

	// 1. Inline values reject all HTTP header CTLs (including BEL, ESC, DEL, CR, LF, NUL).
	for _, badValue := range []string{"sec\x00ret", "sec\rret", "sec\nret", "sec\x07ret", "sec\x1bret", "sec\x7fret"} {
		store := NewStore(nil, func() bool { return true })
		_, err := store.Create(CreateRequest{
			Credentials: []Credential{{Name: "tok", Source: mustMarshal(map[string]string{"type": "inline", "value": badValue})}},
		}, pol)
		require.ErrorContains(t, err, "invalid control characters")
	}

	// 2. Static header injections expand URL/form/JSON redaction variants just like substitutions and exchange headers.
	store := NewStore(nil, func() bool { return true })
	secret := `tok "a"&b+c`
	_, err := store.Create(CreateRequest{
		Credentials: []Credential{{Name: "tok", Source: mustMarshal(map[string]string{"type": "inline", "value": secret})}},
		Bindings: []Binding{{
			Name:  "api",
			Match: Match{Hosts: []string{"api.example.com"}},
			Auth:  Auth{Type: "apiKey", Name: "X-API-Key", Credential: "tok"},
		}},
	}, pol)
	require.NoError(t, err)
	snapshot, _, _, err := store.ActiveSnapshotIfChanged(context.Background(), "")
	require.NoError(t, err)
	for _, variant := range substitutionRedactionVariants(secret) {
		require.Contains(t, snapshot.Redactions, variant)
	}

	// 3. Exchange bindings reject explicit http scheme (runtime requires TLS SNI proof).
	store = testResolverReadyStore()
	_, err = store.Create(CreateRequest{
		Credentials: []Credential{testExchangeCredential("spi-signer")},
		Bindings: []Binding{{
			Name:  "http-exchange",
			Match: Match{Hosts: []string{"api.example.com"}, Schemes: []string{"http"}},
			Auth:  Auth{Credential: "spi-signer"},
		}},
	}, pol)
	require.ErrorContains(t, err, "only supports https scheme")

	// 4. Overlapping bodyDigest="sha256" exchange binding and static "body" substitution binding are rejected.
	store = testResolverReadyStore()
	_, err = store.Create(CreateRequest{
		Credentials: []Credential{
			testExchangeCredential("spi-signer"),
			{Name: "body-tok", Source: mustMarshal(map[string]string{"type": "inline", "value": "body-secret"})},
		},
		Bindings: []Binding{
			{
				Name:  "exchange-digest",
				Match: Match{Hosts: []string{"api.example.com"}, Methods: []string{"POST"}, Paths: []string{"/v1/*"}},
				Auth:  Auth{Credential: "spi-signer", BodyDigest: "sha256"},
			},
			{
				Name:  "body-sub",
				Match: Match{Hosts: []string{"api.example.com"}, Methods: []string{"POST"}, Paths: []string{"/v1/items"}},
				Auth: Auth{
					Type:          "passthrough",
					Substitutions: []Substitution{{Credential: "body-tok", Placeholder: "__TOK__", In: []string{"body"}}},
				},
			},
		},
	}, pol)
	require.ErrorContains(t, err, "combine bodyDigest exchange auth with body substitution")
}

func TestCreateNormalizesIDNABindingHostsAgainstUnicodePolicy(t *testing.T) {
	store := NewStore(nil, nil)

	pol, err := policy.ParsePolicy(`{
		"defaultAction":"deny",
		"egress":[
			{"action":"allow","target":"bücher.example"},
			{"action":"allow","target":"*.例子.测试"},
			{"action":"allow","target":"İ.example.com"},
			{"action":"allow","target":"FAẞ.de"}
		]
	}`)
	require.NoError(t, err)

	state, err := store.Create(CreateRequest{
		Credentials: []Credential{{
			Name:   "tok",
			Source: mustMarshal(map[string]string{"type": "inline", "value": "secret-val"}),
		}},
		Bindings: []Binding{{
			Name:  "intl",
			Match: Match{Hosts: []string{"BÜCHER.example.", "*.例子.测试", "İ.example.com", "FAẞ.de"}},
			Auth:  Auth{Type: "bearer", Credential: "tok"},
		}},
	}, pol)
	require.NoError(t, err)
	require.Len(t, state.Bindings, 1)
	require.Equal(t, []string{
		"xn--bcher-kva.example",
		"*.xn--fsqu00a.xn--0zwm56d",
		"xn--i-9bb.example.com",
		"fass.de",
	}, state.Bindings[0].Match.Hosts)
}

func TestCreateRejectsUTS46CaseFoldedIDNAHostDeniedByPolicy(t *testing.T) {
	store := NewStore(nil, nil)

	// Under UTS #46, 'İ' (U+0130) maps to 'i' + U+0307 -> xn--i-9bb, NOT ASCII 'i'.
	// Pre-lowercasing UTF-8 before ToASCII would mis-map "İ.example.com" to
	// "i.example.com" and bypass the deny rule under defaultAction=allow.
	pol, err := policy.ParsePolicy(`{
		"defaultAction":"allow",
		"egress":[
			{"action":"deny","target":"İ.example.com"},
			{"action":"deny","target":"*.FAẞ.de"}
		]
	}`)
	require.NoError(t, err)

	for _, deniedHost := range []string{"İ.example.com", "*.FAẞ.de", "XN--.EXAMPLE.COM"} {
		_, err := store.Create(CreateRequest{
			Credentials: []Credential{{
				Name:   "tok",
				Source: mustMarshal(map[string]string{"type": "inline", "value": "secret-val"}),
			}},
			Bindings: []Binding{{
				Name:  "denied",
				Match: Match{Hosts: []string{deniedHost}},
				Auth:  Auth{Type: "bearer", Credential: "tok"},
			}},
		}, pol)
		require.Error(t, err, "host %q must be rejected", deniedHost)
	}
}
func TestCredentialVaultRequestHeaderSelectorsAreSanitizedAndRetained(t *testing.T) {
	request := testCredentialVaultRequest()
	request.Bindings[0].Match.RequestHeaders = []RequestHeaderSelector{{
		Name:  "X-Tenant",
		Value: "  selector-private-marker\t",
	}}
	store := NewStore(nil, func() bool { return true })
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
	state, err := store.Create(request, pol)
	require.NoError(t, err)
	require.Len(t, state.Bindings[0].Match.RequestHeaders, 1)
	require.Equal(t, "X-Tenant", state.Bindings[0].Match.RequestHeaders[0].Name)
	require.Empty(t, state.Bindings[0].Match.RequestHeaders[0].Value)
	encodedState, err := json.Marshal(state)
	require.NoError(t, err)
	require.NotContains(t, string(encodedState), "selector-private-marker")

	snapshot, err := store.ActiveSnapshot()
	require.NoError(t, err)
	require.Equal(t, []RequestHeaderSelector{{Name: "X-Tenant", Value: "selector-private-marker"}}, snapshot.Bindings[0].Match.RequestHeaders)
}

func TestCredentialVaultRejectsInvalidRequestHeaderSelectors(t *testing.T) {
	invalid := []RequestHeaderSelector{{Name: "Bad Name", Value: "selector-private-marker"}}
	tests := []struct {
		name      string
		selectors []RequestHeaderSelector
	}{
		{name: "invalid token", selectors: invalid},
		{name: "duplicate case insensitive name", selectors: []RequestHeaderSelector{{Name: "X-Tenant", Value: "a"}, {Name: "x-tenant", Value: "b"}}},
		{name: "reserved name", selectors: []RequestHeaderSelector{{Name: "Host", Value: "selector-private-marker"}}},
		{name: "reserved forwarded header", selectors: []RequestHeaderSelector{{Name: "X-Forwarded-For", Value: "selector-private-marker"}}},
		{name: "blank value", selectors: []RequestHeaderSelector{{Name: "X-Tenant", Value: " \t"}}},
		{name: "value control char", selectors: []RequestHeaderSelector{{Name: "X-Tenant", Value: "a\nb"}}},
		{name: "empty array", selectors: []RequestHeaderSelector{}},
		{name: "too many selectors", selectors: []RequestHeaderSelector{
			{Name: "A", Value: "selector-private-marker"}, {Name: "B", Value: "selector-private-marker"},
			{Name: "C", Value: "selector-private-marker"}, {Name: "D", Value: "selector-private-marker"},
			{Name: "E", Value: "selector-private-marker"},
		}},
	}
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			request := testCredentialVaultRequest()
			request.Bindings[0].Match.RequestHeaders = tc.selectors
			store := NewStore(nil, func() bool { return true })
			_, err := store.Create(request, pol)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "selector-private-marker")
		})
	}
}

func TestCredentialVaultAllowsAuthorizationAndContentTypeSelectors(t *testing.T) {
	for _, name := range []string{"Authorization", "Content-Type"} {
		t.Run(name, func(t *testing.T) {
			request := testCredentialVaultRequest()
			request.Bindings[0].Match.RequestHeaders = []RequestHeaderSelector{{Name: name, Value: "selector-private-marker"}}
			store := NewStore(nil, func() bool { return true })
			pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"code.example.com"}]}`)
			_, err := store.Create(request, pol)
			require.NoError(t, err)
		})
	}
}

func TestBindingConflictHonorsMutuallyExclusiveRequestHeaderSelectors(t *testing.T) {
	base := Match{
		Schemes: []string{"https"},
		Hosts:   []string{"code.example.com"},
		Methods: []string{"GET"},
		Paths:   []string{"/api/*"},
	}
	auth := Auth{Type: "apiKey", Name: "X-Shared", Credential: "gitlab-token"}
	binding := func(name string, selectors ...RequestHeaderSelector) Binding {
		match := cloneMatch(base)
		match.RequestHeaders = selectors
		return Binding{Name: name, Match: match, Auth: auth}
	}
	alpha := RequestHeaderSelector{Name: "X-Tenant", Value: "Alpha"}
	beta := RequestHeaderSelector{Name: "x-tenant", Value: "Beta"}
	tests := []struct {
		name    string
		a       Binding
		b       Binding
		wantErr bool
	}{
		{name: "different shared selector values are mutually exclusive", a: binding("a", alpha), b: binding("b", beta)},
		{name: "same value still conflicts", a: binding("a", alpha), b: binding("b", RequestHeaderSelector{Name: "x-tenant", Value: "Alpha"}), wantErr: true},
		{name: "generic and selector overlap still conflicts", a: binding("a"), b: binding("b", alpha), wantErr: true},
		{name: "different selector names still conflict", a: binding("a", alpha), b: binding("b", RequestHeaderSelector{Name: "X-Region", Value: "Beta"}), wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBindingAmbiguity(map[string]Binding{tc.a.Name: tc.a, tc.b.Name: tc.b})
			if (err != nil) != tc.wantErr {
				t.Fatalf("binding conflict result = %v, want error=%t", err, tc.wantErr)
			}
		})
	}
}
