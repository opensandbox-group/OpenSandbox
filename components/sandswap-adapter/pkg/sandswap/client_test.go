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

package sandswap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func newClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := New(server.URL, "test-key", "", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return client, server
}

func TestExecuteParsesResponseAndSendsBothAuthCarriers(t *testing.T) {
	var gotAuth, gotCustom, gotBody bool
	client, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization") == "Bearer test-key"
		gotCustom = r.Header.Get("X-Sandswap-Api-Key") == "test-key"
		var req ExecuteRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotBody = req.SandfsID == "sandfs-1" && req.Code == "echo hi" && req.Language == "shell"
		_, _ = w.Write([]byte(`{"stdout":"hi\n","stderr":"","exit_code":0,"status":"done"}`))
	})
	resp, err := client.Execute(context.Background(), ExecuteRequest{SandfsID: "sandfs-1", Code: "echo hi", Language: "shell"})
	if err != nil || resp.Stdout != "hi\n" || resp.ExitCode != 0 {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	if !gotAuth || !gotCustom || !gotBody {
		t.Errorf("headers/body: auth=%v custom=%v body=%v", gotAuth, gotCustom, gotBody)
	}
}

func TestErrorShapeIsSurfaced(t *testing.T) {
	client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"no available sandbox, retry","error_code":"NO_AVAILABLE_SANDBOX","retry_after_ms":1000,"retryable":true}`))
	})
	_, err := client.ExecStatus(context.Background(), "sandfs-1", "bg-1")
	if err == nil || err.Status != 503 || err.Code != "NO_AVAILABLE_SANDBOX" || !err.Retryable || err.RetryAfterMS != 1000 {
		t.Fatalf("got %+v", err)
	}
	if err.Error() != "sandswap 503 NO_AVAILABLE_SANDBOX: no available sandbox, retry" {
		t.Errorf("message: %s", err.Error())
	}
}

func TestNotFoundAndPlainTextErrors(t *testing.T) {
	client, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/agent/exec/status" {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"sandfs not found"}`))
			return
		}
		w.WriteHeader(500)
		_, _ = w.Write([]byte("boom"))
	})
	_, err := client.ExecStatus(context.Background(), "sandfs-x", "bg-1")
	if err == nil || !err.IsNotFound() {
		t.Fatalf("404 must map to IsNotFound, got %+v", err)
	}
	_, err = client.Execute(context.Background(), ExecuteRequest{SandfsID: "sandfs-1", Code: "x"})
	if err == nil || err.Status != 500 || err.Message != "boom" {
		t.Fatalf("plain text body must become the message, got %+v", err)
	}
}

func TestExecuteRetriesOnlyNeverDispatchedClasses(t *testing.T) {
	// 1 attempt + 3 retries for never-dispatched classes; a single attempt otherwise.
	cases := map[string]int{"UNMOUNT_IN_PROGRESS": 4, "CONCURRENT_MOUNT": 4, "NO_AVAILABLE_SANDBOX": 4, "MOUNT_CONFLICT": 1, "OWNER_NODE_DOWN": 1, "NODE_UNAVAILABLE": 1}
	for code, wantCalls := range cases {
		var calls atomic.Int32
		client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(503)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "busy", "error_code": code, "retryable": true, "retry_after_ms": 1})
		})
		_, err := client.Execute(context.Background(), ExecuteRequest{SandfsID: "sandfs-1", Code: "x"})
		if err == nil {
			t.Fatalf("%s: expected failure", code)
		}
		if got := int(calls.Load()); got != wantCalls {
			t.Errorf("%s: %d calls, want %d (1 + retries only for never-dispatched classes)", code, got, wantCalls)
		}
	}
}

func TestIdempotentCallsRetryAnyRetryable503(t *testing.T) {
	var calls atomic.Int32
	client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"error":"unmount in progress, retry","error_code":"UNMOUNT_IN_PROGRESS","retryable":true,"retry_after_ms":1}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"done","exit_code":0}`))
	})
	resp, err := client.ExecStatus(context.Background(), "sandfs-1", "bg-1")
	if err != nil || resp.Status != "done" || calls.Load() != 3 {
		t.Fatalf("resp=%+v err=%v calls=%d", resp, err, calls.Load())
	}
}

func TestRedirectToOwnerGatewayKeepsApiKeyHeader(t *testing.T) {
	var forwarded string
	owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded = r.Header.Get("X-Sandswap-Api-Key")
		_, _ = w.Write([]byte(`{"status":"done","exit_code":0}`))
	}))
	defer owner.Close()
	client, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, owner.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	// The follow-up request carries both headers again: the client sets them
	// on every hop of a 307 through the default redirect policy.
	if _, err := client.ExecStatus(context.Background(), "sandfs-1", "bg-1"); err != nil {
		t.Fatal(err)
	}
	if forwarded != "test-key" {
		t.Fatalf("X-Sandswap-Api-Key must survive the redirect, got %q", forwarded)
	}
}

func TestUnreachableGatewayIsRetryable503(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()
	client, _ := New(url, "k", "", time.Second)
	_, err := client.ExecStatus(context.Background(), "sandfs-1", "bg-1")
	if err == nil || err.Status != http.StatusServiceUnavailable || !err.Retryable || err.Code != "NODE_UNAVAILABLE" {
		t.Fatalf("got %+v", err)
	}
}

func TestReadFileDecodesBase64AndPages(t *testing.T) {
	var gotOffset int64 = -1
	var gotLength *int64
	client, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req FileRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotOffset, gotLength = *req.Offset, req.Length
		_, _ = w.Write([]byte(`{"data_base64":"` + base64.StdEncoding.EncodeToString([]byte("\x00\x01binary")) + `","is_text":false,"size":7}`))
	})
	data, err := client.ReadFile(context.Background(), "sandfs-1", "a.bin", 4096, 0)
	if err != nil || string(data) != "\x00\x01binary" {
		t.Fatalf("data=%q err=%v", data, err)
	}
	if gotOffset != 4096 || gotLength != nil {
		t.Errorf("offset=%d length=%v", gotOffset, gotLength)
	}
}

func TestParseCursor(t *testing.T) {
	for raw, want := range map[string]int64{"": 0, "0": 0, "120": 120} {
		if got, _ := ParseCursor(raw); got != want {
			t.Errorf("%q: %d", raw, got)
		}
	}
	for _, bad := range []string{"-1", "x", "1.5"} {
		if _, err := ParseCursor(bad); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}
