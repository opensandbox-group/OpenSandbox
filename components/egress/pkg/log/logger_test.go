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
	"unicode/utf8"

	slogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/stretchr/testify/require"
)

const fatalfChildModeEnv = "EGRESS_LOG_TEST_CHILD_MODE"

func runFatalfChild(t *testing.T, mode, termLogPath string) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestFatalfSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		fatalfChildModeEnv+"="+mode,
		EnvTerminationLog+"="+termLogPath,
	)
	err := cmd.Run()
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("unexpected exec error: %v", err)
	}
	return exitErr.ExitCode()
}

func TestFatalfSubprocessHelper(t *testing.T) {
	switch os.Getenv(fatalfChildModeEnv) {
	case "":
		return
	case "normal":
		Fatalf("failed to load initial egress policy: %s", "invalid CIDR")
	case "oversized":
		Fatalf("policy error: %s", strings.Repeat("中x", 3000))
	case "literal-percent":
		Fatalf("drop rate 100% invalid")
	}
}

func TestFatalf_WritesTerminationLogBeforeExit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")
	if err := os.WriteFile(path, []byte(strings.Repeat("stale-", 50)), 0o644); err != nil {
		t.Fatal(err)
	}

	code := runFatalfChild(t, "normal", path)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "failed to load initial egress policy: invalid CIDR" {
		t.Fatalf("termination log = %q", string(got))
	}
}

func TestFatalf_TruncatesOver4096Bytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")
	code := runFatalfChild(t, "oversized", path)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > slogger.MaxTerminationLogBytes {
		t.Fatalf("len = %d, want <= %d", len(got), slogger.MaxTerminationLogBytes)
	}
	if !utf8.Valid(got) {
		t.Fatal("truncated termination log is not valid UTF-8")
	}
	if !strings.HasPrefix(string(got), "policy error: 中x") || !strings.HasSuffix(string(got), "...") {
		t.Fatalf("unexpected truncated content: head=%q tail=%q", string(got[:20]), string(got[len(got)-10:]))
	}
}

func TestFatalf_PreservesLiteralPercentAndHandlesUnwritablePaths(t *testing.T) {
	dir := t.TempDir()

	percentPath := filepath.Join(dir, "percent")
	if code := runFatalfChild(t, "literal-percent", percentPath); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	got, err := os.ReadFile(percentPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "drop rate 100% invalid" {
		t.Fatalf("got %q", string(got))
	}

	// Missing parent dir, directory path, and empty disabled path all exit 1 cleanly.
	for _, p := range []string{
		filepath.Join(dir, "missing-dir", "termination-log"),
		dir,
		"",
	} {
		if code := runFatalfChild(t, "normal", p); code != 1 {
			t.Fatalf("path=%q: exit code = %d, want 1", p, code)
		}
	}
}

func TestConfigFatalf_Exits78AndWritesMarkerAndTerminationLog(t *testing.T) {
	if os.Getenv("TEST_CONFIG_FATALF_HELPER") == "1" {
		failureMarkerFile = os.Getenv("TEST_MARKER_FILE")
		PurgeStaleFailureMarker()
		if os.Getenv("TEST_CONFIG_FATALF_PERCENT") == "1" {
			ConfigFatalf("invalid proxy URL %s", "http://proxy.example/%2Fpath")
			return
		}
		ConfigFatalf("failed to load initial egress policy: %s", "invalid target")
		return
	}

	dir := t.TempDir()
	markerPath := filepath.Join(dir, "state", "egress.failed")
	termPath := filepath.Join(dir, "termination-log")
	require.NoError(t, os.MkdirAll(filepath.Dir(markerPath), 0o755))
	require.NoError(t, os.WriteFile(markerPath, []byte("stale error\n"), 0o644))

	cmd := exec.Command(os.Args[0], "-test.run=^TestConfigFatalf_Exits78AndWritesMarkerAndTerminationLog$")
	cmd.Env = append(
		os.Environ(),
		"TEST_CONFIG_FATALF_HELPER=1",
		"TEST_MARKER_FILE="+markerPath,
		EnvTerminationLog+"="+termPath,
	)
	_, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.Equal(t, ExitCodeConfig, exitErr.ExitCode())

	data, readErr := os.ReadFile(markerPath)
	require.NoError(t, readErr)
	require.Equal(t, "failed to load initial egress policy: invalid target", strings.TrimSpace(string(data)))

	termData, readErr := os.ReadFile(termPath)
	require.NoError(t, readErr)
	require.Equal(t, "failed to load initial egress policy: invalid target", string(termData))

	cmdLiteral := exec.Command(os.Args[0], "-test.run=^TestConfigFatalf_Exits78AndWritesMarkerAndTerminationLog$")
	cmdLiteral.Env = append(
		os.Environ(),
		"TEST_CONFIG_FATALF_HELPER=1",
		"TEST_CONFIG_FATALF_PERCENT=1",
		"TEST_MARKER_FILE="+markerPath,
		EnvTerminationLog+"=",
	)
	_, err = cmdLiteral.CombinedOutput()
	require.ErrorAs(t, err, &exitErr)
	require.Equal(t, ExitCodeConfig, exitErr.ExitCode())

	data, readErr = os.ReadFile(markerPath)
	require.NoError(t, readErr)
	require.Equal(t, "invalid proxy URL http://proxy.example/%2Fpath", strings.TrimSpace(string(data)))
}

func TestPurgeStaleFailureMarker_RemovesExistingAndIgnoresMissing(t *testing.T) {
	prev := failureMarkerFile
	failureMarkerFile = filepath.Join(t.TempDir(), "state", "egress.failed")
	t.Cleanup(func() { failureMarkerFile = prev })

	WriteFailureMarker("previous failure")
	_, err := os.Stat(failureMarkerFile)
	require.NoError(t, err)

	PurgeStaleFailureMarker()
	_, err = os.Stat(failureMarkerFile)
	require.True(t, os.IsNotExist(err))

	// Second purge on missing marker is a no-op.
	PurgeStaleFailureMarker()
}
