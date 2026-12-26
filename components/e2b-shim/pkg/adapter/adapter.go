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

package adapter

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/alibaba/opensandbox/e2b-shim/pkg/config"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/native"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/rules"
)

const (
	DefaultReadinessTimeout      = 30 * time.Second
	DefaultReadinessPollInterval = 100 * time.Millisecond
	DefaultCleanupTimeout        = 10 * time.Second
	DefaultMaxBodyBytes          = int64(1 << 20)

	apiKeyHeader         = "X-API-KEY"       // #nosec G101 -- HTTP header name, not a credential
	idempotencyKeyHeader = "Idempotency-Key" // #nosec G101 -- HTTP header name, not a credential
	requestIDHeader      = "X-Request-ID"    // #nosec G101 -- HTTP header name, not a credential
	shouldRetryHeader    = "Should-Retry"    // #nosec G101 -- HTTP header name, not a credential
	maxLoggedSandboxID   = 128

	opCreate, opDelete      = "create", "delete"
	opConnect, opPause      = "connect", "pause"
	opGetInfo, opList       = "get_info", "list"
	opSetTimeout, opUnknown = "set_timeout", "unknown"
)

// Options configures the standalone control-plane handler. The first four
// fields are required. Nonpositive limits use the package defaults.
type Options struct {
	Config      *config.Config
	Native      native.Lifecycle
	Initializer EnvdInitializer
	Admission   AdmissionController

	// ReadinessTimeout covers all steps after native allocation through Open.
	ReadinessTimeout      time.Duration
	ReadinessPollInterval time.Duration
	// CleanupTimeout applies independently to Close and to native cleanup.
	CleanupTimeout time.Duration
	MaxBodyBytes   int64
	Logger         *slog.Logger
	Clock          func() time.Time
}

// Handler serves E2B control-plane routes beneath the compatibility prefix.
// Construct one with New for a single trusted administrative scope.
type Handler struct {
	prefix, adapterID, domain, hmacKeyVersion               string
	apiKeyHash                                              [32]byte
	catalog                                                 *rules.TemplateCatalog
	tokenDeriver                                            *rules.TokenDeriver
	native                                                  native.Lifecycle
	initializer                                             EnvdInitializer
	admission                                               AdmissionController
	logger                                                  *slog.Logger
	readinessTimeout, readinessPollInterval, cleanupTimeout time.Duration
	maxBodyBytes                                            int64
	clock                                                   func() time.Time
	reqSeq                                                  *atomic.Uint64

	// Serialize admission changes only while this handler is processing an
	// ID. The native backend remains the source of truth for its lifetime.
	inFlight *sync.Map
}

type errorResponse struct {
	Code      int    `json:"code"`
	Message   string `json:"message"`
	ErrorCode string `json:"error_code"`
}

type createSandboxResponse struct {
	TemplateID      string `json:"templateID"`
	SandboxID       string `json:"sandboxID"`
	ClientID        string `json:"clientID"`
	EnvdVersion     string `json:"envdVersion"`
	EnvdAccessToken string `json:"envdAccessToken"`
	Domain          string `json:"domain,omitempty"`
}

var envdVersionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// New validates opts and builds a prefix-mounted E2B control-plane Handler.
func New(opts Options) (*Handler, error) {
	if opts.Config == nil || opts.Native == nil || opts.Initializer == nil || opts.Admission == nil {
		return nil, errors.New("adapter: config, native, initializer, and admission are required")
	}
	// Validate normalizes paths in place. Keep the caller's configuration intact.
	cfg := *opts.Config
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("adapter: %w", err)
	}
	for _, template := range cfg.Templates {
		if v := template.ExpectedEnvdVersion; !envdVersionPattern.MatchString(v) || strings.HasPrefix(v, "0.0.") {
			return nil, errors.New("adapter: expected_envd_version must be MAJOR.MINOR.PATCH and at least 0.1.0")
		}
	}
	prefix := cfg.CompatPrefix
	if first, _, _ := strings.Cut(prefix[1:], "/"); first == "v1" || first == "v2" || first == "sandboxes" {
		return nil, errors.New("adapter: compat_prefix must not use a reserved native namespace")
	}
	rawAPIKey := cfg.AdapterAPIKey.Reveal()
	if strings.ContainsFunc(rawAPIKey, unicode.IsControl) {
		return nil, errors.New("adapter: adapter_api_key must not contain control characters")
	}
	// net/http removes surrounding spaces from header values before authentication.
	if strings.HasPrefix(rawAPIKey, " ") || strings.HasSuffix(rawAPIKey, " ") {
		return nil, errors.New("adapter: adapter_api_key must not start or end with a space")
	}
	catalog, err := rules.NewTemplateCatalog(cfg.Templates, rules.TimeoutPolicy{
		DefaultSeconds: cfg.TimeoutDefaultSeconds,
		MinSeconds:     cfg.TimeoutMinSeconds,
		MaxSeconds:     cfg.TimeoutMaxSeconds,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: invalid template catalog: %w", err)
	}
	deriver, err := rules.NewTokenDeriver(cfg.HMACKey, cfg.HMACKeyVersion, cfg.AdapterID)
	if err != nil {
		return nil, fmt.Errorf("adapter: invalid token deriver: %w", err)
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	clk := opts.Clock
	if clk == nil {
		clk = time.Now
	}
	h := &Handler{
		prefix:                prefix,
		adapterID:             cfg.AdapterID,
		domain:                cfg.Domain,
		hmacKeyVersion:        cfg.HMACKeyVersion,
		apiKeyHash:            sha256.Sum256([]byte(rawAPIKey)),
		catalog:               catalog,
		tokenDeriver:          deriver,
		native:                opts.Native,
		initializer:           opts.Initializer,
		admission:             opts.Admission,
		logger:                logger,
		readinessTimeout:      positiveOr(opts.ReadinessTimeout, DefaultReadinessTimeout),
		readinessPollInterval: positiveOr(opts.ReadinessPollInterval, DefaultReadinessPollInterval),
		cleanupTimeout:        positiveOr(opts.CleanupTimeout, DefaultCleanupTimeout),
		maxBodyBytes:          positiveOr(opts.MaxBodyBytes, DefaultMaxBodyBytes),
		clock:                 clk,
		reqSeq:                new(atomic.Uint64),
		inFlight:              new(sync.Map),
	}
	return h, nil
}

func positiveOr[T ~int64](v, fallback T) T {
	if v > 0 {
		return v
	}
	return fallback
}

func (h Handler) String() string               { return redacted }
func (h Handler) GoString() string             { return redacted }
func (h Handler) Format(f fmt.State, _ rune)   { _, _ = io.WriteString(f, redacted) }
func (h Handler) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }
func (h Handler) MarshalText() ([]byte, error) { return []byte(redacted), nil }
func (h Handler) LogValue() slog.Value         { return slog.StringValue(redacted) }

// Prefix returns the configured compatibility path without a trailing slash.
func (h *Handler) Prefix() string {
	if h == nil {
		return ""
	}
	return h.prefix
}

// Match the escaped path before decoding an ID. A cleaning redirect from
// ServeMux could turn a malformed mutation path into a different request.
func (h *Handler) matchRoute(path string) (methods map[string]string, rawID string) {
	// Split before unescaping so an encoded slash cannot supply a boundary.
	for want := range strings.SplitSeq(h.prefix, "/") {
		part, rest, ok := strings.Cut(path, "/")
		if got, err := url.PathUnescape(part); !ok || err != nil || got != want {
			return nil, ""
		}
		path = rest
	}
	parts := strings.SplitN(path, "/", 5)
	switch {
	case path == "v2/sandboxes":
		return map[string]string{http.MethodPost: opCreate, http.MethodGet: opList}, ""
	case len(parts) == 2 && parts[0] == "sandboxes" && parts[1] != "":
		return map[string]string{http.MethodDelete: opDelete, http.MethodGet: opGetInfo}, parts[1]
	case len(parts) == 3 && parts[0] == "sandboxes" && parts[1] != "":
		switch parts[2] {
		case "pause":
			return map[string]string{http.MethodPost: opPause}, parts[1]
		case "timeout":
			return map[string]string{http.MethodPost: opSetTimeout}, parts[1]
		}
	case len(parts) == 4 && parts[0] == "v2" && parts[1] == "sandboxes" && parts[2] != "" && parts[3] == "connect":
		return map[string]string{http.MethodPost: opConnect}, parts[2]
	}
	return nil, ""
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h == nil || h.clock == nil {
		h.respondJSON(w, http.StatusInternalServerError, "", false, errorResponse{
			Code: http.StatusInternalServerError, Message: "handler must be constructed with New", ErrorCode: "handler_not_initialized",
		})
		return
	}
	start, reqID := h.clock(), h.nextRequestID()
	methods, rawID := h.matchRoute(r.URL.EscapedPath())
	if methods == nil {
		h.respondError(w, start, reqID, opUnknown, "", http.StatusNotFound, "route not found", "not_found", false)
		return
	}
	op, ok := methods[r.Method]
	if !ok {
		w.Header().Set("Allow", strings.Join(slices.Sorted(maps.Keys(methods)), ", "))
		h.respondError(w, start, reqID, opUnknown, "", http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed", false)
		return
	}
	if !h.authenticate(r) {
		h.respondError(w, start, reqID, op, "", http.StatusUnauthorized, "unauthorized", "unauthorized", false)
		return
	}
	switch op {
	case opCreate:
		h.handleCreate(w, r, start, reqID)
	case opDelete:
		sandboxID, err := url.PathUnescape(rawID)
		if err != nil || !isValidSandboxID(sandboxID) {
			h.respondError(w, start, reqID, opDelete, "", http.StatusBadRequest, "invalid sandbox ID", "invalid_sandbox_id", false)
			return
		}
		h.handleDelete(w, r, start, reqID, sandboxID)
	default:
		h.respondError(w, start, reqID, op, "", http.StatusNotImplemented,
			op+" is not supported in the Gate 1a profile", "operation_not_supported", false)
	}
}

func (h *Handler) handleCreate(w http.ResponseWriter, r *http.Request, start time.Time, reqID string) {
	if len(headerValuesIgnoreCase(r.Header, idempotencyKeyHeader)) > 0 {
		h.respondError(w, start, reqID, opCreate, "", http.StatusBadRequest, "Idempotency-Key is not supported in this profile", "idempotency_key_unsupported", false)
		return
	}
	rawBody, statusErr, msg, code := h.readCreateBody(r.Body)
	if statusErr != 0 {
		h.respondError(w, start, reqID, opCreate, "", statusErr, msg, code, false)
		return
	}
	validated, err := rules.ValidateCreateRequest(rawBody, h.catalog, h.adapterID, h.hmacKeyVersion)
	if err != nil {
		st, errMsg, errCode := classifyCreateValidationError(err)
		h.respondError(w, start, reqID, opCreate, "", st, errMsg, errCode, false)
		return
	}

	stages := make([]slog.Attr, 0, 7)
	record := func(name string, since time.Time) {
		stages = append(stages, slog.Int64(name, max(h.clock().Sub(since).Milliseconds(), 0)))
	}
	timings := func() slog.Attr { return slog.GroupAttrs("stages_ms", stages...) }

	// Strictly single native create attempt: never replay on ambiguous outcomes.
	started := h.clock()
	created, err := h.native.CreateTemplateSandbox(r.Context(), native.CreateTemplateSandboxRequest{
		TemplateID:     validated.Template.NativeTemplateID,
		TimeoutSeconds: validated.TimeoutSeconds,
		Metadata:       validated.NativeMetadata,
	})
	record("allocate", started)
	if native.IsDefiniteFailure(err) {
		st, errMsg, errCode, noRetry := mapNativeDefiniteError(err, true)
		h.respondError(w, start, reqID, opCreate, "", st, errMsg, errCode, noRetry, timings())
		return
	}
	if err != nil || created == nil || !isValidSandboxID(created.ID) {
		h.respondError(w, start, reqID, opCreate, "", http.StatusServiceUnavailable, "sandbox creation outcome is ambiguous", "create_outcome_ambiguous", true, timings())
		return
	}

	sandboxID := created.ID
	if _, busy := h.inFlight.LoadOrStore(sandboxID, struct{}{}); busy {
		// A conflicting native ID cannot safely be initialized or deleted.
		h.respondError(w, start, reqID, opCreate, sandboxID, http.StatusServiceUnavailable,
			"sandbox creation outcome is ambiguous", "create_outcome_ambiguous", true, timings())
		return
	}
	defer h.inFlight.Delete(sandboxID)
	a := allocation{id: sandboxID, revision: validated.Template.Revision}
	failPostAlloc := func(errMsg, errCode string) {
		started := h.clock()
		revoked, deletion := h.cleanupOnCreateFailure(&a)
		record("cleanup", started)
		h.respondError(w, start, reqID, opCreate, sandboxID, http.StatusServiceUnavailable, errMsg, errCode, true,
			slog.Bool("admission_revoked", revoked), slog.String("native_delete", deletion), timings())
	}

	// Native allocation has its own request timeout. Polling, endpoint lookup,
	// initialization and admission share one subsequent readiness budget.
	ctx, cancel := context.WithTimeout(r.Context(), h.readinessTimeout)
	defer cancel()
	failReadiness := func(err error) {
		if errors.Is(err, errIdentityChanged) {
			// An ID alone is no longer enough to target a compensating delete.
			h.respondError(w, start, reqID, opCreate, sandboxID, http.StatusServiceUnavailable,
				"sandbox identity could not be confirmed", "sandbox_identity_unconfirmed", true, timings())
			return
		}
		failPostAlloc("sandbox failed to reach Running readiness", "sandbox_readiness_failed")
	}
	started = h.clock()
	err = h.waitForRunning(ctx, &a, created.Status.State)
	record("wait_running", started)
	if err != nil {
		failReadiness(err)
		return
	}
	token, err := h.tokenDeriver.Derive(sandboxID)
	if err != nil {
		failPostAlloc("failed to derive sandbox access token", "initialization_failed")
		return
	}
	started = h.clock()
	ep, err := h.native.GetEndpoint(ctx, sandboxID, EnvdPort)
	record("endpoint", started)
	if err != nil || ep == nil || ep.URL == "" {
		failPostAlloc("failed to resolve sandbox envd endpoint", "endpoint_resolution_failed")
		return
	}
	started = h.clock()
	initRes, err := h.initializer.Initialize(ctx, EnvdInitRequest{
		SandboxID:           sandboxID,
		AccessToken:         token,
		ExpectedEnvdVersion: validated.Template.ExpectedEnvdVersion,
		DefaultUser:         validated.Template.DefaultUser,
		Endpoint:            &native.Endpoint{URL: ep.URL, Headers: maps.Clone(ep.Headers)},
		EnvVars:             maps.Clone(validated.EnvVars),
	})
	record("envd_init", started)
	if err != nil || initRes == nil || initRes.EnvdVersion == "" || initRes.EnvdVersion != validated.Template.ExpectedEnvdVersion {
		failPostAlloc("failed to initialize sandbox envd daemon", "envd_init_failed")
		return
	}
	started = h.clock()
	after, err := h.readAllocation(ctx, &a)
	record("verify", started)
	if err != nil || after.Status.State != native.StateRunning || !h.live(after) || ctx.Err() != nil {
		failReadiness(err)
		return
	}
	started = h.clock()
	err = h.admission.Open(ctx, AdmissionRecord{
		SandboxID: sandboxID, TemplateRevision: a.revision,
		EnvdVersion: initRes.EnvdVersion, Initialized: true,
	})
	record("admission", started)
	if err != nil || ctx.Err() != nil || !h.live(after) {
		failPostAlloc("failed to open sandbox admission", "admission_open_failed")
		return
	}

	h.respondJSON(w, http.StatusCreated, reqID, false, createSandboxResponse{
		TemplateID: validated.Template.TemplateID, SandboxID: sandboxID, ClientID: h.adapterID,
		EnvdVersion: initRes.EnvdVersion, EnvdAccessToken: token, Domain: h.domain,
	})
	h.logRequest(start, reqID, opCreate, "success", http.StatusCreated, sandboxID, "", timings())
}

func (h *Handler) handleDelete(w http.ResponseWriter, r *http.Request, start time.Time, reqID, sandboxID string) {
	if _, busy := h.inFlight.LoadOrStore(sandboxID, struct{}{}); busy {
		h.respondError(w, start, reqID, opDelete, "", http.StatusConflict, "sandbox lifecycle conflict", "lifecycle_conflict", false)
		return
	}
	defer h.inFlight.Delete(sandboxID)
	ctx := r.Context()
	sbx, err := h.native.GetSandbox(ctx, sandboxID)
	if err != nil || sbx == nil {
		if native.IsNotFound(err) {
			if closeErr := h.admission.Close(ctx, sandboxID); closeErr != nil {
				h.respondError(w, start, reqID, opDelete, "", http.StatusServiceUnavailable,
					"failed to revoke sandbox admission", "admission_close_failed", true)
				return
			}
			h.respondError(w, start, reqID, opDelete, "", http.StatusNotFound, "sandbox not found", "sandbox_not_found", false)
			return
		}
		if native.IsDefiniteFailure(err) {
			st, errMsg, errCode, noRetry := mapNativeDefiniteError(err, false)
			h.respondError(w, start, reqID, opDelete, "", st, errMsg, errCode, noRetry)
			return
		}
		h.respondError(w, start, reqID, opDelete, "", http.StatusServiceUnavailable,
			"failed to query sandbox state", "backend_unavailable", true)
		return
	}

	if own := rules.DecodeSandboxOwnership(sbx.Metadata, h.adapterID, h.hmacKeyVersion, h.catalog); sbx.ID != sandboxID || !own.Owned {
		h.respondError(w, start, reqID, opDelete, "", http.StatusNotFound, "sandbox not found", "sandbox_not_found", false)
		return
	}

	// Revoke data-plane access before asking the native backend to delete.
	if err := h.admission.Close(ctx, sandboxID); err != nil {
		h.respondError(w, start, reqID, opDelete, sandboxID, http.StatusServiceUnavailable,
			"failed to revoke sandbox admission", "admission_close_failed", true)
		return
	}

	// A 204 also requires acceptance or confirmed termination or absence.
	delErr := h.native.DeleteSandbox(ctx, sandboxID)
	switch {
	case delErr == nil:
		h.respondNoContent(w, start, reqID, opDelete, sandboxID)
	case native.IsNotFound(delErr) && sbx.Status.State == native.StateTerminated:
		h.respondError(w, start, reqID, opDelete, "", http.StatusNotFound, "sandbox not found", "sandbox_not_found", false)
	case native.IsDefiniteFailure(delErr) && !native.IsNotFound(delErr):
		st, errMsg, errCode, noRetry := mapNativeDefiniteError(delErr, false)
		h.respondError(w, start, reqID, opDelete, sandboxID, st, errMsg, errCode, noRetry)
	case h.deletionConfirmed(ctx, sbx):
		h.respondNoContent(w, start, reqID, opDelete, sandboxID)
	default:
		h.respondError(w, start, reqID, opDelete, sandboxID, http.StatusServiceUnavailable,
			"sandbox deletion outcome is ambiguous", "delete_outcome_ambiguous", true)
	}
}

// A missing DELETE route can return 404 even for a live sandbox. Reconcile
// that response and ambiguous failures with a GET, without replaying DELETE.
func (h *Handler) deletionConfirmed(ctx context.Context, before *native.Sandbox) bool {
	after, err := h.native.GetSandbox(ctx, before.ID)
	return native.IsNotFound(err) || (err == nil && after != nil && after.ID == before.ID &&
		after.CreatedAt.Equal(before.CreatedAt) && after.Status.State == native.StateTerminated)
}

var errIdentityChanged = errors.New("adapter: sandbox identity changed")

// Anchor CreatedAt on the first native GET. The create response may use
// a different clock. Keep the anchor through readiness errors and cleanup.
type allocation struct {
	id, revision string
	createdAt    time.Time
}

func (h *Handler) readAllocation(ctx context.Context, a *allocation) (*native.Sandbox, error) {
	sbx, err := h.native.GetSandbox(ctx, a.id)
	if err != nil {
		return nil, err
	}
	if sbx == nil {
		return nil, errors.New("adapter: backend returned no sandbox")
	}
	own := rules.DecodeSandboxOwnership(sbx.Metadata, h.adapterID, h.hmacKeyVersion, h.catalog)
	if sbx.ID != a.id || !own.Owned || own.Revision != a.revision || sbx.CreatedAt.IsZero() ||
		(!a.createdAt.IsZero() && !sbx.CreatedAt.Equal(a.createdAt)) {
		return nil, errIdentityChanged
	}
	a.createdAt = sbx.CreatedAt
	return sbx, nil
}

func (h *Handler) live(sbx *native.Sandbox) bool {
	return sbx.ExpiresAt != nil && h.clock().Before(*sbx.ExpiresAt)
}

func (h *Handler) waitForRunning(ctx context.Context, a *allocation, state native.State) error {
	if state != native.StatePending && state != native.StateRunning {
		return fmt.Errorf("adapter: unexpected initial sandbox state %q", state)
	}
	for {
		sbx, err := h.readAllocation(ctx, a)
		if err != nil {
			return err
		}
		if !h.live(sbx) {
			return errors.New("adapter: sandbox requires a live finite expiration")
		}
		switch sbx.Status.State {
		case native.StateRunning:
			return nil
		case native.StatePending:
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(h.readinessPollInterval):
			}
		default:
			return fmt.Errorf("adapter: sandbox transitioned to non-ready state %q", sbx.Status.State)
		}
	}
}

func (h *Handler) cleanupOnCreateFailure(a *allocation) (revoked bool, deletion string) {
	ctx, cancel := context.WithTimeout(context.Background(), h.cleanupTimeout)
	revoked = h.admission.Close(ctx, a.id) == nil
	cancel()

	// Close can block or fail after Open has taken effect. Recheck identity
	// after Close on a fresh budget, even when initialization itself failed.
	ctx, cancel = context.WithTimeout(context.Background(), h.cleanupTimeout)
	defer cancel()
	sbx, err := h.readAllocation(ctx, a)
	switch {
	case native.IsNotFound(err):
		return revoked, "absent"
	case err != nil || ctx.Err() != nil:
		return revoked, "skipped_identity_unconfirmed"
	case sbx.Status.State == native.StateTerminated:
		return revoked, "confirmed"
	}
	err = h.native.DeleteSandbox(ctx, a.id)
	switch {
	case err == nil:
		return revoked, "accepted"
	case native.IsDefiniteFailure(err) && !native.IsNotFound(err):
		return revoked, "rejected"
	case h.deletionConfirmed(ctx, sbx):
		return revoked, "confirmed"
	default:
		return revoked, "unconfirmed"
	}
}

func (h *Handler) authenticate(r *http.Request) bool {
	vals := headerValuesIgnoreCase(r.Header, apiKeyHeader)
	candidate, validCount := "", len(vals) == 1 && vals[0] != ""
	if validCount {
		candidate = vals[0]
	}
	gotHash := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(h.apiKeyHash[:], gotHash[:]) == 1 && validCount
}

func (h *Handler) readCreateBody(body io.ReadCloser) ([]byte, int, string, string) {
	if body == nil {
		return nil, http.StatusBadRequest, "request body is required", "invalid_request"
	}
	defer func() { _ = body.Close() }()
	limited, err := io.ReadAll(io.LimitReader(body, h.maxBodyBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, "failed to read request body", "invalid_request"
	}
	if int64(len(limited)) > h.maxBodyBytes {
		return nil, http.StatusBadRequest, "request body exceeds maximum size", "request_too_large"
	}
	if strings.TrimSpace(string(limited)) == "" {
		return nil, http.StatusBadRequest, "request body is required", "invalid_request"
	}
	return limited, 0, "", ""
}

var createValidationMap = []struct {
	target error
	status int
	msg    string
	code   string
}{
	{rules.ErrTemplateNotFound, http.StatusNotFound, "template not found", "template_not_found"},
	{rules.ErrTemplateNotReady, http.StatusBadRequest, "template is not ready", "template_not_ready"},
	{rules.ErrTemplateProfileIncompatible, http.StatusBadRequest, "template is incompatible with the active profile", "template_profile_incompatible"},
	{rules.ErrMissingTemplateID, http.StatusBadRequest, "templateID is required", "missing_template_id"},
	{rules.ErrUnknownField, http.StatusBadRequest, "unknown field in create request", "unknown_field"},
	{rules.ErrDuplicateField, http.StatusBadRequest, "duplicate JSON field in create request", "duplicate_field"},
	{rules.ErrUnsupportedOption, http.StatusBadRequest, "unsupported create option in the Gate 1a profile", "unsupported_option"},
	{rules.ErrInvalidEnvVar, http.StatusBadRequest, "invalid environment variable in envVars", "invalid_env_var"},
	{rules.ErrTimeoutInvalidType, http.StatusBadRequest, "timeout must be a positive integer", "invalid_timeout"},
	{rules.ErrTimeoutNonPositive, http.StatusBadRequest, "timeout must be a positive integer", "invalid_timeout"},
	{rules.ErrTimeoutBelowMin, http.StatusBadRequest, "timeout is below the profile minimum", "timeout_below_minimum"},
	{rules.ErrTimeoutExceedsMax, http.StatusBadRequest, "timeout exceeds the allowed maximum", "timeout_exceeds_maximum"},
	{rules.ErrReservedMetadataKey, http.StatusBadRequest, "metadata contains a reserved key", "reserved_metadata_key"},
	{rules.ErrInvalidMetadataKey, http.StatusBadRequest, "metadata contains an invalid key", "invalid_metadata_key"},
	{rules.ErrInvalidMetadataValue, http.StatusBadRequest, "metadata contains an invalid value", "invalid_metadata_value"},
}

func classifyCreateValidationError(err error) (int, string, string) {
	for _, m := range createValidationMap {
		if errors.Is(err, m.target) {
			return m.status, m.msg, m.code
		}
	}
	return http.StatusBadRequest, "invalid create request", "invalid_request"
}

func mapNativeDefiniteError(err error, isCreate bool) (int, string, string, bool) {
	var ce *native.CallError
	if !errors.As(err, &ce) || ce == nil {
		return http.StatusBadRequest, "invalid request", "invalid_request", false
	}
	switch ce.HTTPStatus {
	case http.StatusBadRequest:
		return http.StatusBadRequest, "invalid request", "invalid_request", false
	case http.StatusForbidden:
		return http.StatusForbidden, "forbidden", "forbidden", false
	case http.StatusNotFound:
		if isCreate {
			return http.StatusNotFound, "template not found", "template_not_found", false
		}
		return http.StatusNotFound, "sandbox not found", "sandbox_not_found", false
	case http.StatusConflict:
		return http.StatusConflict, "sandbox lifecycle conflict", "lifecycle_conflict", false
	case http.StatusTooManyRequests:
		return http.StatusTooManyRequests, "rate limit exceeded", "rate_limited", false
	default:
		return http.StatusServiceUnavailable, "backend service unavailable", "backend_unavailable", true
	}
}

func (h *Handler) nextRequestID() string { return fmt.Sprintf("e2b-%d", h.reqSeq.Add(1)) }

func (h *Handler) respondNoContent(w http.ResponseWriter, start time.Time, reqID, op, sandboxID string) {
	w.Header().Set(requestIDHeader, reqID)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
	h.logRequest(start, reqID, op, "success", http.StatusNoContent, sandboxID, "")
}

func (h *Handler) respondError(w http.ResponseWriter, start time.Time, reqID, op, sandboxID string, status int, msg, errCode string, setNoRetry bool, details ...slog.Attr) {
	h.respondJSON(w, status, reqID, setNoRetry, errorResponse{Code: status, Message: msg, ErrorCode: errCode})
	outcome := "error"
	if status == http.StatusServiceUnavailable && setNoRetry {
		outcome = "ambiguous_or_unavailable"
	}
	h.logRequest(start, reqID, op, outcome, status, sandboxID, errCode, details...)
}

func (h *Handler) respondJSON(w http.ResponseWriter, status int, reqID string, setNoRetry bool, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		data, status = []byte(`{"code":500,"message":"internal error","error_code":"internal_error"}`), http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set(requestIDHeader, reqID)
	if setNoRetry {
		w.Header().Set(shouldRetryHeader, "false")
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (h *Handler) logRequest(start time.Time, reqID, op, outcome string, status int, sandboxID, errCode string, details ...slog.Attr) {
	attrs := []slog.Attr{
		slog.String("operation", op), slog.String("outcome", outcome),
		slog.Int("status", status), slog.Int64("duration_ms", max(h.clock().Sub(start).Milliseconds(), 0)),
		slog.String("request_id", reqID),
	}
	if isValidSandboxID(sandboxID) && len(sandboxID) <= maxLoggedSandboxID {
		attrs = append(attrs, slog.String("sandbox_id", sandboxID))
	}
	if errCode != "" {
		attrs = append(attrs, slog.String("error_code", errCode))
	}
	h.logger.LogAttrs(context.Background(), slog.LevelInfo, "e2b_request", append(attrs, details...)...)
}

func isValidSandboxID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, "/\\?#") && !hasWhitespaceOrControl(id)
}

func hasWhitespaceOrControl(s string) bool {
	return !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

func headerValuesIgnoreCase(hdr http.Header, target string) []string {
	var out []string
	for k, vals := range hdr {
		if strings.EqualFold(k, target) {
			out = append(out, vals...)
		}
	}
	return out
}
