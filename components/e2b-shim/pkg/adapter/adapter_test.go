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

package adapter_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/e2b-shim/internal/fakenative"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/adapter"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/config"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/native"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/rules"
)

const (
	testAdapterAPIKey = "fake-e2b-adapter-key-SECRET-DO-NOT-LEAK"
	testNativeAPIKey  = "fake-native-api-key-SECRET-DO-NOT-LEAK"
	testHMACKey       = "fake-hmac-signing-key-SECRET-DO-NOT-LEAK"
	testIngressToken  = "fake-ingress-route-secret-DO-NOT-LEAK"
	testEnvSecretVal  = "super-secret-env-var-value-DO-NOT-LEAK"
	testMetaUserVal   = "tenant-private-tag-DO-NOT-LEAK"
	testAdapterID     = "e2b-shim-gate1a"
	testKeyVersion    = "v1"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fakeInitializer struct {
	mu    sync.Mutex
	calls []adapter.EnvdInitRequest
	fn    func(ctx context.Context, req adapter.EnvdInitRequest) (*adapter.EnvdInitResult, error)
}

func (f *fakeInitializer) Initialize(ctx context.Context, req adapter.EnvdInitRequest) (*adapter.EnvdInitResult, error) {
	cloned := req
	if req.Endpoint != nil {
		cloned.Endpoint = &native.Endpoint{URL: req.Endpoint.URL, Headers: maps.Clone(req.Endpoint.Headers)}
	}
	cloned.EnvVars = maps.Clone(req.EnvVars)
	f.mu.Lock()
	f.calls = append(f.calls, cloned)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, cloned)
	}
	return &adapter.EnvdInitResult{EnvdVersion: req.ExpectedEnvdVersion}, nil
}

func (f *fakeInitializer) Calls() []adapter.EnvdInitRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

type hookAdmission struct {
	open    map[string]bool
	onOpen  func(ctx context.Context, rec adapter.AdmissionRecord) error
	onClose func(ctx context.Context, sandboxID string) error
	mu      sync.Mutex
	events  []string
}

func newHookAdmission() *hookAdmission {
	return &hookAdmission{open: make(map[string]bool)}
}
func (a *hookAdmission) IsOpen(ctx context.Context, sandboxID string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.open[sandboxID], ctx.Err()
}
func (a *hookAdmission) Events() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.events)
}

func (a *hookAdmission) Open(ctx context.Context, rec adapter.AdmissionRecord) error {
	a.mu.Lock()
	a.events = append(a.events, "open:"+rec.SandboxID)
	a.mu.Unlock()
	if a.onOpen != nil {
		if err := a.onOpen(ctx, rec); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.open[rec.SandboxID] = true
	return nil
}

func (a *hookAdmission) Close(ctx context.Context, sandboxID string) error {
	a.mu.Lock()
	a.events = append(a.events, "close:"+sandboxID)
	a.mu.Unlock()
	if a.onClose != nil {
		if err := a.onClose(ctx, sandboxID); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.open, sandboxID)
	return nil
}

type harness struct {
	fakeNative                     *fakenative.Server
	client                         *native.Client
	createAttempts, deleteAttempts *atomic.Int32
	shimHTTP                       *httptest.Server
	init                           *fakeInitializer
	admission                      *hookAdmission
	logs                           *syncLogBuffer
	cfg                            *config.Config
	handler                        *adapter.Handler
}

type harnessOpts struct {
	compatPrefix, domain                    string
	retainTerminated                        *bool
	readinessTimeout, readinessPollInterval time.Duration
	maxBodyBytes                            int64
	cleanupTimeout                          time.Duration
	clock                                   func() time.Time
	observe                                 func(int, *native.Sandbox) *native.Sandbox
}

func newHarness(t *testing.T, ho harnessOpts) *harness {
	t.Helper()
	h, err := newHarnessWithKey(t, ho, testAdapterAPIKey)
	if err != nil {
		t.Fatalf("adapter.New: %v", err)
	}
	return h
}

func newHarnessWithKey(t *testing.T, ho harnessOpts, key string) (*harness, error) {
	t.Helper()
	fn := fakenative.New(fakenative.Config{
		APIKey: testNativeAPIKey, BasePath: "/v1", RetainTerminated: ho.retainTerminated,
		DefaultTemplates: []fakenative.TemplateSpec{
			{ID: "native-tpl-base", Ready: true, InitialState: native.StateRunning},
			{ID: "native-tpl-capped", Ready: true, InitialState: native.StateRunning},
		},
	})
	fn.SetEndpoint("*", adapter.EnvdPort, native.Endpoint{
		URL: "http://127.0.0.1:49983", Headers: map[string]string{"OpenSandbox-Ingress-To": testIngressToken},
	})
	var creates, deletes atomic.Int32
	backend := fn.Handler()
	nativeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			creates.Add(1)
		case http.MethodDelete:
			deletes.Add(1)
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(nativeSrv.Close)

	readyFalse, compatFalse, cappedMax := false, false, int64(600)
	templatesJSON, err := json.Marshal([]config.TemplateMapping{
		{TemplateID: "tpl-base", Aliases: []string{"base"}, NativeTemplateID: "native-tpl-base", Revision: "tpl-base.rev-1", ExpectedEnvdVersion: "0.1.4", DefaultUser: "user"},
		{TemplateID: "tpl-capped", NativeTemplateID: "native-tpl-capped", Revision: "tpl-capped.rev-1", ExpectedEnvdVersion: "0.1.4", DefaultUser: "user", TimeoutMaxSeconds: &cappedMax},
		{TemplateID: "tpl-unready", NativeTemplateID: "native-tpl-base", Revision: "tpl-unready.rev-1", ExpectedEnvdVersion: "0.1.4", DefaultUser: "user", Ready: &readyFalse},
		{TemplateID: "tpl-incompat", NativeTemplateID: "native-tpl-base", Revision: "tpl-incompat.rev-1", ExpectedEnvdVersion: "0.1.4", DefaultUser: "user", ProfileCompatible: &compatFalse},
	})
	if err != nil {
		t.Fatalf("marshal templates: %v", err)
	}
	env := map[string]string{
		"E2B_SHIM_NATIVE_API_URL": nativeSrv.URL + "/v1", "E2B_SHIM_ADAPTER_ID": testAdapterID,
		"E2B_SHIM_HMAC_KEY_VERSION": testKeyVersion, "E2B_SHIM_TIMEOUT_MAX_SECONDS": "3600",
		"E2B_SHIM_ADAPTER_API_KEY": key, "E2B_SHIM_NATIVE_API_KEY": testNativeAPIKey,
		"E2B_SHIM_HMAC_KEY": testHMACKey, "E2B_SHIM_TEMPLATES": string(templatesJSON),
	}
	if ho.domain != "" {
		env["E2B_SHIM_DOMAIN"] = ho.domain
	}
	cfg, err := config.Load(config.Source{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if ho.compatPrefix != "" {
		cfg.CompatPrefix = ho.compatPrefix
	}
	nc, err := native.NewClient(native.ClientConfig{
		BaseURL: cfg.NativeAPIURL, APIKey: cfg.NativeAPIKey, ReadMaxAttempts: 2, ReadRetryBackoff: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("native.NewClient: %v", err)
	}

	var lifecycle native.Lifecycle = nc
	if ho.observe != nil {
		lifecycle = &observedLifecycle{Lifecycle: nc, observe: ho.observe}
	}
	init, adm, logs := &fakeInitializer{}, newHookAdmission(), &syncLogBuffer{}
	h, err := adapter.New(adapter.Options{
		Config: cfg, Native: lifecycle, Initializer: init, Admission: adm, Clock: ho.clock,
		Logger:                slog.New(slog.NewJSONHandler(logs, nil)),
		ReadinessTimeout:      cmp.Or(ho.readinessTimeout, 2*time.Second),
		ReadinessPollInterval: cmp.Or(ho.readinessPollInterval, 10*time.Millisecond),
		CleanupTimeout:        cmp.Or(ho.cleanupTimeout, 2*time.Second),
		MaxBodyBytes:          ho.maxBodyBytes,
	})
	if err != nil {
		return nil, err
	}
	shimSrv := httptest.NewServer(h)
	t.Cleanup(shimSrv.Close)
	return &harness{createAttempts: &creates, deleteAttempts: &deletes, fakeNative: fn, client: nc, shimHTTP: shimSrv, init: init, admission: adm, logs: logs, cfg: cfg, handler: h}, nil
}

func (h *harness) addFault(t *testing.T, rule fakenative.FaultRule) {
	t.Helper()
	if err := h.fakeNative.AddFault(rule); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) do(t *testing.T, method, path, apiKey, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, h.shimHTTP.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest(%s %s): %v", method, path, err)
	}
	if apiKey != "" {
		req.Header.Set("X-API-KEY", apiKey)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatalf("Do(%s %s): %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

type apiErrorBody struct {
	Code      int    `json:"code"`
	Message   string `json:"message"`
	ErrorCode string `json:"error_code"`
}

func assertAPIError(t *testing.T, resp *http.Response, raw []byte, wantStatus int, wantCode string, wantNoRetry bool) apiErrorBody {
	t.Helper()
	if resp.StatusCode != wantStatus {
		t.Fatalf("status = %d, want %d; body=%s", resp.StatusCode, wantStatus, string(raw))
	}
	var out apiErrorBody
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal error body %q: %v", string(raw), err)
	}
	if out.Code != wantStatus || (wantCode != "" && out.ErrorCode != wantCode) {
		t.Fatalf("error body = %+v, want status=%d code=%q", out, wantStatus, wantCode)
	}
	if wantNoRetry && resp.Header.Get("Should-Retry") != "false" {
		t.Fatalf("Should-Retry = %q, want false", resp.Header.Get("Should-Retry"))
	}
	return out
}

// Exercise incomplete or changed GET results with real HTTP for all other calls.
type observedLifecycle struct {
	native.Lifecycle
	reads   atomic.Int32
	observe func(int, *native.Sandbox) *native.Sandbox
}

func (n *observedLifecycle) GetSandbox(ctx context.Context, id string) (*native.Sandbox, error) {
	sbx, err := n.Lifecycle.GetSandbox(ctx, id)
	if err != nil {
		return nil, err
	}
	return n.observe(int(n.reads.Add(1)), sbx), nil
}

func TestNilSandbox(t *testing.T) {
	h := newHarness(t, harnessOpts{observe: func(int, *native.Sandbox) *native.Sandbox { return nil }})
	resp, raw := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, `{"templateID":"tpl-base"}`)
	assertAPIError(t, resp, raw, http.StatusServiceUnavailable, "sandbox_readiness_failed", true)
	resp, raw = h.do(t, http.MethodDelete, "/compat/e2b/sandboxes/sbx-1", testAdapterAPIKey, "")
	assertAPIError(t, resp, raw, http.StatusServiceUnavailable, "backend_unavailable", true)
	if st := h.fakeNative.Stats(); st.Get != 3 || h.deleteAttempts.Load() != 0 ||
		len(h.init.Calls()) != 0 || !slices.Equal(h.admission.Events(), []string{"close:sbx-1"}) {
		t.Fatalf("stats=%+v init=%d events=%v", st, len(h.init.Calls()), h.admission.Events())
	}
}

func TestZeroValueHandler(t *testing.T) {
	var h adapter.Handler
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/compat/e2b/v2/sandboxes", nil))
	out := assertAPIError(t, w.Result(), w.Body.Bytes(), http.StatusInternalServerError, "handler_not_initialized", false)
	if out.Message == "" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatal("uninitialized handler must return a JSON error envelope")
	}
}

func TestAdapterAPIKeyWhitespace(t *testing.T) {
	for _, tc := range []struct{ name, key string }{
		{"leading_space", " " + testAdapterAPIKey},
		{"trailing_space", testAdapterAPIKey + " "},
		{"spaces_only", "   "},
		{"leading_tab", "\t" + testAdapterAPIKey},
		{"trailing_tab", testAdapterAPIKey + "\t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := newHarnessWithKey(t, harnessOpts{}, tc.key)
			if err == nil {
				resp, _ := h.do(t, http.MethodGet, "/compat/e2b/v2/sandboxes", tc.key, "")
				t.Fatalf("constructor accepted key with surrounding whitespace, HTTP status with the configured key = %d", resp.StatusCode)
			}
			if !strings.Contains(err.Error(), "adapter_api_key") || strings.Contains(err.Error(), testAdapterAPIKey) {
				t.Fatal("error must identify the field without including the key")
			}
		})
	}

	t.Run("internal_spaces", func(t *testing.T) {
		const key = "fixture  key"
		h, err := newHarnessWithKey(t, harnessOpts{}, key)
		if err != nil {
			t.Fatal(err)
		}
		// The authenticated list route returns 501 without touching the backend.
		resp, body := h.do(t, http.MethodGet, "/compat/e2b/v2/sandboxes", key, "")
		assertAPIError(t, resp, body, http.StatusNotImplemented, "operation_not_supported", false)
		resp, body = h.do(t, http.MethodGet, "/compat/e2b/v2/sandboxes", "fixture key", "")
		assertAPIError(t, resp, body, http.StatusUnauthorized, "unauthorized", false)
	})
}

func TestNewValidationAndPorts(t *testing.T) {
	base := newHarness(t, harnessOpts{})
	for _, prefix := range []string{"/v1", "/v1/e2b", "/v2", "/v2/e2b", "/sandboxes", "/sandboxes/e2b", "/healthz", "/healthz/e2b", "/compat/e2b", "/V1/e2b", "/v10", "/compat/v2"} {
		cfg := *base.cfg
		cfg.CompatPrefix = prefix
		_, err := adapter.New(adapter.Options{Config: &cfg, Native: base.client, Initializer: base.init, Admission: base.admission})
		wantErr := slices.Contains([]string{"v1", "v2", "sandboxes", "healthz"}, strings.Split(prefix, "/")[1])
		if (err != nil) != wantErr || (err != nil && strings.Contains(err.Error(), prefix)) {
			t.Fatalf("prefix %q: error = %v, wantErr=%v (value-free)", prefix, err, wantErr)
		}
	}
	for _, version := range []string{"latest", "0.0.9", "0.0.0", "v0.8.0", "0.8", "0.01.0", "0.1.0-rc.1", "0.1.0", "0.8.0", "1.0.0"} {
		cfg := *base.cfg
		cfg.Templates = slices.Clone(cfg.Templates)
		cfg.Templates[0].ExpectedEnvdVersion = version
		_, err := adapter.New(adapter.Options{Config: &cfg, Native: base.client, Initializer: base.init, Admission: base.admission})
		wantErr := !slices.Contains([]string{"0.1.0", "0.8.0", "1.0.0"}, version)
		if (err != nil) != wantErr || (err != nil && strings.Contains(err.Error(), version)) {
			t.Fatalf("version %q: error = %v, wantErr=%v (value-free)", version, err, wantErr)
		}
	}
	for name, mutate := range map[string]func(*adapter.Options){
		"nil_config":      func(o *adapter.Options) { o.Config = nil },
		"nil_native":      func(o *adapter.Options) { o.Native = nil },
		"nil_initializer": func(o *adapter.Options) { o.Initializer = nil },
		"nil_admission":   func(o *adapter.Options) { o.Admission = nil },
		"empty_prefix":    func(o *adapter.Options) { o.Config.CompatPrefix = "" },
		"root_prefix":     func(o *adapter.Options) { o.Config.CompatPrefix = "/" },
		"double_slash":    func(o *adapter.Options) { o.Config.CompatPrefix = "/compat/e2b//" },
		"health_overlap":  func(o *adapter.Options) { o.Config.CompatPrefix = "/healthz" },
		"relative_prefix": func(o *adapter.Options) { o.Config.CompatPrefix = "compat/e2b" },
		"empty_api_key":   func(o *adapter.Options) { o.Config.AdapterAPIKey = config.Secret{} },
		"invalid_domain":  func(o *adapter.Options) { o.Config.Domain = "https://bad.example" },
	} {
		cfgCopy := *base.cfg
		opts := adapter.Options{Config: &cfgCopy, Native: base.client, Initializer: base.init, Admission: base.admission}
		mutate(&opts)
		if _, err := adapter.New(opts); err == nil {
			t.Errorf("%s: expected error, got nil", name)
		}
	}
}

func TestEquivalentPrefixEncodings(t *testing.T) {
	h := newHarness(t, harnessOpts{compatPrefix: "/compat/e2b!"})
	for prefix, want := range map[string]int{
		h.handler.Prefix(): http.StatusCreated, "/compat/e2b%21": http.StatusCreated,
		"/compat%2Fe2b!": http.StatusNotFound, "/compat/e2b%2521": http.StatusNotFound,
	} {
		resp, _ := h.do(t, http.MethodPost, prefix+"/v2/sandboxes", testAdapterAPIKey, `{"templateID":"tpl-base"}`)
		if resp.StatusCode != want {
			t.Errorf("POST under %q returned %d, want %d", prefix, resp.StatusCode, want)
		}
	}
}

func TestRoutingPrefixesRoot404HealthzAndMethodNotAllowed(t *testing.T) {
	for _, configuredPrefix := range []string{"/compat/e2b", "/custom/e2b", "/custom/e2b/"} {
		t.Run(configuredPrefix, func(t *testing.T) {
			h := newHarness(t, harnessOpts{compatPrefix: configuredPrefix})
			normPrefix := strings.TrimSuffix(configuredPrefix, "/")
			if h.handler.Prefix() != normPrefix {
				t.Fatalf("Prefix() = %q, want %q", h.handler.Prefix(), normPrefix)
			}
			for _, badPath := range []string{
				"/healthz", "/v2/sandboxes", "/v2/sandboxes/sbx-1/connect", "/sandboxes/sbx-1",
				"/sandboxes/sbx-1/pause", "/sandboxes/sbx-1/timeout",
				normPrefix, normPrefix + "/", normPrefix + "extra/v2/sandboxes",
				normPrefix + "/v2/sandboxes/", normPrefix + "/v2/../v2/sandboxes",
				normPrefix + "/sandboxes/a/../b", normPrefix + "//v2/sandboxes",
			} {
				for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
					resp, _ := h.do(t, m, badPath, testAdapterAPIKey, `{"templateID":"tpl-base"}`)
					if resp.StatusCode != http.StatusNotFound {
						t.Errorf("%s %s: status = %d, want 404", m, badPath, resp.StatusCode)
					}
				}
			}

			for _, mc := range []struct{ method, path, wantAllow string }{
				{http.MethodPut, normPrefix + "/v2/sandboxes", "GET, POST"},
				{http.MethodHead, normPrefix + "/v2/sandboxes", "GET, POST"},
				{http.MethodGet, normPrefix + "/v2/sandboxes/sbx-1/connect", "POST"},
				{http.MethodPost, normPrefix + "/sandboxes/sbx-1", "DELETE, GET"},
				{http.MethodHead, normPrefix + "/sandboxes/sbx-1", "DELETE, GET"},
				{http.MethodGet, normPrefix + "/sandboxes/sbx-1/pause", "POST"},
				{http.MethodDelete, normPrefix + "/sandboxes/sbx-1/timeout", "POST"},
			} {
				resp, raw := h.do(t, mc.method, mc.path, "", "")
				if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != mc.wantAllow {
					t.Errorf("%s %s: status=%d Allow=%q, want 405 %q", mc.method, mc.path, resp.StatusCode, resp.Header.Get("Allow"), mc.wantAllow)
				}
				if mc.method != http.MethodHead {
					assertAPIError(t, resp, raw, http.StatusMethodNotAllowed, "method_not_allowed", false)
				}
			}

			for _, p := range []string{normPrefix + "/v2/sandboxes", normPrefix + "/sandboxes/sbx-1"} {
				resp, raw := h.do(t, http.MethodGet, p, testAdapterAPIKey, "")
				assertAPIError(t, resp, raw, http.StatusNotImplemented, "operation_not_supported", false)
			}
		})
	}
}

func TestAuthenticationAndFiveUnsupportedRoutes(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	routes := []struct{ op, method, path, body string }{
		{"create", http.MethodPost, "/compat/e2b/v2/sandboxes", `{"templateID":"tpl-base"}`},
		{"delete", http.MethodDelete, "/compat/e2b/sandboxes/sbx-does-not-exist", ""},
		{"connect", http.MethodPost, "/compat/e2b/v2/sandboxes/sbx-1/connect", `{"timeout":300}`},
		{"pause", http.MethodPost, "/compat/e2b/sandboxes/sbx-1/pause", `{}`},
		{"get_info", http.MethodGet, "/compat/e2b/sandboxes/sbx-1", ""},
		{"list", http.MethodGet, "/compat/e2b/v2/sandboxes", ""},
		{"set_timeout", http.MethodPost, "/compat/e2b/sandboxes/sbx-1/timeout", `{"timeout":0}`},
	}

	for _, rt := range routes {
		for _, key := range []string{"", "wrong-key", testAdapterAPIKey + "-extra"} {
			resp, raw := h.do(t, rt.method, rt.path, key, rt.body)
			assertAPIError(t, resp, raw, http.StatusUnauthorized, "unauthorized", false)
			if resp.Header.Get("X-Request-ID") == "" {
				t.Errorf("%s %s: missing X-Request-ID", rt.method, rt.path)
			}
		}
		req, _ := http.NewRequest(rt.method, h.shimHTTP.URL+rt.path, strings.NewReader(rt.body))
		req.Header["X-API-KEY"] = []string{testAdapterAPIKey, testAdapterAPIKey}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s duplicate X-API-KEY: status = %d, want 401", rt.method, rt.path, resp.StatusCode)
		}
	}

	for _, rt := range routes[2:] {
		resp, raw := h.do(t, rt.method, rt.path, testAdapterAPIKey, rt.body)
		eb := assertAPIError(t, resp, raw, http.StatusNotImplemented, "operation_not_supported", false)
		if wantMsg := rt.op + " is not supported in the Gate 1a profile"; eb.Message != wantMsg {
			t.Fatalf("%s: message = %q, want %q", rt.op, eb.Message, wantMsg)
		}
	}

	if st := h.fakeNative.Stats(); st != (fakenative.Stats{}) {
		t.Fatalf("native stats = %+v, want all zero", st)
	}
	if len(h.init.Calls()) != 0 || len(h.admission.Events()) != 0 {
		t.Fatalf("expected zero init/admission side effects")
	}
}

func TestCreateRejectionsBeforeAllocation(t *testing.T) {
	h := newHarness(t, harnessOpts{maxBodyBytes: 512})

	for _, idemVal := range []string{"req-key-123", ""} {
		req, _ := http.NewRequest(http.MethodPost, h.shimHTTP.URL+"/compat/e2b/v2/sandboxes", strings.NewReader(`{"templateID":"tpl-base"}`))
		req.Header.Set("X-API-KEY", testAdapterAPIKey)
		req.Header["Idempotency-Key"] = []string{idemVal}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		assertAPIError(t, resp, raw, http.StatusBadRequest, "idempotency_key_unsupported", false)
	}

	largeBody := `{"templateID":"tpl-base","envVars":{"A":"` + strings.Repeat("x", 600) + `"}}`
	resp, raw := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, largeBody)
	assertAPIError(t, resp, raw, http.StatusBadRequest, "request_too_large", false)

	for _, tc := range []struct {
		name, body, wantCode string
		wantStatus           int
	}{
		{"empty_body", "", "invalid_request", http.StatusBadRequest},
		{"malformed_json", `{"templateID":`, "invalid_request", http.StatusBadRequest},
		{"duplicate_field", `{"templateID":"tpl-base","templateID":"tpl-base"}`, "duplicate_field", http.StatusBadRequest},
		{"unknown_field", `{"templateID":"tpl-base","extraField":true}`, "unknown_field", http.StatusBadRequest},
		{"missing_template", `{"timeout":120}`, "missing_template_id", http.StatusBadRequest},
		{"empty_template", `{"templateID":""}`, "missing_template_id", http.StatusBadRequest},
		{"unknown_template", `{"templateID":"does-not-exist"}`, "template_not_found", http.StatusNotFound},
		{"unready_template", `{"templateID":"tpl-unready"}`, "template_not_ready", http.StatusBadRequest},
		{"incompatible_template", `{"templateID":"tpl-incompat"}`, "template_profile_incompatible", http.StatusBadRequest},
		{"autoPause_true", `{"templateID":"tpl-base","autoPause":true}`, "unsupported_option", http.StatusBadRequest},
		{"autoPauseMemory", `{"templateID":"tpl-base","autoPauseMemory":true}`, "unsupported_option", http.StatusBadRequest},
		{"autoResume", `{"templateID":"tpl-base","autoResume":{"enabled":true}}`, "unsupported_option", http.StatusBadRequest},
		{"network", `{"templateID":"tpl-base","network":{"allowOut":["1.1.1.1"]}}`, "unsupported_option", http.StatusBadRequest},
		{"mcp", `{"templateID":"tpl-base","mcp":{}}`, "unsupported_option", http.StatusBadRequest},
		{"iam", `{"templateID":"tpl-base","iam":{}}`, "unsupported_option", http.StatusBadRequest},
		{"volumeMounts", `{"templateID":"tpl-base","volumeMounts":[]}`, "unsupported_option", http.StatusBadRequest},
		{"secure_false", `{"templateID":"tpl-base","secure":false}`, "unsupported_option", http.StatusBadRequest},
		{"allow_internet_false", `{"templateID":"tpl-base","allow_internet_access":false}`, "unsupported_option", http.StatusBadRequest},
		{"timeout_null", `{"templateID":"tpl-base","timeout":null}`, "invalid_timeout", http.StatusBadRequest},
		{"timeout_float", `{"templateID":"tpl-base","timeout":60.5}`, "invalid_timeout", http.StatusBadRequest},
		{"timeout_string", `{"templateID":"tpl-base","timeout":"120"}`, "invalid_timeout", http.StatusBadRequest},
		{"timeout_zero", `{"templateID":"tpl-base","timeout":0}`, "invalid_timeout", http.StatusBadRequest},
		{"timeout_negative", `{"templateID":"tpl-base","timeout":-10}`, "invalid_timeout", http.StatusBadRequest},
		{"timeout_below_60", `{"templateID":"tpl-base","timeout":59}`, "timeout_below_minimum", http.StatusBadRequest},
		{"timeout_above_profile_max", `{"templateID":"tpl-base","timeout":3601}`, "timeout_exceeds_maximum", http.StatusBadRequest},
		{"timeout_above_template_max", `{"templateID":"tpl-capped","timeout":601}`, "timeout_exceeds_maximum", http.StatusBadRequest},
		{"reserved_meta_shim", `{"templateID":"tpl-base","metadata":{"e2b-shim-managed":"true"}}`, "reserved_metadata_key", http.StatusBadRequest},
		{"reserved_meta_native", `{"templateID":"tpl-base","metadata":{"opensandbox.io/x":"v"}}`, "reserved_metadata_key", http.StatusBadRequest},
		{"invalid_meta_key", `{"templateID":"tpl-base","metadata":{"UPPERCASE":"v"}}`, "invalid_metadata_key", http.StatusBadRequest},
		{"invalid_meta_val", `{"templateID":"tpl-base","metadata":{"team":"bad space"}}`, "invalid_metadata_value", http.StatusBadRequest},
		{"invalid_env_key", `{"templateID":"tpl-base","envVars":{"A=B":"v"}}`, "invalid_env_var", http.StatusBadRequest},
		{"invalid_env_nul", "{\"templateID\":\"tpl-base\",\"envVars\":{\"A\":\"x\\u0000y\"}}", "invalid_env_var", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, tc.body)
			assertAPIError(t, resp, raw, tc.wantStatus, tc.wantCode, false)
		})
	}

	if st := h.fakeNative.Stats(); st.Create != 0 || st.TotalCreated != 0 {
		t.Fatalf("native Create stats = %+v, want 0 allocations across all rejected create cases", st)
	}
}

func (h *harness) checkStageTimings(t *testing.T, want map[string]int64) {
	t.Helper()
	var log struct {
		Stages map[string]int64 `json:"stages_ms"`
	}
	if err := json.Unmarshal([]byte(h.logs.String()), &log); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(log.Stages, want) {
		t.Fatalf("stages_ms = %v, want %v", log.Stages, want)
	}
}

func TestCreateHappyPathReadinessPollingAndAdmissionOrdering(t *testing.T) {
	now := time.Now()
	var h *harness
	observe := func(read int, s *native.Sandbox) *native.Sandbox {
		if read == 1 {
			now = now.Add(21 * time.Millisecond)
			if err := h.fakeNative.ScheduleTransitions(s.ID, []fakenative.TransitionStep{{State: native.StatePending}, {State: native.StateRunning}}); err != nil {
				t.Error(err)
			}
		}
		return s
	}
	h = newHarness(t, harnessOpts{domain: "sandbox.example.internal", clock: func() time.Time { return now }, observe: observe})
	h.fakeNative.SetTemplate(fakenative.TemplateSpec{ID: "native-tpl-base", Ready: true, InitialState: native.StatePending})

	h.init.fn = func(ctx context.Context, req adapter.EnvdInitRequest) (*adapter.EnvdInitResult, error) {
		now = now.Add(7 * time.Millisecond)
		if openNow, err := h.admission.IsOpen(ctx, req.SandboxID); err != nil || openNow {
			t.Errorf("admission IsOpen during Initialize = (%v, %v), want (false, nil)", openNow, err)
		}
		return &adapter.EnvdInitResult{EnvdVersion: "0.1.4"}, nil
	}
	h.admission.onOpen = func(_ context.Context, rec adapter.AdmissionRecord) error {
		if !rec.Initialized || len(h.init.Calls()) != 1 || h.fakeNative.Stats().Get != 4 {
			t.Error("admission must follow Pending, Pending, Running, initialization and a final Running check")
		}
		return nil
	}

	body := `{"templateID":"base","autoPause":false,"secure":true,"allow_internet_access":true,"envVars":{"APP_SECRET":"` + testEnvSecretVal + `"},"metadata":{"tenant":"` + testMetaUserVal + `"}}`
	resp, raw := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, body)
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("Should-Retry") != "" {
		t.Fatalf("POST /v2/sandboxes status=%d Should-Retry=%q body=%s", resp.StatusCode, resp.Header.Get("Should-Retry"), string(raw))
	}

	var rawMap map[string]any
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		t.Fatalf("unmarshal 201 JSON: %v", err)
	}
	if _, hasTrafficToken := rawMap["trafficAccessToken"]; hasTrafficToken {
		t.Fatalf("201 response MUST NOT contain trafficAccessToken: %s", string(raw))
	}

	deriver, _ := rules.NewTokenDeriver(h.cfg.HMACKey, testKeyVersion, testAdapterID)
	wantToken, _ := deriver.Derive("sbx-1")
	for k, want := range map[string]string{
		"templateID": "tpl-base", "sandboxID": "sbx-1", "clientID": testAdapterID,
		"envdVersion": "0.1.4", "envdAccessToken": wantToken, "domain": "sandbox.example.internal",
	} {
		if got, _ := rawMap[k].(string); got != want {
			t.Errorf("field %q = %q, want %q", k, got, want)
		}
	}

	if isOpen, err := h.admission.IsOpen(context.Background(), "sbx-1"); err != nil || !isOpen {
		t.Fatalf("admission IsOpen(sbx-1) = %v, %v; want true, nil", isOpen, err)
	}
	calls := h.init.Calls()
	if len(calls) != 1 || calls[0].AccessToken != wantToken || calls[0].EnvVars["APP_SECRET"] != testEnvSecretVal ||
		calls[0].Endpoint == nil || calls[0].Endpoint.Headers["OpenSandbox-Ingress-To"] != testIngressToken {
		t.Fatalf("unexpected EnvdInitRequest received by initializer")
	}
	if snap, ok := h.fakeNative.GetSandboxSnapshot("sbx-1"); !ok || snap.Metadata[rules.MetaKeyRevision] != "tpl-base.rev-1" || snap.Metadata["tenant"] != testMetaUserVal {
		t.Fatalf("unexpected persisted native metadata: %v", snap.Metadata)
	}

	h.checkStageTimings(t, map[string]int64{
		"allocate": 0, "wait_running": 21, "endpoint": 0, "envd_init": 7, "verify": 0, "admission": 0,
	})

	hNoDomain := newHarness(t, harnessOpts{})
	resp2, raw2 := hNoDomain.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, `{"templateID":"tpl-base"}`)
	if resp2.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201", resp2.StatusCode)
	}
	var noDomMap map[string]any
	_ = json.Unmarshal(raw2, &noDomMap)
	if _, present := noDomMap["domain"]; present {
		t.Errorf("expected domain omitted when empty, got %s", string(raw2))
	}
}

func TestCreateFailuresZeroReplayAndPostAllocationCleanup(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fault     fakenative.FaultRule
		allocated int
	}{
		{"lost_before_create", fakenative.FaultRule{DropBeforeExecute: true}, 0},
		{"lost_after_create", fakenative.FaultRule{DropAfterExecute: true}, 1},
		{"native_429", fakenative.FaultRule{StatusCode: http.StatusTooManyRequests}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			tc.fault.Operation, tc.fault.Remaining = "create", 1
			h.addFault(t, tc.fault)
			resp, raw := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, `{"templateID":"tpl-base"}`)
			assertAPIError(t, resp, raw, http.StatusServiceUnavailable, "create_outcome_ambiguous", true)
			if st := h.fakeNative.Stats(); h.createAttempts.Load() != 1 || st.TotalCreated != tc.allocated || h.deleteAttempts.Load() != 0 || len(h.init.Calls()) != 0 || len(h.admission.Events()) != 0 {
				t.Fatalf("create attempts=%d delete attempts=%d stats=%+v, want one create attempt and %d allocations", h.createAttempts.Load(), h.deleteAttempts.Load(), st, tc.allocated)
			}
		})
	}

	t.Run("definite_native_create_errors", func(t *testing.T) {
		for _, tc := range []struct {
			nativeStatus, wantStatus int
			wantNoRetry              bool
		}{
			{http.StatusNotFound, http.StatusNotFound, false},
			{http.StatusConflict, http.StatusConflict, false},
			{http.StatusForbidden, http.StatusForbidden, false},
			{http.StatusUnauthorized, http.StatusServiceUnavailable, true},
		} {
			h := newHarness(t, harnessOpts{})
			h.addFault(t, fakenative.FaultRule{Operation: "create", Remaining: 1, StatusCode: tc.nativeStatus})
			resp, raw := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, `{"templateID":"tpl-base"}`)
			assertAPIError(t, resp, raw, tc.wantStatus, "", tc.wantNoRetry)
		}
	})

	for _, tc := range []struct {
		name, wantError string
		setup           func(*harness)
	}{
		{"readiness_timeout_independent_of_ttl", "sandbox_readiness_failed", func(h *harness) {
			h.fakeNative.SetTemplate(fakenative.TemplateSpec{ID: "native-tpl-base", Ready: true, InitialState: native.StatePending})
		}},
		{"readiness_transitions_to_failed", "sandbox_readiness_failed", func(h *harness) {
			h.fakeNative.SetTemplate(fakenative.TemplateSpec{ID: "native-tpl-base", Ready: true, InitialState: native.StateFailed})
		}},
		{"get_endpoint_fails", "endpoint_resolution_failed", func(h *harness) {
			h.addFault(t, fakenative.FaultRule{Operation: "endpoint", Remaining: 1, StatusCode: http.StatusConflict})
		}},
		{"envd_initializer_error", "envd_init_failed", func(h *harness) {
			h.init.fn = func(context.Context, adapter.EnvdInitRequest) (*adapter.EnvdInitResult, error) {
				return nil, errors.New("envd /init failed: secret=" + testEnvSecretVal)
			}
		}},
		{"envd_version_mismatch", "envd_init_failed", func(h *harness) {
			h.init.fn = func(context.Context, adapter.EnvdInitRequest) (*adapter.EnvdInitResult, error) {
				return &adapter.EnvdInitResult{EnvdVersion: "0.1.99"}, nil
			}
		}},
		{"envd_version_empty", "envd_init_failed", func(h *harness) {
			h.init.fn = func(context.Context, adapter.EnvdInitRequest) (*adapter.EnvdInitResult, error) {
				return &adapter.EnvdInitResult{}, nil
			}
		}},
		{"native_stops_during_init", "sandbox_readiness_failed", func(h *harness) {
			h.init.fn = func(_ context.Context, req adapter.EnvdInitRequest) (*adapter.EnvdInitResult, error) {
				err := h.fakeNative.SetState(req.SandboxID, native.StateStopping, "test", "stopped during init")
				return &adapter.EnvdInitResult{EnvdVersion: req.ExpectedEnvdVersion}, err
			}
		}},
		{"admission_open_fails", "admission_open_failed", func(h *harness) {
			h.admission.onOpen = func(context.Context, adapter.AdmissionRecord) error { return errors.New("admission down") }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{readinessTimeout: 60 * time.Millisecond, readinessPollInterval: 10 * time.Millisecond})
			tc.setup(h)
			resp, raw := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, `{"templateID":"tpl-base","timeout":300,"envVars":{"S":"`+testEnvSecretVal+`"}}`)
			assertAPIError(t, resp, raw, http.StatusServiceUnavailable, tc.wantError, true)
			if st := h.fakeNative.Stats(); st.Create != 1 || st.Delete != 1 || st.ActiveSandboxes != 0 {
				t.Fatalf("cleanup verification failed: stats = %+v", st)
			}
			if openNow, err := h.admission.IsOpen(context.Background(), "sbx-1"); err != nil || openNow {
				t.Fatalf("admission must remain closed: open=%v err=%v", openNow, err)
			}
		})
	}
}

func TestCreateStageTimingsOnInitFailure(t *testing.T) {
	now := time.Now()
	h := newHarness(t, harnessOpts{clock: func() time.Time { return now }})
	h.init.fn = func(context.Context, adapter.EnvdInitRequest) (*adapter.EnvdInitResult, error) {
		now = now.Add(7 * time.Millisecond)
		return nil, errors.New("init failed")
	}
	h.admission.onClose = func(context.Context, string) error {
		now = now.Add(3 * time.Millisecond)
		return nil
	}

	resp, raw := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, `{"templateID":"tpl-base"}`)
	assertAPIError(t, resp, raw, http.StatusServiceUnavailable, "envd_init_failed", true)
	h.checkStageTimings(t, map[string]int64{
		"allocate": 0, "wait_running": 0, "endpoint": 0, "envd_init": 7, "cleanup": 3,
	})
}

func TestCreateCleanupRechecksOwnership(t *testing.T) {
	revision := "tpl-capped.rev-1"
	changes := native.MetadataPatch{rules.MetaKeyManaged: nil, rules.MetaKeyRevision: &revision}
	for key, value := range changes {
		t.Run(key, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			h.init.fn = func(ctx context.Context, req adapter.EnvdInitRequest) (*adapter.EnvdInitResult, error) {
				if _, err := h.client.PatchMetadata(ctx, req.SandboxID, native.MetadataPatch{key: value}); err != nil {
					t.Error(err)
				}
				return nil, errors.New("init failed")
			}
			resp, raw := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, `{"templateID":"tpl-base"}`)
			assertAPIError(t, resp, raw, http.StatusServiceUnavailable, "envd_init_failed", true)
			if !strings.Contains(h.logs.String(), `"native_delete":"skipped_identity_unconfirmed"`) {
				t.Error("missing skipped delete outcome")
			}
			if st := h.fakeNative.Stats(); st.PatchMetadata != 1 || h.deleteAttempts.Load() != 0 || st.ActiveSandboxes != 1 {
				t.Fatalf("deletes=%d stats=%+v", h.deleteAttempts.Load(), st)
			}
		})
	}
}

func TestCreateCleanupOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		revoked  bool
		fault    fakenative.FaultRule
		deletion string
		active   int
	}{
		{"both_failed", false, fakenative.FaultRule{DropBeforeExecute: true}, "unconfirmed", 1},
		{"only_revoked", true, fakenative.FaultRule{StatusCode: http.StatusNotFound}, "unconfirmed", 1},
		{"delete_rejected", true, fakenative.FaultRule{StatusCode: http.StatusConflict}, "rejected", 1},
		{"close_timed_out", false, fakenative.FaultRule{}, "accepted", 0},
		{"lost_ack", true, fakenative.FaultRule{DropAfterExecute: true}, "confirmed", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{cleanupTimeout: 200 * time.Millisecond})
			h.admission.onOpen = func(_ context.Context, rec adapter.AdmissionRecord) error {
				h.admission.mu.Lock()
				h.admission.open[rec.SandboxID] = true
				h.admission.mu.Unlock()
				return errors.New("ack lost: " + testEnvSecretVal)
			}
			if !tc.revoked {
				h.admission.onClose = func(ctx context.Context, _ string) error {
					// Even if Close exhausts its deadline, native cleanup has its own budget.
					if tc.name == "close_timed_out" {
						<-ctx.Done()
					}
					return errors.New(testIngressToken)
				}
			}
			tc.fault.Operation, tc.fault.Remaining, tc.fault.ErrorMessage = "delete", 1, testNativeAPIKey
			h.addFault(t, tc.fault)
			resp, raw := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, `{"templateID":"tpl-base"}`)
			assertAPIError(t, resp, raw, http.StatusServiceUnavailable, "admission_open_failed", true)
			if open, _ := h.admission.IsOpen(t.Context(), "sbx-1"); open == tc.revoked || h.deleteAttempts.Load() != 1 || h.fakeNative.Stats().ActiveSandboxes != tc.active {
				t.Fatalf("open=%v deletes=%d stats=%+v", open, h.deleteAttempts.Load(), h.fakeNative.Stats())
			}
			var log map[string]any
			line := h.logs.String()
			if strings.Contains(line+string(raw), "DO-NOT-LEAK") {
				t.Fatal("cleanup leaked a backend error")
			}
			if json.Unmarshal([]byte(line), &log) != nil || log["request_id"] != resp.Header.Get("X-Request-ID") ||
				log["sandbox_id"] != "sbx-1" || log["error_code"] != "admission_open_failed" ||
				log["admission_revoked"] != tc.revoked || log["native_delete"] != tc.deletion {
				t.Fatalf("unexpected cleanup log: %s", line)
			}
		})
	}
}

func TestCreateNativeReadinessBeforeAndAfterInit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		read    int
		change  func(*native.Sandbox)
		code    string
		deletes int32
	}{
		{"missing_expiry", 1, func(s *native.Sandbox) { s.ExpiresAt = nil }, "sandbox_readiness_failed", 1},
		{"missing_created_at", 1, func(s *native.Sandbox) { s.CreatedAt = time.Time{} }, "sandbox_identity_unconfirmed", 0},
		{"wrong_owner", 1, func(s *native.Sandbox) { delete(s.Metadata, rules.MetaKeyManaged) }, "sandbox_identity_unconfirmed", 0},
		{"expired_during_init", 2, func(s *native.Sandbox) { s.ExpiresAt = &s.CreatedAt }, "sandbox_readiness_failed", 1},
		{"owner_removed", 2, func(s *native.Sandbox) { delete(s.Metadata, rules.MetaKeyManaged) }, "sandbox_identity_unconfirmed", 0},
		{"different_revision", 2, func(s *native.Sandbox) { s.Metadata[rules.MetaKeyRevision] = "tpl-capped.rev-1" }, "sandbox_identity_unconfirmed", 0},
		{"different_created_at", 2, func(s *native.Sandbox) { s.CreatedAt = s.CreatedAt.Add(time.Second) }, "sandbox_identity_unconfirmed", 0},
		{"replaced_before_cleanup", 2, func(s *native.Sandbox) { s.CreatedAt = s.CreatedAt.Add(time.Second) }, "envd_init_failed", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{observe: func(read int, s *native.Sandbox) *native.Sandbox {
				if read == tc.read {
					tc.change(s)
				}
				return s
			}})
			if tc.code == "envd_init_failed" {
				h.init.fn = func(context.Context, adapter.EnvdInitRequest) (*adapter.EnvdInitResult, error) {
					return nil, errors.New("init failed")
				}
			}
			resp, raw := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, `{"templateID":"tpl-base"}`)
			assertAPIError(t, resp, raw, http.StatusServiceUnavailable, tc.code, true)
			if reads := h.fakeNative.Stats().Get; reads != tc.read+int(tc.deletes) || len(h.init.Calls()) != tc.read-1 ||
				h.deleteAttempts.Load() != tc.deletes || slices.Contains(h.admission.Events(), "open:sbx-1") {
				t.Fatalf("reads=%d init=%d deletes=%d admission=%v", reads, len(h.init.Calls()), h.deleteAttempts.Load(), h.admission.Events())
			}
		})
	}
}

func TestAdmissionMustFinishWithinNativeLifetime(t *testing.T) {
	now := time.Now()
	base := newHarness(t, harnessOpts{clock: func() time.Time { return now }})
	var deadline time.Time
	base.init.fn = func(ctx context.Context, req adapter.EnvdInitRequest) (*adapter.EnvdInitResult, error) {
		deadline, _ = ctx.Deadline()
		return &adapter.EnvdInitResult{EnvdVersion: req.ExpectedEnvdVersion}, nil
	}
	base.admission.onOpen = func(ctx context.Context, rec adapter.AdmissionRecord) error {
		if d, ok := ctx.Deadline(); !ok || !d.Equal(deadline) {
			t.Error("init and admission must share the readiness deadline")
		}
		snap, ok := base.fakeNative.GetSandboxSnapshot(rec.SandboxID)
		if !ok || snap.ExpiresAt == nil {
			t.Error("missing fixture expiration")
			return errors.New("missing expiration")
		}
		now = *snap.ExpiresAt
		return nil
	}
	resp, raw := base.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, `{"templateID":"tpl-base"}`)
	assertAPIError(t, resp, raw, http.StatusServiceUnavailable, "admission_open_failed", true)
	if !slices.Equal(base.admission.Events(), []string{"open:sbx-1", "close:sbx-1"}) || base.deleteAttempts.Load() != 1 {
		t.Fatalf("admission=%v deletes=%d", base.admission.Events(), base.deleteAttempts.Load())
	}
}

func createOneSandbox(t *testing.T, h *harness) string {
	t.Helper()
	resp, raw := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, `{"templateID":"tpl-base"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("createOneSandbox failed: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var out struct{ SandboxID string }
	if err := json.Unmarshal(raw, &out); err != nil || out.SandboxID == "" {
		t.Fatalf("unmarshal sandboxID: %v (%s)", err, string(raw))
	}
	return out.SandboxID
}

// Issue a DELETE immediately before Open publishes the route. Without
// ordering these operations, a 204 can be followed by a newly open route.
func TestDeleteWhileOpeningAdmission(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	var conflict *httptest.ResponseRecorder
	h.admission.onOpen = func(_ context.Context, rec adapter.AdmissionRecord) error {
		req := httptest.NewRequest(http.MethodDelete, "/compat/e2b/sandboxes/"+rec.SandboxID, nil)
		req.Header.Set("X-API-KEY", testAdapterAPIKey)
		conflict = httptest.NewRecorder()
		h.handler.ServeHTTP(conflict, req)
		return nil
	}
	req := httptest.NewRequest(http.MethodPost, "/compat/e2b/v2/sandboxes", strings.NewReader(`{"templateID":"tpl-base"}`))
	req.Header.Set("X-API-KEY", testAdapterAPIKey)
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, req)
	if w.Code != http.StatusCreated || conflict == nil {
		t.Fatalf("create returned %d without completing Open", w.Code)
	}
	assertAPIError(t, conflict.Result(), conflict.Body.Bytes(), http.StatusConflict, "lifecycle_conflict", false)
	if h.deleteAttempts.Load() != 0 {
		t.Fatal("overlapping delete reached the backend")
	}
	resp, _ := h.do(t, http.MethodDelete, "/compat/e2b/sandboxes/sbx-1", testAdapterAPIKey, "")
	if open, _ := h.admission.IsOpen(context.Background(), "sbx-1"); resp.StatusCode != http.StatusNoContent || open || h.deleteAttempts.Load() != 1 {
		t.Fatalf("delete after creation: status=%d open=%v attempts=%d", resp.StatusCode, open, h.deleteAttempts.Load())
	}
}

func TestDeleteTwoConditionMatrix(t *testing.T) {
	t.Run("invalid_sandbox_id_returns_400_zero_native_calls", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		for _, rawSeg := range []string{".", "..", "%2e%2e", "a%2Fb", "a%5cb", "bad%20id"} {
			resp, raw := h.do(t, http.MethodDelete, "/compat/e2b/sandboxes/"+rawSeg, testAdapterAPIKey, "")
			assertAPIError(t, resp, raw, http.StatusBadRequest, "invalid_sandbox_id", false)
		}
		if st := h.fakeNative.Stats(); st != (fakenative.Stats{}) {
			t.Fatalf("native stats = %+v, want zero", st)
		}
	})

	t.Run("literal_percent_sequence_is_not_decoded_twice", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		id := createOneSandbox(t, h)
		if id != "sbx-1" {
			t.Fatalf("fixture ID = %q", id)
		}
		resp, raw := h.do(t, http.MethodDelete, "/compat/e2b/sandboxes/sbx-%2531", testAdapterAPIKey, "")
		assertAPIError(t, resp, raw, http.StatusNotFound, "sandbox_not_found", false)
		if open, _ := h.admission.IsOpen(context.Background(), id); !open || h.deleteAttempts.Load() != 0 {
			t.Fatal("literal ID sbx-%31 affected sbx-1")
		}
	})

	t.Run("happy_delete_all_states_and_duplicate_delete_404", func(t *testing.T) {
		for _, retain := range []bool{true, false} {
			retainVal := retain
			for _, state := range []native.State{native.StatePending, native.StateRunning, native.StateFailed, native.StatePaused, native.StateStopping} {
				h := newHarness(t, harnessOpts{retainTerminated: &retainVal})
				id := createOneSandbox(t, h)
				if state != native.StateRunning {
					_ = h.fakeNative.SetState(id, state, "test", "transition")
				}
				var closedBeforeNativeDelete atomic.Bool
				h.admission.onClose = func(_ context.Context, sbxID string) error {
					if snap, ok := h.fakeNative.GetSandboxSnapshot(sbxID); ok && snap.Status.State == state {
						closedBeforeNativeDelete.Store(true)
					}
					return nil
				}

				resp, raw := h.do(t, http.MethodDelete, "/compat/e2b/sandboxes/"+id, testAdapterAPIKey, "")
				if resp.StatusCode != http.StatusNoContent || len(raw) != 0 || !closedBeforeNativeDelete.Load() {
					t.Fatalf("retain=%v state=%s: status=%d len=%d closedFirst=%v", retainVal, state, resp.StatusCode, len(raw), closedBeforeNativeDelete.Load())
				}
				if openNow, _ := h.admission.IsOpen(context.Background(), id); openNow {
					t.Fatalf("state %s: admission still open after DELETE", state)
				}

				h.admission.onClose = nil
				resp2, raw2 := h.do(t, http.MethodDelete, "/compat/e2b/sandboxes/"+id, testAdapterAPIKey, "")
				assertAPIError(t, resp2, raw2, http.StatusNotFound, "sandbox_not_found", false)
			}
		}
	})

	t.Run("unknown_and_unowned_sandboxes_return_404_without_deleting_native", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		_ = h.admission.Open(context.Background(), adapter.AdmissionRecord{
			SandboxID: "sbx-ghost", TemplateRevision: "tpl-base.rev-1", EnvdVersion: "0.1.4", Initialized: true,
		})
		resp, raw := h.do(t, http.MethodDelete, "/compat/e2b/sandboxes/sbx-ghost", testAdapterAPIKey, "")
		assertAPIError(t, resp, raw, http.StatusNotFound, "sandbox_not_found", false)
		if openNow, _ := h.admission.IsOpen(context.Background(), "sbx-ghost"); openNow {
			t.Fatal("residual admission for sbx-ghost should have been closed")
		}

		unowned, err := h.client.CreateTemplateSandbox(context.Background(), native.CreateTemplateSandboxRequest{
			TemplateID: "native-tpl-base", TimeoutSeconds: 300, Metadata: map[string]string{"owner": "native-team"},
		})
		if err != nil {
			t.Fatalf("direct native create: %v", err)
		}
		eventsBefore := len(h.admission.Events())
		resp, raw = h.do(t, http.MethodDelete, "/compat/e2b/sandboxes/"+unowned.ID, testAdapterAPIKey, "")
		assertAPIError(t, resp, raw, http.StatusNotFound, "sandbox_not_found", false)
		if len(h.admission.Events()) != eventsBefore || h.fakeNative.Stats().Delete != 0 {
			t.Fatalf("unowned sandbox touched! events=%v stats=%+v", h.admission.Events(), h.fakeNative.Stats())
		}
		if snap, ok := h.fakeNative.GetSandboxSnapshot(unowned.ID); !ok || snap.Status.State != native.StateRunning {
			t.Fatalf("unowned sandbox state = %+v, ok=%v; want Running", snap, ok)
		}
	})

	t.Run("admission_close_failure_blocks_204_and_skips_native_delete", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		id := createOneSandbox(t, h)
		h.admission.onClose = func(context.Context, string) error { return errors.New("revocation failed") }
		resp, raw := h.do(t, http.MethodDelete, "/compat/e2b/sandboxes/"+id, testAdapterAPIKey, "")
		assertAPIError(t, resp, raw, http.StatusServiceUnavailable, "admission_close_failed", true)
		if st := h.fakeNative.Stats(); st.Delete != 0 {
			t.Fatalf("native Delete called despite Admission.Close failure: Delete=%d", st.Delete)
		}
	})

	expire := func(h *harness, id string) error {
		return h.fakeNative.SetState(id, native.StateTerminated, "test", "expired")
	}
	for _, tc := range []struct {
		name            string
		retain          bool
		fault           fakenative.FaultRule
		counted, active int
		afterGet        func(*harness, string) error
	}{
		{"lost_after_terminated", true, fakenative.FaultRule{DropAfterExecute: true}, 1, 0, nil},
		{"lost_after_absent", false, fakenative.FaultRule{DropAfterExecute: true}, 1, 0, nil},
		{"lost_before_running", true, fakenative.FaultRule{DropBeforeExecute: true}, 0, 1, nil},
		{"delete_404_running", true, fakenative.FaultRule{StatusCode: http.StatusNotFound}, 1, 1, nil},
		{"delete_404_unknown", true, fakenative.FaultRule{StatusCode: http.StatusNotFound}, 1, 1, func(h *harness, id string) error {
			return h.fakeNative.AddFault(fakenative.FaultRule{Operation: "get", SandboxID: id, Remaining: 1, StatusCode: http.StatusForbidden})
		}},
		{"delete_404_terminated", true, fakenative.FaultRule{StatusCode: http.StatusNotFound}, 1, 0, expire},
		{"delete_404_absent", false, fakenative.FaultRule{StatusCode: http.StatusNotFound}, 1, 0, expire},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{retainTerminated: &tc.retain})
			id := createOneSandbox(t, h)
			previousGets := h.fakeNative.Stats().Get
			if tc.afterGet != nil {
				h.admission.onClose = func(_ context.Context, id string) error { return tc.afterGet(h, id) }
			}
			tc.fault.Operation, tc.fault.SandboxID, tc.fault.Remaining = "delete", id, 1
			h.addFault(t, tc.fault)
			resp, raw := h.do(t, http.MethodDelete, "/compat/e2b/sandboxes/"+id, testAdapterAPIKey, "")
			if tc.active != 0 {
				assertAPIError(t, resp, raw, http.StatusServiceUnavailable, "delete_outcome_ambiguous", true)
			} else if resp.StatusCode != http.StatusNoContent || len(raw) != 0 {
				t.Fatalf("status=%d body=%q, want 204", resp.StatusCode, raw)
			}
			if st := h.fakeNative.Stats(); h.deleteAttempts.Load() != 1 || st.Delete != tc.counted || st.Get-previousGets != 2 || st.ActiveSandboxes != tc.active {
				t.Fatalf("deletes=%d stats=%+v, want one attempt and two additional GETs", h.deleteAttempts.Load(), st)
			}
			if open, _ := h.admission.IsOpen(t.Context(), id); open {
				t.Fatal("admission must stay closed after delete")
			}
		})
	}

	t.Run("native_delete_409_conflict_returns_409", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		id := createOneSandbox(t, h)
		h.addFault(t, fakenative.FaultRule{Operation: "delete", SandboxID: id, Remaining: 1, StatusCode: http.StatusConflict})
		resp, raw := h.do(t, http.MethodDelete, "/compat/e2b/sandboxes/"+id, testAdapterAPIKey, "")
		assertAPIError(t, resp, raw, http.StatusConflict, "lifecycle_conflict", false)
	})
}

func TestRedactionAndStructuredLogSafety(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	createBody := `{"templateID":"tpl-base","envVars":{"MY_SECRET":"` + testEnvSecretVal + `"},"metadata":{"team":"` + testMetaUserVal + `"}}`
	resp, rawCreate := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, createBody)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d", resp.StatusCode)
	}
	var created struct{ SandboxID, EnvdAccessToken string }
	if err := json.Unmarshal(rawCreate, &created); err != nil || created.EnvdAccessToken == "" {
		t.Fatalf("unmarshal create: %v", err)
	}
	_, errRaw1 := h.do(t, http.MethodGet, "/compat/e2b/v2/sandboxes", "wrong-secret-candidate-DO-NOT-LEAK", "")
	_, errRaw2 := h.do(t, http.MethodPost, "/compat/e2b/v2/sandboxes", testAdapterAPIKey, `{"templateID":"tpl-base","metadata":{"BAD_KEY":"`+testMetaUserVal+`"}}`)
	_, _ = h.do(t, http.MethodDelete, "/compat/e2b/sandboxes/"+created.SandboxID, testAdapterAPIKey, "")

	initReq := adapter.EnvdInitRequest{
		SandboxID: "sbx-1", ExpectedEnvdVersion: "0.1.4", AccessToken: created.EnvdAccessToken,
		Endpoint: &native.Endpoint{URL: "http://10.0.0.5:49983", Headers: map[string]string{"OpenSandbox-Ingress-To": testIngressToken}},
		EnvVars:  map[string]string{"MY_SECRET": testEnvSecretVal},
	}
	var fmtBuf bytes.Buffer
	slog.New(slog.NewJSONHandler(&fmtBuf, nil)).Info("dump", "handler", h.handler, "handler_val", *h.handler, "init_req", initReq)
	hJSON, _ := json.Marshal(h.handler)
	hText, _ := h.handler.MarshalText()
	rJSON, _ := json.Marshal(initReq)
	rText, _ := initReq.MarshalText()
	combined := strings.Join([]string{
		h.logs.String(), string(errRaw1), string(errRaw2),
		fmt.Sprintf("%s %v %+v %#v %q %x", h.handler, h.handler, *h.handler, *h.handler, h.handler, *h.handler),
		fmt.Sprintf("%s %v %+v %#v %q %x", initReq, initReq, initReq, initReq, initReq, initReq),
		string(hJSON), string(hText), string(rJSON), string(rText), fmtBuf.String(),
	}, "\n")
	for _, secret := range []string{
		testAdapterAPIKey, testNativeAPIKey, testHMACKey, testIngressToken,
		testEnvSecretVal, testMetaUserVal, created.EnvdAccessToken, "wrong-secret-candidate-DO-NOT-LEAK", "10.0.0.5",
	} {
		if strings.Contains(combined, secret) {
			t.Fatalf("redaction/log leak detected for %q in output:\n%s", secret, combined)
		}
	}

	allowedLogKeys := map[string]bool{
		"time": true, "level": true, "msg": true, "operation": true, "outcome": true,
		"status": true, "duration_ms": true, "request_id": true, "sandbox_id": true, "error_code": true,
		"admission_revoked": true, "native_delete": true, "stages_ms": true,
	}
	for _, line := range strings.Split(strings.TrimSpace(h.logs.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("malformed JSON log line %q: %v", line, err)
		}
		for k := range entry {
			if !allowedLogKeys[k] {
				t.Fatalf("unexpected field %q in structured log line: %s", k, line)
			}
		}
	}
}
