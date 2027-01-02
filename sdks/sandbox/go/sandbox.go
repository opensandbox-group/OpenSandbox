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
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// serverProxyAuthHeader is the header the lifecycle server's auth middleware
// reads. Data-plane requests routed through the server proxy authenticate with
// the tenant API key in this header; direct-mode requests must not carry it.
const serverProxyAuthHeader = "OPEN-SANDBOX-API-KEY"

// hasHeaderFold reports whether headers already carries name under any HTTP
// casing. Header names are case-insensitive, and endpoint-provided headers may
// use any casing, so a plain map lookup would add a second, conflicting entry.
func hasHeaderFold(headers map[string]string, name string) bool {
	for key := range headers {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

// deleteHeaderFold removes every casing of name from headers.
func deleteHeaderFold(headers map[string]string, name string) {
	for key := range headers {
		if strings.EqualFold(key, name) {
			delete(headers, key)
		}
	}
}

// SandboxCreateOptions configures sandbox creation.
type SandboxCreateOptions struct {
	// InheritSnapshotResources omits the SDK defaults for snapshot restores.
	InheritSnapshotResources bool
	// Image is the container image URI (required).
	Image string
	// SnapshotID restores the sandbox from a previously created snapshot.
	SnapshotID string

	// Entrypoint is the command to run. Image creation defaults to DefaultEntrypoint.
	Entrypoint []string

	// Resource limits (e.g. {"cpu": "500m", "memory": "256Mi"}).
	// Defaults to DefaultResourceLimits.
	ResourceLimits ResourceLimits

	// ResourceRequests sets Kubernetes resource requests (guaranteed minimums).
	// When set, enables Burstable QoS (requests < limits).
	// When nil, limits are used for both limits and requests (Guaranteed QoS).
	ResourceRequests ResourceLimits

	// TimeoutSeconds is the sandbox TTL. Nil means use DefaultTimeoutSeconds.
	TimeoutSeconds *int

	// Env variables injected into the sandbox.
	Env map[string]string

	// SecureAccess enables secured access for sandbox endpoints.
	SecureAccess bool

	// Metadata for filtering and tagging.
	Metadata map[string]string

	// Lifecycle contains optional pre-start and periodic hooks.
	Lifecycle *SandboxLifecycle

	// NetworkPolicy for egress control.
	NetworkPolicy *NetworkPolicy

	// CredentialProxy enables Credential Vault transparent proxy support.
	CredentialProxy *CredentialProxyConfig

	// Volumes to mount.
	Volumes []Volume

	// ImageAuth provides registry credentials for private images.
	ImageAuth *ImageAuth

	// ManualCleanup, when true, creates the sandbox with no TTL so it stays
	// alive until explicitly killed. The timeout field is omitted from the
	// request (nil), causing the server to treat it as infinite.
	ManualCleanup bool

	// Extensions for provider-specific parameters.
	Extensions map[string]string

	// Platform selects the target OS/arch for the sandbox (e.g. {"os":
	// "windows", "arch": "amd64"}). When nil the server applies its default.
	Platform *PlatformSpec

	// SkipHealthCheck skips health probes but still waits for the execd endpoint.
	SkipHealthCheck bool

	// ReadyTimeout overrides DefaultReadyTimeoutSeconds.
	ReadyTimeout time.Duration

	// HealthCheckInterval overrides DefaultHealthCheckPollingInterval.
	HealthCheckInterval time.Duration

	// HealthCheck is a custom health check function. If nil, execd /ping is used.
	HealthCheck func(ctx context.Context, sb *Sandbox) (bool, error)
}

// Sandbox is the high-level object wrapping lifecycle, execd, and egress clients.
// Use CreateSandbox or ConnectSandbox to obtain an instance.
type Sandbox struct {
	id     string
	config *ConnectionConfig

	lifecycle     *LifecycleClient
	execd         *ExecdClient
	egress        *EgressClient
	origin        SandboxOrigin
	egressRouting EgressRouting
	mu            sync.Mutex
}

// ID returns the sandbox identifier.
func (s *Sandbox) ID() string { return s.id }

// Origin reports what backs this sandbox (see SandboxOrigin).
//
// SandboxOriginTemplate when the sandbox runs on a fsb golden-image template:
// set locally by CreateSandboxFromTemplate, and reported by the server's
// OPEN-SANDBOX-ORIGIN response header otherwise (also honored for snapshot
// restores, which boot the template's published artifact set).
// SandboxOriginUnknown for everything else.
//
// Template-backed sandboxes route egress policy operations through the
// lifecycle control plane (/sandboxes/{id}/networkpolicy) instead of the
// sandbox-side egress sidecar.
func (s *Sandbox) Origin() SandboxOrigin {
	s.mu.Lock()
	origin := s.origin
	s.mu.Unlock()
	if origin == "" {
		return SandboxOriginUnknown
	}
	return origin
}

// templateBacked reports whether this sandbox runs on a fsb golden-image
// template and therefore has no sandbox-side egress sidecar.
func (s *Sandbox) templateBacked() bool {
	s.mu.Lock()
	origin := s.origin
	s.mu.Unlock()
	return origin == SandboxOriginTemplate
}

// usesControlPlaneEgress reports whether egress policy operations should route
// through the lifecycle control plane (/sandboxes/{id}/networkpolicy) rather
// than a sandbox-side egress sidecar on port 18080.
func (s *Sandbox) usesControlPlaneEgress() bool {
	s.mu.Lock()
	origin, egressRouting := s.origin, s.egressRouting
	s.mu.Unlock()
	return origin == SandboxOriginTemplate || strings.EqualFold(string(egressRouting), string(EgressRoutingControlPlane))
}

// CreateSandbox creates a new sandbox and waits for it to be ready.
func CreateSandbox(ctx context.Context, config ConnectionConfig, opts SandboxCreateOptions) (*Sandbox, error) {
	hasPoolRef := strings.TrimSpace(opts.Extensions["poolRef"]) != ""
	snapshotID := opts.SnapshotID
	if hasPoolRef {
		if strings.TrimSpace(snapshotID) != "" {
			return nil, &InvalidArgumentError{
				Field:   "SnapshotID",
				Message: "cannot be used together with extensions.poolRef",
			}
		}
		snapshotID = ""
	} else if (opts.Image == "") == (snapshotID == "") {
		return nil, &InvalidArgumentError{
			Field:   "Image/SnapshotID",
			Message: "specify exactly one of image or snapshotID, or use extensions.poolRef for a pool allocation",
		}
	}
	if opts.InheritSnapshotResources && snapshotID == "" {
		return nil, &InvalidArgumentError{Field: "InheritSnapshotResources", Message: "requires a snapshot ID"}
	}

	entrypoint := opts.Entrypoint
	if opts.Image != "" && len(entrypoint) == 0 {
		entrypoint = DefaultEntrypoint
	}
	limits := opts.ResourceLimits
	if (opts.Image != "" || snapshotID != "") && limits == nil && !opts.InheritSnapshotResources {
		limits = DefaultResourceLimits
	}
	var timeout *int
	if opts.ManualCleanup {
		// nil timeout — omitted from JSON via omitempty, server treats as no TTL.
	} else if opts.TimeoutSeconds != nil {
		timeout = opts.TimeoutSeconds
	} else {
		t := DefaultTimeoutSeconds
		timeout = &t
	}

	lc := config.lifecycleClient()
	startupSource := opts.Image
	if startupSource == "" {
		startupSource = snapshotID
	}
	started := time.Now()

	req := CreateSandboxRequest{
		Image:            nil,
		SnapshotID:       snapshotID,
		Entrypoint:       entrypoint,
		ResourceLimits:   limits,
		ResourceRequests: opts.ResourceRequests,
		Timeout:          timeout,
		Env:              opts.Env,
		SecureAccess:     opts.SecureAccess,
		Metadata:         opts.Metadata,
		Lifecycle:        opts.Lifecycle,
		NetworkPolicy:    opts.NetworkPolicy,
		CredentialProxy:  opts.CredentialProxy,
		Volumes:          opts.Volumes,
		Extensions:       opts.Extensions,
		Platform:         opts.Platform,
	}
	if opts.Image != "" {
		req.Image = &ImageSpec{URI: opts.Image, Auth: opts.ImageAuth}
	}

	created, err := lc.CreateSandbox(ctx, req)
	if err != nil {
		reportSandboxCreateMetric(config, "", startupSource, time.Since(started).Milliseconds(), false)
		return nil, fmt.Errorf("opensandbox: create sandbox: %w", err)
	}
	if created.ID == "" {
		reportSandboxCreateMetric(config, "", startupSource, time.Since(started).Milliseconds(), false)
		return nil, fmt.Errorf("opensandbox: create sandbox: missing sandbox ID in response")
	}

	return finishCreate(ctx, config, lc, created, startupSource, SandboxOriginUnknown, started, opts.readyOptions())
}

// SandboxFromTemplateOptions configures template-based sandbox creation.
// Without env or Extensions["bootstrap.execd.runtime-init"] = "enable", template
// creates remain compatible with legacy pools. Passing env requires that opt-in
// extension on a runtime-init-capable pool.
type SandboxFromTemplateOptions struct {
	// TimeoutSeconds is the sandbox TTL. Required: the server rejects
	// template-based creation without a timeout.
	TimeoutSeconds int

	// Env applies only to new standard commands and bash/PTY sessions without restarting the entrypoint.
	Env map[string]string

	// Metadata for filtering and tagging.
	Metadata map[string]string

	// NetworkPolicy for egress control.
	NetworkPolicy *NetworkPolicy

	// Extensions for provider-specific parameters.
	Extensions map[string]string

	// IdlePolicy is the optional idle behavior (OSEP-0024, fast-sandbox
	// only). Control-plane state, not workload shape, so template mode
	// accepts it.
	IdlePolicy *IdlePolicy

	// SecureAccess enables secured access for sandbox endpoints.
	SecureAccess bool

	// SkipHealthCheck skips health probes but still waits for the execd endpoint.
	SkipHealthCheck bool

	// ReadyTimeout overrides DefaultReadyTimeoutSeconds.
	ReadyTimeout time.Duration

	// HealthCheckInterval overrides DefaultHealthCheckPollingInterval.
	HealthCheckInterval time.Duration

	// HealthCheck is a custom health check function. If nil, execd /ping is used.
	HealthCheck func(ctx context.Context, sb *Sandbox) (bool, error)
}

// CreateSandboxFromTemplate creates a new sandbox from a Succeeded fsb
// template and waits for it to be ready.
//
// Without env or Extensions["bootstrap.execd.runtime-init"] = "enable", template
// creates remain compatible with legacy pools. Passing env requires that opt-in
// extension on a runtime-init-capable pool.
// Env applies only to new standard commands and bash/PTY sessions without restarting the prewarmed entrypoint.
func CreateSandboxFromTemplate(ctx context.Context, config ConnectionConfig, templateID string, opts SandboxFromTemplateOptions) (*Sandbox, error) {
	if templateID == "" {
		return nil, &InvalidArgumentError{Field: "templateID", Message: "template ID is required"}
	}
	if opts.TimeoutSeconds <= 0 {
		return nil, &InvalidArgumentError{Field: "TimeoutSeconds", Message: "timeout is required when creating from a template"}
	}
	if err := opts.IdlePolicy.Validate(); err != nil {
		return nil, err
	}

	lc := config.lifecycleClient()
	startupSource := "template:" + templateID
	started := time.Now()

	req := CreateSandboxRequest{
		TemplateID:    templateID,
		Timeout:       &opts.TimeoutSeconds,
		Env:           opts.Env,
		SecureAccess:  opts.SecureAccess,
		Metadata:      opts.Metadata,
		NetworkPolicy: opts.NetworkPolicy,
		Extensions:    opts.Extensions,
	}
	if opts.IdlePolicy != nil {
		req.Lifecycle = &SandboxLifecycle{IdlePolicy: opts.IdlePolicy}
	}

	created, err := lc.CreateSandbox(ctx, req)
	if err != nil {
		reportSandboxCreateMetric(config, "", startupSource, time.Since(started).Milliseconds(), false)
		return nil, fmt.Errorf("opensandbox: create sandbox from template: %w", err)
	}
	if created.ID == "" {
		reportSandboxCreateMetric(config, "", startupSource, time.Since(started).Milliseconds(), false)
		return nil, fmt.Errorf("opensandbox: create sandbox from template: missing sandbox ID in response")
	}

	return finishCreate(ctx, config, lc, created, startupSource, SandboxOriginTemplate, started, opts.readyOptions())
}

// readyOptions is the shared subset of create options that controls the
// post-create readiness flow.
type readyOptions struct {
	skipHealthCheck     bool
	readyTimeout        time.Duration
	healthCheckInterval time.Duration
	healthCheck         func(ctx context.Context, sb *Sandbox) (bool, error)
}

func (o SandboxCreateOptions) readyOptions() readyOptions {
	return readyOptions{
		skipHealthCheck:     o.SkipHealthCheck,
		readyTimeout:        o.ReadyTimeout,
		healthCheckInterval: o.HealthCheckInterval,
		healthCheck:         o.HealthCheck,
	}
}

func (o SandboxFromTemplateOptions) readyOptions() readyOptions {
	return readyOptions{
		skipHealthCheck:     o.SkipHealthCheck,
		readyTimeout:        o.ReadyTimeout,
		healthCheckInterval: o.HealthCheckInterval,
		healthCheck:         o.HealthCheck,
	}
}

// finishCreate completes the shared create flow: wait for the sandbox to
// reach Running, resolve execd, verify readiness, and report create metrics.
// origin is the locally known sandbox origin (SandboxOriginUnknown unless the
// caller created the sandbox from a template); the server can refine it via
// the OPEN-SANDBOX-ORIGIN header during execd resolution. On failure the
// created sandbox is deleted best-effort.
func finishCreate(ctx context.Context, config ConnectionConfig, lc *LifecycleClient, created *SandboxInfo, startupSource string, origin SandboxOrigin, started time.Time, opts readyOptions) (*Sandbox, error) {
	sb := &Sandbox{
		id:        created.ID,
		config:    &config,
		lifecycle: lc,
		origin:    origin,
	}

	if err := sb.waitForRunning(ctx, opts.readyTimeout); err != nil {
		// Best-effort cleanup
		_ = lc.DeleteSandbox(context.Background(), created.ID)
		reportSandboxCreateMetric(config, created.ID, startupSource, time.Since(started).Milliseconds(), false)
		return nil, err
	}

	ready := ReadyOptions{
		Timeout:         opts.readyTimeout,
		PollingInterval: opts.healthCheckInterval,
		HealthCheck:     opts.healthCheck,
	}
	timeout, interval := readinessDurations(ready)
	deadline := time.Now().Add(timeout)
	if err := sb.waitForExecd(ctx, deadline, timeout, interval); err != nil {
		_ = lc.DeleteSandbox(context.Background(), created.ID)
		reportSandboxCreateMetric(config, created.ID, startupSource, time.Since(started).Milliseconds(), false)
		return nil, fmt.Errorf("opensandbox: resolve execd: %w", err)
	}

	if !opts.skipHealthCheck {
		if err := sb.waitUntilReady(ctx, ready, deadline, timeout); err != nil {
			_ = lc.DeleteSandbox(context.Background(), created.ID)
			reportSandboxCreateMetric(config, created.ID, startupSource, time.Since(started).Milliseconds(), false)
			return nil, err
		}
	}
	reportSandboxCreateMetric(config, created.ID, startupSource, time.Since(started).Milliseconds(), true)

	return sb, nil
}

// ConnectSandbox connects to an existing sandbox by ID.
func ConnectSandbox(ctx context.Context, config ConnectionConfig, sandboxID string, opts ...ReadyOptions) (*Sandbox, error) {
	if sandboxID == "" {
		return nil, &InvalidArgumentError{Field: "sandboxID", Message: "sandbox ID is required"}
	}
	if err := validateReadyOptions(opts); err != nil {
		return nil, err
	}

	lc := config.lifecycleClient()

	sb := &Sandbox{
		id:        sandboxID,
		config:    &config,
		lifecycle: lc,
	}

	ready := ReadyOptions{}
	if len(opts) > 0 {
		ready = opts[0]
	}
	timeout, interval := readinessDurations(ready)
	deadline := time.Now().Add(timeout)
	if err := sb.waitForExecd(ctx, deadline, timeout, interval); err != nil {
		return nil, err
	}
	if len(opts) > 0 {
		if err := sb.waitUntilReady(ctx, ready, deadline, timeout); err != nil {
			return nil, err
		}
	}

	return sb, nil
}

func (s *Sandbox) waitForExecd(ctx context.Context, deadline time.Time, timeout, interval time.Duration) error {
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !time.Now().Before(deadline) {
			return &SandboxReadyTimeoutError{SandboxID: s.id, Elapsed: timeout.String(), LastErr: lastErr}
		}
		err := s.resolveExecd(waitCtx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && time.Now().Before(deadline) {
			return nil
		}
		if err != nil && waitCtx.Err() != nil && lastErr == nil {
			lastErr = err
		}
		if err != nil && waitCtx.Err() == nil {
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != 404 || apiErr.Response.Code != "KUBERNETES::POD_IP_NOT_AVAILABLE" {
				return err
			}
			lastErr = err
		}
		timer := time.NewTimer(readinessSleep(interval, deadline))
		select {
		case <-waitCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

// ResumeSandbox resumes a paused sandbox and reconnects to it.
func ResumeSandbox(ctx context.Context, config ConnectionConfig, sandboxID string, opts ...ReadyOptions) (*Sandbox, error) {
	// Validate before the resume call, which changes sandbox state.
	if err := validateReadyOptions(opts); err != nil {
		return nil, err
	}
	lc := config.lifecycleClient()
	if err := lc.ResumeSandbox(ctx, sandboxID); err != nil {
		return nil, fmt.Errorf("opensandbox: resume sandbox: %w", err)
	}
	return ConnectSandbox(ctx, config, sandboxID, opts...)
}

// ResumeSandboxWithTimeout resumes a Fast Sandbox with a new lifetime in seconds.
// The lifetime is independent of the readiness budget in opts.
func ResumeSandboxWithTimeout(ctx context.Context, config ConnectionConfig, sandboxID string, timeoutSeconds int, opts ...ReadyOptions) (*Sandbox, error) {
	// Validate before the resume call, which changes sandbox state.
	if err := validateReadyOptions(opts); err != nil {
		return nil, err
	}
	if err := config.lifecycleClient().ResumeSandboxWithTimeout(ctx, sandboxID, timeoutSeconds); err != nil {
		return nil, fmt.Errorf("opensandbox: resume sandbox: %w", err)
	}
	return ConnectSandbox(ctx, config, sandboxID, opts...)
}

// ResumeWithTimeout resumes this Fast Sandbox with a new lifetime in seconds and reconnects.
func (s *Sandbox) ResumeWithTimeout(ctx context.Context, timeoutSeconds int, opts ...ReadyOptions) (*Sandbox, error) {
	return ResumeSandboxWithTimeout(ctx, *s.config, s.id, timeoutSeconds, opts...)
}

// Resume resumes this sandbox if it was paused and reconnects to it.
func (s *Sandbox) Resume(ctx context.Context, opts ...ReadyOptions) (*Sandbox, error) {
	return ResumeSandbox(ctx, *s.config, s.id, opts...)
}

// Kill requests irreversible sandbox termination.
// Returns when deletion is accepted; runtime cleanup may continue afterward.
func (s *Sandbox) Kill(ctx context.Context) error {
	if s.lifecycle.cache != nil {
		s.lifecycle.cache.Invalidate(s.id)
	}
	return s.lifecycle.DeleteSandbox(ctx, s.id)
}

// Close is a no-op; it does not terminate the sandbox.
func (s *Sandbox) Close() error {
	return nil
}

// Pause pauses the sandbox while preserving its state.
// Endpoint cache is invalidated because endpoints may change across pause/resume.
func (s *Sandbox) Pause(ctx context.Context) error {
	if s.lifecycle.cache != nil {
		s.lifecycle.cache.Invalidate(s.id)
	}
	return s.lifecycle.PauseSandbox(ctx, s.id)
}

// GetInfo returns the sandbox's current info (status, metadata, image, etc.).
func (s *Sandbox) GetInfo(ctx context.Context) (*SandboxInfo, error) {
	return s.lifecycle.GetSandbox(ctx, s.id)
}

// PatchMetadata patches this sandbox's metadata. Non-nil values add or replace
// keys. Nil values delete keys.
func (s *Sandbox) PatchMetadata(ctx context.Context, patch MetadataPatch) (*SandboxInfo, error) {
	return s.lifecycle.PatchSandboxMetadata(ctx, s.id, patch)
}

// IsHealthy checks whether the sandbox's execd service is responsive.
func (s *Sandbox) IsHealthy(ctx context.Context) bool {
	if s.execd == nil {
		return false
	}
	return s.execd.Ping(ctx) == nil
}

// Ping checks if the execd service is responsive.
func (s *Sandbox) Ping(ctx context.Context) error {
	if s.execd == nil {
		return fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.Ping(ctx)
}

// Renew sets the sandbox's expiration to the given duration from now.
// This may shorten or extend the remaining lifetime. The creation-time
// server timeout limit does not apply.
func (s *Sandbox) Renew(ctx context.Context, duration time.Duration) (*RenewExpirationResponse, error) {
	return s.lifecycle.RenewExpiration(ctx, s.id, time.Now().Add(duration))
}

// CreateSnapshot creates a persistent snapshot from this sandbox.
func (s *Sandbox) CreateSnapshot(ctx context.Context, req CreateSnapshotRequest) (*SnapshotInfo, error) {
	return s.lifecycle.CreateSnapshot(ctx, s.id, req)
}

// GetEndpoint retrieves the public access endpoint for a service port.
func (s *Sandbox) GetEndpoint(ctx context.Context, port int) (*Endpoint, error) {
	useProxy := s.config.UseServerProxy
	return s.lifecycle.GetEndpoint(ctx, s.id, port, &useProxy)
}

// GetSignedEndpoint retrieves a signed endpoint URL with an OSEP-0011 route
// token that expires at the given Unix epoch timestamp (seconds).
func (s *Sandbox) GetSignedEndpoint(ctx context.Context, port int, expires int64) (*Endpoint, error) {
	return s.lifecycle.GetSignedEndpoint(ctx, s.id, port, expires)
}

// ReadyOptions configures WaitUntilReady behavior.
// Timely timeout requires custom health checks and transports to honor context cancellation.
type ReadyOptions struct {
	Timeout         time.Duration
	PollingInterval time.Duration
	HealthCheck     func(ctx context.Context, sb *Sandbox) (bool, error)
}

func validateReadyOptions(opts []ReadyOptions) error {
	if len(opts) > 1 {
		return &InvalidArgumentError{
			Field:   "opts",
			Message: "at most one ReadyOptions is supported",
		}
	}
	if len(opts) == 1 && opts[0].Timeout < 0 {
		// A negative budget expires at once. Callers check this before a resume
		// request, which changes sandbox state, so it must be caught here too.
		return &InvalidArgumentError{
			Field:   "Timeout",
			Message: fmt.Sprintf("must not be negative, got %s", opts[0].Timeout),
		}
	}
	return nil
}

// WaitUntilReady polls until the sandbox is ready or the timeout expires.
// By default it checks execd /ping; if HealthCheck is provided, it uses that instead.
func (s *Sandbox) WaitUntilReady(ctx context.Context, opts ReadyOptions) error {
	timeout, _ := readinessDurations(opts)
	return s.waitUntilReady(ctx, opts, time.Now().Add(timeout), timeout)
}

func readinessDurations(opts ReadyOptions) (time.Duration, time.Duration) {
	timeout, interval := opts.Timeout, opts.PollingInterval
	if timeout == 0 {
		timeout = time.Duration(DefaultReadyTimeoutSeconds) * time.Second
	}
	if interval <= 0 {
		interval = DefaultHealthCheckPollingInterval
	}
	return timeout, interval
}

// isReadinessAuthError reports whether err is the built-in readiness probe's
// 401/403 verdict. It does not unwrap: a custom HealthCheck that keeps failing
// until the deadline surfaces a *SandboxReadyTimeoutError wrapping its last
// error, and that must stay a retryable condition.
func isReadinessAuthError(err error) bool {
	apiErr, ok := err.(*APIError)
	return ok && (apiErr.StatusCode == 401 || apiErr.StatusCode == 403)
}

func (s *Sandbox) waitUntilReady(ctx context.Context, opts ReadyOptions, deadline time.Time, timeout time.Duration) error {
	_, interval := readinessDurations(opts)
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var lastErr error
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var healthy bool
		var err error
		if opts.HealthCheck != nil {
			healthy, err = opts.HealthCheck(waitCtx, s)
		} else {
			err = s.execd.Ping(waitCtx)
			healthy = err == nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			// Fast-fail on 401/403 applies only to the built-in /ping probe: a custom
			// HealthCheck may poll an app whose authorization is still starting up, so
			// it keeps the retry-until-deadline behavior.
			if opts.HealthCheck == nil && isReadinessAuthError(err) {
				return err
			}
			lastErr = err
		}
		if healthy && time.Now().Before(deadline) {
			return nil
		}
		timer := time.NewTimer(readinessSleep(interval, deadline))
		select {
		case <-waitCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &SandboxReadyTimeoutError{SandboxID: s.id, Elapsed: timeout.String(), LastErr: lastErr}
}

func (s *Sandbox) waitForRunning(ctx context.Context, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = time.Duration(DefaultReadyTimeoutSeconds) * time.Second
	}

	// Always enforce the running-state budget, including when the caller has
	// a longer deadline. WithTimeout preserves an earlier parent deadline.
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	for {
		if err := waitCtx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return &SandboxRunningTimeoutError{
					SandboxID: s.id,
					Elapsed:   time.Since(start).String(),
					LastErr:   err,
				}
			}
			return fmt.Errorf("opensandbox: sandbox %s did not reach Running state: %w", s.id, err)
		}

		info, err := s.lifecycle.GetSandbox(waitCtx, s.id)
		if err != nil {
			if waitCtx.Err() != nil {
				// Classify a deadline or cancellation during the request the
				// same way as one observed between status polls.
				continue
			}
			return fmt.Errorf("opensandbox: get sandbox status: %w", err)
		}
		if info.Status.State == StateRunning {
			return nil
		}
		if status := info.Status; status.State == StateFailed || status.State == StateTerminated {
			detail := string(status.State)
			message := strings.TrimSpace(status.Message)
			if status.Reason != "" || message == "" {
				detail += " (" + status.Reason + ")"
			}
			if message != "" {
				detail += ": " + message
			}
			return fmt.Errorf("opensandbox: sandbox %s entered terminal state: %s", s.id, detail)
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-waitCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (s *Sandbox) resolveExecd(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.execd != nil {
		return nil
	}

	useProxy := s.config.UseServerProxy
	endpoint, err := s.lifecycle.getEndpointFromServer(ctx, s.id, DefaultExecdPort, &useProxy)
	if err != nil {
		return err
	}

	// The server is authoritative about the runtime backing: for fsb-
	// prefixed sandboxes it reports "template" even when the create used a
	// snapshotId (a restore boots the template's published artifact set).
	// Never overwrite locally known origin with a missing header.
	if endpoint.Origin != "" {
		s.origin = endpoint.Origin
	}
	if endpoint.EgressRouting != "" {
		s.egressRouting = endpoint.EgressRouting
	}

	execdURL := s.config.RewriteEndpointURL(endpoint.Endpoint)
	if !strings.HasPrefix(execdURL, "http") {
		execdURL = s.config.GetProtocol() + "://" + execdURL
	}

	headers := make(map[string]string, len(endpoint.Headers)+1)
	for k, v := range endpoint.Headers {
		headers[k] = v
	}
	if s.config.UseServerProxy {
		// The server proxy authenticates data-plane requests with the tenant
		// API key in OPEN-SANDBOX-API-KEY, the only header its auth middleware
		// reads. Never reuse the execd token header here: the proxy forwards
		// unknown headers to the backend, so that would send the tenant key
		// into the untrusted sandbox (and still leave proxied requests
		// unauthenticated).
		//
		// A caller-supplied key wins, whether it arrives in the endpoint
		// headers or in ConnectionConfig.Headers. Both maps are merged into the
		// request headers, so adding the fallback under a second casing would
		// leave the effective value to map iteration order.
		if !hasHeaderFold(headers, serverProxyAuthHeader) &&
			!hasHeaderFold(s.config.Headers, serverProxyAuthHeader) {
			if apiKey := s.config.GetAPIKey(); apiKey != "" {
				headers[serverProxyAuthHeader] = apiKey
			}
		}
	}

	s.execd = s.config.execdClient(execdURL, headers)
	return nil
}

func (s *Sandbox) resolveEgress(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.egress != nil {
		return nil
	}

	useProxy := s.config.UseServerProxy
	endpoint, err := s.lifecycle.GetEndpoint(ctx, s.id, DefaultEgressPort, &useProxy)
	if err != nil {
		return err
	}

	egressURL := s.config.RewriteEndpointURL(endpoint.Endpoint)
	if !strings.HasPrefix(egressURL, "http") {
		egressURL = s.config.GetProtocol() + "://" + egressURL
	}

	headers := make(map[string]string, len(endpoint.Headers)+1)
	for k, v := range endpoint.Headers {
		headers[k] = v
	}
	if s.config.UseServerProxy {
		// Same server-proxy auth contract as resolveExecd: the tenant key goes
		// in OPEN-SANDBOX-API-KEY, never in the egress auth header, which the
		// proxy forwards into the sandbox. Caller-supplied keys in the endpoint
		// headers or ConnectionConfig.Headers are preserved for the same reason
		// as there.
		if !hasHeaderFold(headers, serverProxyAuthHeader) &&
			!hasHeaderFold(s.config.Headers, serverProxyAuthHeader) {
			if apiKey := s.config.GetAPIKey(); apiKey != "" {
				headers[serverProxyAuthHeader] = apiKey
			}
		}
	}

	s.egress = s.config.egressClient(egressURL, headers)
	return nil
}

func readinessSleep(interval time.Duration, deadline time.Time) time.Duration {
	if remaining := time.Until(deadline); remaining < interval {
		return remaining
	}
	return interval
}
