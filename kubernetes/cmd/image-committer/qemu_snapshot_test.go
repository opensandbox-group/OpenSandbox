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
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const fakeNerdctlScript = `#!/bin/sh
case " $* " in
  *" ps "*)
    case "$*" in
      *"label=io.kubernetes.container.name=sidecar"*)
        echo "sidecar-id"
        ;;
      *"label=io.kubernetes.container.name=qemu"*)
        echo "qemu-id"
        ;;
    esac
    exit 0
    ;;
  *" unpause "*)
    case "$*" in
      *sidecar-id*)
        echo "injected unpause failure" >&2
        exit 1
        ;;
      *qemu-id*)
        echo "container qemu-id is not paused" >&2
        exit 1
        ;;
    esac
    exit 0
    ;;
  *" inspect "*)
    case "$*" in
      *sidecar-id*)
        if [ "$FAKE_SIDECAR_PAUSED" = "1" ]; then
          echo '[{"State":{"Paused":true,"Running":false}}]'
        else
          echo '[{"State":{"Paused":false,"Running":true}}]'
        fi
        ;;
      *qemu-id*)
        echo '[{"State":{"Paused":false,"Running":true}}]'
        ;;
      *)
        echo "unknown inspect arguments" >&2
        exit 1
        ;;
    esac
    exit 0
    ;;
esac
exit 0
`

func TestRecoverQEMUHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_RECOVER_QEMU_HELPER") != "1" {
		return
	}
	os.Args = []string{
		"image-committer",
		"recover-qemu",
		"pod-1",
		"default",
		"qemu",
		"/run/opensandbox/qemu/qmp.sock",
		"qemu",
		"sidecar",
	}
	main()
	os.Exit(0)
}

func TestRecoverQEMUExitsNonZeroWhenSidecarRemainsPaused(t *testing.T) {
	exitCode, output := runRecoverQEMUWithFakeNerdctl(t, true)
	if exitCode == 0 {
		t.Fatalf("expected non-zero exit when sidecar remains paused, got 0; output:\n%s", output)
	}
	if !strings.Contains(output, "sidecar") {
		t.Fatalf("expected sidecar recovery error in output, got:\n%s", output)
	}
}

func TestRecoverQEMUAcceptsAlreadyRunningSidecar(t *testing.T) {
	exitCode, output := runRecoverQEMUWithFakeNerdctl(t, false)
	if exitCode != 0 {
		t.Fatalf("expected zero exit for already-running sidecar, got %d; output:\n%s", exitCode, output)
	}
}

func runRecoverQEMUWithFakeNerdctl(t *testing.T, sidecarPaused bool) (int, string) {
	t.Helper()

	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	binDir := t.TempDir()
	scriptPath := filepath.Join(binDir, "nerdctl")
	if err := os.WriteFile(scriptPath, []byte(fakeNerdctlScript), 0755); err != nil {
		t.Fatalf("write fake nerdctl: %v", err)
	}

	pausedValue := "0"
	if sidecarPaused {
		pausedValue = "1"
	}
	cmd := exec.Command(binary, "-test.run=^TestRecoverQEMUHelperProcess$")
	cmd.Env = append(os.Environ(),
		"GO_WANT_RECOVER_QEMU_HELPER=1",
		"FAKE_SIDECAR_PAUSED="+pausedValue,
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
	)
	output, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(output)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), string(output)
	}
	t.Fatalf("run helper process: %v", err)
	return 0, string(output)
}
