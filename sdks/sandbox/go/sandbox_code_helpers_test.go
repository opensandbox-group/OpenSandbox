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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSandboxCodeContextHelpers(t *testing.T) {
	want := CodeContext{ID: "ctx-1", Language: "python"}
	var gotGet, gotDeleteByLanguage, gotInterrupt bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /code/contexts/ctx-1":
			gotGet = true
			fmt.Fprint(w, `{"id":"ctx-1","language":"python"}`)
		case "DELETE /code/contexts":
			if r.URL.Query().Get("language") != "python" {
				t.Errorf("language = %q, want python", r.URL.Query().Get("language"))
			}
			gotDeleteByLanguage = true
			w.WriteHeader(http.StatusNoContent)
		case "DELETE /code":
			if r.URL.Query().Get("id") != "exec-1" {
				t.Errorf("execution ID = %q, want exec-1", r.URL.Query().Get("id"))
			}
			gotInterrupt = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := &Sandbox{execd: NewExecdClient(srv.URL, "")}
	ctx := context.Background()

	got, err := s.GetContext(ctx, "ctx-1")
	if err != nil || got == nil || *got != want {
		t.Fatalf("GetContext = %#v, %v; want %#v", got, err, want)
	}
	if err := s.DeleteContextsByLanguage(ctx, "python"); err != nil {
		t.Fatalf("DeleteContextsByLanguage: %v", err)
	}
	if err := s.InterruptCode(ctx, "exec-1"); err != nil {
		t.Fatalf("InterruptCode: %v", err)
	}
	if !gotGet || !gotDeleteByLanguage || !gotInterrupt {
		t.Fatalf("requests reached: get=%v deleteByLanguage=%v interrupt=%v", gotGet, gotDeleteByLanguage, gotInterrupt)
	}
}

func TestSandboxCodeContextHelpersWithoutExecd(t *testing.T) {
	s := &Sandbox{}
	ctx := context.Background()

	if got, err := s.GetContext(ctx, "ctx-1"); err == nil || got != nil || !strings.Contains(err.Error(), "execd client not initialized") {
		t.Fatalf("GetContext without execd = %#v, %v", got, err)
	}
	if err := s.DeleteContextsByLanguage(ctx, "python"); err == nil || !strings.Contains(err.Error(), "execd client not initialized") {
		t.Fatalf("DeleteContextsByLanguage without execd = %v", err)
	}
	if err := s.InterruptCode(ctx, "exec-1"); err == nil || !strings.Contains(err.Error(), "execd client not initialized") {
		t.Fatalf("InterruptCode without execd = %v", err)
	}
}

func TestSandboxCodeContextHelpersPropagateErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"code":"CONTEXT_NOT_FOUND","message":"no such context"}`)
	}))
	defer srv.Close()

	s := &Sandbox{execd: NewExecdClient(srv.URL, "")}
	ctx := context.Background()

	check := func(name string, err error) {
		t.Helper()
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("%s: error = %v, want *APIError", name, err)
		}
		if apiErr.StatusCode != http.StatusNotFound || apiErr.Response.Code != "CONTEXT_NOT_FOUND" {
			t.Fatalf("%s: APIError = %#v", name, apiErr)
		}
	}

	if got, err := s.GetContext(ctx, "ctx-missing"); got != nil || err == nil {
		t.Fatalf("GetContext = %#v, %v; want nil, error", got, err)
	} else {
		check("GetContext", err)
	}
	check("DeleteContextsByLanguage", s.DeleteContextsByLanguage(ctx, "python"))
	check("InterruptCode", s.InterruptCode(ctx, "exec-missing"))
}

func TestSandboxCodeContextHelpersViaCreateSandbox(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/sandboxes":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":"sbx-pub","status":{"state":"Running"}}`)
		case "GET /v1/sandboxes/sbx-pub":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"sbx-pub","status":{"state":"Running"}}`)
		case "DELETE /v1/sandboxes/sbx-pub":
			w.WriteHeader(http.StatusNoContent)
		case "GET /v1/sandboxes/sbx-pub/endpoints/44772":
			fmt.Fprintf(w, `{"endpoint":%q}`, strings.TrimPrefix(srv.URL, "http://"))
		case "GET /code/contexts/ctx-pub":
			fmt.Fprint(w, `{"id":"ctx-pub","language":"python"}`)
		case "DELETE /code/contexts":
			if r.URL.Query().Get("language") != "python" {
				t.Errorf("language = %q, want python", r.URL.Query().Get("language"))
			}
			w.WriteHeader(http.StatusNoContent)
		case "DELETE /code":
			if r.URL.Query().Get("id") != "ctx-pub" {
				t.Errorf("execution ID = %q, want ctx-pub", r.URL.Query().Get("id"))
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sb, err := CreateSandbox(context.Background(), ConnectionConfig{Domain: srv.URL, Protocol: "http", APIKey: "test-key", DisableMetrics: true}, SandboxCreateOptions{
		Image:           "ubuntu:22.04",
		SkipHealthCheck: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	got, err := sb.GetContext(ctx, "ctx-pub")
	if err != nil || got == nil || got.ID != "ctx-pub" {
		t.Fatalf("GetContext = %#v, %v", got, err)
	}
	if err := sb.InterruptCode(ctx, "ctx-pub"); err != nil {
		t.Fatalf("InterruptCode: %v", err)
	}
	if err := sb.DeleteContextsByLanguage(ctx, "python"); err != nil {
		t.Fatalf("DeleteContextsByLanguage: %v", err)
	}
}
