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

package logger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFormatMessage(t *testing.T) {
	if got := FormatMessage("policy %s failed: %d", "default", 42); got != "policy default failed: 42" {
		t.Fatalf("got %q", got)
	}
	if got := FormatMessage("100% packet drop"); got != "100% packet drop" {
		t.Fatalf("literal percent mangled: got %q", got)
	}
	if got := FormatMessage("", "raw error"); got != "raw error" {
		t.Fatalf("empty template single string: got %q", got)
	}
	if got := FormatMessage("", "a", 1); got != "a1" {
		t.Fatalf("empty template multi args: got %q", got)
	}
}

func TestWriteTerminationLog_NormalAndOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")

	WriteTerminationLog(path, "first longer fatal error message\n")
	if got := ReadTerminationLog(path); got != "first longer fatal error message" {
		t.Fatalf("first read = %q", got)
	}

	WriteTerminationLog(path, "short error")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "short error" {
		t.Fatalf("overwrite did not truncate old bytes: %q", string(raw))
	}
}

func TestWriteTerminationLog_TruncatesOver4096BytesAndPreservesUTF8(t *testing.T) {
	dir := t.TempDir()

	// Exact 4096 bytes should not be truncated.
	exactPath := filepath.Join(dir, "exact")
	exact := strings.Repeat("a", MaxTerminationLogBytes)
	WriteTerminationLog(exactPath, exact)
	gotExact, err := os.ReadFile(exactPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotExact) != exact {
		t.Fatalf("exact 4096-byte message modified: len=%d", len(gotExact))
	}

	// Over 4096 ASCII bytes caps to 4096 with "...".
	asciiPath := filepath.Join(dir, "ascii")
	WriteTerminationLog(asciiPath, strings.Repeat("x", 5000))
	gotASCII, err := os.ReadFile(asciiPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotASCII) != MaxTerminationLogBytes {
		t.Fatalf("len(gotASCII) = %d, want %d", len(gotASCII), MaxTerminationLogBytes)
	}
	if !strings.HasSuffix(string(gotASCII), "...") {
		t.Fatalf("expected ellipsis suffix, got tail %q", string(gotASCII[len(gotASCII)-10:]))
	}

	// Multi-byte UTF-8 runes straddling every alignment offset near 4093 bytes.
	for _, pad := range []int{0, 1, 2, 3} {
		utf8Path := filepath.Join(dir, "utf8")
		msg := strings.Repeat("a", pad) + strings.Repeat("中🔥", 1000)
		WriteTerminationLog(utf8Path, msg)
		got, err := os.ReadFile(utf8Path)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) > MaxTerminationLogBytes {
			t.Fatalf("pad=%d: len=%d exceeds %d", pad, len(got), MaxTerminationLogBytes)
		}
		if !utf8.Valid(got) {
			t.Fatalf("pad=%d: truncated output is invalid UTF-8", pad)
		}
		if !strings.HasSuffix(string(got), "...") {
			t.Fatalf("pad=%d: missing ellipsis suffix", pad)
		}
	}
}

func TestWriteTerminationLog_MissingOrUnwritableIsNoop(t *testing.T) {
	dir := t.TempDir()

	// Empty path disabled.
	WriteTerminationLog("", "ignored")

	// Missing parent directory: must not create directories or panic.
	missing := filepath.Join(dir, "no-such-dir", "termination-log")
	WriteTerminationLog(missing, "fatal error")
	if _, err := os.Stat(filepath.Dir(missing)); !os.IsNotExist(err) {
		t.Fatalf("expected missing parent dir to remain absent, stat err=%v", err)
	}

	// Target path is a directory (fails even as root with EISDIR).
	WriteTerminationLog(dir, "fatal error")

	// Whitespace-only message does not write empty noise.
	emptyMsgPath := filepath.Join(dir, "whitespace")
	WriteTerminationLog(emptyMsgPath, "   \n")
	if _, err := os.Stat(emptyMsgPath); !os.IsNotExist(err) {
		t.Fatalf("whitespace-only message should not create file, err=%v", err)
	}

	// Read-only file when running unprivileged.
	if os.Geteuid() != 0 {
		ro := filepath.Join(dir, "readonly")
		if err := os.WriteFile(ro, []byte("original"), 0o400); err != nil {
			t.Fatal(err)
		}
		WriteTerminationLog(ro, "overwritten")
		got, err := os.ReadFile(ro)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "original" {
			t.Fatalf("read-only file changed: %q", string(got))
		}
	}
}

func TestClearTerminationLog(t *testing.T) {
	dir := t.TempDir()

	// Non-existent path must not be created.
	absent := filepath.Join(dir, "absent")
	ClearTerminationLog(absent)
	if _, err := os.Stat(absent); !os.IsNotExist(err) {
		t.Fatalf("ClearTerminationLog created absent file: err=%v", err)
	}

	// Existing file is truncated to 0 bytes.
	existing := filepath.Join(dir, "existing")
	if err := os.WriteFile(existing, []byte("stale fatal error"), 0o644); err != nil {
		t.Fatal(err)
	}
	ClearTerminationLog(existing)
	if got := ReadTerminationLog(existing); got != "" {
		t.Fatalf("expected empty file after clear, got %q", got)
	}
}
