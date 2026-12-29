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
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// A cold start must generate a different memory nonce even when its disk
// journal survives. Otherwise a rootfs-only restore could pass the VM probe.
func TestCanaryDistinguishesColdBootFromMemoryContinuity(t *testing.T) {
	journal := filepath.Join(t.TempDir(), "journal")
	s, err := newCanary(journal)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.advance(); err != nil {
		t.Fatal(err)
	}
	if err := s.advance(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRecorder()
	s.ServeHTTP(r, httptest.NewRequest("GET", "/", nil))
	var got observation
	if err := json.Unmarshal(r.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Counter != 2 || got.JournalCounter != 2 || len(got.Nonce) != 64 {
		t.Fatalf("missing consistent memory/disk evidence: %+v", got)
	}
	disk, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	if string(disk) != "2\n" {
		t.Fatalf("nonce must never be written to journal: %q", disk)
	}
	rebooted, err := newCanary(journal)
	if err != nil {
		t.Fatal(err)
	}
	if rebooted.nonce == got.Nonce {
		t.Fatal("cold boot reused memory-only nonce")
	}
	if rebooted.counter != 0 {
		t.Fatal("cold boot pretended to resume memory counter")
	}
}

// If journal sync fails, reporting an incremented counter would fabricate a
// consistent checkpoint point even though writable disk state did not commit.
func TestCanaryDoesNotAdvanceMemoryOnJournalFailure(t *testing.T) {
	s, err := newCanary(filepath.Join(t.TempDir(), "missing", "journal"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.advance(); err == nil {
		t.Fatal("missing journal directory accepted")
	}
	if s.counter != 0 {
		t.Fatal("memory advanced without durable journal")
	}
}
