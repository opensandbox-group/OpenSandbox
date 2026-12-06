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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestIsolatedDiffAndCommit_SessionAndSandboxMethods(t *testing.T) {
	var sawDiffPath string
	var sawDiffAccept string
	var sawCommitBody IsolatedCommitRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/isolated/session":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"session_id":"sess-42","created_at":"2026-06-01T00:00:00Z"}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v1/isolated/session/sess-42/diff":
			sawDiffPath = r.URL.Query().Get("path")
			sawDiffAccept = r.Header.Get("Accept")
			if sawDiffPath == "/too-big" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = w.Write([]byte(`{"code":"PAYLOAD_TOO_LARGE","message":"exceeds diff_max_bytes"}`))
				return
			}
			w.Header().Set("Content-Type", "application/gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("gzip-tar-bytes"))

		case r.Method == http.MethodPost && r.URL.Path == "/v1/isolated/session/sess-42/commit":
			if err := json.NewDecoder(r.Body).Decode(&sawCommitBody); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(sawCommitBody.Paths) > 0 && sawCommitBody.Paths[0] == "/busy" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"code":"SESSION_BUSY","message":"background run active"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"committed_paths":["/workspace"],"files_written":3,"entries_deleted":1,"upper_reset":true}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sbx := &Sandbox{
		id:    "sbx-1",
		execd: NewExecdClient(srv.URL, "token-xyz"),
	}

	ctx := context.Background()
	sess, err := sbx.IsolationCreate(ctx, CreateIsolatedSessionRequest{
		Workspace: &IsolatedWorkspaceSpec{Path: "/workspace", Mode: "overlay"},
	})
	if err != nil {
		t.Fatalf("IsolationCreate: %v", err)
	}

	rc, err := sess.Diff(ctx, IsolatedDiffOptions{Path: "/workspace"})
	if err != nil {
		t.Fatalf("sess.Diff: %v", err)
	}
	body, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read diff body: %v", err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("close diff body: %v", err)
	}
	if string(body) != "gzip-tar-bytes" {
		t.Fatalf("diff body = %q, want %q", string(body), "gzip-tar-bytes")
	}
	if sawDiffPath != "/workspace" {
		t.Fatalf("diff query path = %q, want /workspace", sawDiffPath)
	}
	if sawDiffAccept != "application/gzip" {
		t.Fatalf("diff Accept = %q, want application/gzip", sawDiffAccept)
	}

	commitRes, err := sess.Commit(ctx, IsolatedCommitRequest{
		Paths:           []string{"/workspace"},
		ResetUpperAfter: true,
	})
	if err != nil {
		t.Fatalf("sess.Commit: %v", err)
	}
	if !reflect.DeepEqual(commitRes.CommittedPaths, []string{"/workspace"}) {
		t.Fatalf("CommittedPaths = %v, want [/workspace]", commitRes.CommittedPaths)
	}
	if commitRes.FilesWritten != 3 || commitRes.EntriesDeleted != 1 || !commitRes.UpperReset {
		t.Fatalf("unexpected commit result: %+v", commitRes)
	}
	if !sawCommitBody.ResetUpperAfter {
		t.Fatalf("expected ResetUpperAfter=true in wire body")
	}

	// 413 error mapping on IsolationDiff.
	_, err = sbx.IsolationDiff(ctx, "sess-42", IsolatedDiffOptions{Path: "/too-big"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 APIError, got %v", err)
	}

	// 409 error mapping on IsolationCommit.
	_, err = sbx.IsolationCommit(ctx, "sess-42", IsolatedCommitRequest{Paths: []string{"/busy"}})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 APIError, got %v", err)
	}

	// Empty sessionID validation.
	_, err = sbx.IsolationDiff(ctx, "")
	var argErr *InvalidArgumentError
	if !errors.As(err, &argErr) {
		t.Fatalf("expected InvalidArgumentError on empty diff sessionID, got %v", err)
	}
	_, err = sbx.IsolationCommit(ctx, "", IsolatedCommitRequest{})
	if !errors.As(err, &argErr) {
		t.Fatalf("expected InvalidArgumentError on empty commit sessionID, got %v", err)
	}
}
