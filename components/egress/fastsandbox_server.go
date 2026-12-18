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

// The control-plane listener binds Pod-netns loopback, unreachable from sandbox network namespaces.
// Binding input seeds policy; persisted relay mutations supersede it on replay.
package main

import (
	"context"
	"fmt"
	"hash/crc32"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/iptables"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/mitmproxy"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/alibaba/opensandbox/internal/safego"
)

// fastSandboxNftApplier is the per-subject nft surface used by the fast-sandbox control plane
// (implemented by fastsandboxnft.Applier; narrowed here for testability).
type fastSandboxNftApplier interface {
	ApplyDenyFirst(ctx context.Context, s subject.Subject, att actionhandler.NetworkAttachment) error
	ApplyPolicy(ctx context.Context, s subject.Subject, pol *policy.NetworkPolicy) error
	ApplyAlwaysRulesReload(ctx context.Context, portFloor []policy.PortRange, pols map[subject.Subject]*policy.NetworkPolicy) error
	Remove(ctx context.Context, s subject.Subject) error
}

// fastSandboxNftBatchApplier is an optional extension implemented by
// fastsandboxnft.Applier that appends auxiliary nft statements (e.g. O(1) MITM
// set/map element updates) into the ApplyDenyFirst atomic batch.
type fastSandboxNftBatchApplier interface {
	ApplyDenyFirstWithExtra(ctx context.Context, s subject.Subject, att actionhandler.NetworkAttachment, extraScript string) error
}

// alwaysRuleReloadLoader stages the operator always-rule files with an apply
// veto: a failed apply keeps the previous rules published and the candidate
// retried next tick (policy.AlwaysRuleLoader's contract). Narrowed from
// policy.AlwaysRuleLoader for testability.
type alwaysRuleReloadLoader interface {
	CurrentRules() (deny, allow []policy.EgressRule)
	SetCurrentRules(deny, allow []policy.EgressRule)
	RefreshIfDueWithApply(now time.Time, apply func(deny, allow []policy.EgressRule) error) (deny, allow []policy.EgressRule, changed bool, err error)
}

// fastSandboxPolicyServer is the multi-subject control plane. OnRegistered
// installs deny-first enforcement (nft + gateway DNS redirect + MITM
// interception) under the registry lock.
type fastSandboxPolicyServer struct {
	ctx context.Context
	reg *subject.MemoryRegistry
	nft fastSandboxNftApplier

	// actionGate serializes registry writers without making cancellation wait
	// for a mutex holder. Vault transactions use mu, never this gate.
	actionGate chan struct{}

	// Never acquire mu while holding a registry lock (including callbacks).
	// Registry lookups also stay outside mu so kernel I/O cannot pin mu.
	// Pre-read identities are validated against subjFence under mu.
	mu      sync.RWMutex
	rebinds map[subject.Subject]*subjectRebind
	// Keep pending policy outside the registry so DNS denies until data-plane-ready activates it.
	pendingPolicies map[subject.Subject]*policy.NetworkPolicy
	vaults          map[subject.Subject]vaultEntry
	// subjAtt records the latest validated registration attempt, including
	// failed enforcement, for same-fence comparison and old-IP cleanup.
	subjAtt map[subject.Subject]actionhandler.NetworkAttachment
	// subjSandbox mirrors the SET_BINDING SandboxRef.Name (wire sandboxId,
	// D11); the resolve path puts it on the resolver wire. Refreshed and
	// purged with subjAtt.
	subjSandbox map[subject.Subject]string
	// Mirror the registered fence under mu to reject pre-reads made stale by rebinds without nesting registry locks.
	subjFence map[subject.Subject]subject.Fencing
	// Set once during attach, then read-only; nil outside experimental subject mode.
	subjectDrain *fastSandboxSubjectDrain

	// vaultFiles owns the per-subject vault files; nil keeps the vault
	// memory-only (the default, and the sidecar posture).
	vaultFiles *vaultPersistence
	// vaultRecovery is the sticky recovery latch: non-nil freezes vault
	// writes until the process restarts (first reason wins; reads are
	// lock-free so healthz never contends).
	vaultRecovery atomic.Pointer[vaultRecoveryState]

	// Revision/fence/persistence metadata only; policy bodies live in the registry or pendingPolicies.
	policies map[subject.Subject]*policyEntry
	// policyFiles owns the per-subject policy files. Always non-nil in the
	// fast-sandbox profile (startup fails without it); nil only in unit
	// tests that assemble the server directly.
	policyFiles *policyPersistence
	// policyRecovery is the policy persistence recovery latch (same
	// mechanics as vaultRecovery).
	policyRecovery atomic.Pointer[policyRecoveryState]
	// policyCommitMu is the table-wide overlay fence: applyAlwaysOverlay takes
	// the write lock, while single-subject transactions take RLock() paired
	// with their subjectCommitLocks stripe so unrelated subjects run in parallel.
	policyCommitMu     sync.RWMutex
	subjectCommitLocks [256]sync.RWMutex

	// Under gwMu, publish gateway ownership only after nft replacement succeeds so failed cleanup stays retryable.
	// appliedGateways caches the last gateway set committed to the kernel; nil means unknown/ambiguous
	// (startup or after a failed apply) and forces a full reconcile.
	gwMu             sync.Mutex
	gatewayDNSRefs   map[subject.Subject]netip.Addr
	appliedGateways  map[netip.Addr]struct{}
	dnsRedirectApply func(ctx context.Context, gateways []netip.Addr, port int) error

	// Under mitmMu, track per-subject MITM entries; nil mitmInstall disables interception.
	// When mitmIncremental is true (wired via SetMitm), OnRegistered folds O(1) set/map
	// element updates into ApplyDenyFirst's nft batch and unload uses O(1) delete element.
	mitmMu                 sync.Mutex
	mitmEntries            map[subject.Subject]iptables.MitmRedirectEntry
	mitmInstall            func(entries []iptables.MitmRedirectEntry) error
	mitmRemove             func() error
	mitmDeleteEntry        func(entry iptables.MitmRedirectEntry) error
	mitmGate               *mitmproxy.HealthGate // nil when MITM disabled
	mitmPort               int
	mitmDports             []int
	mitmIncremental        bool
	mitmTableReady         bool
	mitmConfigured         bool
	vaultInterceptionIssue string

	// alwaysLoader polls the operator always-rule files; nil disables the
	// reload job. Wired by SetAlwaysRuleLoader at profile assembly.
	alwaysLoader alwaysRuleReloadLoader

	maxEgressRules int // 0 = unlimited; cap len(Egress) for relay PUT/PATCH

	// instanceID identifies this Handler process incarnation; a changed value
	// makes the Fastlet invalidate Binding readiness and replay SET_BINDING
	// followed by the reached Hooks (restart recovery).
	instanceID string
	// actionsAPIVersion is one protocol for the whole shared Fastlet domain.
	// V2 is explicit and default-off; in that mode v1 action and relay routes
	// are not mounted, so older senders fail closed.
	actionsAPIVersion string
	actionOwners      map[subject.Subject]actionhandler.Owner
	actionOwnerLocks  [256]sync.RWMutex
	// ownerUnconfirmed holds subjects whose last owner write returned an
	// uncertain outcome (e.g. FileUnknown after rename). Their visible owner
	// image may not be durable; see readOwnerRecord.
	ownerUnconfirmed sync.Map

	retiredOwnerMu     sync.Mutex
	retiredOwners      map[subject.Subject]time.Time
	retiredOwnerSeed   bool
	retiredOwnerWake   chan struct{}
	retiredOwnerTTL    time.Duration
	retiredOwnerMinAge time.Duration
	maxRetiredOwners   int
}

func newFastSandboxPolicyServer(ctx context.Context, reg *subject.MemoryRegistry, nft fastSandboxNftApplier) *fastSandboxPolicyServer {
	return &fastSandboxPolicyServer{
		ctx:                ctx,
		reg:                reg,
		nft:                nft,
		actionGate:         make(chan struct{}, 1),
		rebinds:            make(map[subject.Subject]*subjectRebind),
		vaults:             make(map[subject.Subject]vaultEntry),
		pendingPolicies:    make(map[subject.Subject]*policy.NetworkPolicy),
		policies:           make(map[subject.Subject]*policyEntry),
		subjAtt:            make(map[subject.Subject]actionhandler.NetworkAttachment),
		subjSandbox:        make(map[subject.Subject]string),
		subjFence:          make(map[subject.Subject]subject.Fencing),
		gatewayDNSRefs:     make(map[subject.Subject]netip.Addr),
		dnsRedirectApply:   iptables.ReplaceGatewayDNSRedirects,
		mitmEntries:        make(map[subject.Subject]iptables.MitmRedirectEntry),
		maxEgressRules:     maxEgressRulesFromEnv(),
		instanceID:         newHandlerInstanceID(),
		actionsAPIVersion:  constants.ActionsAPIVersion,
		actionOwners:       make(map[subject.Subject]actionhandler.Owner),
		retiredOwners:      make(map[subject.Subject]time.Time),
		retiredOwnerWake:   make(chan struct{}, 1),
		retiredOwnerTTL:    defaultRetiredOwnerTTL,
		retiredOwnerMinAge: defaultRetiredOwnerMinAge,
		maxRetiredOwners:   defaultMaxRetiredOwners,
	}
}

func (s *fastSandboxPolicyServer) SetActionsAPIVersion(version string) {
	s.actionsAPIVersion = version
}

func (s *fastSandboxPolicyServer) ownerLock(subj subject.Subject) *sync.RWMutex {
	// Subject names are caller-provided identifiers. A bounded stripe set
	// prevents requests for arbitrary subjects from growing a lock map forever;
	// hash collisions only serialize otherwise independent subjects.
	return &s.actionOwnerLocks[crc32.ChecksumIEEE([]byte(subj))%uint32(len(s.actionOwnerLocks))]
}

func (s *fastSandboxPolicyServer) subjectCommitStripe(subj subject.Subject) uint32 {
	return crc32.ChecksumIEEE([]byte(subj)) % uint32(len(s.subjectCommitLocks))
}

func (s *fastSandboxPolicyServer) subjectCommitLock(subj subject.Subject) *sync.RWMutex {
	return &s.subjectCommitLocks[s.subjectCommitStripe(subj)]
}

// lockSubjectCommit acquires the global overlay read lock and the subject's
// exclusive commit stripe. Lock order: ownerLock → policyCommitMu → subjectCommitLocks → s.mu.
func (s *fastSandboxPolicyServer) lockSubjectCommit(subj subject.Subject) func() {
	s.policyCommitMu.RLock()
	stripe := s.subjectCommitLock(subj)
	stripe.Lock()
	return func() {
		stripe.Unlock()
		s.policyCommitMu.RUnlock()
	}
}

// rlockSubjectCommit acquires the global overlay read lock and the subject's
// shared commit stripe for consistent read-only relay snapshots.
func (s *fastSandboxPolicyServer) rlockSubjectCommit(subj subject.Subject) func() {
	s.policyCommitMu.RLock()
	stripe := s.subjectCommitLock(subj)
	stripe.RLock()
	return func() {
		stripe.RUnlock()
		s.policyCommitMu.RUnlock()
	}
}

// tryRLockSubjectCommit non-blockingly checks whether both the global overlay
// and this subject's commit stripe are free of writers.
func (s *fastSandboxPolicyServer) tryRLockSubjectCommit(subj subject.Subject) (func(), bool) {
	if !s.policyCommitMu.TryRLock() {
		return nil, false
	}
	stripe := s.subjectCommitLock(subj)
	if !stripe.TryRLock() {
		s.policyCommitMu.RUnlock()
		return nil, false
	}
	return func() {
		stripe.RUnlock()
		s.policyCommitMu.RUnlock()
	}, true
}

// SetMitm wires the shared mitmproxy into the control plane: the healthz gate
// and the per-subject interception redirect install/remove. Called once at
// assembly, before the controller starts; a nil gate (MITM disabled) leaves
// the lifecycle hooks skipping interception. A non-nil gate with port <= 0 is
// the addon-down assembly (pinned CA unavailable): the gate stays wired so
// /healthz and the actions status payload surface the down reason, while the
// lifecycle hooks skip interception.
func (s *fastSandboxPolicyServer) SetMitm(gate *mitmproxy.HealthGate, port int, dports []int) {
	s.mitmConfigured = true
	s.mitmGate = gate
	s.mitmPort = 0
	s.mitmDports = nil
	s.mitmIncremental = false
	s.mitmTableReady = false
	s.mitmInstall = nil
	s.mitmDeleteEntry = nil
	s.mitmRemove = nil
	if gate == nil || port <= 0 {
		return
	}
	s.mitmPort = port
	s.mitmDports = append([]int(nil), dports...)
	s.mitmIncremental = true
	s.mitmTableReady = false
	s.mitmInstall = func(entries []iptables.MitmRedirectEntry) error {
		return iptables.InstallMitmRedirects(entries, port, dports)
	}
	s.mitmDeleteEntry = iptables.DeleteMitmRedirectEntry
	s.mitmRemove = iptables.RemoveMitmRedirects
}

// SetVaultInterceptionIssue records a static MITM configuration issue (such as
// ssl_insecure in config.yaml under FSB_INTERCEPTION_MODE=all) that leaves
// policy actions functional while failing Credential Vault writes closed.
func (s *fastSandboxPolicyServer) SetVaultInterceptionIssue(reason string) {
	s.vaultInterceptionIssue = strings.TrimSpace(reason)
}

// vaultMitmWriteStatusLocked checks that transparent MITM interception and
// upstream TLS verification are active and healthy before permitting any
// Credential Vault write. Returns (0, "") when writes are allowed.
func (s *fastSandboxPolicyServer) vaultMitmWriteStatusLocked() (int, string) {
	if val, ok := os.LookupEnv(constants.EnvMitmproxyTransparent); ok && !constants.IsTruthy(val) {
		return http.StatusPreconditionFailed, "credential vault requires transparent mitmproxy"
	}
	if constants.IsTruthy(os.Getenv(constants.EnvMitmproxySslInsecure)) {
		return http.StatusPreconditionFailed, "credential vault rejects insecure upstream TLS mode"
	}
	if val, ok := os.LookupEnv(constants.EnvEgressMode); ok && strings.TrimSpace(val) != "" && !constants.ModeUsesNft(val) {
		return http.StatusPreconditionFailed, "credential vault requires dns+nft egress enforcement"
	}
	if s.vaultInterceptionIssue != "" {
		return http.StatusPreconditionFailed, s.vaultInterceptionIssue
	}
	if s.mitmGate != nil {
		if reason, down := s.mitmGate.DownReason(); down {
			return http.StatusServiceUnavailable, "credential vault unavailable: mitmproxy addon down: " + reason
		}
		if s.mitmGate.MitmPending() {
			return http.StatusServiceUnavailable, "credential vault unavailable: mitmproxy not ready"
		}
	}
	if s.mitmConfigured && (s.mitmGate == nil || s.mitmPort <= 0) {
		return http.StatusPreconditionFailed, "credential vault requires transparent mitmproxy"
	}
	return 0, ""
}

// MarkMitmTableReady marks opensandbox_gateway_mitm as pre-installed at startup.
func (s *fastSandboxPolicyServer) MarkMitmTableReady() {
	s.mitmMu.Lock()
	defer s.mitmMu.Unlock()
	if s.mitmIncremental && s.mitmInstall != nil {
		s.mitmTableReady = true
	}
}

// mitmRedirectRebuild installs the interception table from the current entry
// map. Callers hold mitmMu. A nil installer (MITM disabled) is a no-op.
func (s *fastSandboxPolicyServer) mitmRedirectRebuild() error {
	if s.mitmInstall == nil {
		return nil
	}
	entries := make([]iptables.MitmRedirectEntry, 0, len(s.mitmEntries))
	for _, e := range s.mitmEntries {
		entries = append(entries, e)
	}
	return s.mitmInstall(entries)
}

const fastSandboxDNSProxyPort = 15353

// policyApplyTimeout bounds one kernel policy transaction on every path
// that runs under policyCommitMu (see applyPolicy).
const policyApplyTimeout = 10 * time.Second

// installGatewayDNSRedirect stages a subject's gateway and reconciles the
// shared prerouting table when the desired unique gateway set changed (or
// after a prior apply error left kernel state unknown). Fails closed: a
// subject whose DNS cannot reach the proxy must not register as usable.
func (s *fastSandboxPolicyServer) installGatewayDNSRedirect(ctx context.Context, subj subject.Subject, gateway netip.Addr) error {
	s.gwMu.Lock()
	defer s.gwMu.Unlock()
	next := cloneGatewayDNSRefs(s.gatewayDNSRefs)
	next[subj] = gateway.Unmap()
	if err := s.reconcileGatewayDNSRedirectsLocked(ctx, next); err != nil {
		return fmt.Errorf("gateway DNS redirect install: %w", err)
	}
	s.gatewayDNSRefs = next
	return nil
}

// releaseGatewayDNSRedirect stages ownership removal and reconciles the shared
// prerouting table when the desired unique gateway set changed (or after a
// prior apply error left kernel state unknown, even when the subject is
// absent). On failure, retain the old map for a retry.
func (s *fastSandboxPolicyServer) releaseGatewayDNSRedirect(ctx context.Context, subj subject.Subject) error {
	s.gwMu.Lock()
	defer s.gwMu.Unlock()
	next := cloneGatewayDNSRefs(s.gatewayDNSRefs)
	delete(next, subj)
	if err := s.reconcileGatewayDNSRedirectsLocked(ctx, next); err != nil {
		return fmt.Errorf("gateway DNS redirect release: %w", err)
	}
	s.gatewayDNSRefs = next
	return nil
}

// reconcileGatewayDNSRedirectsLocked derives a normalized gateway set from
// the staged subject map. Callers hold gwMu; when the desired unique set
// matches the last committed kernel set, the redundant nft rebuild is skipped.
// Any apply failure clears appliedGateways so the next install/release always
// reconciles ambiguous kernel state.
func (s *fastSandboxPolicyServer) reconcileGatewayDNSRedirectsLocked(ctx context.Context, refs map[subject.Subject]netip.Addr) error {
	if s.dnsRedirectApply == nil {
		return nil
	}
	set := make(map[netip.Addr]struct{}, len(refs))
	for _, gateway := range refs {
		set[gateway.Unmap()] = struct{}{}
	}
	if s.appliedGateways != nil && sameAddrSet(s.appliedGateways, set) {
		return nil
	}
	gateways := make([]netip.Addr, 0, len(set))
	for gateway := range set {
		gateways = append(gateways, gateway)
	}
	if err := s.dnsRedirectApply(ctx, gateways, fastSandboxDNSProxyPort); err != nil {
		s.appliedGateways = nil
		return err
	}
	s.appliedGateways = set
	return nil
}

func sameAddrSet(a, b map[netip.Addr]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func cloneGatewayDNSRefs(refs map[subject.Subject]netip.Addr) map[subject.Subject]netip.Addr {
	clone := make(map[subject.Subject]netip.Addr, len(refs))
	for subj, gateway := range refs {
		clone[subj] = gateway
	}
	return clone
}

// Handler returns the fast-sandbox-profile HTTP mux: the Sandbox Actions
// Handler endpoints, the relay surfaces (/policy/{uid}, /vault/{uid}), and
// the healthz probe. No proxy-route surface.
func (s *fastSandboxPolicyServer) Handler() http.Handler {
	mux := http.NewServeMux()
	if s.actionsAPIVersion == constants.ActionsAPIVersionV2 {
		mux.HandleFunc(vaultInitializationPrefix, s.handleVaultInitialization)
		mux.HandleFunc(vaultStatePrefix, s.handleVaultState)
		mux.HandleFunc(constants.ActionsV2StatusPath, s.handleActionsV2Status)
		mux.HandleFunc(constants.ActionsV2DispatchPath, s.handleActionsV2)
		mux.HandleFunc(constants.ActionsV2OwnerPathPrefix, s.handleActionsV2Owner)
		mux.HandleFunc(constants.ActionsV2VaultRelayPathPrefix, s.handleVaultRelay)
		mux.HandleFunc(constants.ActionsV2PolicyRelayPathPrefix, s.handlePolicyRelay)
	} else {
		mux.HandleFunc(constants.ActionsStatusPath, s.handleActionsStatus)
		mux.HandleFunc(constants.ActionsDispatchPath, s.handleActions)
		mux.HandleFunc(constants.VaultRelayPathPrefix, s.handleVaultRelay)
		mux.HandleFunc(constants.PolicyRelayPathPrefix, s.handlePolicyRelay)
	}
	mux.HandleFunc("/healthz", s.handleHealthz)
	return traceFastSandboxHTTP(mux)
}

// healthzResponse is the /healthz body: status plus the pinned-CA
// observability fields (OSEP-0022). The pre-create probe consumes the HTTP
// status; the body is for operators and dashboards.
type healthzResponse struct {
	Status string `json:"status"`
	// MitmCaFingerprint is the pinned CA's SHA-256 fingerprint (lowercase
	// hex); empty when MITM is disabled or no CA is provisioned.
	MitmCaFingerprint string `json:"mitmCaFingerprint,omitempty"`
	// MitmCaDown is the explicit addon-down signal: the pinned CA is missing
	// or unloadable, the MITM addon refused to start, and the down state is
	// latched until process restart.
	MitmCaDown  bool   `json:"mitmCaDown,omitempty"`
	MitmCaError string `json:"mitmCaError,omitempty"`
	// VaultHealthIssue is the non-empty vault-persistence reason (recovery
	// latch; see fastsandbox_vault_persist.go). Status mirrors its class.
	VaultHealthIssue string `json:"vaultHealthIssue,omitempty"`
	// PolicyHealthIssue is the non-empty policy-persistence reason (recovery
	// latch; see fastsandbox_policy_persist.go).
	PolicyHealthIssue string `json:"policyHealthIssue,omitempty"`
}

// handleHealthz: 503 while the mitm stack is not ready (pre-create probe) and
// 503 with an explicit addon-down signal when the pinned CA failed (permanent
// until process restart) — the runtime driver refuses sandbox creation for
// both; policy actions keep serving regardless. The vault recovery latch
// reports 503 the same way.
func (s *fastSandboxPolicyServer) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	if s.mitmGate != nil {
		if reason, down := s.mitmGate.DownReason(); down {
			writeJSON(w, http.StatusServiceUnavailable, healthzResponse{
				Status:      "mitm-addon-down",
				MitmCaDown:  true,
				MitmCaError: reason,
			})
			return
		}
		if issue := s.vaultHealthIssue(); issue != "" {
			writeJSON(w, http.StatusServiceUnavailable, healthzResponse{
				Status:           "vault-unhealthy",
				VaultHealthIssue: issue,
			})
			return
		}
		if issue := s.policyHealthIssue(); issue != "" {
			writeJSON(w, http.StatusServiceUnavailable, healthzResponse{
				Status:            "policy-unhealthy",
				PolicyHealthIssue: issue,
			})
			return
		}
		if s.mitmGate.MitmPending() {
			writeJSON(w, http.StatusServiceUnavailable, healthzResponse{Status: "mitmproxy-not-ready"})
			return
		}
		writeJSON(w, http.StatusOK, healthzResponse{
			Status:            "ok",
			MitmCaFingerprint: s.mitmGate.CAFingerprint(),
		})
		return
	}
	if issue := s.vaultHealthIssue(); issue != "" {
		writeJSON(w, http.StatusServiceUnavailable, healthzResponse{
			Status:           "vault-unhealthy",
			VaultHealthIssue: issue,
		})
		return
	}
	if issue := s.policyHealthIssue(); issue != "" {
		writeJSON(w, http.StatusServiceUnavailable, healthzResponse{
			Status:            "policy-unhealthy",
			PolicyHealthIssue: issue,
		})
		return
	}
	writeJSON(w, http.StatusOK, healthzResponse{Status: "ok"})
}

const activeVaultSubjectHeader = "X-OpenSandbox-Subject"

// handleCredentialVaultActive is the fast-sandbox-profile active vault API: one
// shared socket, dispatch inside. The addon carries the flow's client IP
// (REDIRECT/DNAT preserves the source), and the handler resolves clientIp ->
// subject -> that subject's vault snapshot. Unknown IPs and subjects without a
// vault return 404. Conditional requests return 304 when the subject's opaque
// active-snapshot tag is unchanged.
func (s *fastSandboxPolicyServer) handleCredentialVaultActive(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("clientIp"))
	if raw == "" {
		http.Error(w, "clientIp query parameter required", http.StatusBadRequest)
		return
	}
	ip, err := netip.ParseAddr(raw)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid clientIp %q", raw), http.StatusBadRequest)
		return
	}
	ip = ip.Unmap()
	result := s.withVaultAccess(ip, func(store *credentialvault.Store, _ string) vaultAccessResult {
		return vaultAccessResult{respond: captureActiveVaultSnapshot(r, store)}
	})
	if result.err != nil {
		result.err.write(w)
		return
	}
	if result.subject != "" {
		w.Header().Set(activeVaultSubjectHeader, string(result.subject))
	}
	result.respond(w)
}

// vaultAccessError is a fixed-vocabulary failure of the clientIp → subject →
// vault derivation.
type vaultAccessError struct {
	status int
	reason string
}

func (e *vaultAccessError) write(w http.ResponseWriter) {
	http.Error(w, e.reason, e.status)
}

// vaultAccessResult is the locked derivation outcome: store and wire
// sandboxId, or a failure. respond, when set, was produced under the same
// s.mu hold (the active-snapshot capture).
type vaultAccessResult struct {
	subject   subject.Subject
	store     *credentialvault.Store
	sandboxID string
	respond   func(http.ResponseWriter)
	err       *vaultAccessError
}

// withVaultAccess applies the active-vault identity discipline (registry
// pre-read, then s.mu; lock order registry → s.mu unchanged) and runs derive
// under the same hold. Shared by the _active and _resolve paths; the resolve
// path additionally requires the recorded sandboxId.
func (s *fastSandboxPolicyServer) withVaultAccess(
	ip netip.Addr,
	derive func(store *credentialvault.Store, sandboxID string) vaultAccessResult,
) vaultAccessResult {
	ip = ip.Unmap()
	subj, resolved := s.reg.Resolve(subject.SubjectKey{SourceIP: ip})
	fence, registered := s.reg.Fence(subj)
	s.mu.RLock()
	if !resolved {
		s.mu.RUnlock()
		return vaultAccessResult{err: &vaultAccessError{http.StatusNotFound, "no subject for clientIp"}}
	}
	if s.subjectRebindingLocked(subj) {
		s.mu.RUnlock()
		return vaultAccessResult{err: &vaultAccessError{http.StatusServiceUnavailable, "subject rebind in progress"}}
	}
	if !registered || !s.fenceMatchesLocked(subj, fence) || s.subjAtt[subj].IP.Unmap() != ip || fence == (subject.Fencing{}) {
		s.mu.RUnlock()
		return vaultAccessResult{err: &vaultAccessError{http.StatusNotFound, "no subject for clientIp"}}
	}
	if entry, ok := s.vaults[subj]; ok && entry.fence == fence && !(entry.lazyVaultProbe && entry.vaultStateUnknown && !entry.vaultStateProtected) {
		if entry.sealed {
			s.mu.RUnlock()
			return vaultAccessResult{err: &vaultAccessError{http.StatusConflict, "subject vault is sealed"}}
		}
		if entry.vaultStateUnknown {
			s.mu.RUnlock()
			return vaultAccessResult{err: &vaultAccessError{http.StatusServiceUnavailable, "vault state is unknown"}}
		}
		res := derive(entry.store, s.subjSandbox[subj])
		res.subject = subj
		s.mu.RUnlock()
		return res
	}
	s.mu.RUnlock()

	// Cold path: subject has not materialized a vault entry yet (e.g. null
	// binding) or needs a lazy probe retry. Inspect disk outside s.mu under
	// the subject's shared commit stripe.
	unlockCommit := s.rlockSubjectCommit(subj)
	defer unlockCommit()
	subj2, resolved := s.reg.Resolve(subject.SubjectKey{SourceIP: ip})
	fence, registered = s.reg.Fence(subj)
	if !resolved || subj2 != subj || !registered {
		return vaultAccessResult{err: &vaultAccessError{http.StatusNotFound, "no subject for clientIp"}}
	}
	s.mu.RLock()
	vp := s.vaultFiles
	s.mu.RUnlock()
	probe := probeLazyVaultDiskState(vp, subj)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subjectRebindingLocked(subj) {
		return vaultAccessResult{err: &vaultAccessError{http.StatusServiceUnavailable, "subject rebind in progress"}}
	}
	if !s.fenceMatchesLocked(subj, fence) || s.subjAtt[subj].IP.Unmap() != ip {
		return vaultAccessResult{err: &vaultAccessError{http.StatusNotFound, "no subject for clientIp"}}
	}
	store := s.materializeVaultEntryWithProbeLocked(subj, fence, probe)
	if s.vaultSealedLocked(subj) {
		return vaultAccessResult{err: &vaultAccessError{http.StatusConflict, "subject vault is sealed"}}
	}
	if entry := s.vaults[subj]; entry.vaultStateUnknown {
		return vaultAccessResult{err: &vaultAccessError{http.StatusServiceUnavailable, "vault state is unknown"}}
	}
	res := derive(store, s.subjSandbox[subj])
	res.subject = subj
	return res
}

// resolveVaultAccess derives the fast-sandbox resolve access: clientIp →
// subject → store plus the wire subject (the SET_BINDING-recorded sandboxId,
// never a protocol value). Runs again at recheck; failure there is a scoped
// invalidation of the in-flight resolution.
func (s *fastSandboxPolicyServer) resolveVaultAccess(r *http.Request) (credentialvault.ResolveAccess, *credentialvault.ResolveAccessError) {
	admission, err := credentialvault.ReadResolveAdmission(r)
	if err != nil {
		return credentialvault.ResolveAccess{}, &credentialvault.ResolveAccessError{Status: http.StatusBadRequest, Reason: "invalid resolve admission"}
	}
	if admission != nil {
		return s.resolveAdmittedVaultAccess(*admission)
	}
	s.mu.RLock()
	credentialBound := s.subjectDrain != nil && s.subjectDrain.tlsAdmission
	s.mu.RUnlock()
	if credentialBound {
		return credentialvault.ResolveAccess{}, &credentialvault.ResolveAccessError{Status: http.StatusBadRequest, Reason: "resolve admission required"}
	}

	raw := strings.TrimSpace(r.URL.Query().Get("clientIp"))
	if raw == "" {
		return credentialvault.ResolveAccess{}, &credentialvault.ResolveAccessError{
			Status: http.StatusBadRequest,
			Reason: "clientIp query parameter required",
		}
	}
	ip, err := netip.ParseAddr(raw)
	if err != nil {
		return credentialvault.ResolveAccess{}, &credentialvault.ResolveAccessError{
			Status: http.StatusBadRequest,
			Reason: "invalid clientIp",
		}
	}
	result := s.withVaultAccess(ip, func(store *credentialvault.Store, sandboxID string) vaultAccessResult {
		if sandboxID == "" {
			return vaultAccessResult{err: &vaultAccessError{http.StatusServiceUnavailable, "sandbox identity unavailable"}}
		}
		return vaultAccessResult{store: store, sandboxID: sandboxID}
	})
	if result.err != nil {
		return credentialvault.ResolveAccess{}, &credentialvault.ResolveAccessError{
			Status: result.err.status,
			Reason: result.err.reason,
		}
	}
	return credentialvault.ResolveAccess{SandboxID: result.sandboxID, Store: result.store}, nil
}

// resolveAdmittedVaultAccess never consults source-IP dispatch. Capture and
// recheck both require the exact acknowledged identity and current authority.
func (s *fastSandboxPolicyServer) resolveAdmittedVaultAccess(admission credentialvault.ResolveAdmission) (credentialvault.ResolveAccess, *credentialvault.ResolveAccessError) {
	subj := subject.Subject(admission.SubjectKey)
	fence, registered := s.reg.Fence(subj)
	denied := &credentialvault.ResolveAccessError{Status: http.StatusConflict, Reason: "resolution invalidated"}
	s.mu.RLock()
	defer s.mu.RUnlock()
	d := s.subjectDrain
	if !registered || d == nil || !s.fenceMatchesLocked(subj, fence) || s.subjectRebindingLocked(subj) ||
		s.vaultSealedLocked(subj) || !s.subjectSnapshotAcknowledgedLocked(subj, fence) ||
		d.acked[subj].identity != admission.Revision ||
		mustSubjectTarget(subj, fence).SubjectGeneration != admission.Revision.SubjectGeneration {
		return credentialvault.ResolveAccess{}, denied
	}
	sandboxID := s.subjSandbox[subj]
	entry := s.vaults[subj]
	if sandboxID == "" || entry.store == nil {
		return credentialvault.ResolveAccess{}, denied
	}
	return credentialvault.ResolveAccess{SandboxID: sandboxID, Store: entry.store, ExpectedRevision: &admission.Revision.VaultRevision}, nil
}

// applyPolicy applies a policy to a subject. Callers hold policyCommitMu(R) +
// subjectCommitLocks(subj) (or policyCommitMu(W) for whole-table operations),
// which serializes same-subject mutations and excludes applyAlwaysOverlay while
// allowing distinct subjects to enter nft.ApplyPolicy concurrently for batching.
// Ordering: nft FIRST, registry AFTER — a failed kernel apply leaves the
// registry (and therefore DNS dispatch) on the previous policy, so the
// documented atomic transition stays fail-closed.
func (s *fastSandboxPolicyServer) applyPolicy(subj subject.Subject, pol *policy.NetworkPolicy) error {
	eff := s.reg.EffectiveOf(pol)
	// Bounded (policyApplyTimeout): prevents one stalled nft transaction from
	// pinning the subject's commit stripe indefinitely.
	nftCtx, cancel := context.WithTimeout(s.ctx, policyApplyTimeout)
	defer cancel()
	if err := s.nft.ApplyPolicy(nftCtx, subj, eff); err != nil {
		return fmt.Errorf("nft policy apply: %w", err)
	}
	if err := s.reg.ApplyPolicy(subj, pol); err != nil {
		return err
	}
	log.Infof("subject %s: policy applied (defaultAction=%s, rules=%d)", subj, pol.DefaultAction, len(pol.Egress))
	return nil
}

// SetAlwaysRuleLoader wires the periodic always-rule reloader; nil (the
// test default) keeps the reload job off.
func (s *fastSandboxPolicyServer) SetAlwaysRuleLoader(l alwaysRuleReloadLoader) {
	s.alwaysLoader = l
}

// startAlwaysRuleReloadJob polls the operator always-rule files every
// minute (the sidecar cadence, matched to the kubelet ConfigMap sync
// period); failures log and retry on the next tick.
func (s *fastSandboxPolicyServer) startAlwaysRuleReloadJob() {
	if s.alwaysLoader == nil {
		return
	}
	safego.Go(func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				changed, err := s.reloadAlwaysRules()
				if err != nil {
					log.Warnf("fast-sandbox: periodic always-rule reload failed (will retry): %v", err)
					continue
				}
				if !changed {
					continue
				}
				deny, allow := s.alwaysLoader.CurrentRules()
				log.Infof("fast-sandbox: always rules reloaded (deny=%d allow=%d fp=%016x)",
					len(deny), len(allow), fingerprintRules(deny, allow))
			}
		}
	})
}

// reloadAlwaysRules applies a changed always overlay fail-closed: kernel
// rebuild first, registry (DNS dispatch) second; a kernel failure leaves the
// loader's previous state published and the candidate retries next tick.
// Unlike the sidecar, no telemetry endpoints join always-allow (startup
// parity), and the shared dnsproxy needs no update — its per-query selector
// reads the registry effective policies that SetAlwaysRules recomputes.
func (s *fastSandboxPolicyServer) reloadAlwaysRules() (bool, error) {
	if s.alwaysLoader == nil {
		return false, nil
	}
	_, _, changed, err := s.alwaysLoader.RefreshIfDueWithApply(time.Now(), s.applyAlwaysOverlay)
	return changed, err
}

// applyAlwaysOverlay is the loader's apply callback. Holding policyCommitMu's
// write lock excludes all single-subject transactions (which take RLock) so no
// concurrent policy or deny-first transition can race the whole-table rebuild.
func (s *fastSandboxPolicyServer) applyAlwaysOverlay(deny, allow []policy.EgressRule) error {
	s.policyCommitMu.Lock()
	defer s.policyCommitMu.Unlock()

	pols := make(map[subject.Subject]*policy.NetworkPolicy)
	for _, subj := range s.reg.List() {
		if state, ok := s.reg.Get(subj); !ok || state != subject.StateActive {
			continue
		}
		user := s.reg.UserPolicy(subj)
		if user == nil {
			continue
		}
		pols[subj] = policy.MergeAlwaysOverlay(user, deny, allow)
	}

	// Kernel first, bounded like applyPolicy; one atomic transaction swaps
	// the floor and every subject's merged policy.
	nftCtx, cancel := context.WithTimeout(s.ctx, policyApplyTimeout)
	defer cancel()
	if err := s.nft.ApplyAlwaysRulesReload(nftCtx, alwaysFloorRanges(deny), pols); err != nil {
		return fmt.Errorf("always-overlay nft rebuild: %w", err)
	}
	// Registry second: DNS dispatch picks up the new overlay per query.
	s.reg.SetAlwaysRules(deny, allow)
	return nil
}

// alwaysFloorRanges extracts the port-floor ranges from a candidate deny
// set: only the reachable.ports.cap floor rules carry PortRanges, so the
// union is exactly the floor.
func alwaysFloorRanges(deny []policy.EgressRule) []policy.PortRange {
	var out []policy.PortRange
	for _, r := range deny {
		out = append(out, r.PortRanges...)
	}
	return out
}

// vaultEntry binds a vault store to the registration fence it was
// materialized under. degraded is non-empty while the persisted vault could
// not be reloaded: the slice stays empty (interception fails closed for that
// subject, policy unaffected) until a successful relay write clears it.
// sealed marks a paused subject whose vault file was exported into the
// snapshot bundle: every vault op answers 409; enforcement is unchanged.
type vaultEntry struct {
	store             *credentialvault.Store
	fence             subject.Fencing
	degraded          string
	sealed            bool
	fileMeta          vaultFileMetadata
	vaultStateUnknown bool
	v2Verified        bool
	// vaultStateProtected records that this live fence previously observed a
	// non-v1 or unreadable source. A later missing/legacy file cannot erase that
	// provenance and reopen the v1 writer path.
	vaultStateProtected bool
	// lazyVaultProbe limits retry-on-read to entries first created without a
	// binding reload; ordinary reload failures still require SET_BINDING replay.
	lazyVaultProbe bool
}

// vaultFileMetadata keeps the complete decoded ordering/initialization
// identity beside the read-only live slice. The source file remains the
// durable authority; this metadata prevents a reload from silently dropping
// lineage information even though OS-1 does not write v2 yet.
type vaultFileMetadata struct {
	version          int
	revision         int64
	state            credentialvault.FileState
	lineage          string
	stateRevision    uint64
	initializationID string
}

// vaultFor returns nil for absent or rebinding subjects. Otherwise the vault
// is created on first use (rehydrated
// from its persisted file at registration, OSEP-0022 stage 2).
// A store is only valid under the fence it was created with: a mismatch
// (same-UID rebind without REMOVE_BINDING, or a TOCTOU store materialized
// against an unregistered subject) is dropped, never inherited — a reset
// never carries old credentials into a new sandbox (OSEP-0022). The fence is
// pre-read outside s.mu and checked against the published mirror under s.mu.
func (s *fastSandboxPolicyServer) vaultFor(subj subject.Subject) *credentialvault.Store {
	fence, registered := s.reg.Fence(subj)
	if !registered {
		return nil
	}
	s.mu.RLock()
	if s.subjectRebindingLocked(subj) || !s.fenceMatchesLocked(subj, fence) {
		s.mu.RUnlock()
		return nil
	}
	vp := s.vaultFiles
	s.mu.RUnlock()

	probe := probeLazyVaultDiskState(vp, subj)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subjectRebindingLocked(subj) || !s.fenceMatchesLocked(subj, fence) {
		return nil
	}
	return s.materializeVaultEntryWithProbeLocked(subj, fence, probe)
}

func (s *fastSandboxPolicyServer) materializeVaultEntryWithProbeLocked(subj subject.Subject, fence subject.Fencing, probe lazyVaultDiskProbe) *credentialvault.Store {
	if fence == (subject.Fencing{}) {
		return nil
	}
	if e, ok := s.vaults[subj]; ok {
		if e.fence == fence {
			if e.lazyVaultProbe && e.vaultStateUnknown && !e.vaultStateProtected {
				applyLazyVaultDiskProbe(&e, probe)
			} else if probe.checked && probe.sealed {
				e.sealed = true
			}
			s.setSubjectVaultEntryLocked(subj, e)
			return e.store
		}
		delete(s.vaults, subj)
	}
	v := credentialvault.NewSubjectStore()
	e := vaultEntry{store: v, fence: fence, lazyVaultProbe: true}
	applyLazyVaultDiskProbe(&e, probe)
	s.setSubjectVaultEntryLocked(subj, e)
	return v
}

// vaultForLocked implements vaultFor when the caller already holds s.mu.
func (s *fastSandboxPolicyServer) vaultForLocked(subj subject.Subject, fence subject.Fencing) *credentialvault.Store {
	if fence == (subject.Fencing{}) {
		return nil
	}
	if e, ok := s.vaults[subj]; ok {
		if e.fence == fence {
			if e.lazyVaultProbe && e.vaultStateUnknown && !e.vaultStateProtected {
				s.inspectLazyVaultStateLocked(subj, &e)
			}
			if s.vaultFiles != nil && s.vaultFiles.isSealed(subj) {
				e.sealed = true
			}
			s.setSubjectVaultEntryLocked(subj, e)
			return e.store
		}
		delete(s.vaults, subj)
	}
	v := credentialvault.NewSubjectStore()
	e := vaultEntry{store: v, fence: fence, lazyVaultProbe: true}
	s.inspectLazyVaultStateLocked(subj, &e)
	if s.vaultFiles != nil && s.vaultFiles.isSealed(subj) {
		e.sealed = true
	}
	s.setSubjectVaultEntryLocked(subj, e)
	return v
}

// detachSubjectMemoryStateLocked removes in-memory per-subject bookkeeping under
// s.mu and returns any recorded wire sandboxId for post-unlock eviction.
func (s *fastSandboxPolicyServer) detachSubjectMemoryStateLocked(subj subject.Subject) string {
	sandboxID := s.subjSandbox[subj]
	delete(s.vaults, subj)
	delete(s.policies, subj)
	delete(s.subjFence, subj)
	delete(s.pendingPolicies, subj)
	delete(s.subjAtt, subj)
	delete(s.subjSandbox, subj)
	return sandboxID
}

// purgeSubjectFiles performs best-effort file and credential-cache cleanup
// outside s.mu while the caller holds the subject's commit lock.
func (s *fastSandboxPolicyServer) purgeSubjectFiles(subj subject.Subject, sandboxID string) {
	if sandboxID != "" {
		credentialvault.EvictDefaultResolverCredentialSubject(sandboxID)
	}
	_ = s.purgeVaultFile(subj)
	s.purgePolicyFile(subj)
}

// OnRegistered installs deny-first enforcement (nft rules + gateway DNS
// redirect + MITM interception). Runs under the registry write lock, so no
// registry calls here.
func (s *fastSandboxPolicyServer) OnRegistered(subj subject.Subject, att actionhandler.NetworkAttachment) error {
	// Bounded (policyApplyTimeout): SET_BINDING runs under policyCommitMu,
	// so a slow deny-first install would head-of-line-block every subject's
	// policy writes.
	nftCtx, cancel := context.WithTimeout(s.ctx, policyApplyTimeout)
	defer cancel()
	denyFirstStarted := time.Now()
	batchedMitm, err := s.applyDenyFirstAndBatchedMitm(nftCtx, subj, att)
	if err != nil {
		return err
	}
	dnsStarted := time.Now()
	if err := s.installGatewayDNSRedirect(nftCtx, subj, att.Gateway); err != nil {
		// Fail closed: sandbox DNS addressed to gateway:53 must reach the
		// proxy; without the redirect the sandbox would fall back to a
		// resolver the policy cannot see.
		if batchedMitm {
			s.removeMitmRedirect(subj)
		}
		return err
	}
	dnsRedirect := time.Since(dnsStarted)
	mitmStarted := time.Now()
	if !batchedMitm {
		if err := s.setMitmRedirect(subj, att, false); err != nil {
			// Fail closed: a sandbox whose HTTP(S) is not intercepted must not
			// register as usable (it could exfiltrate credentials-bearing
			// traffic the MITM layer is responsible for). Roll back the gateway
			// DNS redirect installed above — the caller retries OnRegistered,
			// and an unreleased mapping would keep the gateway redirect forever.
			if rollbackErr := s.releaseGatewayDNSRedirect(nftCtx, subj); rollbackErr != nil {
				return fmt.Errorf("mitm redirect: %w (DNS rollback failed: %v)", err, rollbackErr)
			}
			return err
		}
	}
	log.Infof("subject %s deny-first enforced (nft + gateway redirect + mitm redirect) total=%dms denyFirst=%dms dnsRedirect=%dms mitm=%dms",
		subj, time.Since(denyFirstStarted).Milliseconds(), dnsStarted.Sub(denyFirstStarted).Milliseconds(), dnsRedirect.Milliseconds(), time.Since(mitmStarted).Milliseconds())
	return nil
}

// applyDenyFirstAndBatchedMitm runs ApplyDenyFirst, folding O(1) MITM set/map
// element installation into the same atomic nft batch when incremental MITM is
// enabled and the nft applier supports batched extra fragments.
func (s *fastSandboxPolicyServer) applyDenyFirstAndBatchedMitm(ctx context.Context, subj subject.Subject, att actionhandler.NetworkAttachment) (bool, error) {
	batchNft, canBatch := s.nft.(fastSandboxNftBatchApplier)
	if !canBatch {
		return false, s.nft.ApplyDenyFirst(ctx, subj, att)
	}
	s.mitmMu.Lock()
	if !s.mitmIncremental || s.mitmInstall == nil {
		s.mitmMu.Unlock()
		return false, s.nft.ApplyDenyFirst(ctx, subj, att)
	}
	defer s.mitmMu.Unlock()
	entry := iptables.MitmRedirectEntry{SandboxIP: att.IP.Unmap(), Gateway: att.Gateway.Unmap()}
	if !entry.SandboxIP.IsValid() || !entry.Gateway.IsValid() {
		return false, fmt.Errorf("mitm redirect: subject %s has no valid sandbox IP/gateway in attachment", subj)
	}
	if entry.SandboxIP.Is4() != entry.Gateway.Is4() {
		return false, fmt.Errorf("mitm redirect: subject %s sandbox IP %s and gateway %s are different families", subj, entry.SandboxIP, entry.Gateway)
	}
	prev, existed := s.mitmEntries[subj]
	var frag strings.Builder
	if !s.mitmTableReady {
		// The header flushes every set/map, so re-add all other live
		// subjects; otherwise they would silently lose interception.
		frag.WriteString(iptables.MitmTableHeaderFragment(s.mitmDports))
		for other, e := range s.mitmEntries {
			if other == subj {
				continue
			}
			otherFrag, err := iptables.MitmAddElementFragment(e, s.mitmPort)
			if err != nil {
				return false, err
			}
			frag.WriteString(otherFrag)
		}
	} else if existed && prev != entry {
		delFrag, err := iptables.MitmDeleteElementFragment(prev)
		if err != nil {
			return false, err
		}
		frag.WriteString(delFrag)
	}
	addFrag, err := iptables.MitmAddElementFragment(entry, s.mitmPort)
	if err != nil {
		return false, err
	}
	frag.WriteString(addFrag)
	if err := batchNft.ApplyDenyFirstWithExtra(ctx, subj, att, frag.String()); err != nil {
		if !s.mitmTableReady {
			return false, err
		}
		// Self-heal if the MITM table was externally deleted or carries stale
		// elements (EEXIST/ENOENT): fall back to separate deny-first + full
		// MITM table rebuild so registration stays fail-closed and recovers.
		log.Warnf("subject %s batched deny-first + MITM failed (tableReady=true), falling back to full rebuild: %v", subj, err)
		s.mitmTableReady = false
		if denyErr := s.nft.ApplyDenyFirst(ctx, subj, att); denyErr != nil {
			return false, denyErr
		}
		s.mitmEntries[subj] = entry
		if rebuildErr := s.mitmRedirectRebuild(); rebuildErr != nil {
			if existed {
				s.mitmEntries[subj] = prev
			} else {
				delete(s.mitmEntries, subj)
			}
			return false, rebuildErr
		}
		s.mitmTableReady = true
		return true, nil
	}
	s.mitmEntries[subj] = entry
	s.mitmTableReady = true
	return true, nil
}

// setMitmRedirect upserts the subject's interception entry and rebuilds the
// Pod-netns table. On failure, keepOnError decides whether the entry is
// rolled back (registration: the subject must stay unregistered) or kept
// (the next rebuild converges; a failed rebuild is transactional and leaves
// the previous table live). The entry is validated before the rebuild: the
// gateway must be valid and same-family as the sandbox IP — a cross-family
// rule is an illegal nft expression that would abort the whole transactional
// rebuild.
func (s *fastSandboxPolicyServer) setMitmRedirect(subj subject.Subject, att actionhandler.NetworkAttachment, keepOnError bool) error {
	s.mitmMu.Lock()
	defer s.mitmMu.Unlock()
	if s.mitmInstall == nil {
		return nil
	}
	entry := iptables.MitmRedirectEntry{SandboxIP: att.IP.Unmap(), Gateway: att.Gateway.Unmap()}
	if !entry.SandboxIP.IsValid() || !entry.Gateway.IsValid() {
		return fmt.Errorf("mitm redirect: subject %s has no valid sandbox IP/gateway in attachment", subj)
	}
	if entry.SandboxIP.Is4() != entry.Gateway.Is4() {
		return fmt.Errorf("mitm redirect: subject %s sandbox IP %s and gateway %s are different families", subj, entry.SandboxIP, entry.Gateway)
	}
	s.mitmEntries[subj] = entry
	if err := s.mitmRedirectRebuild(); err != nil {
		if !keepOnError {
			delete(s.mitmEntries, subj)
		}
		return err
	}
	return nil
}

// OnUnloaded removes enforcement only.
// The caller unregisters and then purges local state outside the registry lock.
// Gateway membership is reconciled from the remaining subject owners; a
// failed DNS update is returned so terminal cleanup can retry.
//
// Enforcement removal runs FIRST. A transient nft failure leaves later
// teardown steps undone; a DNS reconcile failure also prevents the caller from
// unregistering the subject and is retried with the same terminal cleanup.
func (s *fastSandboxPolicyServer) OnUnloaded(subj subject.Subject, _ actionhandler.NetworkAttachment) error {
	if err := s.unloadEnforcement(subj); err != nil {
		return err
	}
	log.Infof("subject %s enforcement removed", subj)
	return nil
}

// unloadEnforcement tears down kernel/redirect state only. It must never
// acquire s.mu or read the registry: takeover calls it under the registry
// write lock. Registry calls and their callbacks never span s.mu acquisition.
// nft removal goes first; nft or DNS failure retains the existing cleanup
// retry boundary, and DNS ownership is committed only after reconciliation.
func (s *fastSandboxPolicyServer) unloadEnforcement(subj subject.Subject) error {
	nftCtx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	if err := s.nft.Remove(nftCtx, subj); err != nil {
		return err
	}
	if err := s.releaseGatewayDNSRedirect(nftCtx, subj); err != nil {
		return err
	}
	s.removeMitmRedirect(subj)
	return nil
}

// takeoverStaleSubject implements the OSEP-0022 stale-subject defense: an
// incoming SET_BINDING claimed the dispatch key of a still-live subject —
// authoritative that the previous owner is gone. The stale nft rules must go
// first (they match the slot IP: until removed, first-match dispatch would
// send the successor's traffic to the stale policy). Runs under the registry
// write lock, which evicts the stale subject in the same critical section; a
// failure fails the successor's registration (the Fastlet retries).
func (s *fastSandboxPolicyServer) takeoverStaleSubject(stale subject.Subject) error {
	if err := s.unloadEnforcement(stale); err != nil {
		return err
	}
	log.Infof("subject %s taken over (dispatch key claimed by successor)", stale)
	return nil
}

// dropSubjectState removes every piece of per-subject bookkeeping (vault,
// policy record, pending policy, attachment) plus the persisted files —
// terminal cleanup.
//
// Purges run after registry eviction, never in a registry callback, and
// filesystem unlinks run outside s.mu.
func (s *fastSandboxPolicyServer) dropSubjectState(subj subject.Subject) {
	if _, err := s.vaultPurgeStatus(subj); err != nil {
		log.Warnf("subject %s: local state cleanup refused: %v", subj, err)
		return
	}
	s.mu.Lock()
	if _, err := s.vaultPurgeMemoryStatusLocked(subj); err != nil {
		s.mu.Unlock()
		log.Warnf("subject %s: local state cleanup refused: %v", subj, err)
		return
	}
	sandboxID := s.detachSubjectMemoryStateLocked(subj)
	cleared := s.rebinds[subj] != nil
	delete(s.rebinds, subj)
	s.mu.Unlock()
	s.purgeSubjectFiles(subj, sandboxID)
	if cleared {
		log.Infof("subject_rebind_cleared")
	}
}

// recordBindingState records a validated network attempt before enforcement
// (a failed deny-first may already have kernel effects; retries must compare
// its network). sandboxName is the envelope's SandboxRef.Name — the wire
// sandboxId; the CR name is immutable per fence, so only a non-empty name is
// recorded (a degenerate replay cannot erase the identity). Called outside
// the registry lock.
func (s *fastSandboxPolicyServer) recordBindingState(subj subject.Subject, att actionhandler.NetworkAttachment, sandboxName string) {
	s.mu.Lock()
	s.subjAtt[subj] = att
	if name := strings.TrimSpace(sandboxName); name != "" {
		s.subjSandbox[subj] = name
	}
	s.mu.Unlock()
}

// sandboxIDForSubject returns the wire sandboxId (SET_BINDING SandboxRef.Name)
// recorded for subj, falling back to the subject's bare UID when no explicit
// name was supplied so multi-tenant deny webhooks still attribute the subject.
func (s *fastSandboxPolicyServer) sandboxIDForSubject(subj subject.Subject) string {
	s.mu.RLock()
	id := s.subjSandbox[subj]
	s.mu.RUnlock()
	if id != "" {
		return id
	}
	return strings.TrimPrefix(string(subj), "s-")
}

// recordRegisteredFence publishes relay bookkeeping after registration succeeds.
func (s *fastSandboxPolicyServer) recordRegisteredFence(subj subject.Subject, fence subject.Fencing) {
	s.mu.Lock()
	s.subjFence[subj] = fence
	s.recordSubjectIntentLocked(subj, fence, false)
	s.mu.Unlock()
}

// fenceMatchesLocked reports whether the recorded fence equals the request
// fence (commit-time re-validation for the pre-read window). Callers hold
// s.mu.
func (s *fastSandboxPolicyServer) fenceMatchesLocked(subj subject.Subject, fence subject.Fencing) bool {
	got, ok := s.subjFence[subj]
	return ok && got == fence
}

// attachment returns the last observed network attachment for a registered
// subject (used by terminal cleanup when the REMOVE_BINDING envelope omits
// the attachment block).
func (s *fastSandboxPolicyServer) attachment(subj subject.Subject) (actionhandler.NetworkAttachment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	att, ok := s.subjAtt[subj]
	return att, ok
}

// clearPendingPolicy drops a subject's pending policy (binding removal or
// unload).
func (s *fastSandboxPolicyServer) clearPendingPolicy(subj subject.Subject) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pendingPolicies, subj)
}

// pendingPolicy returns the subject's pending policy without consuming it
// (a failed data-plane-ready apply must leave it in place for the retry).
func (s *fastSandboxPolicyServer) pendingPolicy(subj subject.Subject) *policy.NetworkPolicy {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingPolicies[subj]
}

// revertToDenyFirst returns an active subject to deny-first (SET_BINDING with
// a null input: the binding was removed from a still-live sandbox, so the
// sandbox must be fully blocked again). nft commits before the registry
// state, so the transition stays fail-closed.
func (s *fastSandboxPolicyServer) revertToDenyFirst(subj subject.Subject, att actionhandler.NetworkAttachment) error {
	nftCtx, cancel := context.WithTimeout(s.ctx, policyApplyTimeout)
	defer cancel()
	if err := s.nft.ApplyDenyFirst(nftCtx, subj, att); err != nil {
		return fmt.Errorf("revert to deny-first: %w", err)
	}
	return s.reg.UnsetPolicy(subj)
}

// removeMitmRedirect drops the subject's interception entry, using O(1)
// incremental element deletion when enabled and falling back to a full table
// rebuild on error. Best effort: if the fallback rebuild also fails,
// mitmTableReady is cleared so the next registration heals the table.
func (s *fastSandboxPolicyServer) removeMitmRedirect(subj subject.Subject) {
	s.mitmMu.Lock()
	defer s.mitmMu.Unlock()
	if s.mitmInstall == nil {
		return
	}
	entry, ok := s.mitmEntries[subj]
	if !ok {
		return
	}
	delete(s.mitmEntries, subj)
	if s.mitmIncremental && s.mitmTableReady && s.mitmDeleteEntry != nil {
		if err := s.mitmDeleteEntry(entry); err == nil {
			return
		} else {
			log.Warnf("mitm redirect incremental delete for subject %s failed, falling back to rebuild: %v", subj, err)
		}
	}
	if err := s.mitmRedirectRebuild(); err != nil {
		if s.mitmIncremental {
			s.mitmTableReady = false
		}
		log.Warnf("mitm redirect rebuild after subject %s unload failed, ignoring: %v", subj, err)
	} else if s.mitmIncremental {
		s.mitmTableReady = true
	}
}
