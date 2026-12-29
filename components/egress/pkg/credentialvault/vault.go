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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/config"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/mitmproxy"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/passthrough"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/policy/hostselector"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/idna"
	"gopkg.in/yaml.v3"
)

const (
	maxCredentialVaultBodyBytes = 1 << 20
	mitmproxyConfigPath         = constants.MitmproxyConfigPath
)

var (
	ErrNotFound         = errors.New("credential vault not found")
	ErrExists           = errors.New("credential vault already exists")
	ErrRevisionConflict = errors.New("credential vault revision conflict")

	headerFieldNamePattern = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+\-.^_` + "`" + `|~]+$`)
	hostnameLabelPattern   = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	reservedHeaderNames    = map[string]struct{}{
		"host":                {},
		"content-length":      {},
		"content-type":        {},
		"transfer-encoding":   {},
		"connection":          {},
		"upgrade":             {},
		"te":                  {},
		"trailer":             {},
		"proxy-authorization": {},
		"proxy-authenticate":  {},
		"forwarded":           {},
		"x-forwarded-for":     {},
		"x-forwarded-host":    {},
		"x-forwarded-proto":   {},
	}
	reservedRequestSelectorNames = map[string]struct{}{
		"host": {}, "content-length": {}, "transfer-encoding": {}, "connection": {},
		"upgrade": {}, "te": {}, "trailer": {}, "cookie": {},
		"proxy-authorization": {}, "proxy-authenticate": {}, "forwarded": {},
		"x-forwarded-for": {}, "x-forwarded-host": {}, "x-forwarded-proto": {},
	}
)

var activeSnapshotTagFallback atomic.Uint64

type Store struct {
	mu                sync.RWMutex
	exists            bool
	revision          int64
	credentials       map[string]record
	bindings          map[string]Binding
	activeTag         string
	activeSnapshot    *ActiveSnapshot
	mutationTag       string
	mitmGate          *mitmproxy.HealthGate
	requireToken      func() bool
	sources           *SourceRegistry
	strictMatch       bool
	liveAdmission     bool
	staticPassthrough passthrough.Config
	resolverConfig    ResolverConfig
}

type record struct {
	Name       string
	SourceType string
	Source     CredentialSource
	// raw is the credential's source object exactly as delivered — what the
	// internal relay GET returns so consumers can round-trip the revision.
	raw      json.RawMessage
	Revision int64
}

type CreateRequest struct {
	Credentials []Credential `json:"credentials"`
	Bindings    []Binding    `json:"bindings"`
}

// ReplaceRequest is a full-revision replace (relay PUT): the complete vault
// JSON plus an optional revision precondition. With no vault present the
// replace creates one. When expectedRevision is absent, Revision (the relay
// GET's top-level field) is tolerated as the precondition, so a GET body can
// be edited and PUT straight back; both present and differing is an error.
type ReplaceRequest struct {
	ExpectedRevision *int64 `json:"expectedRevision,omitempty"`
	Revision         *int64 `json:"revision,omitempty"`
	CreateRequest
}

// precondition resolves the effective revision precondition of a replace.
func (req ReplaceRequest) precondition() (*int64, error) {
	switch {
	case req.ExpectedRevision == nil:
		return req.Revision, nil
	case req.Revision == nil || *req.Revision == *req.ExpectedRevision:
		return req.ExpectedRevision, nil
	default:
		return nil, fmt.Errorf("ambiguous revision precondition: expectedRevision %d and revision %d differ", *req.ExpectedRevision, *req.Revision)
	}
}

// FullRevision is the complete vault revision INCLUDING credential values —
// the internal relay shape only (what a server-side PATCH merges against).
type FullRevision struct {
	Revision    int64        `json:"revision"`
	Credentials []Credential `json:"credentials"`
	Bindings    []Binding    `json:"bindings"`
}

type MutationRequest struct {
	ExpectedRevision *int64                 `json:"expectedRevision,omitempty"`
	Credentials      *CredentialMutationSet `json:"credentials,omitempty"`
	Bindings         *BindingMutationSet    `json:"bindings,omitempty"`
}

type CredentialMutationSet struct {
	Add     []Credential `json:"add,omitempty"`
	Replace []Credential `json:"replace,omitempty"`
	Delete  []string     `json:"delete,omitempty"`
}

type BindingMutationSet struct {
	Add     []Binding `json:"add,omitempty"`
	Replace []Binding `json:"replace,omitempty"`
	Delete  []string  `json:"delete,omitempty"`
}

type Credential struct {
	Name   string          `json:"name"`
	Source json.RawMessage `json:"source"`
}

type Binding struct {
	Name  string `json:"name"`
	Match Match  `json:"match"`
	Auth  Auth   `json:"auth"`
}

type Match struct {
	Schemes        []string                `json:"schemes,omitempty"`
	Ports          []int                   `json:"ports,omitempty"` // Deprecated: ignored, port is derived from scheme.
	Hosts          []string                `json:"hosts"`
	Methods        []string                `json:"methods,omitempty"`
	Paths          []string                `json:"paths,omitempty"`
	RequestHeaders []RequestHeaderSelector `json:"requestHeaders,omitempty"`
}

type RequestHeaderSelector struct {
	Name  string `json:"name"`
	Value string `json:"value,omitempty"`
}

type Auth struct {
	Type          string              `json:"type,omitempty"`
	Credential    string              `json:"credential,omitempty"`
	BodyDigest    string              `json:"bodyDigest,omitempty"`
	Name          string              `json:"name,omitempty"`
	Headers       []CustomHeaderEntry `json:"headers,omitempty"`
	Substitutions []Substitution      `json:"substitutions,omitempty"`
}

type CustomHeaderEntry struct {
	Name       string `json:"name"`
	Credential string `json:"credential"`
}

type Substitution struct {
	Credential  string   `json:"credential"`
	Placeholder string   `json:"placeholder"`
	In          []string `json:"in"`
}

type State struct {
	Revision    int64             `json:"revision"`
	Credentials []Metadata        `json:"credentials"`
	Bindings    []BindingMetadata `json:"bindings"`
}

type ListResponse struct {
	Revision    int64      `json:"revision"`
	Credentials []Metadata `json:"credentials"`
}

type BindingListResponse struct {
	Revision int64             `json:"revision"`
	Bindings []BindingMetadata `json:"bindings"`
}

type Metadata struct {
	Name       string `json:"name"`
	SourceType string `json:"sourceType"`
	Revision   int64  `json:"revision"`
}

type BindingMetadata struct {
	Name     string       `json:"name"`
	Revision int64        `json:"revision"`
	Match    Match        `json:"match"`
	Auth     AuthMetadata `json:"auth"`
}

type AuthMetadata struct {
	Type       string `json:"type,omitempty"`
	Name       string `json:"name,omitempty"`
	Credential string `json:"credential,omitempty"`
	BodyDigest string `json:"bodyDigest,omitempty"`
}

type ActiveSnapshot struct {
	Revision   int64           `json:"revision"`
	Bindings   []ActiveBinding `json:"bindings"`
	Redactions []string        `json:"redactions,omitempty"`
}

// ExchangeRef marks an exchange-resolved binding in snapshots: no material
// is rendered locally, only the credential the per-request resolve path
// consults (always exchange-sourced, per the cross-lock).
type ExchangeRef struct {
	Credential string `json:"credential"`
	BodyDigest string `json:"bodyDigest,omitempty"`
}

type ActiveBinding struct {
	Name          string                   `json:"name"`
	Match         Match                    `json:"match"`
	Headers       []InjectionHeader        `json:"headers"`
	Substitutions *[]InjectionSubstitution `json:"substitutions,omitempty"`
	Exchange      *ExchangeRef             `json:"exchange,omitempty"`
}

type InjectionHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type InjectionSubstitution struct {
	Placeholder string   `json:"placeholder"`
	Value       string   `json:"value"`
	In          []string `json:"in"`
}

// NewLiveStore freezes the live runtime's static passthrough policy.
func NewLiveStore(gate *mitmproxy.HealthGate, requireToken func() bool, config passthrough.Config) *Store {
	store := NewStore(gate, requireToken)
	store.liveAdmission = true
	store.staticPassthrough = config
	return store
}

// ResolverConfig reports whether the resolver operator configuration is
// ready: resolve timeout configured, plus an ES512 signing key for TCP
// (https:// or loopback http://) exchange endpoints. unix:// exchange vaults
// require only TimeoutConfigured.
type ResolverConfig struct {
	TimeoutConfigured bool
	SigningKeyReady   bool
}

func (c ResolverConfig) Ready() bool {
	return c.TimeoutConfigured
}

func (c ResolverConfig) ReadyForTCP() bool {
	return c.TimeoutConfigured && c.SigningKeyReady
}

// SetResolverConfig installs the exchange capability gate's readiness. Call
// before serving vault mutations.
func (v *Store) SetResolverConfig(config ResolverConfig) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.resolverConfig = config
}

func NewStore(mitmGate *mitmproxy.HealthGate, requireToken func() bool) *Store {
	return NewStoreWithRegistry(mitmGate, requireToken, nil)
}

// Nil registry selects the built-in inline and exchange source providers.
func NewStoreWithRegistry(mitmGate *mitmproxy.HealthGate, requireToken func() bool, registry *SourceRegistry) *Store {
	if registry == nil {
		registry = NewSourceRegistry()
	}
	return &Store{
		credentials:  make(map[string]record),
		bindings:     make(map[string]Binding),
		mutationTag:  newActiveSnapshotTag(),
		mitmGate:     mitmGate,
		requireToken: requireToken,
		sources:      registry,
		strictMatch:  config.EnvBool(constants.EnvCredentialVaultRequireScopedMatch),
	}
}

func (v *Store) Create(req CreateRequest, pol *policy.NetworkPolicy) (State, error) {
	var warnings scopeWarnings
	defer warnings.log()
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.exists {
		return State{}, ErrExists
	}

	credentials, bindings, err := v.buildCreate(req, pol, 1)
	if err != nil {
		return State{}, err
	}
	v.publishLocked(true, 1, credentials, bindings)
	warnings.collect(req.Bindings)
	return v.sanitizedLocked(), nil
}

// Replace installs req as the complete vault revision: creates at revision 1
// when no vault exists, otherwise swaps all credentials and bindings and
// advances the revision. expectedRevision, when resolved, is the
// create-or-replace precondition (ErrRevisionConflict on mismatch, including
// a missing vault). Returns the sanitized state and whether it created.
func (v *Store) Replace(req ReplaceRequest, pol *policy.NetworkPolicy) (State, bool, error) {
	var warnings scopeWarnings
	defer warnings.log()
	v.mu.Lock()
	defer v.mu.Unlock()
	expected, err := req.precondition()
	if err != nil {
		return State{}, false, err
	}
	created := !v.exists
	if expected != nil && (created || *expected != v.revision) {
		return State{}, false, fmt.Errorf("%w: expectedRevision %d does not match current revision %d", ErrRevisionConflict, *expected, v.revision)
	}
	next := int64(1)
	if !created {
		next = v.revision + 1
	}
	credentials, bindings, err := v.buildCreate(req.CreateRequest, pol, next)
	if err != nil {
		return State{}, false, err
	}
	v.publishLocked(true, next, credentials, bindings)
	warnings.collect(req.Bindings)
	return v.sanitizedLocked(), created, nil
}

func (v *Store) Patch(req MutationRequest, pol *policy.NetworkPolicy) (State, error) {
	var warnings scopeWarnings
	defer warnings.log()
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.exists {
		return State{}, ErrNotFound
	}
	if req.ExpectedRevision != nil && *req.ExpectedRevision != v.revision {
		return State{}, fmt.Errorf("%w: expectedRevision %d does not match current revision %d", ErrRevisionConflict, *req.ExpectedRevision, v.revision)
	}

	nextRevision := v.revision + 1
	credentials, bindings, err := v.buildPatch(req, pol, nextRevision)
	if err != nil {
		return State{}, err
	}
	v.publishLocked(true, nextRevision, credentials, bindings)
	warnings.collectPatch(req.Bindings)
	return v.sanitizedLocked(), nil
}

// Reload installs an exact revision from durable state — the egress-restart
// recovery path (vault file → memory at registration). The full validation
// pipeline runs against pol; on error the store keeps its previous contents
// and the caller treats the subject's vault as degraded. Per-credential
// metadata revisions are not part of the file format: after a reload every
// record carries the reloaded file revision.
func (v *Store) Reload(revision int64, req CreateRequest, pol *policy.NetworkPolicy) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if revision < 1 {
		return fmt.Errorf("vault reload revision %d must be positive", revision)
	}
	credentials, bindings, err := v.buildCreate(req, pol, revision)
	if err != nil {
		return err
	}
	v.publishLocked(true, revision, credentials, bindings)
	return nil
}

func (v *Store) Delete() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.exists {
		return ErrNotFound
	}
	v.publishLocked(false, 0, make(map[string]record), make(map[string]Binding))
	return nil
}

func (v *Store) Sanitized() (State, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.exists {
		return State{}, ErrNotFound
	}
	return v.sanitizedLocked(), nil
}

// Full returns the complete revision including credential values — internal
// relay surface only; the server strips values on public reads.
func (v *Store) Full() (FullRevision, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.exists {
		return FullRevision{}, ErrNotFound
	}
	full := FullRevision{
		Revision:    v.revision,
		Credentials: make([]Credential, 0, len(v.credentials)),
		Bindings:    make([]Binding, 0, len(v.bindings)),
	}
	for _, r := range v.credentials {
		full.Credentials = append(full.Credentials, Credential{
			Name:   r.Name,
			Source: append(json.RawMessage(nil), r.raw...),
		})
	}
	for _, b := range v.bindings {
		full.Bindings = append(full.Bindings, cloneBinding(b))
	}
	sort.Slice(full.Credentials, func(i, j int) bool { return full.Credentials[i].Name < full.Credentials[j].Name })
	sort.Slice(full.Bindings, func(i, j int) bool { return full.Bindings[i].Name < full.Bindings[j].Name })
	return full, nil
}

func (v *Store) sanitizedLocked() State {
	return sanitizedState(v.revision, v.credentials, v.bindings)
}

func (v *Store) ActiveSnapshot() (ActiveSnapshot, error) {
	return v.ActiveSnapshotWithContext(context.Background())
}

func (v *Store) ActiveSnapshotWithContext(ctx context.Context) (ActiveSnapshot, error) {
	snapshot, _, _, err := v.ActiveSnapshotIfChanged(ctx, "")
	return snapshot, err
}

// ActiveSnapshotIfChanged atomically compares the caller's opaque snapshot tag
// with the active vault and renders credentials only when the tag differs.
// The comparison and rendering share one read lock so a mutation cannot make
// the returned revision and snapshot disagree.
func (v *Store) ActiveSnapshotIfChanged(
	ctx context.Context,
	knownTag string,
) (ActiveSnapshot, string, bool, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.exists {
		return ActiveSnapshot{}, "", false, ErrNotFound
	}
	if knownTag != "" && knownTag == v.activeTag {
		return ActiveSnapshot{Revision: v.revision}, v.activeTag, false, nil
	}
	if v.activeSnapshot != nil {
		return cloneActiveSnapshot(*v.activeSnapshot), v.activeTag, true, nil
	}
	snapshot, err := renderActiveSnapshot(ctx, v.revision, v.credentials, v.bindings)
	if err != nil {
		return ActiveSnapshot{}, "", false, err
	}
	return snapshot, v.activeTag, true, nil
}

func newActiveSnapshotTag() string {
	var value [16]byte
	if _, err := rand.Read(value[:]); err == nil {
		return hex.EncodeToString(value[:])
	}
	return fmt.Sprintf(
		"fallback-%x-%x-%x",
		os.Getpid(),
		time.Now().UnixNano(),
		activeSnapshotTagFallback.Add(1),
	)
}

func (v *Store) ValidateActiveAgainstPolicy(pol *policy.NetworkPolicy) error {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.exists || len(v.bindings) == 0 {
		return nil
	}
	return v.validateCandidate(v.credentials, v.bindings, pol)
}

func (v *Store) Ready(ctx context.Context) error {
	if v.requireToken != nil && !v.requireToken() {
		return fmt.Errorf("credential vault requires egress API auth token")
	}
	if !config.EnvBool(constants.EnvMitmproxyTransparent) {
		return fmt.Errorf("credential vault requires transparent mitmproxy")
	}
	if config.EnvBool(constants.EnvMitmproxySslInsecure) {
		return fmt.Errorf("credential vault rejects insecure upstream TLS mode")
	}
	if !config.ModeUsesNft(config.EnvRaw(constants.EnvEgressMode)) {
		return fmt.Errorf("credential vault requires dns+nft egress enforcement")
	}
	if v.mitmGate != nil && !v.mitmGate.WaitReady(ctx) {
		return fmt.Errorf("credential proxy is not ready")
	}
	return nil
}

func (v *Store) validateCandidate(credentials map[string]record, bindings map[string]Binding, pol *policy.NetworkPolicy) error {
	if len(bindings) > 0 && pol == nil {
		return fmt.Errorf("credential vault bindings require an egress policy")
	}
	if len(bindings) > 0 && pol.DefaultAction != policy.ActionDeny {
		log.Warnf("credential vault: default-allow egress policy is deprecated and may allow credential destination bypass; use defaultAction=deny")
	}
	if err := v.validateExchangeAdmission(credentials); err != nil {
		return err
	}
	for _, b := range bindings {
		if err := validateBindingCredentialRefs(b, credentials); err != nil {
			return err
		}
		if err := validateAuthSourceCrossLock(b, credentials); err != nil {
			return err
		}
		if err := v.validateBindingPolicy(b, pol); err != nil {
			return err
		}
	}
	if err := validateBindingAmbiguity(bindings); err != nil {
		return err
	}
	return nil
}

// validateExchangeAdmission fails closed on exchange-sourced credentials:
// unix:// requires TimeoutConfigured, while TCP (https:// or loopback http://)
// additionally requires a loaded ES512 signing key. Inline-only vaults and
// unix:// exchange vaults are unaffected when no signing key is configured.
func (v *Store) validateExchangeAdmission(credentials map[string]record) error {
	hasExchange := false
	hasTCPExchange := false
	for _, credential := range credentials {
		if credential.SourceType != "exchange" {
			continue
		}
		hasExchange = true
		if ex, ok := credential.Source.(*exchangeSource); ok && IsTCPResolverEndpoint(ex.endpoint) {
			hasTCPExchange = true
		}
	}
	if !hasExchange {
		return nil
	}
	if !v.resolverConfig.Ready() {
		return fmt.Errorf("exchange credentials are not supported until the credential resolver operator configuration is ready")
	}
	if hasTCPExchange && !v.resolverConfig.ReadyForTCP() {
		return fmt.Errorf("TCP exchange credentials require a loaded ES512 resolver caller-auth signing key")
	}
	return nil
}

func (v *Store) validateBindingPolicy(b Binding, pol *policy.NetworkPolicy) error {
	if v.liveAdmission && slices.Contains(b.Match.Schemes, "https") {
		for _, host := range b.Match.Hosts {
			// Match the snapshot's exclusion of wildcards with an empty DNS language.
			if strings.HasPrefix(host, "*.") && len(host[2:]) > 251 {
				continue
			}
			selector, err := hostselector.ParseCanonical(host)
			if err != nil {
				return fmt.Errorf("binding %q host %q: invalid credential TLS selector: %w", b.Name, host, err)
			}
			if v.staticPassthrough.Overlaps(selector) {
				return fmt.Errorf("binding %q host %q: credential TLS binding overlaps static passthrough", b.Name, host)
			}
		}
	}
	for _, host := range b.Match.Hosts {
		if !explicitAllowCoversHost(pol, host) {
			return fmt.Errorf("binding %q host %q is not allowed by egress policy", b.Name, host)
		}
		if !v.liveAdmission && bindingHostMatchesIgnoreHosts(host) {
			return fmt.Errorf("binding %q host %q matches mitmproxy ignore_hosts", b.Name, host)
		}
	}
	return nil
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}

func (v *Store) normalizeCredential(c Credential, revision int64) (record, error) {
	name := strings.TrimSpace(c.Name)
	if name == "" {
		return record{}, fmt.Errorf("credential name cannot be blank")
	}
	if hasControlChar(name) {
		return record{}, fmt.Errorf("credential name cannot contain control characters")
	}
	if strings.ContainsRune(name, '/') {
		return record{}, fmt.Errorf("credential name cannot contain '/'")
	}
	raw := append(json.RawMessage(nil), c.Source...)
	source, err := v.sources.Create(raw)
	if err != nil {
		return record{}, fmt.Errorf("credential %q: %w", name, err)
	}
	return record{Name: name, SourceType: source.Type(), Source: source, raw: raw, Revision: revision}, nil
}

func normalizeBinding(b Binding) (Binding, error) {
	b = cloneBinding(b)
	b.Name = strings.TrimSpace(b.Name)
	if b.Name == "" {
		return Binding{}, fmt.Errorf("binding name cannot be blank")
	}
	if hasControlChar(b.Name) {
		return Binding{}, fmt.Errorf("binding name cannot contain control characters")
	}
	if strings.ContainsRune(b.Name, '/') {
		return Binding{}, fmt.Errorf("binding name cannot contain '/'")
	}
	if err := normalizeMatch(&b.Match); err != nil {
		return Binding{}, fmt.Errorf("binding %q: %w", b.Name, err)
	}
	if err := normalizeAuth(&b.Auth); err != nil {
		return Binding{}, fmt.Errorf("binding %q: %w", b.Name, err)
	}
	if b.Auth.Type == "" && slices.Contains(b.Match.Schemes, "http") {
		return Binding{}, fmt.Errorf("binding %q: typeless exchange auth only supports https scheme", b.Name)
	}
	return b, nil
}

// normalizeBinding works on a clone, so the submitted bindings still distinguish
// omitted methods and paths from explicit values after validation.
type scopeWarnings struct {
	implicitMethods int
	implicitPaths   int
	hostWidePaths   int
}

func (w *scopeWarnings) collect(bindings []Binding) {
	for _, binding := range bindings {
		if len(binding.Match.Methods) == 0 {
			w.implicitMethods++
		}
		if len(binding.Match.Paths) == 0 {
			w.implicitPaths++
		} else if slices.ContainsFunc(binding.Match.Paths, func(path string) bool {
			// Strict mode compares paths after normalizeMatch trims them.
			return strings.TrimSpace(path) == "/*"
		}) {
			w.hostWidePaths++
		}
	}
}

func (w *scopeWarnings) collectPatch(changes *BindingMutationSet) {
	if changes != nil {
		w.collect(changes.Add)
		w.collect(changes.Replace)
	}
}

// Deferred before locking so the log sink runs after the store is unlocked.
func (w *scopeWarnings) log() {
	if *w != (scopeWarnings{}) {
		log.Warnf("credential vault: scoped-match enforcement would reject this write (implicit methods=%d, implicit paths=%d, explicit /*=%d). Set match.methods and narrow match.paths before enabling %s",
			w.implicitMethods, w.implicitPaths, w.hostWidePaths, constants.EnvCredentialVaultRequireScopedMatch)
	}
}

func (v *Store) normalizeBinding(b Binding) (Binding, error) {
	methodsExplicit := len(b.Match.Methods) > 0
	pathsExplicit := len(b.Match.Paths) > 0
	normalized, err := normalizeBinding(b)
	if err != nil {
		return Binding{}, err
	}
	if v.strictMatch {
		if !methodsExplicit {
			return Binding{}, fmt.Errorf("binding %q: match.methods must be explicit when scoped-match enforcement is enabled", normalized.Name)
		}
		if !pathsExplicit {
			return Binding{}, fmt.Errorf("binding %q: match.paths must be explicit when scoped-match enforcement is enabled", normalized.Name)
		}
		for _, path := range normalized.Match.Paths {
			if path == "/*" {
				return Binding{}, fmt.Errorf("binding %q: match.paths must not contain /* when scoped-match enforcement is enabled", normalized.Name)
			}
		}
	}
	return normalized, nil
}

func normalizeMatch(m *Match) error {
	if len(m.Schemes) == 0 {
		m.Schemes = []string{"https"}
	}
	if len(m.Methods) == 0 {
		m.Methods = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}
	}
	if len(m.Paths) == 0 {
		m.Paths = []string{"/*"}
	}
	if len(m.Hosts) == 0 {
		return fmt.Errorf("match.hosts cannot be empty")
	}

	for i, scheme := range m.Schemes {
		scheme = strings.ToLower(strings.TrimSpace(scheme))
		if scheme != "https" && scheme != "http" {
			return fmt.Errorf("unsupported scheme %q", scheme)
		}
		m.Schemes[i] = scheme
	}
	if len(m.Ports) > 0 {
		for _, port := range m.Ports {
			if port != 80 && port != 443 {
				return fmt.Errorf("unsupported port %d: only ports 80 and 443 are supported (derived from scheme)", port)
			}
		}
		m.Ports = nil
	}
	for i, host := range m.Hosts {
		normalized, err := normalizeCredentialHost(host)
		if err != nil {
			return err
		}
		m.Hosts[i] = normalized
	}
	for i, method := range m.Methods {
		method = strings.ToUpper(strings.TrimSpace(method))
		if method == "" {
			return fmt.Errorf("method cannot be blank")
		}
		if hasControlChar(method) {
			return fmt.Errorf("method cannot contain control characters")
		}
		m.Methods[i] = method
	}
	for i, path := range m.Paths {
		path = strings.TrimSpace(path)
		if path == "" || !strings.HasPrefix(path, "/") {
			return fmt.Errorf("path pattern must start with /")
		}
		if hasControlChar(path) {
			return fmt.Errorf("path pattern cannot contain control characters")
		}
		m.Paths[i] = path
	}
	dedupeStringsInPlace(&m.Schemes)
	dedupeStringsInPlace(&m.Hosts)
	dedupeStringsInPlace(&m.Methods)
	dedupeStringsInPlace(&m.Paths)
	if m.RequestHeaders != nil && len(m.RequestHeaders) == 0 {
		return fmt.Errorf("match.requestHeaders must not be empty when specified")
	}
	if len(m.RequestHeaders) > 4 {
		return fmt.Errorf("match.requestHeaders must contain between 1 and 4 selectors")
	}
	seenRequestHeaders := make(map[string]struct{}, len(m.RequestHeaders))
	for i := range m.RequestHeaders {
		header := &m.RequestHeaders[i]
		if header.Name == "" || !headerFieldNamePattern.MatchString(header.Name) {
			return fmt.Errorf("match.requestHeaders contains an invalid HTTP field name")
		}
		key := strings.ToLower(header.Name)
		if _, denied := reservedRequestSelectorNames[key]; denied {
			return fmt.Errorf("match.requestHeaders contains a reserved HTTP field name")
		}
		if _, duplicate := seenRequestHeaders[key]; duplicate {
			return fmt.Errorf("match.requestHeaders contains duplicate HTTP field names")
		}
		seenRequestHeaders[key] = struct{}{}
		header.Value = strings.Trim(header.Value, " \t")
		if header.Value == "" {
			return fmt.Errorf("match.requestHeaders selector values cannot be blank")
		}
		if hasControlChar(header.Value) {
			return fmt.Errorf("match.requestHeaders selector values cannot contain control characters")
		}
	}
	return nil
}

func normalizeAuth(a *Auth) error {
	a.Type = strings.TrimSpace(a.Type)
	if a.BodyDigest != "" && (a.Type != "" || a.BodyDigest != "sha256") {
		return fmt.Errorf("bodyDigest must be sha256 and is only supported for typeless exchange auth")
	}
	switch a.Type {
	case "bearer", "basic":
		a.Credential = strings.TrimSpace(a.Credential)
		if a.Credential == "" {
			return fmt.Errorf("%s auth requires credential", a.Type)
		}
		if strings.TrimSpace(a.Name) != "" {
			return fmt.Errorf("%s auth does not accept name", a.Type)
		}
		if len(a.Headers) != 0 {
			return fmt.Errorf("%s auth does not accept headers", a.Type)
		}
	case "apiKey":
		a.Name = canonicalHeaderName(strings.TrimSpace(a.Name))
		if err := validateCredentialHeaderName(a.Name); err != nil {
			return err
		}
		a.Credential = strings.TrimSpace(a.Credential)
		if a.Credential == "" {
			return fmt.Errorf("%s auth requires credential", a.Type)
		}
		if len(a.Headers) != 0 {
			return fmt.Errorf("apiKey auth does not accept headers")
		}
	case "customHeaders":
		if strings.TrimSpace(a.Credential) != "" {
			return fmt.Errorf("customHeaders auth does not accept credential")
		}
		if strings.TrimSpace(a.Name) != "" {
			return fmt.Errorf("customHeaders auth does not accept name")
		}
		if len(a.Headers) == 0 {
			return fmt.Errorf("customHeaders auth requires headers")
		}
		seen := make(map[string]struct{}, len(a.Headers))
		for i := range a.Headers {
			h := &a.Headers[i]
			h.Name = canonicalHeaderName(strings.TrimSpace(h.Name))
			if err := validateCredentialHeaderName(h.Name); err != nil {
				return err
			}
			key := strings.ToLower(h.Name)
			if _, ok := seen[key]; ok {
				return fmt.Errorf("duplicate custom header name %q", h.Name)
			}
			seen[key] = struct{}{}
			h.Credential = strings.TrimSpace(h.Credential)
			if h.Credential == "" {
				return fmt.Errorf("customHeaders entry %q requires credential", h.Name)
			}
		}
	case "passthrough":
		if strings.TrimSpace(a.Credential) != "" {
			return fmt.Errorf("passthrough auth does not accept credential")
		}
		if strings.TrimSpace(a.Name) != "" {
			return fmt.Errorf("passthrough auth does not accept name")
		}
		if len(a.Headers) != 0 {
			return fmt.Errorf("passthrough auth does not accept headers")
		}
	case "":
		// Typeless: the exchange-only reference form; cross-lock enforces
		// the exchange source. Headers resolve per request, never locally.
		a.Credential = strings.TrimSpace(a.Credential)
		if a.Credential == "" {
			return fmt.Errorf("typeless auth requires credential")
		}
		if strings.TrimSpace(a.Name) != "" {
			return fmt.Errorf("typeless auth does not accept name")
		}
		if len(a.Headers) != 0 {
			return fmt.Errorf("typeless auth does not accept headers")
		}
		if len(a.Substitutions) != 0 {
			return fmt.Errorf("typeless auth does not accept substitutions")
		}
		return nil
	default:
		return fmt.Errorf("unsupported auth type %q", a.Type)
	}
	return normalizeSubstitutions(a.Substitutions)
}

func validateCredentialHeaderName(name string) error {
	if name == "" || !headerFieldNamePattern.MatchString(name) {
		return fmt.Errorf("invalid credential header name %q", name)
	}
	if _, denied := reservedHeaderNames[strings.ToLower(name)]; denied {
		return fmt.Errorf("reserved credential header name %q", name)
	}
	return nil
}

func validateBindingCredentialRefs(b Binding, credentials map[string]record) error {
	for _, name := range credentialRefsForAuth(b.Auth) {
		if _, ok := credentials[name]; !ok {
			return fmt.Errorf("binding %q references unknown credential %q", b.Name, name)
		}
	}
	return nil
}

// validateAuthSourceCrossLock pins the exchange reference discipline: static
// auth types and substitutions render locally and reject exchange-sourced
// credentials; the typeless form accepts only exchange-sourced ones.
// passthrough references no auth credential.
func validateAuthSourceCrossLock(b Binding, credentials map[string]record) error {
	for _, name := range authCredentialRefs(b.Auth) {
		rec, ok := credentials[name]
		if !ok {
			continue // unknown references are reported by validateBindingCredentialRefs
		}
		switch b.Auth.Type {
		case "":
			if rec.SourceType != "exchange" {
				return fmt.Errorf("binding %q typeless auth requires an exchange credential, but %q is %s-sourced", b.Name, name, rec.SourceType)
			}
		case "passthrough":
		default:
			if rec.SourceType == "exchange" {
				return fmt.Errorf("binding %q %s auth cannot reference the exchange credential %q; only the typeless auth form may use exchange credentials", b.Name, b.Auth.Type, name)
			}
		}
	}
	for _, name := range substitutionCredentialRefs(b.Auth) {
		rec, ok := credentials[name]
		if !ok {
			continue
		}
		if rec.SourceType == "exchange" {
			return fmt.Errorf("binding %q substitution cannot reference the exchange credential %q; substitutions render locally and only inline credentials support that", b.Name, name)
		}
	}
	return nil
}

func credentialRefsForAuth(auth Auth) []string {
	return append(authCredentialRefs(auth), substitutionCredentialRefs(auth)...)
}

func authCredentialRefs(auth Auth) []string {
	var out []string
	switch auth.Type {
	case "customHeaders":
		for _, h := range auth.Headers {
			out = append(out, h.Credential)
		}
	case "passthrough":
	default:
		if auth.Credential != "" {
			out = append(out, auth.Credential)
		}
	}
	return out
}

func substitutionCredentialRefs(auth Auth) []string {
	var out []string
	for _, substitution := range auth.Substitutions {
		out = append(out, substitution.Credential)
	}
	return out
}

func resolveCredentialValue(ctx context.Context, name string, credentials map[string]record) (string, error) {
	c, ok := credentials[name]
	if !ok {
		return "", fmt.Errorf("unknown credential %q", name)
	}
	return c.Source.Resolve(ctx)
}

func renderInjectionHeaders(ctx context.Context, auth Auth, credentials map[string]record) ([]InjectionHeader, []string, error) {
	var headers []InjectionHeader
	var redactions []string
	switch auth.Type {
	case "bearer":
		value, err := resolveCredentialValue(ctx, auth.Credential, credentials)
		if err != nil {
			return nil, nil, err
		}
		rendered := "Bearer " + value
		if !httpguts.ValidHeaderFieldValue(rendered) {
			return nil, nil, fmt.Errorf("bearer credential contains invalid HTTP header characters")
		}
		headers = append(headers, InjectionHeader{Name: "Authorization", Value: rendered})
		redactions = append(redactions, substitutionRedactionVariants(value)...)
		redactions = append(redactions, substitutionRedactionVariants(rendered)...)
	case "basic":
		value, err := resolveCredentialValue(ctx, auth.Credential, credentials)
		if err != nil {
			return nil, nil, err
		}
		rendered := "Basic " + value
		if !httpguts.ValidHeaderFieldValue(rendered) {
			return nil, nil, fmt.Errorf("basic credential contains invalid HTTP header characters")
		}
		headers = append(headers, InjectionHeader{Name: "Authorization", Value: rendered})
		redactions = append(redactions, substitutionRedactionVariants(value)...)
		redactions = append(redactions, substitutionRedactionVariants(rendered)...)
	case "apiKey":
		value, err := resolveCredentialValue(ctx, auth.Credential, credentials)
		if err != nil {
			return nil, nil, err
		}
		if !httpguts.ValidHeaderFieldValue(value) {
			return nil, nil, fmt.Errorf("apiKey credential contains invalid HTTP header characters")
		}
		headers = append(headers, InjectionHeader{Name: auth.Name, Value: value})
		redactions = append(redactions, substitutionRedactionVariants(value)...)
	case "customHeaders":
		for _, h := range auth.Headers {
			value, err := resolveCredentialValue(ctx, h.Credential, credentials)
			if err != nil {
				return nil, nil, err
			}
			if !httpguts.ValidHeaderFieldValue(value) {
				return nil, nil, fmt.Errorf("custom header %q credential contains invalid HTTP header characters", h.Name)
			}
			headers = append(headers, InjectionHeader{Name: h.Name, Value: value})
			redactions = append(redactions, substitutionRedactionVariants(value)...)
		}
	case "passthrough":
	case "":
		// Typeless bindings render as snapshot markers only; this branch is
		// defensive — renderActiveSnapshot never routes them here.
		return nil, nil, fmt.Errorf("typeless exchange auth cannot be rendered as static injection headers")
	default:
		return nil, nil, fmt.Errorf("unsupported auth type %q", auth.Type)
	}
	return headers, redactions, nil
}

func renderSubstitutions(ctx context.Context, auth Auth, credentials map[string]record) ([]InjectionSubstitution, []string, error) {
	substitutions := make([]InjectionSubstitution, 0, len(auth.Substitutions))
	redactions := make([]string, 0, len(auth.Substitutions)*6)
	for _, substitution := range auth.Substitutions {
		value, err := resolveCredentialValue(ctx, substitution.Credential, credentials)
		if err != nil {
			return nil, nil, err
		}
		substitutions = append(substitutions, InjectionSubstitution{
			Placeholder: substitution.Placeholder,
			Value:       value,
			In:          append([]string(nil), substitution.In...),
		})
		redactions = append(redactions, substitution.Placeholder)
		redactions = append(redactions, substitutionRedactionVariants(value)...)
	}
	return substitutions, redactions, nil
}

func substitutionRedactionVariants(value string) []string {
	urlEncoded := strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
	formEncoded := url.QueryEscape(value)
	jsonEncoded := value
	if data, err := json.Marshal(value); err == nil && len(data) >= 2 {
		jsonEncoded = string(data[1 : len(data)-1])
	}
	return []string{
		value,
		urlEncoded,
		lowercasePercentEscapes(urlEncoded),
		formEncoded,
		lowercasePercentEscapes(formEncoded),
		jsonEncoded,
		jsonASCIIEncodedStringContent(value),
	}
}

func lowercasePercentEscapes(value string) string {
	var b strings.Builder
	changed := false
	for i := 0; i < len(value); i++ {
		if value[i] == '%' && i+2 < len(value) && isHexDigit(value[i+1]) && isHexDigit(value[i+2]) {
			b.WriteByte('%')
			b.WriteByte(lowerHexByte(value[i+1]))
			b.WriteByte(lowerHexByte(value[i+2]))
			i += 2
			changed = true
			continue
		}
		b.WriteByte(value[i])
	}
	if !changed {
		return value
	}
	return b.String()
}

func isHexDigit(b byte) bool {
	return ('0' <= b && b <= '9') || ('a' <= b && b <= 'f') || ('A' <= b && b <= 'F')
}

func lowerHexByte(b byte) byte {
	if 'A' <= b && b <= 'F' {
		return b + ('a' - 'A')
	}
	return b
}

func jsonASCIIEncodedStringContent(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			switch {
			case r < 0x20:
				fmt.Fprintf(&b, `\u%04x`, r)
			case r < 0x80:
				b.WriteRune(r)
			case r <= 0xffff:
				fmt.Fprintf(&b, `\u%04x`, r)
			default:
				v := r - 0x10000
				high := 0xd800 + (v >> 10)
				low := 0xdc00 + (v & 0x3ff)
				fmt.Fprintf(&b, `\u%04x\u%04x`, high, low)
			}
		}
	}
	return b.String()
}

func sanitizeAuth(auth Auth) AuthMetadata {
	meta := AuthMetadata{Type: auth.Type}
	switch auth.Type {
	case "apiKey":
		meta.Name = auth.Name
	case "":
		meta.Credential = auth.Credential
		meta.BodyDigest = auth.BodyDigest
	}
	return meta
}

func normalizeSubstitutions(substitutions []Substitution) error {
	allowed := map[string]struct{}{
		"path":   {},
		"query":  {},
		"header": {},
		"body":   {},
	}
	seenPairs := make(map[[2]string]int)
	for i := range substitutions {
		substitution := &substitutions[i]
		substitution.Credential = strings.TrimSpace(substitution.Credential)
		if substitution.Credential == "" {
			return fmt.Errorf("substitution %d requires credential", i)
		}
		if strings.TrimSpace(substitution.Placeholder) == "" {
			return fmt.Errorf("substitution %d requires placeholder", i)
		}
		if len(substitution.In) == 0 {
			return fmt.Errorf("substitution %d requires at least one target surface", i)
		}
		seen := make(map[string]struct{}, len(substitution.In))
		normalized := make([]string, 0, len(substitution.In))
		for _, surface := range substitution.In {
			surface = strings.ToLower(strings.TrimSpace(surface))
			if _, ok := allowed[surface]; !ok {
				return fmt.Errorf("substitution %d has unsupported target surface %q", i, surface)
			}
			if _, duplicate := seen[surface]; duplicate {
				continue
			}
			seen[surface] = struct{}{}
			pair := [2]string{substitution.Placeholder, surface}
			if previous, duplicate := seenPairs[pair]; duplicate {
				return fmt.Errorf("substitution %d duplicates placeholder %q on %s surface from substitution %d", i, substitution.Placeholder, surface, previous)
			}
			seenPairs[pair] = i
			normalized = append(normalized, surface)
		}
		substitution.In = normalized
	}
	return nil
}

func (v *Store) applyCredentialMutations(credentials map[string]record, mutations *CredentialMutationSet, revision int64) error {
	if mutations == nil {
		return nil
	}
	mentioned := make(map[string]struct{})
	for _, name := range mutations.Delete {
		name = strings.TrimSpace(name)
		if name == "" {
			return fmt.Errorf("credential delete name cannot be blank")
		}
		if _, duplicate := mentioned[name]; duplicate {
			return fmt.Errorf("credential %q mentioned by multiple operations", name)
		}
		mentioned[name] = struct{}{}
		if _, ok := credentials[name]; !ok {
			return fmt.Errorf("credential %q does not exist", name)
		}
		delete(credentials, name)
	}
	for _, raw := range mutations.Replace {
		rec, err := v.normalizeCredential(raw, revision)
		if err != nil {
			return err
		}
		if _, duplicate := mentioned[rec.Name]; duplicate {
			return fmt.Errorf("credential %q mentioned by multiple operations", rec.Name)
		}
		mentioned[rec.Name] = struct{}{}
		if _, ok := credentials[rec.Name]; !ok {
			return fmt.Errorf("credential %q does not exist", rec.Name)
		}
		credentials[rec.Name] = rec
	}
	addSeen := make(map[string]struct{})
	for _, raw := range mutations.Add {
		rec, err := v.normalizeCredential(raw, revision)
		if err != nil {
			return err
		}
		if _, duplicate := mentioned[rec.Name]; duplicate {
			return fmt.Errorf("credential %q mentioned by multiple operations", rec.Name)
		}
		if _, duplicate := addSeen[rec.Name]; duplicate {
			return fmt.Errorf("duplicate credential add name %q", rec.Name)
		}
		addSeen[rec.Name] = struct{}{}
		if _, ok := credentials[rec.Name]; ok {
			return fmt.Errorf("credential %q already exists", rec.Name)
		}
		credentials[rec.Name] = rec
	}
	return nil
}

func (v *Store) applyBindingMutations(bindings map[string]Binding, mutations *BindingMutationSet) error {
	if mutations == nil {
		return nil
	}
	mentioned := make(map[string]struct{})
	for _, name := range mutations.Delete {
		name = strings.TrimSpace(name)
		if name == "" {
			return fmt.Errorf("binding delete name cannot be blank")
		}
		if _, duplicate := mentioned[name]; duplicate {
			return fmt.Errorf("binding %q mentioned by multiple operations", name)
		}
		mentioned[name] = struct{}{}
		if _, ok := bindings[name]; !ok {
			return fmt.Errorf("binding %q does not exist", name)
		}
		delete(bindings, name)
	}
	for _, raw := range mutations.Replace {
		b, err := v.normalizeBinding(raw)
		if err != nil {
			return err
		}
		if _, duplicate := mentioned[b.Name]; duplicate {
			return fmt.Errorf("binding %q mentioned by multiple operations", b.Name)
		}
		mentioned[b.Name] = struct{}{}
		if _, ok := bindings[b.Name]; !ok {
			return fmt.Errorf("binding %q does not exist", b.Name)
		}
		bindings[b.Name] = b
	}
	addSeen := make(map[string]struct{})
	for _, raw := range mutations.Add {
		b, err := v.normalizeBinding(raw)
		if err != nil {
			return err
		}
		if _, duplicate := mentioned[b.Name]; duplicate {
			return fmt.Errorf("binding %q mentioned by multiple operations", b.Name)
		}
		if _, duplicate := addSeen[b.Name]; duplicate {
			return fmt.Errorf("duplicate binding add name %q", b.Name)
		}
		addSeen[b.Name] = struct{}{}
		if _, ok := bindings[b.Name]; ok {
			return fmt.Errorf("binding %q already exists", b.Name)
		}
		bindings[b.Name] = b
	}
	return nil
}

func cloneCredentialRecords(in map[string]record) map[string]record {
	out := make(map[string]record, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneCredentialBindings(in map[string]Binding) map[string]Binding {
	out := make(map[string]Binding, len(in))
	for k, v := range in {
		out[k] = cloneBinding(v)
	}
	return out
}

var credentialHostIDNALookup = idna.New(idna.MapForLookup(), idna.Transitional(false), idna.BidiRule())

func containsASCIIFold(s, needleLower string) bool {
	if len(s) < len(needleLower) {
		return false
	}
	for i := 0; i <= len(s)-len(needleLower); i++ {
		matched := true
		for j := 0; j < len(needleLower); j++ {
			ch := s[i+j]
			if ch >= 'A' && ch <= 'Z' {
				ch += 'a' - 'A'
			}
			if ch != needleLower[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func normalizeCredentialHost(rawHost string) (string, error) {
	host := strings.TrimSpace(rawHost)
	if host == "" {
		return "", fmt.Errorf("host cannot be blank")
	}
	if strings.Contains(host, "://") || strings.Contains(host, "/") {
		return "", fmt.Errorf("host %q must not include scheme or path", host)
	}
	hasUnicode := false
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			hasUnicode = true
			break
		}
	}
	if hasUnicode {
		host = strings.NewReplacer("\u3002", ".", "\uff0e", ".", "\uff61", ".").Replace(host)
	}
	// Preserve UTF-8 case until UTS #46 ToASCII runs so characters whose UTS #46
	// mapping differs from Go's strings.ToLower (e.g. U+0130 'İ', U+1E9E 'ẞ')
	// canonicalize identically to pkg/policy.
	host = strings.TrimSuffix(host, ".")
	if host == "" || strings.HasSuffix(host, ".") {
		return "", fmt.Errorf("credential binding host %q must be an FQDN", rawHost)
	}
	if strings.HasPrefix(host, "*.") {
		suffix := strings.TrimPrefix(host, "*.")
		if suffix == "" || strings.Contains(suffix, "*") {
			return "", fmt.Errorf("invalid wildcard host %q", host)
		}
		if _, err := netip.ParseAddr(suffix); err == nil {
			return "", fmt.Errorf("wildcard host %q cannot target an IP address", host)
		}
		if hasUnicode || containsASCIIFold(suffix, "xn--") {
			ascii, err := credentialHostIDNALookup.ToASCII(suffix)
			if err != nil {
				return "", fmt.Errorf("invalid wildcard host %q", rawHost)
			}
			suffix = strings.ToLower(strings.TrimSuffix(ascii, "."))
		} else {
			suffix = strings.ToLower(suffix)
		}
		if !isValidCredentialFQDN(suffix) {
			return "", fmt.Errorf("invalid wildcard host %q", rawHost)
		}
		return "*." + suffix, nil
	}
	if strings.Contains(host, "*") {
		return "", fmt.Errorf("invalid wildcard host %q", host)
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return "", fmt.Errorf("credential binding host %q must be an FQDN, not an IP address", host)
	}
	if hasUnicode || containsASCIIFold(host, "xn--") {
		ascii, err := credentialHostIDNALookup.ToASCII(host)
		if err != nil {
			return "", fmt.Errorf("credential binding host %q must be an FQDN", rawHost)
		}
		host = strings.ToLower(strings.TrimSuffix(ascii, "."))
	} else {
		host = strings.ToLower(host)
	}
	if !isValidCredentialFQDN(host) {
		return "", fmt.Errorf("credential binding host %q must be an FQDN", rawHost)
	}
	return host, nil
}

func normalizeWireCredentialHost(rawHost string) (string, error) {
	for i := 0; i < len(rawHost); i++ {
		if rawHost[i] >= 0x80 {
			return "", fmt.Errorf("wire host %q must be ASCII", rawHost)
		}
	}
	return normalizeCredentialHost(rawHost)
}

func isValidCredentialFQDN(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !hostnameLabelPattern.MatchString(label) {
			return false
		}
	}
	return true
}

func explicitAllowCoversHost(pol *policy.NetworkPolicy, host string) bool {
	if pol == nil {
		return false
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" {
		return false
	}
	if strings.HasPrefix(host, "*.") {
		return pol.Evaluate("probe."+strings.TrimPrefix(host, "*.")) == policy.ActionAllow
	}
	return pol.Evaluate(host) == policy.ActionAllow
}

type cachedIgnoreHosts struct {
	mu       sync.Mutex
	path     string
	info     os.FileInfo
	compiled []*regexp.Regexp
}

var ignoreHostsCache cachedIgnoreHosts

func compiledIgnoreHosts(path string) []*regexp.Regexp {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	ignoreHostsCache.mu.Lock()
	defer ignoreHostsCache.mu.Unlock()
	if ignoreHostsCache.path == path && sameFileSnapshot(ignoreHostsCache.info, info) {
		return ignoreHostsCache.compiled
	}
	patterns, err := parseMitmproxyIgnoreHosts(readMitmproxyConfig(path))
	if err != nil {
		log.Warnf("credential vault: cannot decode mitmproxy config %s as YAML (%v); reading ignore_hosts line by line instead", path, err)
	}
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, part := range patterns {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if re, err := regexp.Compile(part); err == nil {
			compiled = append(compiled, re)
		}
	}
	ignoreHostsCache.path = path
	ignoreHostsCache.info = info
	ignoreHostsCache.compiled = compiled
	return compiled
}

func bindingHostMatchesIgnoreHosts(host string) bool {
	compiled := compiledIgnoreHosts(mitmproxyConfigPath)
	if len(compiled) == 0 {
		return false
	}
	candidates := []string{host}
	if strings.HasPrefix(host, "*.") {
		candidates = append(candidates, "probe."+strings.TrimPrefix(host, "*."))
	}
	for _, re := range compiled {
		for _, candidate := range candidates {
			if re.MatchString(candidate) {
				return true
			}
		}
	}
	return false
}

func readMitmproxyConfig(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Warnf("credential vault: cannot read mitmproxy config %s (%v); ignore_hosts check skipped", path, err)
		}
		return ""
	}
	return string(data)
}

// yamlVersionDirective matches a %YAML 1.x directive. yaml.v3 only accepts
// "%YAML 1.1" and rejects others such as "%YAML 1.2", so it is rewritten.
var yamlVersionDirective = regexp.MustCompile(`(?m)^%YAML[ \t]+1\.[0-9]+[ \t]*$`)

// parseMitmproxyIgnoreHosts reads ignore_hosts with a YAML decoder, as
// mitmproxy does, so quoting, escapes and trailing comments match what
// mitmproxy itself sees. If the document cannot be decoded (for example a
// duplicate key, which yaml.v3 rejects), it returns the decode error together
// with the entries found by a line scan, so the ignore_hosts check does not
// silently turn off.
func parseMitmproxyIgnoreHosts(config string) ([]string, error) {
	var options struct {
		IgnoreHosts any `yaml:"ignore_hosts"`
	}
	doc := yamlVersionDirective.ReplaceAllString(config, "%YAML 1.1")
	if err := yaml.Unmarshal([]byte(doc), &options); err != nil {
		return scanMitmproxyIgnoreHosts(config), err
	}
	switch hosts := options.IgnoreHosts.(type) {
	case string:
		return []string{hosts}, nil
	case []any:
		var out []string
		for _, item := range hosts {
			s, ok := item.(string)
			if !ok {
				log.Debugf("credential vault: skipping non-string mitmproxy ignore_hosts entry %v", item)
				continue
			}
			if s != "" {
				out = append(out, s)
			}
		}
		return out, nil
	}
	return nil, nil
}

// scanMitmproxyIgnoreHosts is the line-based fallback for configs the YAML
// decoder rejects. It collects entries from every ignore_hosts key, so a
// duplicated key errs towards rejecting more bindings, not fewer.
func scanMitmproxyIgnoreHosts(config string) []string {
	lines := strings.Split(config, "\n")
	var out []string
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, value, ok := strings.Cut(trimmed, ":")
		if !ok || strings.TrimSpace(key) != "ignore_hosts" {
			continue
		}
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, scanMitmproxyInlineList(value)...)
			continue
		}
		for _, itemLine := range lines[i+1:] {
			itemTrimmed := strings.TrimSpace(itemLine)
			if itemTrimmed == "" || strings.HasPrefix(itemTrimmed, "#") {
				continue
			}
			if !strings.HasPrefix(itemLine, " ") && !strings.HasPrefix(itemLine, "\t") {
				break
			}
			if !strings.HasPrefix(itemTrimmed, "-") {
				continue
			}
			item := strings.TrimSpace(strings.TrimPrefix(itemTrimmed, "-"))
			if item != "" {
				out = append(out, trimYAMLScalar(item))
			}
		}
	}
	return out
}

func scanMitmproxyInlineList(value string) []string {
	value = strings.TrimSpace(value)
	if value == "" || value == "[]" {
		return nil
	}
	if !strings.HasPrefix(value, "[") || !strings.HasSuffix(value, "]") {
		return []string{trimYAMLScalar(value)}
	}
	value = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(value, "["), "]"))
	if value == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, trimYAMLScalar(part))
		}
	}
	return out
}

func trimYAMLScalar(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 {
		if (value[0] == '\'' && value[len(value)-1] == '\'') || (value[0] == '"' && value[len(value)-1] == '"') {
			return value[1 : len(value)-1]
		}
	}
	return value
}

func validateBindingAmbiguity(bindings map[string]Binding) error {
	list := make([]Binding, 0, len(bindings))
	for _, b := range bindings {
		list = append(list, b)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	for i := 0; i < len(list); i++ {
		for j := i + 1; j < len(list); j++ {
			if err := bindingPairConflict(list[i], list[j]); err != nil {
				return err
			}
		}
	}
	return nil
}

func bindingPairConflict(a, b Binding) error {
	if !bindingsMatchOverlap(a.Match, b.Match) {
		return nil
	}
	// Multiple matching bindings compose additively when their injected
	// headers and substitution surfaces are disjoint. Static overlaps fail
	// closed here; dynamic exchange header collisions are enforced per request
	// in the egress addon.
	aHeaders := bindingStaticHeaders(a.Auth)
	bHeaders := bindingStaticHeaders(b.Auth)
	headerKeys := make([]string, 0, len(aHeaders))
	for key := range aHeaders {
		headerKeys = append(headerKeys, key)
	}
	sort.Strings(headerKeys)
	for _, key := range headerKeys {
		if _, conflict := bHeaders[key]; conflict {
			return fmt.Errorf("bindings %q and %q can match the same request and both inject header %q", a.Name, b.Name, aHeaders[key])
		}
	}

	aSurfaces := bindingSubstitutionSurfaces(a.Auth)
	bSurfaces := bindingSubstitutionSurfaces(b.Auth)
	if _, bHasBodySub := bSurfaces["body"]; a.Auth.Type == "" && a.Auth.BodyDigest == "sha256" && bHasBodySub {
		return fmt.Errorf("bindings %q and %q can match the same request and combine bodyDigest exchange auth with body substitution", a.Name, b.Name)
	}
	if _, aHasBodySub := aSurfaces["body"]; b.Auth.Type == "" && b.Auth.BodyDigest == "sha256" && aHasBodySub {
		return fmt.Errorf("bindings %q and %q can match the same request and combine bodyDigest exchange auth with body substitution", a.Name, b.Name)
	}
	surfaceKeys := make([]string, 0, len(aSurfaces))
	for surface := range aSurfaces {
		surfaceKeys = append(surfaceKeys, surface)
	}
	sort.Strings(surfaceKeys)
	for _, surface := range surfaceKeys {
		if _, conflict := bSurfaces[surface]; conflict {
			return fmt.Errorf("bindings %q and %q can match the same request and both substitute on surface %q", a.Name, b.Name, surface)
		}
	}
	return nil
}

func bindingStaticHeaders(auth Auth) map[string]string {
	headers := make(map[string]string)
	switch auth.Type {
	case "bearer", "basic":
		headers["authorization"] = "Authorization"
	case "apiKey":
		if auth.Name != "" {
			headers[strings.ToLower(auth.Name)] = auth.Name
		}
	case "customHeaders":
		for _, h := range auth.Headers {
			if h.Name != "" {
				headers[strings.ToLower(h.Name)] = h.Name
			}
		}
	}
	return headers
}

func bindingSubstitutionSurfaces(auth Auth) map[string]struct{} {
	surfaces := make(map[string]struct{})
	for _, sub := range auth.Substitutions {
		for _, surface := range sub.In {
			surfaces[strings.ToLower(surface)] = struct{}{}
		}
	}
	return surfaces
}

func bindingsMatchOverlap(a, b Match) bool {
	if !stringSlicesOverlap(a.Schemes, b.Schemes) ||
		!stringSlicesOverlap(a.Methods, b.Methods) ||
		!pathPatternsOverlap(a.Paths, b.Paths) ||
		!requestHeaderSelectorsOverlap(a.RequestHeaders, b.RequestHeaders) {
		return false
	}
	return hostSetsOverlap(a.Hosts, b.Hosts)
}

// requestHeaderSelectorsOverlap reports whether a single request could satisfy
// both selector lists. Two predicates on the same field name with different
// canonical values are mutually exclusive; every other combination overlaps.
func requestHeaderSelectorsOverlap(a, b []RequestHeaderSelector) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	for _, left := range a {
		for _, right := range b {
			if strings.EqualFold(left.Name, right.Name) && left.Value != right.Value {
				return false
			}
		}
	}
	return true
}

func hostSetsOverlap(aHosts, bHosts []string) bool {
	for _, a := range aHosts {
		for _, b := range bHosts {
			if hostPatternsOverlap(a, b) {
				return true
			}
		}
	}
	return false
}

func hostPatternsOverlap(a, b string) bool {
	aWild := strings.HasPrefix(a, "*.")
	bWild := strings.HasPrefix(b, "*.")
	switch {
	case !aWild && !bWild:
		return a == b
	case aWild && bWild:
		return wildcardHostsOverlap(a, b)
	case aWild:
		return strings.HasSuffix(b, a[1:])
	default:
		return strings.HasSuffix(a, b[1:])
	}
}

func wildcardHostsOverlap(a, b string) bool {
	aSuffix := strings.TrimPrefix(a, "*.")
	bSuffix := strings.TrimPrefix(b, "*.")
	return aSuffix == bSuffix || strings.HasSuffix(aSuffix, "."+bSuffix) || strings.HasSuffix(bSuffix, "."+aSuffix)
}

func pathPatternsOverlap(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if pathPatternOverlaps(x, y) {
				return true
			}
		}
	}
	return false
}

func pathPatternOverlaps(a, b string) bool {
	if a == b {
		return true
	}
	if strings.HasSuffix(a, "*") {
		if strings.HasPrefix(b, strings.TrimSuffix(a, "*")) {
			return true
		}
	}
	if strings.HasSuffix(b, "*") {
		if strings.HasPrefix(a, strings.TrimSuffix(b, "*")) {
			return true
		}
	}
	return false
}

func stringSlicesOverlap(a, b []string) bool {
	set := make(map[string]struct{}, len(a))
	for _, x := range a {
		set[x] = struct{}{}
	}
	for _, y := range b {
		if _, ok := set[y]; ok {
			return true
		}
	}
	return false
}

func canonicalHeaderName(name string) string {
	return http.CanonicalHeaderKey(name)
}

func dedupeStringsInPlace(values *[]string) {
	seen := make(map[string]struct{}, len(*values))
	out := (*values)[:0]
	for _, value := range *values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	*values = out
}

func ReadJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, maxCredentialVaultBodyBytes+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > maxCredentialVaultBodyBytes {
		return fmt.Errorf("request body exceeds %d bytes", maxCredentialVaultBodyBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("unexpected trailing JSON data")
	}
	return nil
}

func WriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, ErrExists):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, ErrRevisionConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}
