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

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/cabundle"
	"github.com/alibaba/opensandbox/execd/pkg/ebpf"
	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/lifecycle"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// maxInitTelemetryAttrs bounds the /internal/init telemetry attribute map.
const maxInitTelemetryAttrs = 64

// maxInitRequestBodyBytes caps POST /internal/init request payloads so an
// unauthenticated pre-init caller cannot exhaust execd memory.
const maxInitRequestBodyBytes = 1 << 20

// InitAuthBindingContextKey stores the *binding.RuntimeBinding observed by
// accessTokenMiddleware when --init-auth is active so Apply can verify under
// m.mu that no concurrent rotation invalidated the authenticated credential.
const InitAuthBindingContextKey = "opensandbox.init_auth.binding"

// RuntimeInitConfig wires the manager to the process-wide collaborators it
// needs to apply a RuntimeBinding. Nil pointers disable the corresponding
// step (e.g. no isolated runner, classic mode has no supervised entrypoint).
type RuntimeInitConfig struct {
	Ctrl *runtime.Controller

	// IsolatedResetter clears the previous generation's isolated sessions
	// without shutting the runner down; nil when isolation is unavailable.
	IsolatedResetter interface{ Reset() error }

	// LaunchEntrypoint starts (or replaces) the supervised user entrypoint;
	// nil in classic mode where the container entrypoint is external.
	LaunchEntrypoint func([]string) error

	// EntrypointArgs are the user command arguments (init mode only).
	EntrypointArgs []string

	// TemplateLifecycle is the lifecycle config from the container template
	// (OPENSANDBOX_LIFECYCLE / persisted file). Used when /internal/init omits the
	// lifecycle field.
	TemplateLifecycle *lifecycle.Config

	// AppendStartupStatus reports lifecycle progress to the bootstrap
	// watchdog file (no-op when no status file is configured).
	AppendStartupStatus func(string) error

	// CABundleManager reconciles runtime-delivered custom CA certificates into
	// the guest trust store. When nil, DefaultConfig() is used on demand.
	CABundleManager *cabundle.Manager

	// TriggerResourceSnapshot wakes the shared resource sampler for the new
	// allocation without blocking readiness publication.
	TriggerResourceSnapshot func()

	// InitialSandboxID is the template/container OPENSANDBOX_ID captured at
	// startup so a failed first /internal/init can restore eBPF attribution.
	InitialSandboxID string

	// TransportLifecycle is the config the environment delivered at startup.
	// When the loaded config is a replacement for another sandbox, an
	// /internal/init that omits the lifecycle starts from it.
	TransportLifecycle *lifecycle.Config
}

// RuntimeInitManager serializes POST /internal/init handling and owns the active
// periodic-hook manager. It also tracks readiness for GET /ready.
//
// Each /internal/init either runs the full startup sequence or, when requested,
// only replaces the sandbox-scoped binding while preserving runtime state.
type RuntimeInitManager struct {
	cfg RuntimeInitConfig

	mu    sync.Mutex
	ready atomic.Bool

	// startup and periodic are readable without mu, which is held for as long
	// as preStart runs, so the lifecycle status stays available meanwhile.
	startup  *lifecycle.Startup
	periodic atomic.Pointer[lifecycle.PeriodicManager]

	// lifecycle is the state of the current allocation: the config its
	// triggered hooks are resolved from, and the context they run under. It
	// is published as a whole, so that a hook always runs under the
	// allocation it was resolved for.
	lifecycle atomic.Pointer[allocationLifecycle]

	// replacement is the config POST /v1/lifecycle/config installed. It is the
	// default for the sandbox it was made for alone. Guarded by mu.
	replacement *lifecycle.Config
}

// allocationLifecycle is the lifecycle state of one allocation.
type allocationLifecycle struct {
	config  *lifecycle.Config
	hookRun *hookRun
}

type hookRun struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// publishLifecycleLocked makes cfg the config of the current allocation,
// keeping the context its hooks run under. The caller must hold mu.
func (m *RuntimeInitManager) publishLifecycleLocked(cfg *lifecycle.Config) {
	state := m.lifecycle.Load()
	var run *hookRun
	if state != nil {
		run = state.hookRun
	}
	m.lifecycle.Store(&allocationLifecycle{config: cfg, hookRun: run})
}

// rearmHookRuns cancels the runs of the previous allocation and gives the next
// one a context of its own. Nothing is triggerable until its config is set.
func (m *RuntimeInitManager) rearmHookRuns() {
	if state := m.lifecycle.Load(); state != nil && state.hookRun != nil {
		state.hookRun.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.lifecycle.Store(&allocationLifecycle{hookRun: &hookRun{ctx: ctx, cancel: cancel}})
}

var runtimeInitManager atomic.Pointer[RuntimeInitManager]

// InitRuntimeInitManager installs the process-wide manager. Call once from
// main after the runtime collaborators are constructed.
func InitRuntimeInitManager(cfg *RuntimeInitConfig) *RuntimeInitManager {
	manager := &RuntimeInitManager{cfg: *cfg, startup: lifecycle.NewStartup()}
	manager.rearmHookRuns()
	manager.publishLifecycleLocked(cfg.TemplateLifecycle)
	runtimeInitManager.Store(manager)
	return manager
}

// GetRuntimeInitManager returns the installed manager, or nil.
func GetRuntimeInitManager() *RuntimeInitManager {
	return runtimeInitManager.Load()
}

// SetPeriodic hands a legacy-startup periodic manager to the manager so
// shutdown and /internal/init swaps stop the right instance.
func (m *RuntimeInitManager) SetPeriodic(manager *lifecycle.PeriodicManager) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopPeriodicLocked()
	m.periodic.Store(manager)
}

// Startup returns the lifecycle startup tracker shared with the legacy startup
// path.
func (m *RuntimeInitManager) Startup() *lifecycle.Startup {
	return m.startup
}

// LifecycleStatus reports lifecycle startup and hook results.
func (m *RuntimeInitManager) LifecycleStatus() lifecycle.Status {
	status := m.startup.Status()
	status.Periodic = m.periodic.Load().Status()
	return status
}

// LifecycleConfig returns the config that a triggered hook is resolved from.
func (m *RuntimeInitManager) LifecycleConfig() *lifecycle.Config {
	if state := m.lifecycle.Load(); state != nil {
		return state.config
	}
	return nil
}

// ApplyLifecycleConfig makes cfg the effective lifecycle config, replacing
// every hook. The config is persisted first: execd after a restart must find
// the same hooks. It is remembered for the current sandbox, whose later
// /internal/init calls that omit the lifecycle start from it.
//
// admitted is the runtime binding the request was authorized under, if any.
// /internal/init can install another allocation while the request waits for
// the lock; a request admitted under that other allocation must not write the
// hooks of the current one.
func (m *RuntimeInitManager) ApplyLifecycleConfig(cfg *lifecycle.Config, admitted *binding.Snapshot) (model.ErrorCode, int, error) {
	if err := lifecycle.ValidateConfig(cfg); err != nil {
		return model.ErrorCodeInvalidRequest, http.StatusBadRequest, fmt.Errorf("invalid lifecycle config: %w", err)
	}
	// The lock spans persistence and the update, so overlapping replacements
	// cannot leave a file that differs from the effective config.
	m.mu.Lock()
	defer m.mu.Unlock()
	if admitted != nil && !admitted.SameAllocation(binding.CurrentSnapshot()) {
		return model.ErrorCodeRuntimeError, http.StatusUnauthorized, errors.New("Unauthorized: runtime binding changed concurrently during /v1/lifecycle/config")
	}
	// The replacement belongs to the sandbox it was made for: the current
	// allocation, or the one execd started for when there is no binding yet.
	cfg.ReplacedFor = m.cfg.InitialSandboxID
	if current := binding.Current(); current != nil {
		cfg.ReplacedFor = current.SandboxID
	}
	if err := lifecycle.PersistReplacement(cfg, cfg.ReplacedFor); err != nil {
		return model.ErrorCodeRuntimeError, http.StatusInternalServerError, fmt.Errorf("persist lifecycle config: %w", err)
	}
	m.stopPeriodicLocked()
	m.replacement = cfg
	m.publishLifecycleLocked(cfg)
	periodicManager, err := lifecycle.StartPeriodic(cfg)
	if err != nil {
		log.Error("lifecycle config: periodic hooks disabled: %v", err)
		periodicManager = nil
	}
	m.periodic.Store(periodicManager)
	return "", http.StatusOK, nil
}

// StopPeriodic stops the active periodic manager (process shutdown).
func (m *RuntimeInitManager) StopPeriodic() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopPeriodicLocked()
}

func (m *RuntimeInitManager) stopPeriodicLocked() {
	if manager := m.periodic.Swap(nil); manager != nil {
		manager.Stop()
	}
}

// StopTriggeredHooks ends the triggered hook runs in flight (process
// shutdown). A hook runs in a process group of its own, so in a sandbox whose
// processes execd does not supervise, nothing else ends one that is still
// running when execd exits.
func (m *RuntimeInitManager) StopTriggeredHooks() {
	if m == nil {
		return
	}
	if state := m.lifecycle.Load(); state != nil && state.hookRun != nil {
		state.hookRun.cancel()
	}
}

// MarkReady records that user workloads are allowed to run. The legacy
// startup path calls it after preStart + entrypoint; the /init path after
// applying the binding.
func (m *RuntimeInitManager) MarkReady() {
	if m == nil {
		return
	}
	m.ready.Store(true)
}

func (m *RuntimeInitManager) markBindingReady() {
	if m.cfg.TriggerResourceSnapshot != nil {
		m.cfg.TriggerResourceSnapshot()
	}
	m.MarkReady()
}

// Ready reports whether the apply sequence completed. The runtime-init gate
// consults this instead of binding presence: a half-completed apply (500)
// keeps a binding but must stay gated, matching the /ready 503.
func (m *RuntimeInitManager) Ready() bool {
	if m == nil {
		return false
	}
	return m.ready.Load()
}

// InitController serves POST /internal/init and GET /ready.
type InitController struct {
	*basicController
}

// NewInitController follows the per-request controller constructor pattern.
func NewInitController(ctx *gin.Context) *InitController {
	return &InitController{basicController: newBasicController(ctx)}
}

// Ready implements GET /ready: 200 once user workloads may run, 503 while
// execd is uninitialized or still starting up.
func (c *InitController) Ready() {
	initialized := GetRuntimeInitManager().Ready()
	status := http.StatusOK
	if !initialized {
		status = http.StatusServiceUnavailable
	}
	resp := model.RuntimeReadyResponse{Initialized: initialized}
	if b := binding.Current(); b != nil {
		resp.SandboxID = b.SandboxID
		resp.Generation = b.Generation
		resp.CAFingerprints = b.CAFingerprints
	}
	c.ctx.JSON(status, resp)
}

// Init implements POST /internal/init. By default it performs a complete
// initialization. Callers restoring a snapshot may explicitly request a
// binding-only update that preserves runtime state.
func (c *InitController) Init() {
	manager := GetRuntimeInitManager()
	if manager == nil {
		c.RespondError(http.StatusServiceUnavailable, model.ErrorCodeServiceUnavailable, "runtime init is not available")
		return
	}

	if c.ctx.Request.Body != nil {
		c.ctx.Request.Body = http.MaxBytesReader(c.ctx.Writer, c.ctx.Request.Body, maxInitRequestBodyBytes)
	}

	var req model.RuntimeInitRequest
	if err := c.bindJSON(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			c.RespondError(http.StatusRequestEntityTooLarge, model.ErrorCodeInvalidRequest, "runtime init request body too large")
			return
		}
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, "invalid runtime init request: "+err.Error())
		return
	}

	var (
		expectedBinding *binding.RuntimeBinding
		fenced          bool
	)
	if raw, ok := c.ctx.Get(InitAuthBindingContextKey); ok {
		fenced = true
		if b, typed := raw.(*binding.RuntimeBinding); typed {
			expectedBinding = b
		}
	}

	warnings, errorCode, httpStatus, err := manager.ApplyWithFence(&req, expectedBinding, fenced)
	if err != nil {
		c.RespondError(httpStatus, errorCode, err.Error())
		return
	}
	c.RespondSuccess(model.RuntimeInitResponse{
		Status:     "initialized",
		SandboxID:  req.SandboxID,
		Generation: req.Generation,
		Warning:    warnings,
	})
}

// Apply runs the /internal/init sequence. Status mapping: 400 invalid request,
// 500 startup failure. PreserveRuntimeState atomically replaces the
// RuntimeBinding without resetting user processes, sessions, lifecycle hooks,
// or the entrypoint; the default path always performs complete initialization.
func (m *RuntimeInitManager) Apply(req *model.RuntimeInitRequest) ([]string, model.ErrorCode, int, error) {
	return m.ApplyWithFence(req, nil, false)
}

// ApplyWithFence runs Apply and, when fenced is true, verifies under m.mu that
// binding.Current() still matches expectedBinding (preventing TOCTOU races
// between accessTokenMiddleware and lock acquisition under --init-auth).
func (m *RuntimeInitManager) ApplyWithFence(req *model.RuntimeInitRequest, expectedBinding *binding.RuntimeBinding, fenced bool) ([]string, model.ErrorCode, int, error) {
	warnings, err := validateInitRequest(req)
	if err != nil {
		return nil, model.ErrorCodeInvalidRequest, http.StatusBadRequest, err
	}
	tokenHash, hasToken, parsedCACerts, err := parseInitCredentials(req)
	if err != nil {
		return nil, model.ErrorCodeInvalidRequest, http.StatusBadRequest, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	prevBinding := binding.Current()
	if fenced && prevBinding != expectedBinding {
		return nil, model.ErrorCodeRuntimeError, http.StatusUnauthorized, errors.New("Unauthorized: runtime binding changed concurrently during /internal/init")
	}
	tokenHash, hasToken, err = inheritInitAccessToken(req, prevBinding, tokenHash, hasToken)
	if err != nil {
		return nil, model.ErrorCodeInvalidRequest, http.StatusBadRequest, err
	}
	if req.PreserveRuntimeState {
		caWarnings, err := m.applyPreservingRuntimeLocked(req, prevBinding, tokenHash, hasToken, parsedCACerts)
		warnings = append(warnings, caWarnings...)
		if err != nil {
			return warnings, model.ErrorCodeRuntimeError, http.StatusInternalServerError, err
		}
		return warnings, "", http.StatusOK, nil
	}
	m.ready.Store(false)
	m.startup.Reset()

	// 1. Stop any workloads started before init (legacy fallback path may
	// have run the template-driven startup already). With keep the
	// supervised entrypoint is spared and adopted as-is.
	warnings = append(warnings, m.resetGenerationWorkloadsLocked(req.EntrypointPolicy)...)

	// 2. Reconcile custom CA bundle after prior workloads have stopped, then
	// apply the RuntimeBinding atomically: auth, env resolution, and telemetry
	// attribution switch to the new sandbox in one swap. If a subsequent
	// startup step fails (500), restore prevBinding (keeping any committed on-disk
	// CA bundle metadata synced) so the caller can retry with the same credentials.
	caRes, err := m.reconcileCABundleLocked(req.CABundle != nil, parsedCACerts, false)
	if err != nil {
		return warnings, model.ErrorCodeRuntimeError, http.StatusInternalServerError, fmt.Errorf("runtime init caBundle: %w", err)
	}
	warnings = append(warnings, caRes.Warnings...)
	rollbackBinding := restoreBindingWithCA(prevBinding, req.CABundle != nil, caRes)
	m.applyBinding(req, tokenHash, hasToken, caRes)
	log.Info("runtime init: binding applied sandbox_id=%s generation=%d", req.SandboxID, req.Generation)

	// 3. Run preStart, then start periodic hooks. An omitted lifecycle keeps
	// the template-level config (migration compatibility), or the replacement
	// made for this sandbox; a present one (even empty) replaces both.
	lifecycleCfg := m.defaultLifecycleLocked(req.SandboxID)
	if req.Lifecycle != nil {
		lifecycleCfg = req.Lifecycle
	}
	if err := m.runPreStart(lifecycleCfg); err != nil {
		m.restoreBinding(rollbackBinding)
		return warnings, model.ErrorCodeRuntimeError, http.StatusInternalServerError, fmt.Errorf("runtime init preStart: %w", err)
	}
	periodicManager, err := lifecycle.StartPeriodic(lifecycleCfg)
	if err != nil {
		log.Error("runtime init: periodic hooks disabled: %v", err)
		warnings = append(warnings, "periodic hooks failed to start")
	}
	m.periodic.Store(periodicManager)

	// 4. Entrypoint policy. Default keep: never start or restart the user
	// entrypoint (a running one is adopted as-is). restart — init mode only
	// — retires the running entrypoint and starts a fresh one with the
	// RuntimeBinding env.
	epWarnings, err := m.applyEntrypointPolicyLocked(req.EntrypointPolicy, rollbackBinding)
	warnings = append(warnings, epWarnings...)
	if err != nil {
		return warnings, model.ErrorCodeRuntimeError, http.StatusInternalServerError, err
	}

	// 5. The triggered hooks are published once the allocation is complete. A
	// failed entrypoint start restores the previous binding, whose requests
	// must not find this allocation's hook: like the periodic hooks, none is
	// served until an init succeeds.
	m.publishLifecycleLocked(lifecycleCfg)

	m.markBindingReady()
	return warnings, "", http.StatusOK, nil
}

func parseInitCredentials(req *model.RuntimeInitRequest) ([32]byte, bool, []cabundle.Certificate, error) {
	var tokenHash [32]byte
	hasToken := req.AccessTokenHash != ""
	if hasToken {
		digest, err := binding.ParseAccessTokenHash(req.AccessTokenHash)
		if err != nil {
			return tokenHash, false, nil, err
		}
		tokenHash = digest
	}
	var parsedCACerts []cabundle.Certificate
	if req.CABundle != nil {
		certs, err := cabundle.ParsePEMBundle(*req.CABundle)
		if err != nil {
			return tokenHash, false, nil, err
		}
		parsedCACerts = certs
	}
	return tokenHash, hasToken, parsedCACerts, nil
}

func inheritInitAccessToken(req *model.RuntimeInitRequest, prevBinding *binding.RuntimeBinding, tokenHash [32]byte, hasToken bool) ([32]byte, bool, error) {
	if hasToken || prevBinding == nil || !prevBinding.HasAccessToken {
		return tokenHash, hasToken, nil
	}
	if prevBinding.SandboxID == req.SandboxID {
		// Preserve the active token on same-sandbox resume/retry when
		// accessTokenHash is omitted; never carry a token across a sandboxId swap.
		return prevBinding.AccessTokenHash, true, nil
	}
	if flag.InitAuth && !hasUsableEnvAccessToken(flag.ServerAccessToken) {
		// Fail closed: with --init-auth enabled and no usable EXECD_ACCESS_TOKEN
		// fallback, a cross-sandbox rebind that omits accessTokenHash would
		// otherwise disarm authentication or brick the instance.
		return tokenHash, false, errors.New("accessTokenHash is required when --init-auth is enabled without a valid EXECD_ACCESS_TOKEN")
	}
	return tokenHash, hasToken, nil
}

func (m *RuntimeInitManager) applyPreservingRuntimeLocked(
	req *model.RuntimeInitRequest,
	prevBinding *binding.RuntimeBinding,
	tokenHash [32]byte,
	hasToken bool,
	parsedCACerts []cabundle.Certificate,
) ([]string, error) {
	caRes, err := m.reconcileCABundleLocked(req.CABundle != nil, parsedCACerts, true)
	if err != nil {
		return nil, fmt.Errorf("runtime init caBundle: %w", err)
	}
	if prevBinding == nil || prevBinding.SandboxID != req.SandboxID {
		m.ready.Store(false)
	}
	m.applyBinding(req, tokenHash, hasToken, caRes)
	m.startup.AdoptRuntime()
	m.markBindingReady()
	log.Info("runtime init: binding replaced with runtime state preserved sandbox_id=%s generation=%d", req.SandboxID, req.Generation)
	return caRes.Warnings, nil
}

func (m *RuntimeInitManager) resetGenerationWorkloadsLocked(policy string) []string {
	var warnings []string
	m.stopPeriodicLocked()
	// A hook the server triggered for the previous allocation must not run on
	// into the next one, and the previous allocation's config must not be
	// triggerable while the next one starts.
	m.rearmHookRuns()
	if m.cfg.Ctrl != nil {
		m.cfg.Ctrl.Reset()
	}
	if m.cfg.IsolatedResetter != nil {
		if err := m.cfg.IsolatedResetter.Reset(); err != nil {
			log.Warn("runtime init: isolated runner cleanup: %v", err)
			warnings = append(warnings, "isolated session cleanup reported errors")
		}
	}
	// Retire the supervised entrypoint BEFORE killing the remaining
	// children: retirement must be visible before the entrypoint process
	// exits, or its waiter treats the exit as the container exiting
	// (stopChildrenExcept + os.Exit) instead of a generation replacement.
	if policy == model.EntrypointPolicyRestart {
		runtime.RetireEntrypoint()
	}
	runtime.StopUserProcesses(policy == model.EntrypointPolicyKeep)
	return warnings
}

func (m *RuntimeInitManager) applyEntrypointPolicyLocked(policy string, rollbackBinding *binding.RuntimeBinding) ([]string, error) {
	switch {
	case policy == model.EntrypointPolicyRestart && m.cfg.LaunchEntrypoint != nil && len(m.cfg.EntrypointArgs) > 0:
		if err := m.cfg.LaunchEntrypoint(m.cfg.EntrypointArgs); err != nil {
			m.stopPeriodicLocked()
			m.restoreBinding(rollbackBinding)
			return nil, fmt.Errorf("runtime init entrypoint: %w", err)
		}
	case policy == model.EntrypointPolicyRestart:
		if len(m.cfg.EntrypointArgs) > 0 {
			return []string{"entrypointPolicy=restart ignored: execd does not own the entrypoint in this mode"}, nil
		}
	case runtime.EntrypointRunning():
		log.Info("runtime init: keeping running entrypoint (entrypointPolicy=keep)")
	case len(m.cfg.EntrypointArgs) > 0:
		return []string{"entrypointPolicy=keep: template entrypoint was not started"}, nil
	}
	return nil, nil
}

func (m *RuntimeInitManager) reconcileCABundleLocked(provided bool, certs []cabundle.Certificate, preserveRuntimeState bool) (cabundle.Result, error) {
	if !provided {
		if prev := binding.Current(); prev != nil {
			return cabundle.Result{
				BundlePath:   prev.CABundlePath,
				ExtraPath:    prev.CAExtraPath,
				Fingerprints: append([]string(nil), prev.CAFingerprints...),
			}, nil
		}
		if m.cfg.CABundleManager != nil {
			return m.cfg.CABundleManager.LoadActive()
		}
		return cabundle.Result{}, nil
	}
	caMgr := m.cfg.CABundleManager
	if caMgr == nil {
		caMgr = cabundle.NewManager(cabundle.DefaultConfig())
		m.cfg.CABundleManager = caMgr
	}
	return caMgr.ReconcileWithOptions(certs, cabundle.ReconcileOptions{
		PreserveBundleFilesOnClear: preserveRuntimeState,
	})
}

func restoreBindingWithCA(prev *binding.RuntimeBinding, updateCA bool, caRes cabundle.Result) *binding.RuntimeBinding {
	if prev == nil || !updateCA {
		return prev
	}
	cp := *prev
	cp.CABundlePath = caRes.BundlePath
	cp.CAExtraPath = caRes.ExtraPath
	cp.CAFingerprints = append([]string(nil), caRes.Fingerprints...)
	return &cp
}

func hasUsableEnvAccessToken(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	if !strings.HasPrefix(trimmed, binding.AccessTokenHashPrefix) {
		return true
	}
	parts := strings.Split(trimmed, ":")
	if len(parts) != 2 && (len(parts) != 4 || parts[1] == "" || parts[2] == "") {
		return false
	}
	_, err := binding.ParseAccessTokenHash(binding.AccessTokenHashPrefix + parts[len(parts)-1])
	return err == nil
}

func (m *RuntimeInitManager) restoreBinding(prev *binding.RuntimeBinding) {
	binding.Apply(prev)
	restoreID := m.cfg.InitialSandboxID
	if prev != nil {
		restoreID = prev.SandboxID
	}
	if restoreID != "" {
		if state, msg := ebpf.SetSandboxID(restoreID); state != "" {
			runtime.SetEbpfState(runtime.LayerState{State: state, Message: msg})
		}
	}
}

func (m *RuntimeInitManager) applyBinding(req *model.RuntimeInitRequest, tokenHash [32]byte, hasToken bool, caRes cabundle.Result) {
	newBinding := &binding.RuntimeBinding{
		SandboxID:       req.SandboxID,
		Generation:      req.Generation,
		AccessTokenHash: tokenHash,
		HasAccessToken:  hasToken,
		Envs:            req.Envs,
		CABundlePath:    caRes.BundlePath,
		CAExtraPath:     caRes.ExtraPath,
		CAFingerprints:  caRes.Fingerprints,
	}
	if req.Telemetry != nil {
		newBinding.TelemetryAttrs = req.Telemetry.Attributes
	}
	if req.PreserveRuntimeState {
		binding.ApplyPreservingRuntime(newBinding)
	} else {
		binding.Apply(newBinding)
	}

	// Sandbox attribution for the eBPF observation layer (no-op for builds
	// without it).
	if state, msg := ebpf.SetSandboxID(req.SandboxID); state != "" {
		runtime.SetEbpfState(runtime.LayerState{State: state, Message: msg})
	}
}

// runPreStart executes the lifecycle preStart hook, mirroring the legacy
// startup-status protocol ("running N" → "done 0|1") for the bootstrap
// watchdog. Status-file failures are logged, never fatal (bootstrap may
// already have consumed and removed the file); a preStart failure itself is
// returned so /internal/init reports 500 and stays uninitialized.
func (m *RuntimeInitManager) runPreStart(cfg *lifecycle.Config) error {
	if cfg != nil && cfg.PreStart != nil {
		m.appendStartupStatus(fmt.Sprintf("running %d", int64(cfg.PreStartTimeout()/time.Second)))
	}
	if err := m.startup.RunPreStart(context.Background(), cfg); err != nil {
		m.appendStartupStatus("done 1")
		return err
	}
	m.appendStartupStatus("done 0")
	return nil
}

// appendStartupStatus reports lifecycle progress to the bootstrap watchdog
// file when configured.
func (m *RuntimeInitManager) appendStartupStatus(status string) {
	if m.cfg.AppendStartupStatus == nil {
		return
	}
	if err := m.cfg.AppendStartupStatus(status); err != nil {
		log.Warn("runtime init: append lifecycle startup status %q: %v", status, err)
	}
}

// validateInitRequest sanity-checks the /internal/init payload. Env keys
// colliding with execd's own config/credential names are rejected outright;
// reserved telemetry attribute keys are dropped with a warning.
func validateInitRequest(req *model.RuntimeInitRequest) ([]string, error) {
	if err := validateInitIdentity(req); err != nil {
		return nil, err
	}
	if err := validateInitEnvs(req.Envs); err != nil {
		return nil, err
	}
	if req.Lifecycle != nil {
		if err := lifecycle.ValidateConfig(req.Lifecycle); err != nil {
			return nil, fmt.Errorf("invalid lifecycle: %w", err)
		}
	}
	return validateInitTelemetry(req.Telemetry)
}

func validateInitIdentity(req *model.RuntimeInitRequest) error {
	req.SandboxID = strings.TrimSpace(req.SandboxID)
	if req.SandboxID == "" {
		return errors.New("sandboxId must not be blank")
	}
	if len(req.SandboxID) > 128 {
		return errors.New("sandboxId must not exceed 128 characters")
	}
	if req.Generation == 0 {
		return errors.New("generation must be a positive integer")
	}
	switch req.EntrypointPolicy {
	case "":
		// Default: never start or restart the entrypoint.
		req.EntrypointPolicy = model.EntrypointPolicyKeep
	case model.EntrypointPolicyKeep, model.EntrypointPolicyRestart:
	default:
		return fmt.Errorf("entrypointPolicy must be %q or %q", model.EntrypointPolicyKeep, model.EntrypointPolicyRestart)
	}
	return nil
}

func validateInitEnvs(envs map[string]string) error {
	if len(envs) == 0 {
		return nil
	}
	blocked := make(map[string]struct{})
	for _, name := range isolation.ExecdConfigEnvBlacklist() {
		blocked[strings.ToUpper(name)] = struct{}{}
	}
	for key := range envs {
		if key == "" {
			return errors.New("envs must not contain blank keys")
		}
		if len(key) > 256 {
			return fmt.Errorf("env key %q must not exceed 256 characters", key)
		}
		if strings.ContainsRune(key, '=') {
			return fmt.Errorf("env key %q must not contain '='", key)
		}
		if _, found := blocked[strings.ToUpper(key)]; found {
			return fmt.Errorf("env key %q is reserved by execd and must not be set via /internal/init", key)
		}
	}
	return nil
}

func validateInitTelemetry(telemetry *model.RuntimeInitTelemetry) ([]string, error) {
	if telemetry == nil {
		return nil, nil
	}
	if len(telemetry.Attributes) > maxInitTelemetryAttrs {
		return nil, fmt.Errorf("telemetry attributes must not exceed %d entries", maxInitTelemetryAttrs)
	}
	var warnings []string
	for key, value := range telemetry.Attributes {
		if strings.TrimSpace(key) == "" {
			return nil, errors.New("telemetry attributes must not contain blank keys")
		}
		if len(key) > 128 {
			return nil, fmt.Errorf("telemetry attribute key %q must not exceed 128 characters", key)
		}
		if len(value) > 1024 {
			return nil, fmt.Errorf("telemetry attribute %q value must not exceed 1024 bytes", key)
		}
		if key == "sandbox_id" || key == "generation" {
			// Delivered structurally from the binding; drop user attempts
			// to override them.
			delete(telemetry.Attributes, key)
			warnings = append(warnings, "telemetry attribute "+key+" is reserved and was dropped")
		}
	}
	return warnings, nil
}

// TriggerHook returns the hook the current allocation holds for event,
// together with the context it runs under. Both come from one reading of the
// allocation, so that the hook cannot be launched under the next one. The
// caller passes that context to the run, which is cancelled with the
// allocation.
//
// admitted is the binding the request was authorized under. By the time the
// request has been read, the sandbox may have been rebound, so the hook is
// resolved under the lock an /internal/init holds from replacing the
// allocation to publishing its config: a request that another access admitted
// gets errAccessChanged instead of the new allocation's hook.
func (m *RuntimeInitManager) TriggerHook(event string, admitted *binding.Snapshot) (lifecycle.Hook, context.Context, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !admitted.SameAccess(binding.CurrentSnapshot()) {
		return lifecycle.Hook{}, context.Background(), false, errAccessChanged
	}
	state := m.lifecycle.Load()
	if state == nil || state.config == nil || state.hookRun == nil {
		return lifecycle.Hook{}, context.Background(), false, nil
	}
	hook, ok := state.config.HookFor(event)
	if !ok {
		return lifecycle.Hook{}, context.Background(), false, nil
	}
	return hook, state.hookRun.ctx, true, nil
}

// defaultLifecycleLocked returns what an /internal/init that omits the
// lifecycle starts from: the replacement made for the same sandbox, or else
// the template-level config. The caller must hold mu.
func (m *RuntimeInitManager) defaultLifecycleLocked(sandboxID string) *lifecycle.Config {
	if m.replacement != nil && m.replacement.ReplacedFor == sandboxID {
		return m.replacement
	}
	template := m.cfg.TemplateLifecycle
	if template != nil && template.Replaced && template.ReplacedFor != sandboxID {
		// execd restarted into a replacement, which is the default for its own
		// sandbox only: another sandbox starts from what the transport delivered.
		return m.cfg.TransportLifecycle
	}
	return template
}
