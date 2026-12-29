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

package router

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/e2b-shim/pkg/adapter"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/config"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/native"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/rules"
)

const sandboxID = "sbx-1"

// fakeBackend holds native observations in memory. hook runs after a result is
// captured, so it can delay a response that is already in flight.
type fakeBackend struct {
	mu            sync.Mutex
	sandboxes     map[string]native.Sandbox
	endpoints     map[string]native.Endpoint
	err           error
	endpointErr   error
	reads         int
	endpointReads int
	hook          func(ctx context.Context, id string)
	lateSuccess   bool // GetEndpoint succeeds even after ctx is done.
}

func (b *fakeBackend) GetSandbox(ctx context.Context, id string) (*native.Sandbox, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	b.reads++
	sbx, ok := b.sandboxes[id]
	if b.err != nil {
		return nil, b.err
	}
	if !ok {
		return nil, &native.CallError{Outcome: native.OutcomeDefiniteFailure, HTTPStatus: http.StatusNotFound}
	}
	sbx.Metadata = maps.Clone(sbx.Metadata)
	return &sbx, nil
}

func (b *fakeBackend) GetEndpoint(ctx context.Context, id string, _ int) (*native.Endpoint, error) {
	b.mu.Lock()
	ep, ok := b.endpoints[id]
	epErr, hook, lateSuccess := b.endpointErr, b.hook, b.lateSuccess
	b.endpointReads++
	b.mu.Unlock()
	if hook != nil {
		hook(ctx, id)
	}
	if ctx.Err() != nil && !lateSuccess {
		return nil, ctx.Err()
	}
	if epErr != nil {
		return nil, epErr
	}
	if !ok {
		return &native.Endpoint{}, nil
	}
	return &ep, nil
}

func (b *fakeBackend) set(change func(*fakeBackend)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change(b)
}

func (b *fakeBackend) readCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reads
}

func (b *fakeBackend) endpointReadCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.endpointReads
}

func testConfig(t *testing.T, override map[string]string) *config.Config {
	t.Helper()
	env := map[string]string{
		"E2B_SHIM_NATIVE_API_URL": "http://127.0.0.1:1/v1", "E2B_SHIM_ADAPTER_ID": "e7-test", "E2B_SHIM_DOMAIN": "e2b.test",
		"E2B_SHIM_HMAC_KEY_VERSION": "v1", "E2B_SHIM_TIMEOUT_MAX_SECONDS": "3600",
		"E2B_SHIM_ADAPTER_API_KEY": "test-adapter-key", "E2B_SHIM_NATIVE_API_KEY": "test-native-key", "E2B_SHIM_HMAC_KEY": "test-hmac-key",
		"E2B_SHIM_TEMPLATES": `[{"template_id":"base","native_template_id":"native-base","revision":"base.rev-1","expected_envd_version":"0.8.0","default_user":"user"},
			{"template_id":"other","native_template_id":"native-other","revision":"other.rev-1","expected_envd_version":"0.8.0","default_user":"user"}]`,
	}
	maps.Copy(env, override)
	cfg, err := config.Load(config.Source{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// newFixture returns a router and running sandboxes sbx-1 and sbx-2 whose
// endpoint is upstream.
func newFixture(t *testing.T, upstream string) (*Handler, *fakeBackend) {
	t.Helper()
	meta, err := rules.EncodeSandboxMetadata(rules.MetadataEncodeInput{AdapterID: "e7-test", Revision: "base.rev-1", HMACKeyVersion: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	b := &fakeBackend{sandboxes: map[string]native.Sandbox{}, endpoints: map[string]native.Endpoint{}}
	for _, id := range []string{sandboxID, "sbx-2"} {
		expires := time.Now().Add(time.Hour)
		b.sandboxes[id] = native.Sandbox{ID: id, Status: native.SandboxStatus{State: native.StateRunning}, Metadata: meta, ExpiresAt: &expires, CreatedAt: time.Now()}
		b.endpoints[id] = native.Endpoint{URL: upstream, Headers: map[string]string{"OpenSandbox-Ingress-To": "signed-" + id}}
	}
	h, err := New(Options{Config: testConfig(t, nil), Native: b})
	if err != nil {
		t.Fatal(err)
	}
	return h, b
}

func newRequest(t *testing.T, h *Handler, method, target, id string, body io.Reader) *http.Request {
	t.Helper()
	token, err := h.tokens.Derive(id)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, target, body)
	r.Host = "49983-" + id + ".e2b.test"
	r.Header.Set("E2b-Sandbox-Id", id)
	r.Header.Set("E2b-Sandbox-Port", "49983")
	r.Header.Set("X-Access-Token", token)
	return r
}

func serve(h *Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func requireStatus(t *testing.T, got *httptest.ResponseRecorder, want int) {
	t.Helper()
	if got.Code != want {
		t.Fatalf("status = %d, want %d: %s", got.Code, want, got.Body)
	}
}

func TestAuthorize(t *testing.T) {
	for _, tt := range []struct {
		name   string
		target string
		change func(h *Handler, r *http.Request)
		want   int
	}{
		{"host and headers", "/files", func(*Handler, *http.Request) {}, 204},
		{"host only", "/files", func(_ *Handler, r *http.Request) { r.Header.Del("E2b-Sandbox-Id"); r.Header.Del("E2b-Sandbox-Port") }, 204},
		{"headers only", "/files", func(_ *Handler, r *http.Request) { r.Host = "127.0.0.1:8080" }, 204},
		{"host case, port and root dot", "/files", func(_ *Handler, r *http.Request) { r.Host = "49983-SBX-1.E2B.test.:443" }, 204},
		{"untested envd method", "/process.Process/Unknown", func(*Handler, *http.Request) {}, 204},
		{"no selector", "/files", func(_ *Handler, r *http.Request) {
			r.Host = "example.test"
			r.Header.Del("E2b-Sandbox-Id")
			r.Header.Del("E2b-Sandbox-Port")
		}, 400},
		{"header without port", "/files", func(_ *Handler, r *http.Request) { r.Header.Del("E2b-Sandbox-Port") }, 400},
		{"repeated header", "/files", func(_ *Handler, r *http.Request) {
			r.Header.Add("E2b-Sandbox-Id", "sbx-2")
			r.Header.Add("E2b-Sandbox-Port", "49983")
		}, 400},
		{"host names another sandbox", "/files", func(_ *Handler, r *http.Request) { r.Host = "49983-sbx-2.e2b.test" }, 400},
		{"host names another port", "/files", func(_ *Handler, r *http.Request) { r.Host = "8080-sbx-1.e2b.test" }, 400},
		{"nested host label", "/files", func(_ *Handler, r *http.Request) { r.Host = "49983-sbx-1.extra.e2b.test" }, 400},
		{"another port", "/files", func(_ *Handler, r *http.Request) { r.Host = "x"; r.Header.Set("E2b-Sandbox-Port", "8080") }, 403},
		{"missing token", "/files", func(_ *Handler, r *http.Request) { r.Header.Del("X-Access-Token") }, 401},
		{"wrong token", "/files", func(_ *Handler, r *http.Request) { r.Header.Set("X-Access-Token", strings.Repeat("0", 64)) }, 401},
		{"repeated token", "/files", func(_ *Handler, r *http.Request) {
			r.Header.Add("X-Access-Token", r.Header.Get("X-Access-Token"))
		}, 401},
		{"token of another sandbox", "/files", func(h *Handler, r *http.Request) {
			token, _ := h.tokens.Derive("sbx-2")
			r.Header.Set("X-Access-Token", token)
		}, 401},
		{"signed URL without token", "/files?path=/a&signature=v1_x", func(_ *Handler, r *http.Request) { r.Header.Del("X-Access-Token") }, 401},
		{"init", "/init", func(*Handler, *http.Request) {}, 403},
		{"init with extra slashes", "//init/", func(*Handler, *http.Request) {}, 403},
		{"escaped init", "/%69nit", func(*Handler, *http.Request) {}, 403},
		{"upgrade", "/upgrade", func(*Handler, *http.Request) {}, 403},
		{"freeze", "/freeze", func(*Handler, *http.Request) {}, 403},
		{"unfreeze", "/unfreeze", func(*Handler, *http.Request) {}, 403},
		{"collapse", "/collapse", func(*Handler, *http.Request) {}, 403},
		{"fsfreeze", "/fsfreeze", func(*Handler, *http.Request) {}, 403},
		{"fsthaw", "/fsthaw", func(*Handler, *http.Request) {}, 403},
		{"dot segment", "/files/../../other", func(*Handler, *http.Request) {}, 400},
		{"escaped dot segment", "/files/%2e%2e%2f%2e%2e/other", func(*Handler, *http.Request) {}, 400},
		{"backslash dot segment", "/files%5c..%5cinit", func(*Handler, *http.Request) {}, 400},
		{"connect method", "/files", func(_ *Handler, r *http.Request) { r.Method = http.MethodConnect }, 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var hits atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.WriteHeader(204)
			}))
			defer upstream.Close()
			h, b := newFixture(t, upstream.URL)
			r := newRequest(t, h, http.MethodPost, tt.target, sandboxID, nil)
			tt.change(h, r)
			requireStatus(t, serve(h, r), tt.want)
			if admitted := tt.want == 204; admitted != (hits.Load() == 1) || admitted != (b.readCount() == 1) {
				t.Fatalf("upstream hits = %d, native reads = %d", hits.Load(), b.readCount())
			}
		})
	}
}

func TestNativeStateDecidesAdmission(t *testing.T) {
	past := time.Now().Add(-time.Second)
	for _, tt := range []struct {
		name    string
		change  func(*fakeBackend, *native.Sandbox)
		want    int
		message string
	}{
		{"absent", func(b *fakeBackend, s *native.Sandbox) {
			b.err = &native.CallError{Outcome: native.OutcomeDefiniteFailure, HTTPStatus: http.StatusNotFound}
		}, 502, "was not found"},
		{"terminated", func(_ *fakeBackend, s *native.Sandbox) { s.Status.State = native.StateTerminated }, 502, "was not found"},
		{"expired", func(_ *fakeBackend, s *native.Sandbox) { s.ExpiresAt = &past }, 502, "was not found"},
		{"expired and stopping", func(_ *fakeBackend, s *native.Sandbox) {
			s.Status.State = native.StateStopping
			s.ExpiresAt = &past
		}, 502, "was not found"},
		{"expired and paused", func(_ *fakeBackend, s *native.Sandbox) {
			s.Status.State = native.StatePaused
			s.ExpiresAt = &past
		}, 502, "was not found"},
		{"not created by this adapter", func(_ *fakeBackend, s *native.Sandbox) { s.Metadata = nil }, 502, "was not found"},
		{"stopping", func(_ *fakeBackend, s *native.Sandbox) { s.Status.State = native.StateStopping }, 503, "not ready"},
		{"stopping without expiration", func(_ *fakeBackend, s *native.Sandbox) {
			s.Status.State = native.StateStopping
			s.ExpiresAt = nil
		}, 503, "not ready"},
		{"paused", func(_ *fakeBackend, s *native.Sandbox) { s.Status.State = native.StatePaused }, 503, "not ready"},
		{"failed", func(_ *fakeBackend, s *native.Sandbox) { s.Status.State = native.StateFailed }, 503, "not ready"},
		{"no expiration", func(_ *fakeBackend, s *native.Sandbox) { s.ExpiresAt = nil }, 503, "not ready"},
		{"another ID", func(_ *fakeBackend, s *native.Sandbox) { s.ID = "sbx-2" }, 503, "could not be confirmed"},
		{"backend failure", func(b *fakeBackend, _ *native.Sandbox) { b.err = errors.New("unavailable") }, 503, "could not be confirmed"},
		{"no endpoint", func(b *fakeBackend, _ *native.Sandbox) { b.endpoints = nil }, 503, "could not be confirmed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, b := newFixture(t, "http://127.0.0.1:1")
			b.set(func(b *fakeBackend) {
				sbx := b.sandboxes[sandboxID]
				tt.change(b, &sbx)
				b.sandboxes[sandboxID] = sbx
			})
			w := serve(h, newRequest(t, h, http.MethodGet, "/health", sandboxID, nil))
			requireStatus(t, w, tt.want)
			if !strings.Contains(w.Body.String(), tt.message) {
				t.Fatalf("body = %s", w.Body)
			}
			if strings.HasPrefix(tt.name, "expired") && b.endpointReadCount() != 0 {
				t.Fatalf("endpoint reads for %s = %d, want 0", tt.name, b.endpointReadCount())
			}
			if err := h.Open(t.Context(), record(sandboxID)); err == nil {
				t.Fatal("Open succeeded")
			}
			requireStatus(t, serve(h, newRequest(t, h, http.MethodGet, "/health", sandboxID, nil)), 502)
		})
	}
}

func TestForwardingPreservesRequestsAndResponses(t *testing.T) {
	var got *http.Request
	var body []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Trailer", "Grpc-Status")
		w.Header().Set("X-Envd-Version", "0.8.0")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte{0x1f, 0x8b, 0, 0xff})
		w.Header().Set("Grpc-Status", "0")
	}))
	defer upstream.Close()
	h, _ := newFixture(t, upstream.URL+"/route/signed%2Fvalue?scope=a")
	front := httptest.NewServer(h)
	defer front.Close()

	r := newRequest(t, h, http.MethodPost, "/files/a%2Fb%20c", sandboxID, nil)
	req, err := http.NewRequest(r.Method, front.URL+"/files/a%2Fb%20c?path=/a;b&x=%zz", strings.NewReader("bin\x00\xffary"))
	if err != nil {
		t.Fatal(err)
	}
	req.Host, req.Header = r.Host, r.Header
	for name, value := range map[string]string{
		"Authorization": "Basic dXNlcjo=", "Connect-Protocol-Version": "1", "X-API-KEY": "test-adapter-key",
		"OpenSandbox-Ingress-To": "spoofed", "Open-Sandbox-Api-Key": "spoofed", "OpenSandbox-Secure-Access": "spoofed",
		"X-Fast-Sandbox-Route-Credential": "spoofed", "X-Forwarded-Host": "spoofed", "Connection": "Upgrade", "Upgrade": "h2c",
	} {
		req.Header.Set(name, value)
	}
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	if want := "/route/signed%2Fvalue/files/a%2Fb%20c?scope=a&path=/a;b&x=%zz"; got.RequestURI != want || got.Method != http.MethodPost {
		t.Errorf("upstream request = %s %s, want POST %s", got.Method, got.RequestURI, want)
	}
	if string(body) != "bin\x00\xffary" || "http://"+got.Host != upstream.URL {
		t.Errorf("upstream body = %q, host = %q", body, got.Host)
	}
	for name, want := range map[string]string{
		"Authorization": "Basic dXNlcjo=", "Connect-Protocol-Version": "1", "X-Access-Token": r.Header.Get("X-Access-Token"),
		"OpenSandbox-Ingress-To": "signed-sbx-1", "Open-Sandbox-Api-Key": "", "OpenSandbox-Secure-Access": "",
		"X-Fast-Sandbox-Route-Credential": "", "X-API-KEY": "", "X-Forwarded-Host": "", "X-Forwarded-For": "", "Upgrade": "", "Accept-Encoding": "",
	} {
		if values := got.Header.Values(name); strings.Join(values, ",") != want {
			t.Errorf("upstream %s = %q, want %q", name, values, want)
		}
	}
	if resp.StatusCode != http.StatusTeapot || string(reply) != "\x1f\x8b\x00\xff" ||
		resp.Header.Get("X-Envd-Version") != "0.8.0" || resp.Header.Get("Content-Encoding") != "gzip" || resp.Trailer.Get("Grpc-Status") != "0" {
		t.Errorf("response = %d %q, headers = %v, trailers = %v", resp.StatusCode, reply, resp.Header, resp.Trailer)
	}
}

func TestRequestIsNeverReplayed(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			var hits atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				if hits.Add(1) > 1 {
					panic(http.ErrAbortHandler) // The request arrived, but its response is lost.
				}
			}))
			defer upstream.Close()
			h, _ := newFixture(t, upstream.URL)
			requireStatus(t, serve(h, newRequest(t, h, method, "/files", sandboxID, nil)), 200)
			r := newRequest(t, h, method, "/files", sandboxID, nil)
			r.Header.Set("Idempotency-Key", "key")
			w := serve(h, r)
			requireStatus(t, w, 502)
			if hits.Load() != 2 || strings.Contains(w.Body.String(), "was not found") {
				t.Fatalf("hits = %d, body = %s", hits.Load(), w.Body)
			}
		})
	}
}

func TestNewRejectsIncompleteOptions(t *testing.T) {
	cfg := testConfig(t, nil)
	invalid := *cfg
	invalid.HMACKeyVersion = ""
	for name, opts := range map[string]Options{
		"no config": {Native: &fakeBackend{}}, "no native": {Config: cfg}, "invalid config": {Config: &invalid, Native: &fakeBackend{}},
	} {
		if _, err := New(opts); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
}

func record(id string) adapter.AdmissionRecord {
	return adapter.AdmissionRecord{SandboxID: id, TemplateRevision: "base.rev-1", EnvdVersion: "0.8.0", Initialized: true}
}
