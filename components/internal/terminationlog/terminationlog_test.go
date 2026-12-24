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

package terminationlog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// emptyFile mimics the kubelet-provided termination log: it exists and is empty.
func emptyFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "termination-log")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWrite_ReplacesContent(t *testing.T) {
	path := emptyFile(t)
	if err := Write(path, "a much longer stale message"); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, "fatal: boom"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "fatal: boom" {
		t.Errorf("content = %q, want %q", got, "fatal: boom")
	}
}

func TestWrite_TruncatesToMaxBytes(t *testing.T) {
	path := emptyFile(t)
	if err := Write(path, strings.Repeat("x", MaxBytes+100)); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); len(got) != MaxBytes {
		t.Errorf("len = %d, want %d", len(got), MaxBytes)
	}
}

func TestWrite_TruncationKeepsUTF8Valid(t *testing.T) {
	path := emptyFile(t)
	// "é" is two bytes, so a byte cut at MaxBytes would split the last rune.
	if err := Write(path, "x"+strings.Repeat("é", MaxBytes)); err != nil {
		t.Fatal(err)
	}
	got := readFile(t, path)
	if len(got) > MaxBytes {
		t.Errorf("len = %d, want <= %d", len(got), MaxBytes)
	}
	if !utf8.ValidString(got) {
		t.Error("truncated message is not valid UTF-8")
	}
}

func TestWrite_MissingPathIsNotCreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")
	if err := Write(path, "fatal"); err == nil {
		t.Error("expected an error for a missing path")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("Write must not create the file, stat err = %v", err)
	}
}

func TestWrite_UnwritablePathReturnsError(t *testing.T) {
	// A directory can never be opened for writing, even as root.
	if err := Write(t.TempDir(), "fatal"); err == nil {
		t.Error("expected an error for an unwritable path")
	}
}

func TestWrite_EmptyPathIsNoop(t *testing.T) {
	if err := Write("", "fatal"); err != nil {
		t.Errorf("empty path: %v", err)
	}
	if err := WriteIfEmpty("", "fatal"); err != nil {
		t.Errorf("empty path: %v", err)
	}
}

func TestWriteIfEmpty_PreservesExistingMessage(t *testing.T) {
	path := emptyFile(t)
	if err := os.WriteFile(path, []byte("worker: failed to load policy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteIfEmpty(path, "supervisor: crashloop budget exceeded"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "worker: failed to load policy" {
		t.Errorf("content = %q, want worker message preserved", got)
	}
}

func TestWriteIfEmpty_WritesWhenEmpty(t *testing.T) {
	path := emptyFile(t)
	if err := WriteIfEmpty(path, "supervisor: crashloop budget exceeded"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "supervisor: crashloop budget exceeded" {
		t.Errorf("content = %q", got)
	}
}

func TestWriteIfEmpty_MissingPathIsNotCreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")
	if err := WriteIfEmpty(path, "fatal"); err == nil {
		t.Error("expected an error for a missing path")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("WriteIfEmpty must not create the file, stat err = %v", err)
	}
}

func TestClear_EmptiesExistingAndNeverCreates(t *testing.T) {
	path := emptyFile(t)
	if err := os.WriteFile(path, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Clear(path); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "" {
		t.Errorf("content = %q, want empty", got)
	}
	missing := filepath.Join(t.TempDir(), "termination-log")
	_ = Clear(missing)
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("Clear must not create the file, stat err = %v", err)
	}
	if err := Clear(""); err != nil {
		t.Errorf("empty path: %v", err)
	}
}
