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

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestReportDoesNotPassEmptyBlockedOrMockEvidence(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"empty", `{}`, "NOT_RUN"},
		{"blocked", `{"warm":{"status":"BLOCKED","kind":"live"}}`, "BLOCKED"},
		{"mock", `{"warm":{"status":"PASS","kind":"mock","references":["fixture.json"]}}`, "BLOCKED"},
		{"skip", `{"warm":{"status":"SKIP"}}`, "FAIL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "evidence.json")
			if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			if code := run([]string{"--evidence", path}, &stdout, &stderr); code != 1 {
				t.Fatalf("exit=%d, want 1: %s", code, stderr.String())
			}
			var report struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil || report.Status != tc.want {
				t.Fatalf("report=%s, want %s: %v", stdout.String(), tc.want, err)
			}
		})
	}
}

func TestReportRejectsUnknownOrMalformedInput(t *testing.T) {
	for _, body := range []string{`{"overall":"PASS"}`, `null`, `{`, `{} {}`} {
		path := filepath.Join(t.TempDir(), "evidence.json")
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if code := run([]string{"--evidence", path}, &stdout, &stderr); code != 2 || stdout.Len() != 0 {
			t.Fatalf("input=%q exit=%d stdout=%s stderr=%s", body, code, stdout.String(), stderr.String())
		}
	}
}

func TestReportRequiresExplicitEvidencePath(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(nil, &stdout, &stderr); code != 2 || stdout.Len() != 0 {
		t.Fatalf("missing input exit=%d stdout=%s", code, stdout.String())
	}
}
