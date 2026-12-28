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

package envdinit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/alibaba/opensandbox/e2b-shim/internal/fakeenvd"
	"github.com/alibaba/opensandbox/e2b-shim/internal/fakenative"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/adapter"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/config"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/envdinit"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/native"
)

// admission records which sandboxes are open and checks envd before opening.
type admission struct {
	mu    sync.Mutex
	open  map[string]bool
	ready func(sandboxID string) bool
}

func (a *admission) Open(_ context.Context, rec adapter.AdmissionRecord) error {
	if !a.ready(rec.SandboxID) {
		return errors.New("opened before envd required the token")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.open[rec.SandboxID] = true
	return nil
}

func (a *admission) Close(_ context.Context, sandboxID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.open, sandboxID)
	return nil
}

func probe(envd http.Handler, token string) int {
	r := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	r.Header.Set("X-Access-Token", token)
	w := httptest.NewRecorder()
	envd.ServeHTTP(w, r)
	return w.Code
}

// TestAdapterCreate runs the merged create handler and native client with the
// real initializer against local native and envd servers.
func TestAdapterCreate(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  fakeenvd.Config
		want int
	}{
		{"initialized", fakeenvd.Config{}, http.StatusCreated},
		{"lost init reply", fakeenvd.Config{DropInitResponse: true}, http.StatusServiceUnavailable},
		{"wrong version", fakeenvd.Config{Version: "0.7.9"}, http.StatusServiceUnavailable},
		{"default user ignored", fakeenvd.Config{IgnoreDefaultUser: true}, http.StatusServiceUnavailable},
		{"restart drops the token", fakeenvd.Config{RestartAfterInit: true}, http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backend := fakenative.New(fakenative.Config{
				APIKey: "test-native-key", BasePath: "/v1",
				DefaultTemplates: []fakenative.TemplateSpec{{ID: "native-base", Ready: true, InitialState: native.StateRunning}},
			})
			nativeSrv := httptest.NewServer(backend.Handler())
			defer nativeSrv.Close()
			envds := map[string]*fakeenvd.Server{"sbx-1": fakeenvd.New(tt.cfg), "sbx-2": fakeenvd.New(tt.cfg)}
			for id, envd := range envds {
				srv := httptest.NewServer(envd)
				defer srv.Close()
				backend.SetEndpoint(id, adapter.EnvdPort, native.Endpoint{URL: strings.TrimPrefix(srv.URL, "http://")})
			}

			env := map[string]string{
				"E2B_SHIM_NATIVE_API_URL": nativeSrv.URL + "/v1", "E2B_SHIM_ADAPTER_ID": "e6-test",
				"E2B_SHIM_HMAC_KEY_VERSION": "v1", "E2B_SHIM_TIMEOUT_MAX_SECONDS": "3600",
				"E2B_SHIM_ADAPTER_API_KEY": "test-adapter-key", "E2B_SHIM_NATIVE_API_KEY": "test-native-key", "E2B_SHIM_HMAC_KEY": "test-hmac-key",
				"E2B_SHIM_TEMPLATES": `[{"template_id":"base","native_template_id":"native-base","revision":"base.rev-1","expected_envd_version":"0.8.0","default_user":"user"}]`,
			}
			cfg, err := config.Load(config.Source{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }})
			if err != nil {
				t.Fatal(err)
			}
			client, err := native.NewClient(native.ClientConfig{BaseURL: cfg.NativeAPIURL, APIKey: cfg.NativeAPIKey})
			if err != nil {
				t.Fatal(err)
			}
			adm := &admission{open: map[string]bool{}, ready: func(id string) bool { return probe(envds[id], "") == http.StatusUnauthorized }}
			var logs bytes.Buffer
			handler, err := adapter.New(adapter.Options{
				Config: cfg, Native: client, Initializer: envdinit.New(nil), Admission: adm,
				Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
			})
			if err != nil {
				t.Fatal(err)
			}

			tokens := map[string]string{}
			for _, id := range []string{"sbx-1", "sbx-2"} {
				r := httptest.NewRequest(http.MethodPost, cfg.CompatPrefix+"/v2/sandboxes", strings.NewReader(`{"templateID":"base","envVars":{"NAME":"test-value"}}`))
				r.Header.Set("X-API-KEY", "test-adapter-key")
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != tt.want {
					t.Fatalf("%s: status = %d, want %d: %s", id, w.Code, tt.want, w.Body)
				}
				if tt.want != http.StatusCreated {
					if !strings.Contains(w.Body.String(), `"envd_init_failed"`) || strings.Contains(w.Body.String(), "envdAccessToken") {
						t.Fatalf("%s: body = %s", id, w.Body)
					}
					continue
				}
				var created struct{ SandboxID, EnvdAccessToken, EnvdVersion string }
				if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
					t.Fatal(err)
				}
				if created.SandboxID != id || created.EnvdVersion != "0.8.0" || envds[id].EnvVars()["NAME"] != "test-value" {
					t.Fatalf("%s: created = %+v, envVars = %v", id, created, envds[id].EnvVars())
				}
				tokens[id] = created.EnvdAccessToken
			}

			stats := backend.Stats()
			if tt.want != http.StatusCreated {
				if stats.Create != 2 || stats.Delete != 2 || stats.ActiveSandboxes != 0 || len(adm.open) != 0 {
					t.Fatalf("native = %+v, open = %v", stats, adm.open)
				}
				return
			}
			if stats.Create != 2 || stats.Delete != 0 || stats.ActiveSandboxes != 2 || len(adm.open) != 2 {
				t.Fatalf("native = %+v, open = %v", stats, adm.open)
			}
			if probe(envds["sbx-1"], tokens["sbx-1"]) != 200 || probe(envds["sbx-2"], tokens["sbx-2"]) != 200 {
				t.Fatal("envd rejected its own token")
			}
			if probe(envds["sbx-1"], tokens["sbx-2"]) != 401 || probe(envds["sbx-2"], tokens["sbx-1"]) != 401 {
				t.Fatal("envd accepted the other sandbox's token")
			}
			for _, secret := range []string{tokens["sbx-1"], tokens["sbx-2"], "test-value", "test-native-key"} {
				if strings.Contains(logs.String(), secret) {
					t.Fatal("log contains a private value")
				}
			}
		})
	}
}
