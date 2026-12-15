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

package fakenative_test

import (
	"bytes"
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
	"github.com/alibaba/opensandbox/e2b-shim/pkg/config"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/native"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/rules"
)

const testNativeSecret = "fake-native-secret-DO-NOT-LEAK"

type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func newManualClock(t0 time.Time) *manualClock { return &manualClock{now: t0.UTC()} }
func (c *manualClock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *manualClock) Advance(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

type okResult[T any] struct {
	v   T
	err error
}

func ok[T any](v T, err error) okResult[T] { return okResult[T]{v: v, err: err} }

func (r okResult[T]) must(t *testing.T) T {
	t.Helper()
	if r.err != nil {
		t.Fatalf("unexpected error: %v", r.err)
	}
	return r.v
}

func mustNativeClient(t *testing.T, baseURL, apiKey string, mod func(*native.ClientConfig)) *native.Client {
	t.Helper()
	env := map[string]string{
		"E2B_SHIM_NATIVE_API_URL": "https://native.example.internal/v1", "E2B_SHIM_ADAPTER_ID": "e2b-shim-test",
		"E2B_SHIM_HMAC_KEY_VERSION": "v1", "E2B_SHIM_TIMEOUT_MAX_SECONDS": "3600",
		"E2B_SHIM_ADAPTER_API_KEY": "adapter-key-placeholder", "E2B_SHIM_NATIVE_API_KEY": apiKey,
		"E2B_SHIM_HMAC_KEY": "hmac-key-placeholder",
	}
	cfg := ok(config.Load(config.Source{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }})).must(t)
	cc := native.ClientConfig{BaseURL: baseURL, APIKey: cfg.NativeAPIKey}
	if mod != nil {
		mod(&cc)
	}
	return ok(native.NewClient(cc)).must(t)
}

func rawJSONRequest(t *testing.T, method, url, apiKey, body string) (*http.Response, string) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := ok(http.NewRequest(method, url, rdr)).must(t)
	if apiKey != "" {
		req.Header.Set("OPEN-SANDBOX-API-KEY", apiKey)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp := ok(http.DefaultClient.Do(req)).must(t)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

func TestAuthenticationBasePathAndSecretRedaction(t *testing.T) {
	cfg := fakenative.Config{
		APIKey: testNativeSecret, BasePath: "custom/v1///",
		DefaultTemplates: []fakenative.TemplateSpec{{ID: "tpl-auth", Ready: true}}, MaxTimeoutSeconds: 3600,
	}
	fake := fakenative.New(cfg)
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	var logBuf bytes.Buffer
	slog.New(slog.NewJSONHandler(&logBuf, nil)).Info("dump", "cfg", cfg, "srv", fake)
	cfgJSON := ok(json.Marshal(cfg)).must(t)
	srvJSON := ok(json.Marshal(fake)).must(t)
	cfgText := ok(cfg.MarshalText()).must(t)
	srvText := ok(fake.MarshalText()).must(t)
	if dumped := fmt.Sprintf("%s|%+v|%#v|%s|%+v|%#v|%s|%s|%s|%s|%s",
		cfg, cfg, cfg, fake, fake, fake, cfgJSON, srvJSON, cfgText, srvText, logBuf.String()); strings.Contains(dumped, testNativeSecret) {
		t.Fatalf("secret leaked in formatted/logged output: %s", dumped)
	}
	for _, key := range []string{"", "wrong-key", testNativeSecret + "-extra"} {
		resp, raw := rawJSONRequest(t, http.MethodPost, ts.URL+"/custom/v1/sandboxes", key, `{"templateId":"tpl-auth","timeout":60}`)
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("X-Request-ID") == "" ||
			strings.Contains(raw, testNativeSecret) || (key != "" && strings.Contains(raw, key)) {
			t.Fatalf("key=%q: status=%d body=%s", key, resp.StatusCode, raw)
		}
	}
	cli := mustNativeClient(t, ts.URL+"/custom/v1", testNativeSecret, nil)
	res := ok(cli.CreateTemplateSandbox(context.Background(), native.CreateTemplateSandboxRequest{TemplateID: "tpl-auth", TimeoutSeconds: 60})).must(t)
	if res.ID != "sbx-1" {
		t.Fatalf("got ID %q, want sbx-1", res.ID)
	}
}

func TestTemplateModeCreateValidationMatrix(t *testing.T) {
	fake := fakenative.New(fakenative.Config{
		APIKey: testNativeSecret, MaxTimeoutSeconds: 3600,
		DefaultTemplates: []fakenative.TemplateSpec{
			{ID: "tpl-ready", Ready: true, Entrypoint: []string{"/usr/bin/envd", "--port", "49983"}},
			{ID: "tpl-unready", Ready: false},
		},
	})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	validShimMeta := ok(rules.EncodeSandboxMetadata(rules.MetadataEncodeInput{
		AdapterID: "e2b-shim-dev", Revision: "tpl-ready.rev-1", HMACKeyVersion: "v1",
		UserMetadata: map[string]string{"team": "core-1"},
	})).must(t)
	validMetaJSON, _ := json.Marshal(validShimMeta)

	for _, tc := range []struct {
		name, body string
		wantStatus int
		wantCode   string
	}{
		{"valid_minimal_min_timeout", `{"templateId":"tpl-ready","timeout":60}`, http.StatusAccepted, ""},
		{"valid_max_timeout_and_shim_meta", fmt.Sprintf(`{"templateId":"tpl-ready","timeout":3600,"secureAccess":false,"metadata":%s,"extensions":{"trace.id":"t1"}}`, validMetaJSON), http.StatusAccepted, ""},
		{"missing_templateId", `{"timeout":300}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"empty_templateId", `{"templateId":"","timeout":300}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"whitespace_templateId", `{"templateId":"tpl ready","timeout":300}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"non_string_templateId", `{"templateId":123,"timeout":300}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"unknown_field_templateID", `{"templateID":"tpl-ready","timeout":300}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"unknown_template", `{"templateId":"tpl-missing","timeout":300}`, http.StatusNotFound, "NOT_FOUND"},
		{"unready_template", `{"templateId":"tpl-unready","timeout":300}`, http.StatusNotFound, "NOT_FOUND"},
		{"missing_timeout", `{"templateId":"tpl-ready"}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"null_timeout", `{"templateId":"tpl-ready","timeout":null}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"float_timeout", `{"templateId":"tpl-ready","timeout":60.0}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"string_timeout", `{"templateId":"tpl-ready","timeout":"60"}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"leading_zero_timeout", `{"templateId":"tpl-ready","timeout":060}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"timeout_below_60", `{"templateId":"tpl-ready","timeout":59}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"timeout_above_max", `{"templateId":"tpl-ready","timeout":3601}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"override_image", `{"templateId":"tpl-ready","timeout":300,"image":{"uri":"alpine:3"}}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"override_snapshotId", `{"templateId":"tpl-ready","timeout":300,"snapshotId":"snap-1"}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"override_entrypoint", `{"templateId":"tpl-ready","timeout":300,"entrypoint":["/bin/sh"]}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"override_env", `{"templateId":"tpl-ready","timeout":300,"env":{"FOO":"bar"}}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"override_resourceLimits", `{"templateId":"tpl-ready","timeout":300,"resourceLimits":{"cpu":"1"}}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"override_resourceRequests", `{"templateId":"tpl-ready","timeout":300,"resourceRequests":{"memory":"512Mi"}}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"override_volumes", `{"templateId":"tpl-ready","timeout":300,"volumes":[]}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"override_platform", `{"templateId":"tpl-ready","timeout":300,"platform":{"os":"linux","arch":"amd64"}}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"override_secureAccess_true", `{"templateId":"tpl-ready","timeout":300,"secureAccess":true}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"override_secureAccess_bad_type", `{"templateId":"tpl-ready","timeout":300,"secureAccess":"false"}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"override_lifecycle", `{"templateId":"tpl-ready","timeout":300,"lifecycle":{"idlePolicy":{}}}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"override_poolRef", `{"templateId":"tpl-ready","timeout":300,"extensions":{"poolRef":"pool-a"}}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"meta_opensandbox_reserved", `{"templateId":"tpl-ready","timeout":300,"metadata":{"opensandbox.io/owner":"x"}}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"meta_bare_e2b_prefix", `{"templateId":"tpl-ready","timeout":300,"metadata":{"e2b-shim-":"x"}}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"meta_uppercase_e2b_key", `{"templateId":"tpl-ready","timeout":300,"metadata":{"e2b-shim-BAD":"x"}}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"meta_uppercase_key", `{"templateId":"tpl-ready","timeout":300,"metadata":{"BadKey":"x"}}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"meta_oversize_e2b_key", fmt.Sprintf(`{"templateId":"tpl-ready","timeout":300,"metadata":{"e2b-shim-%s":"x"}}`, strings.Repeat("a", 56)), http.StatusBadRequest, "INVALID_REQUEST"},
		{"meta_invalid_value", `{"templateId":"tpl-ready","timeout":300,"metadata":{"team":"bad value"}}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"meta_null", `{"templateId":"tpl-ready","timeout":300,"metadata":null}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"duplicate_json_key", `{"templateId":"tpl-ready","templateId":"tpl-ready","timeout":300}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"trailing_json", `{"templateId":"tpl-ready","timeout":300}{}`, http.StatusBadRequest, "INVALID_REQUEST"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := rawJSONRequest(t, http.MethodPost, ts.URL+"/v1/sandboxes", testNativeSecret, tc.body)
			if resp.StatusCode != tc.wantStatus || resp.Header.Get("X-Request-ID") == "" ||
				resp.Header.Get("Content-Type") != "application/json" ||
				(tc.wantCode != "" && !strings.Contains(raw, `"code":"`+tc.wantCode+`"`)) {
				t.Fatalf("status=%d (want %d) hdr=%v body=%s", resp.StatusCode, tc.wantStatus, resp.Header, raw)
			}
		})
	}
	if st := fake.Stats(); st.TotalCreated != 2 || st.ActiveSandboxes != 2 {
		t.Fatalf("Stats = %+v, want 2 created/active", st)
	}
}

func TestGatewayEndpointModes(t *testing.T) {
	fake := fakenative.New(fakenative.Config{
		APIKey: testNativeSecret, DefaultTemplates: []fakenative.TemplateSpec{{ID: "tpl", Ready: true}},
	})
	ts := httptest.NewTLSServer(fake.Handler())
	defer ts.Close()
	cli := mustNativeClient(t, ts.URL+"/v1", testNativeSecret, func(cc *native.ClientConfig) {
		cc.HTTPClient = ts.Client()
	})
	sbx := ok(cli.CreateTemplateSandbox(t.Context(), native.CreateTemplateSandboxRequest{
		TemplateID: "tpl", TimeoutSeconds: 60,
	})).must(t)

	// Fast Sandbox returns an authority for header routing and a path for URI routing.
	for _, tc := range []struct {
		name, address string
		headers       map[string]string
	}{
		{"header", "gateway.test:8443", map[string]string{"OpenSandbox-Ingress-To": "fixture-route"}},
		{"uri", "gateway.test:8443/fixture-route", map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake.SetEndpoint(sbx.ID, 49983, native.Endpoint{URL: tc.address, Headers: tc.headers})
			ep := ok(cli.GetEndpoint(t.Context(), sbx.ID, 49983)).must(t)
			if ep.URL != "https://"+tc.address || !maps.Equal(ep.Headers, tc.headers) {
				t.Fatal("endpoint scheme, path or routing headers did not round-trip")
			}
		})
	}
}

func TestFullLifecycleEndpointsMetadataAndRetainModes(t *testing.T) {
	clk := newManualClock(time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC))
	fake := fakenative.New(fakenative.Config{
		APIKey: testNativeSecret, MaxTimeoutSeconds: 7200, Clock: clk.Now,
		DefaultTemplates: []fakenative.TemplateSpec{{ID: "tpl-base", Ready: true, Entrypoint: []string{"/bin/envd"}}},
	})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()
	cli := mustNativeClient(t, ts.URL+"/v1", testNativeSecret, nil)
	ctx := context.Background()

	meta := ok(rules.EncodeSandboxMetadata(rules.MetadataEncodeInput{
		AdapterID: "e2b-shim-dev", Revision: "tpl-base.rev-1", HMACKeyVersion: "v1",
		UserMetadata: map[string]string{"env": "dev", "obsolete": "yes"},
	})).must(t)
	created := ok(cli.CreateTemplateSandbox(ctx, native.CreateTemplateSandboxRequest{
		TemplateID: "tpl-base", TimeoutSeconds: 300, Metadata: meta,
	})).must(t)
	if created.ID != "sbx-1" || created.Status.State != native.StateRunning ||
		!created.CreatedAt.Equal(clk.Now()) || created.ExpiresAt == nil || !created.ExpiresAt.Equal(clk.Now().Add(300*time.Second)) ||
		!slices.Equal(created.Entrypoint, []string{"/bin/envd"}) {
		t.Fatalf("CreateTemplateSandbox: got=%+v", created)
	}
	if got := ok(cli.GetSandbox(ctx, created.ID)).must(t); got.Metadata["env"] != "dev" || got.Metadata[rules.MetaKeyManaged] != "true" {
		t.Fatalf("GetSandbox: got=%+v", got)
	}
	if ep := ok(cli.GetEndpoint(ctx, created.ID, 49983)).must(t); ep.URL != "http://127.0.0.1:49983" || ep.Headers["OpenSandbox-Ingress-To"] != "sbx-1:49983" {
		t.Fatalf("default GetEndpoint: ep=%v", ep)
	}
	fake.SetEndpoint(created.ID, 49983, native.Endpoint{URL: "http://127.0.0.1:59999", Headers: map[string]string{"OpenSandbox-Ingress-To": "custom-route"}})
	if ep := ok(cli.GetEndpoint(ctx, created.ID, 49983)).must(t); ep.URL != "http://127.0.0.1:59999" || ep.Headers["OpenSandbox-Ingress-To"] != "custom-route" {
		t.Fatalf("overridden GetEndpoint: ep=%v", ep)
	}
	for _, badPath := range []string{
		"/v1/sandboxes/sbx-1/endpoints/49983?expires=1700000000", "/v1/sandboxes/sbx-1/endpoints/49983?expires=",
		"/v1/sandboxes/sbx-1/endpoints/0", "/v1/sandboxes/sbx-1/endpoints/65536",
		"/v1/sandboxes/sbx-1/endpoints/080", "/v1/sandboxes/sbx-1/endpoints/notaport",
	} {
		if resp, _ := rawJSONRequest(t, http.MethodGet, ts.URL+badPath, testNativeSecret, ""); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET %s: status=%d, want 400", badPath, resp.StatusCode)
		}
	}
	_ = fake.SetState(created.ID, native.StatePaused, "paused", "test pause")
	if _, err := cli.GetEndpoint(ctx, created.ID, 49983); !native.IsConflict(err) {
		t.Fatalf("GetEndpoint while Paused: err=%v, want 409", err)
	}
	_ = fake.SetState(created.ID, native.StateRunning, "resumed", "back to running")

	for _, badPatch := range []string{`{"opensandbox.io/x":"1"}`, `{"env":123}`, `{"env":"ok","BAD":"v"}`} {
		if resp, _ := rawJSONRequest(t, http.MethodPatch, ts.URL+"/v1/sandboxes/sbx-1/metadata", testNativeSecret, badPatch); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("PATCH %s: status=%d, want 400", badPatch, resp.StatusCode)
		}
	}
	if snap, ok := fake.GetSandboxSnapshot(created.ID); !ok || snap.Metadata["env"] != "dev" {
		t.Fatalf("failed patch mutated metadata: %+v", snap)
	}
	patched := ok(cli.PatchMetadata(ctx, created.ID, native.MetadataPatch{
		"env": strPtr("prod"), "team": strPtr("infra"), "e2b-shim-deleting": strPtr("true"),
		"obsolete": nil, "nonexistent": nil,
	})).must(t)
	if _, hasObsolete := patched.Metadata["obsolete"]; hasObsolete || patched.Metadata["env"] != "prod" ||
		patched.Metadata["team"] != "infra" || patched.Metadata["e2b-shim-deleting"] != "true" {
		t.Fatalf("PatchMetadata: got=%+v", patched.Metadata)
	}

	if err := cli.DeleteSandbox(ctx, created.ID); err != nil {
		t.Fatalf("first DeleteSandbox: %v", err)
	}
	if err := cli.DeleteSandbox(ctx, created.ID); !native.IsNotFound(err) {
		t.Fatalf("second DeleteSandbox: err=%v, want 404", err)
	}
	// A PATCH 404 can also come from a read after the server applied the write.
	_, patchErr := cli.PatchMetadata(ctx, created.ID, native.MetadataPatch{"env": strPtr("x")})
	var ce *native.CallError
	if !errors.As(patchErr, &ce) || ce.HTTPStatus != http.StatusNotFound || !native.IsAmbiguous(patchErr) || native.IsNotFound(patchErr) {
		t.Fatalf("PatchMetadata after delete: err=%v, want an ambiguous 404", patchErr)
	}
	if termSbx := ok(cli.GetSandbox(ctx, created.ID)).must(t); termSbx.Status.State != native.StateTerminated || termSbx.Status.Reason != "user_delete" {
		t.Fatalf("GetSandbox after delete (RetainTerminated=true): got=%+v", termSbx)
	}

	fakeNoRetain := fakenative.New(fakenative.Config{
		APIKey: testNativeSecret, DefaultTemplates: []fakenative.TemplateSpec{{ID: "tpl-base", Ready: true}},
		RetainTerminated: boolPtr(false), Clock: clk.Now,
	})
	tsNoRetain := httptest.NewServer(fakeNoRetain.Handler())
	defer tsNoRetain.Close()
	cliNoRetain := mustNativeClient(t, tsNoRetain.URL+"/v1", testNativeSecret, nil)
	c1 := ok(cliNoRetain.CreateTemplateSandbox(ctx, native.CreateTemplateSandboxRequest{TemplateID: "tpl-base", TimeoutSeconds: 60})).must(t)
	c2 := ok(cliNoRetain.CreateTemplateSandbox(ctx, native.CreateTemplateSandboxRequest{TemplateID: "tpl-base", TimeoutSeconds: 60})).must(t)
	if err := cliNoRetain.DeleteSandbox(ctx, c1.ID); err != nil {
		t.Fatalf("DeleteSandbox no-retain: %v", err)
	}
	if _, err := cliNoRetain.GetSandbox(ctx, c1.ID); !native.IsNotFound(err) {
		t.Fatalf("GetSandbox after delete (RetainTerminated=false): err=%v, want 404", err)
	}
	clk.Advance(61 * time.Second)
	if _, err := cliNoRetain.GetSandbox(ctx, c2.ID); !native.IsNotFound(err) {
		t.Fatalf("GetSandbox after TTL expiry (RetainTerminated=false): err=%v, want 404", err)
	}
}

func newNonRetainingFixture(t *testing.T) (*fakenative.Server, *native.Client, *manualClock) {
	t.Helper()
	clk := newManualClock(time.Unix(1700000000, 0))
	fake := fakenative.New(fakenative.Config{
		APIKey: testNativeSecret, Clock: clk.Now, RetainTerminated: boolPtr(false),
		DefaultTemplates: []fakenative.TemplateSpec{{ID: "tpl", Ready: true}},
	})
	ts := httptest.NewServer(fake.Handler())
	t.Cleanup(ts.Close)
	return fake, mustNativeClient(t, ts.URL+"/v1", testNativeSecret, nil), clk
}

func TestSandboxIDDecodedOnce(t *testing.T) {
	fake, cli, _ := newNonRetainingFixture(t)
	ctrl := httptest.NewServer(fake.ControlHandler())
	defer ctrl.Close()
	sbx := ok(cli.CreateTemplateSandbox(t.Context(), native.CreateTemplateSandboxRequest{
		TemplateID: "tpl", TimeoutSeconds: 60,
	})).must(t)
	if sbx.ID != "sbx-1" {
		t.Fatalf("expected sbx-1, got %q", sbx.ID)
	}
	setPaused := func(segment string) int {
		t.Helper()
		res, _ := rawJSONRequest(t, http.MethodPost, ctrl.URL+"/control/sandboxes/"+segment+"/state", "", `{"state":"Paused"}`)
		return res.StatusCode
	}
	if status := setPaused("sbx-%2531"); status != http.StatusNotFound {
		t.Errorf("control request for literal %%31 returned %d, want 404", status)
	}
	if err := cli.DeleteSandbox(t.Context(), "sbx-%31"); !native.IsNotFound(err) {
		t.Errorf("DELETE for literal %%31 returned %v, want 404", err)
	}
	if got, found := fake.GetSandboxSnapshot(sbx.ID); !found || got.Status.State != native.StateRunning {
		t.Fatal("the original sandbox was changed")
	}
	if status := setPaused("sbx-%31"); status != http.StatusOK {
		t.Fatalf("single-escaped state request returned %d, want 200", status)
	}
	if got := ok(cli.GetSandbox(t.Context(), sbx.ID)).must(t); got.Status.State != native.StatePaused {
		t.Fatalf("expected Paused, got %s", got.Status.State)
	}
}

func TestDueTransitionsWithoutGet(t *testing.T) {
	for _, first := range []string{"stats", "snapshot", "delete"} {
		t.Run(first, func(t *testing.T) {
			fake, cli, clk := newNonRetainingFixture(t)
			sbx := ok(cli.CreateTemplateSandbox(t.Context(), native.CreateTemplateSandboxRequest{
				TemplateID: "tpl", TimeoutSeconds: 60,
			})).must(t)
			if err := fake.ScheduleTransitions(sbx.ID, []fakenative.TransitionStep{
				{State: native.StateTerminated, After: 5 * time.Second},
			}); err != nil {
				t.Fatal(err)
			}
			clk.Advance(6 * time.Second)
			switch first {
			case "stats":
				if n := fake.Stats().ActiveSandboxes; n != 0 {
					t.Fatalf("active sandboxes = %d, want 0", n)
				}
			case "snapshot":
				if _, found := fake.GetSandboxSnapshot(sbx.ID); found {
					t.Fatal("snapshot still visible after scheduled termination")
				}
			case "delete":
				if err := cli.DeleteSandbox(t.Context(), sbx.ID); !native.IsNotFound(err) {
					t.Fatalf("DELETE returned %v, want 404", err)
				}
			}
		})
	}
}

func TestPollStepWaitsForGet(t *testing.T) {
	fake, cli, clk := newNonRetainingFixture(t)
	schedule := func() string {
		t.Helper()
		sbx := ok(cli.CreateTemplateSandbox(t.Context(), native.CreateTemplateSandboxRequest{
			TemplateID: "tpl", TimeoutSeconds: 60,
		})).must(t)
		if err := fake.ScheduleTransitions(sbx.ID, []fakenative.TransitionStep{
			{State: native.StatePaused, After: 5 * time.Second}, {State: native.StateTerminated},
		}); err != nil {
			t.Fatal(err)
		}
		return sbx.ID
	}
	getID, deleteID := schedule(), schedule()
	clk.Advance(5 * time.Second)
	if n := fake.Stats().ActiveSandboxes; n != 2 {
		t.Fatalf("active sandboxes = %d, want 2", n)
	}
	if got, found := fake.GetSandboxSnapshot(getID); !found || got.Status.State != native.StatePaused {
		t.Fatalf("expected timed Paused step only, found=%t, state=%s", found, got.Status.State)
	}
	if _, err := cli.GetSandbox(t.Context(), getID); !native.IsNotFound(err) {
		t.Fatalf("GET should consume the terminal poll step, got %v", err)
	}
	if err := cli.DeleteSandbox(t.Context(), deleteID); err != nil {
		t.Fatalf("DELETE should not consume the terminal poll step, got %v", err)
	}
}

func TestFaultStatusValidation(t *testing.T) {
	fake, cli, _ := newNonRetainingFixture(t)
	ctrl := httptest.NewServer(fake.ControlHandler())
	defer ctrl.Close()
	register := func(code int) int {
		t.Helper()
		body := fmt.Sprintf(`{"operation":"create","remaining":1,"statusCode":%d}`, code)
		res, _ := rawJSONRequest(t, http.MethodPost, ctrl.URL+"/control/faults", "", body)
		return res.StatusCode
	}
	for _, code := range []int{99, -1, 100, 199, 600, 999, 1000} {
		if status := register(code); status != http.StatusBadRequest {
			t.Fatalf("register statusCode=%d returned %d, want 400", code, status)
		}
	}
	req := native.CreateTemplateSandboxRequest{TemplateID: "tpl", TimeoutSeconds: 60}
	_ = ok(cli.CreateTemplateSandbox(t.Context(), req)).must(t)
	for _, code := range []int{0, 200, 599} {
		if status := register(code); status != http.StatusCreated {
			t.Fatalf("register statusCode=%d returned %d, want 201", code, status)
		}
		_, err := cli.CreateTemplateSandbox(t.Context(), req)
		var ce *native.CallError
		if code == 0 {
			if err != nil {
				t.Fatalf("zero status should leave create unchanged, got %v", err)
			}
		} else if !errors.As(err, &ce) || ce.HTTPStatus != code {
			t.Fatalf("expected injected status %d, got %v", code, err)
		}
	}
	if n := fake.Stats().TotalCreated; n != 2 {
		t.Fatalf("created %d sandboxes, want 2", n)
	}
}

func TestTerminatedVisibilityBeforeExpiry(t *testing.T) {
	for _, retain := range []bool{false, true} {
		for _, source := range []string{"initial", "manual", "scheduled"} {
			t.Run(fmt.Sprintf("%s/retain=%t", source, retain), func(t *testing.T) {
				clk := newManualClock(time.Unix(1700000000, 0))
				tpl := fakenative.TemplateSpec{ID: "tpl", Ready: true}
				if source == "initial" {
					tpl.InitialState = native.StateTerminated
				}
				fake := fakenative.New(fakenative.Config{
					APIKey: testNativeSecret, Clock: clk.Now, RetainTerminated: boolPtr(retain),
					DefaultTemplates: []fakenative.TemplateSpec{tpl},
				})
				ts := httptest.NewServer(fake.Handler())
				defer ts.Close()
				cli := mustNativeClient(t, ts.URL+"/v1", testNativeSecret, nil)
				sbx := ok(cli.CreateTemplateSandbox(t.Context(), native.CreateTemplateSandboxRequest{
					TemplateID: "tpl", TimeoutSeconds: 60,
				})).must(t)
				var err error
				switch source {
				case "manual":
					err = fake.SetState(sbx.ID, native.StateTerminated, source, "")
				case "scheduled":
					err = fake.ScheduleTransitions(sbx.ID, []fakenative.TransitionStep{{State: native.StateTerminated, Reason: source}})
				}
				if err != nil {
					t.Fatal(err)
				}
				got, err := cli.GetSandbox(t.Context(), sbx.ID)
				if retain {
					if err != nil || got.Status.State != native.StateTerminated || (source != "initial" && got.Status.Reason != source) {
						t.Fatalf("expected retained termination, got %+v, err=%v", got, err)
					}
				} else if !native.IsNotFound(err) {
					t.Fatalf("expected 404 before TTL expiry, got %+v, err=%v", got, err)
				}
				if _, found := fake.GetSandboxSnapshot(sbx.ID); found != retain || fake.Stats().ActiveSandboxes != 0 {
					t.Fatalf("snapshot visible=%t, stats=%+v", found, fake.Stats())
				}
			})
		}
	}
}

func TestTTLExpiryAndScheduledTransitions(t *testing.T) {
	clk := newManualClock(time.Date(2026, 11, 22, 15, 0, 0, 0, time.UTC))
	fake := fakenative.New(fakenative.Config{
		APIKey: testNativeSecret, Clock: clk.Now,
		DefaultTemplates: []fakenative.TemplateSpec{{ID: "tpl-pending", Ready: true, InitialState: native.StatePending}},
	})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()
	cli := mustNativeClient(t, ts.URL+"/v1", testNativeSecret, nil)
	ctx := context.Background()

	sbx := ok(cli.CreateTemplateSandbox(ctx, native.CreateTemplateSandboxRequest{TemplateID: "tpl-pending", TimeoutSeconds: 60})).must(t)
	if sbx.Status.State != native.StatePending {
		t.Fatalf("Create pending: got=%+v", sbx)
	}
	_ = fake.ScheduleTransitions(sbx.ID, []fakenative.TransitionStep{
		{State: native.StatePending, Reason: "booting"}, {State: native.StateRunning, Reason: "ready"},
	})
	if _, err := cli.GetEndpoint(ctx, sbx.ID, 49983); !native.IsConflict(err) {
		t.Fatalf("GetEndpoint while Pending: err=%v, want 409", err)
	}
	if p1 := ok(cli.GetSandbox(ctx, sbx.ID)).must(t); p1.Status.State != native.StatePending || p1.Status.Reason != "booting" {
		t.Fatalf("poll 1: got=%+v", p1)
	}
	if p2 := ok(cli.GetSandbox(ctx, sbx.ID)).must(t); p2.Status.State != native.StateRunning || p2.Status.Reason != "ready" {
		t.Fatalf("poll 2: got=%+v", p2)
	}
	_ = ok(cli.GetEndpoint(ctx, sbx.ID, 49983)).must(t)

	clk.Advance(59 * time.Second)
	if s59 := ok(cli.GetSandbox(ctx, sbx.ID)).must(t); s59.Status.State != native.StateRunning {
		t.Fatalf("at +59s: got=%+v", s59)
	}
	clk.Advance(1 * time.Second)
	if exp := ok(cli.GetSandbox(ctx, sbx.ID)).must(t); exp.Status.State != native.StateTerminated || exp.Status.Reason != "ttl_expiry" || fake.Stats().ActiveSandboxes != 0 {
		t.Fatalf("at +60s: got=%+v stats=%+v", exp, fake.Stats())
	}

	sbxTimed := ok(cli.CreateTemplateSandbox(ctx, native.CreateTemplateSandboxRequest{TemplateID: "tpl-pending", TimeoutSeconds: 120})).must(t)
	_ = fake.ScheduleTransitions(sbxTimed.ID, []fakenative.TransitionStep{{State: native.StateRunning, Reason: "vm_booted", After: 5 * time.Second}})
	clk.Advance(4 * time.Second)
	if s4 := ok(cli.GetSandbox(ctx, sbxTimed.ID)).must(t); s4.Status.State != native.StatePending {
		t.Fatalf("at +4s: got=%+v", s4)
	}
	clk.Advance(1 * time.Second)
	if s5 := ok(cli.GetSandbox(ctx, sbxTimed.ID)).must(t); s5.Status.State != native.StateRunning {
		t.Fatalf("at +5s: got=%+v", s5)
	}

	// A timed step cannot predate the poll that unblocked it.
	if err := fake.ScheduleTransitions(sbxTimed.ID, []fakenative.TransitionStep{
		{State: native.StatePaused},
		{State: native.StateTerminated, After: 6 * time.Second},
	}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(5 * time.Second)
	st := ok(cli.GetSandbox(ctx, sbxTimed.ID)).must(t).Status
	if st.State != native.StateTerminated || st.LastTransitionAt == nil || !st.LastTransitionAt.Equal(clk.Now()) {
		t.Fatalf("at +10s: got=%+v, want termination at poll time", st)
	}
}

func TestTerminationOrderAtExpiry(t *testing.T) {
	const ttl = 60 * time.Second
	for _, tc := range []struct {
		name       string
		after      time.Duration
		wantReason string
		wantAt     time.Duration
	}{
		{"before", ttl - time.Nanosecond, "scheduled", ttl - time.Nanosecond},
		{"at", ttl, "ttl_expiry", ttl},
		{"after", 2 * ttl, "ttl_expiry", ttl},
		{"poll", 0, "ttl_expiry", ttl},
	} {
		for _, first := range []string{"direct", "stats", "snapshot", "get-at-expiry"} {
			t.Run(tc.name+"/"+first, func(t *testing.T) {
				start := time.Unix(1700000000, 0).UTC()
				clk := newManualClock(start)
				fake := fakenative.New(fakenative.Config{
					APIKey: testNativeSecret, Clock: clk.Now,
					DefaultTemplates: []fakenative.TemplateSpec{{ID: "tpl", Ready: true}},
				})
				ts := httptest.NewServer(fake.Handler())
				defer ts.Close()
				cli := mustNativeClient(t, ts.URL+"/v1", testNativeSecret, nil)
				sbx := ok(cli.CreateTemplateSandbox(t.Context(), native.CreateTemplateSandboxRequest{
					TemplateID: "tpl", TimeoutSeconds: 60,
				})).must(t)
				if err := fake.ScheduleTransitions(sbx.ID, []fakenative.TransitionStep{
					{State: native.StateTerminated, Reason: "scheduled", After: tc.after},
				}); err != nil {
					t.Fatal(err)
				}

				switch first {
				case "stats":
					clk.Advance(ttl + time.Second)
					if n := fake.Stats().ActiveSandboxes; n != 0 {
						t.Fatalf("active sandboxes = %d, want 0", n)
					}
				case "snapshot":
					clk.Advance(ttl + time.Second)
					if got, found := fake.GetSandboxSnapshot(sbx.ID); !found || got.Status.State != native.StateTerminated {
						t.Fatal("expected retained terminal snapshot")
					}
				case "get-at-expiry":
					clk.Advance(ttl)
					_ = ok(cli.GetSandbox(t.Context(), sbx.ID)).must(t)
				}
				clk.Advance(start.Add(3 * ttl).Sub(clk.Now()))
				st := ok(cli.GetSandbox(t.Context(), sbx.ID)).must(t).Status
				if st.State != native.StateTerminated || st.Reason != tc.wantReason ||
					st.LastTransitionAt == nil || !st.LastTransitionAt.Equal(start.Add(tc.wantAt)) {
					t.Fatalf("got %+v, want Terminated with reason %q at %v", st, tc.wantReason, start.Add(tc.wantAt))
				}
			})
		}
	}
}

func TestHTTP2DroppedReplies(t *testing.T) {
	fake := fakenative.New(fakenative.Config{
		APIKey: testNativeSecret, DefaultTemplates: []fakenative.TemplateSpec{{ID: "tpl", Ready: true}},
	})
	var getAttempts atomic.Int32
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("expected HTTP/2, got %s", r.Proto)
		}
		if r.Method == http.MethodGet {
			getAttempts.Add(1)
		}
		fake.Handler().ServeHTTP(w, r)
	}))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()
	cli := mustNativeClient(t, ts.URL+"/v1", testNativeSecret, func(cc *native.ClientConfig) {
		cc.HTTPClient = ts.Client()
	})
	sbx := ok(cli.CreateTemplateSandbox(t.Context(), native.CreateTemplateSandboxRequest{
		TemplateID: "tpl", TimeoutSeconds: 60,
	})).must(t)

	for _, tc := range []struct {
		before         bool
		wantExecutions int
	}{{true, 1}, {false, 2}} {
		attempts, executions := getAttempts.Load(), fake.Stats().Get
		if err := fake.AddFault(fakenative.FaultRule{
			Operation: "get", Remaining: 1, DropBeforeExecute: tc.before, DropAfterExecute: !tc.before,
		}); err != nil {
			t.Fatal(err)
		}
		got, err := cli.GetSandbox(t.Context(), sbx.ID)
		attempts, executions = getAttempts.Load()-attempts, fake.Stats().Get-executions
		if err != nil || got.ID != sbx.ID || attempts != 2 || executions != tc.wantExecutions {
			t.Errorf("drop before=%t: got %+v, err=%v, attempts=%d, executions=%d", tc.before, got, err, attempts, executions)
		}
	}
	if err := fake.AddFault(fakenative.FaultRule{Operation: "delete", Remaining: 1, DropBeforeExecute: true}); err != nil {
		t.Fatal(err)
	}
	err := cli.DeleteSandbox(t.Context(), sbx.ID)
	var ce *native.CallError
	if !errors.As(err, &ce) || ce.HTTPStatus != 0 || !native.IsAmbiguous(err) || fake.Stats().Delete != 0 {
		t.Fatalf("expected transport error without executing DELETE, got %v, stats=%+v", err, fake.Stats())
	}
}

func TestStandaloneControlSecurityAndFaultInjectionZeroReplay(t *testing.T) {
	for _, badCtrl := range []string{"0.0.0.0:0", ":0", "[::]:0", "192.0.2.1:0", "invalid-addr"} {
		if inst, err := fakenative.StartStandalone("127.0.0.1:0", badCtrl); err == nil || !errors.Is(err, fakenative.ErrNonLoopbackControl) {
			if inst != nil {
				_ = inst.Close(context.Background())
			}
			t.Fatalf("StartStandalone(%q) err=%v, want ErrNonLoopbackControl", badCtrl, err)
		}
	}
	ctrlSrv := fakenative.New(fakenative.Config{})
	for _, remoteAddr := range []string{"192.0.2.1:1234", "10.1.2.3:9000", "8.8.8.8:443", "malformed"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/control/stats", nil)
		req.RemoteAddr = remoteAddr
		req.Header.Set("X-Forwarded-For", "127.0.0.1")
		req.Header.Set("X-Real-IP", "127.0.0.1")
		ctrlSrv.ControlHandler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("RemoteAddr=%q: got %d, want 403", remoteAddr, rec.Code)
		}
	}
	if err := ok(fakenative.StartStandalone("127.0.0.1:0", "localhost:0")).must(t).Close(context.Background()); err != nil {
		t.Fatalf("Close localhost:0: %v", err)
	}

	inst := ok(fakenative.New(fakenative.Config{APIKey: testNativeSecret}).StartStandalone("127.0.0.1:0", "127.0.0.1:0")).must(t)
	defer func() { _ = inst.Close(context.Background()) }()
	ctrlBase, apiBase := "http://"+inst.ControlAddr(), "http://"+inst.APIAddr()+"/v1"
	mustCtrl := func(method, path, body string, wantStatus int) string {
		t.Helper()
		resp, raw := rawJSONRequest(t, method, ctrlBase+path, "", body)
		if resp.StatusCode != wantStatus {
			t.Fatalf("control %s %s: status=%d want=%d body=%s", method, path, resp.StatusCode, wantStatus, raw)
		}
		return raw
	}
	readStats := func() (st fakenative.Stats) {
		t.Helper()
		_ = json.Unmarshal([]byte(mustCtrl(http.MethodGet, "/control/stats", "", http.StatusOK)), &st)
		return st
	}

	mustCtrl(http.MethodPost, "/control/templates", `{"id":"tpl-e2e","ready":true,"entrypoint":["/bin/envd"]}`, http.StatusOK)
	cli := mustNativeClient(t, apiBase, testNativeSecret, func(cc *native.ClientConfig) {
		cc.ReadMaxAttempts, cc.ReadRetryBackoff, cc.RequestTimeout = 3, 5*time.Millisecond, 80*time.Millisecond
	})
	ctx := context.Background()

	mustCtrl(http.MethodPost, "/control/faults", `{"operation":"create","remaining":1,"dropBeforeExecute":true}`, http.StatusCreated)
	if _, err := cli.CreateTemplateSandbox(ctx, native.CreateTemplateSandboxRequest{TemplateID: "tpl-e2e", TimeoutSeconds: 120}); !native.IsAmbiguous(err) || native.IsDefiniteFailure(err) {
		t.Fatalf("DropBeforeExecute Create: err=%v, want OutcomeAmbiguous", err)
	}
	if st := readStats(); st.Create != 0 || st.TotalCreated != 0 {
		t.Fatalf("Stats after DropBeforeExecute Create = %+v, want 0", st)
	}

	mustCtrl(http.MethodPost, "/control/faults", `{"operation":"create","remaining":1,"dropAfterExecute":true}`, http.StatusCreated)
	if _, err := cli.CreateTemplateSandbox(ctx, native.CreateTemplateSandboxRequest{
		TemplateID: "tpl-e2e", TimeoutSeconds: 120, Metadata: map[string]string{"phase": "init"},
	}); !native.IsAmbiguous(err) || native.IsDefiniteFailure(err) {
		t.Fatalf("DropAfterExecute Create: err=%v, want OutcomeAmbiguous", err)
	}
	if st := readStats(); st.Create != 1 || st.TotalCreated != 1 || st.ActiveSandboxes != 1 {
		t.Fatalf("Stats after DropAfterExecute Create = %+v, want strictly 1 execution", st)
	}
	if sbx1 := ok(cli.GetSandbox(ctx, "sbx-1")).must(t); sbx1.Metadata["phase"] != "init" {
		t.Fatalf("GetSandbox(sbx-1) after DropAfterExecute Create: got=%+v", sbx1)
	}

	beforeGet := readStats().Get
	mustCtrl(http.MethodPost, "/control/faults", `{"operation":"get","sandboxId":"sbx-1","remaining":1,"statusCode":503}`, http.StatusCreated)
	if got := ok(cli.GetSandbox(ctx, "sbx-1")).must(t); got.ID != "sbx-1" || readStats().Get-beforeGet != 2 {
		t.Fatalf("GetSandbox 503 recovery: got=%+v", got)
	}

	mustCtrl(http.MethodPost, "/control/endpoints", `{"sandboxId":"sbx-1","port":49983,"endpoint":"http://127.0.0.1:49999","headers":{"OpenSandbox-Ingress-To":"tok-1"}}`, http.StatusOK)
	mustCtrl(http.MethodPost, "/control/faults", `{"operation":"endpoint","sandboxId":"sbx-1","remaining":1,"dropBeforeExecute":true}`, http.StatusCreated)
	if ep := ok(cli.GetEndpoint(ctx, "sbx-1", 49983)).must(t); ep.URL != "http://127.0.0.1:49999" || ep.Headers["OpenSandbox-Ingress-To"] != "tok-1" {
		t.Fatalf("GetEndpoint recovery: ep=%v", ep)
	}

	beforePatch := readStats().PatchMetadata
	mustCtrl(http.MethodPost, "/control/faults", `{"operation":"patch_metadata","sandboxId":"sbx-1","remaining":1,"dropAfterExecute":true}`, http.StatusCreated)
	if _, err := cli.PatchMetadata(ctx, "sbx-1", native.MetadataPatch{"phase": strPtr("patched")}); !native.IsAmbiguous(err) || readStats().PatchMetadata-beforePatch != 1 {
		t.Fatalf("DropAfterExecute PatchMetadata: err=%v", err)
	}
	if sbxAfterPatch := ok(cli.GetSandbox(ctx, "sbx-1")).must(t); sbxAfterPatch.Metadata["phase"] != "patched" {
		t.Fatalf("PatchMetadata state check: got=%+v", sbxAfterPatch)
	}

	mustCtrl(http.MethodPost, "/control/sandboxes/sbx-missing/state", `{"state":"Running"}`, http.StatusNotFound)
	mustCtrl(http.MethodPost, "/control/sandboxes/sbx-1/state", `{"state":"Stopping","reason":"draining"}`, http.StatusOK)
	if _, err := cli.GetEndpoint(ctx, "sbx-1", 49983); !native.IsConflict(err) {
		t.Fatalf("GetEndpoint while Stopping: err=%v, want 409", err)
	}
	mustCtrl(http.MethodPost, "/control/sandboxes/sbx-1/state", `{"state":"Running","reason":"ready"}`, http.StatusOK)

	mustCtrl(http.MethodPost, "/control/faults", `{"operation":"get","sandboxId":"sbx-1","delayMs":400}`, http.StatusCreated)
	shortCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	_, err := cli.GetSandbox(shortCtx, "sbx-1")
	cancel()
	if !native.IsAmbiguous(err) {
		t.Fatalf("DelayMs context timeout: err=%v, want OutcomeAmbiguous", err)
	}
	mustCtrl(http.MethodDelete, "/control/faults", "", http.StatusNoContent)

	mustCtrl(http.MethodPost, "/control/faults", `{"operation":"get","sandboxId":"sbx-1","remaining":1,"malformedBody":true}`, http.StatusCreated)
	if _, err := cli.GetSandbox(ctx, "sbx-1"); !native.IsAmbiguous(err) {
		t.Fatalf("MalformedBody GetSandbox: err=%v, want OutcomeAmbiguous", err)
	}

	beforeDel := readStats().Delete
	mustCtrl(http.MethodPost, "/control/faults", `{"operation":"delete","sandboxId":"sbx-1","remaining":1,"dropAfterExecute":true}`, http.StatusCreated)
	if err := cli.DeleteSandbox(ctx, "sbx-1"); !native.IsAmbiguous(err) || native.IsDefiniteFailure(err) {
		t.Fatalf("DropAfterExecute DeleteSandbox: err=%v, want OutcomeAmbiguous", err)
	}
	if st := readStats(); st.Delete-beforeDel != 1 || st.ActiveSandboxes != 0 {
		t.Fatalf("Stats after DropAfterExecute Delete = %+v, want strictly 1 execution and 0 active", st)
	}
	if err := cli.DeleteSandbox(ctx, "sbx-1"); !native.IsNotFound(err) {
		t.Fatalf("follow-up DeleteSandbox: err=%v, want 404", err)
	}
}

func TestConcurrentOperationsRaceSafety(t *testing.T) {
	fake := fakenative.New(fakenative.Config{
		APIKey: testNativeSecret, DefaultTemplates: []fakenative.TemplateSpec{{ID: "tpl-race", Ready: true}},
	})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()
	cli := mustNativeClient(t, ts.URL+"/v1", testNativeSecret, nil)
	ctx := context.Background()

	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			res, err := cli.CreateTemplateSandbox(ctx, native.CreateTemplateSandboxRequest{
				TemplateID: "tpl-race", TimeoutSeconds: 120, Metadata: map[string]string{"worker": fmt.Sprintf("w-%d", w)},
			})
			if err != nil {
				t.Errorf("worker %d create: %v", w, err)
				return
			}
			_, _ = cli.GetSandbox(ctx, res.ID)
			_, _ = cli.GetEndpoint(ctx, res.ID, 49983)
			_, _ = cli.PatchMetadata(ctx, res.ID, native.MetadataPatch{"step": strPtr("done")})
			_, _ = fake.GetSandboxSnapshot(res.ID)
			_ = fake.Stats()
			_ = cli.DeleteSandbox(ctx, res.ID)
		}(worker)
	}
	wg.Wait()
	if st := fake.Stats(); st.TotalCreated != 8 || st.ActiveSandboxes != 0 {
		t.Fatalf("final Stats = %+v, want TotalCreated=8 ActiveSandboxes=0", st)
	}
}
