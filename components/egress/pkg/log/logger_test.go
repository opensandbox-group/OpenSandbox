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

package log

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alibaba/opensandbox/internal/terminationlog"
)

// fatalChildEnv makes the re-executed test binary call Fatalf with the
// termination log pointed at the given path.
const fatalChildEnv = "EGRESS_LOG_TEST_FATAL_TERMINATION_LOG"

func TestMain(m *testing.M) {
	if path, ok := os.LookupEnv(fatalChildEnv); ok {
		terminationLogPath = path
		Fatalf("failed to load initial egress policy: %s", os.Getenv("EGRESS_LOG_TEST_FATAL_DETAIL"))
	}
	os.Exit(m.Run())
}

// runFatalChild re-executes the test binary so Fatalf's os.Exit does not
// terminate the test process, and returns the child's exit code.
func runFatalChild(t *testing.T, path, detail string) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), fatalChildEnv+"="+path, "EGRESS_LOG_TEST_FATAL_DETAIL="+detail)
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected the child to exit non-zero, got %v", err)
	}
	return exitErr.ExitCode()
}

func emptyTerminationLog(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "termination-log")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFatalf_WritesTerminationLog(t *testing.T) {
	path := emptyTerminationLog(t)
	if code := runFatalChild(t, path, "open /etc/egress/policy.json: no such file"); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "failed to load initial egress policy: open /etc/egress/policy.json: no such file"
	if string(got) != want {
		t.Errorf("termination log = %q, want %q", got, want)
	}
}

func TestFatalf_TruncatesTerminationLog(t *testing.T) {
	path := emptyTerminationLog(t)
	if code := runFatalChild(t, path, strings.Repeat("x", 2*terminationlog.MaxBytes)); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != terminationlog.MaxBytes {
		t.Errorf("termination log length = %d, want %d", len(got), terminationlog.MaxBytes)
	}
	if !strings.HasPrefix(string(got), "failed to load initial egress policy: ") {
		t.Errorf("truncation must keep the start of the message, got %.60q", got)
	}
}

func TestFatalf_MissingTerminationLogStillExits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")
	if code := runFatalChild(t, path, "boom"); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("Fatalf must not create a missing termination log, stat err = %v", err)
	}
}
