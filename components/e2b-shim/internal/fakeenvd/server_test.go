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

package fakeenvd

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInitAndTokenChecks(t *testing.T) {
	s := New(Config{})
	for _, tt := range []struct {
		name, method, path, body, token string
		status                          int
	}{
		{"health before init", "GET", "/health", "", "", 204},
		{"open before init", "GET", "/metrics", "", "", 200},
		{"init without a token", "POST", "/init", "", "", 204},
		{"still open", "GET", "/metrics", "", "", 200},
		{"first token", "POST", "/init", `{"accessToken":"token-a","envVars":{"K":"v"}}`, "", 204},
		{"health stays open", "GET", "/health", "", "", 204},
		{"missing token", "GET", "/metrics", "", "", 401},
		{"wrong token", "GET", "/metrics", "", "token-b", 401},
		{"correct token", "GET", "/metrics", "", "token-a", 200},
		{"unknown route", "GET", "/unknown", "", "token-a", 404},
		{"same token again", "POST", "/init", `{"accessToken":"token-a"}`, "", 204},
		{"another token", "POST", "/init", `{"accessToken":"token-b"}`, "token-a", 401},
		{"clear token", "POST", "/init", `{}`, "token-a", 401},
		{"trailing JSON", "POST", "/init", `{} {}`, "", 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			r.Header.Set("X-Access-Token", tt.token)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != tt.status {
				t.Fatalf("status = %d, want %d", w.Code, tt.status)
			}
			if tt.path == "/init" && w.Header().Get("X-Envd-Version") != DefaultVersion {
				t.Fatal("version header missing")
			}
		})
	}
	if s.token != "token-a" || s.EnvVars()["K"] != "v" {
		t.Fatal("rejected or partial init changed the stored state")
	}
	if len(s.Requests()) != 14 {
		t.Fatalf("requests = %v", s.Requests())
	}
}

func TestDefaultUser(t *testing.T) {
	s := New(Config{})
	for _, tt := range []struct{ body, want string }{
		{`{}`, `{"user":"root","fallback":true}`},
		{`{"defaultUser":"user"}`, `{"user":"user","fallback":false}`},
		{`{}`, `{"user":"user","fallback":false}`},
	} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("POST", "/init", strings.NewReader(tt.body)))
		if got := w.Header().Get("X-Envd-Defaults"); got != tt.want {
			t.Fatalf("%s: defaults = %s, want %s", tt.body, got, tt.want)
		}
	}
}

func TestRestartAfterInit(t *testing.T) {
	s := New(Config{RestartAfterInit: true})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("POST", "/init", strings.NewReader(`{"accessToken":"token-a","envVars":{"K":"v"}}`)))
	if w.Code != 204 || s.EnvVars() != nil {
		t.Fatalf("status = %d, envVars = %v", w.Code, s.EnvVars())
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != 200 {
		t.Fatalf("status after restart = %d, want 200", w.Code)
	}
}
