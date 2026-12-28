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
	"slices"
	"strings"
	"testing"
)

const (
	inspectRunning = `[{"State":{"Status":"running","Running":true,"Paused":false}}]`
	inspectPaused  = `[{"State":{"Status":"paused","Running":true,"Paused":true}}]`
	inspectExited  = `[{"State":{"Status":"exited","Running":false,"Paused":false}}]`
)

func TestRecoverQEMUContainerUnpauseFailures(t *testing.T) {
	tests := []struct {
		name              string
		sidecarUnpauseErr bool
		sidecarInspect    string
		inspectErr        error
		wantErr           bool
	}{
		{
			name:              "sidecar remains paused",
			sidecarUnpauseErr: true,
			sidecarInspect:    inspectPaused,
			wantErr:           true,
		},
		{
			name:              "sidecar exited unpaused",
			sidecarUnpauseErr: true,
			sidecarInspect:    inspectExited,
			wantErr:           true,
		},
		{
			name:              "sidecar already running",
			sidecarUnpauseErr: true,
			sidecarInspect:    inspectRunning,
			wantErr:           false,
		},
		{
			name:              "sidecar inspect output has trailing warning",
			sidecarUnpauseErr: true,
			sidecarInspect:    "WARNING: nerdctl notice\n" + inspectRunning + "\nWARNING: trailing notice\n",
			wantErr:           false,
		},
		{
			name:              "sidecar inspect returns multiple containers",
			sidecarUnpauseErr: true,
			sidecarInspect:    `[{"State":{"Status":"running","Running":true,"Paused":false}},{"State":{"Status":"running","Running":true,"Paused":false}}]`,
			wantErr:           true,
		},
		{
			name:              "sidecar state inspection fails",
			sidecarUnpauseErr: true,
			inspectErr:        errors.New("inspect failed"),
			wantErr:           true,
		},
		{
			name:              "sidecar unpaused",
			sidecarUnpauseErr: false,
			wantErr:           false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installFakeNerdctl(t, tt.sidecarUnpauseErr, tt.sidecarInspect, tt.inspectErr)
			t.Setenv("SOURCE_POD_UID", "")

			err := recoverQEMU([]string{"pod-1", "default", "qemu", "/run/qemu/qmp.sock", "qemu", "sidecar"})
			if (err != nil) != tt.wantErr {
				t.Fatalf("recoverQEMU() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func installFakeNerdctl(t *testing.T, sidecarUnpauseErr bool, sidecarInspect string, inspectErr error) {
	t.Helper()
	original := commandCombinedOutput
	t.Cleanup(func() { commandCombinedOutput = original })

	commandCombinedOutput = func(name string, args ...string) ([]byte, error) {
		if name != "nerdctl" {
			t.Fatalf("unexpected command %q", name)
		}
		switch {
		case slices.Contains(args, "ps"):
			for _, arg := range args {
				if containerName, ok := strings.CutPrefix(arg, "label=io.kubernetes.container.name="); ok {
					return []byte(containerName + "-id\n"), nil
				}
			}
			t.Fatalf("nerdctl ps missing container name filter: %v", args)
		case slices.Contains(args, "unpause"):
			containerID := args[len(args)-1]
			if containerID == "qemu-id" || (containerID == "sidecar-id" && sidecarUnpauseErr) {
				return []byte("container " + containerID + " is not paused"), errors.New("exit status 1")
			}
			return []byte(containerID + "\n"), nil
		case slices.Contains(args, "inspect"):
			if !slices.Contains(args, "--type=container") {
				t.Fatalf("nerdctl inspect missing --type=container: %v", args)
			}
			containerID := args[len(args)-1]
			if containerID == "qemu-id" {
				return []byte(inspectRunning), nil
			}
			if containerID != "sidecar-id" {
				t.Fatalf("unexpected inspect for %q: %v", containerID, args)
			}
			if inspectErr != nil {
				return []byte(inspectErr.Error()), inspectErr
			}
			return []byte(sidecarInspect), nil
		case slices.Contains(args, "cp"), slices.Contains(args, "exec"):
			return nil, nil
		default:
			t.Fatalf("unexpected nerdctl args: %v", args)
		}
		return nil, nil
	}
}

func TestRecoverQEMUHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_RECOVER_QEMU_HELPER") != "1" {
		return
	}
	t.Setenv("SOURCE_POD_UID", "")
	sidecarInspect := inspectRunning
	if os.Getenv("RECOVER_QEMU_HELPER_CASE") == "paused" {
		sidecarInspect = inspectPaused
	}
	installFakeNerdctl(t, true, sidecarInspect, nil)
	os.Args = []string{
		"image-committer",
		"recover-qemu",
		"pod-1",
		"default",
		"qemu",
		"/run/qemu/qmp.sock",
		"qemu",
		"sidecar",
	}
	main()
	os.Exit(0)
}

func TestRecoverQEMUProcessExitStatus(t *testing.T) {
	tests := []struct {
		name     string
		helper   string
		wantExit int
	}{
		{name: "sidecar remains paused exits non-zero", helper: "paused", wantExit: 1},
		{name: "sidecar already running exits zero", helper: "running", wantExit: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binary, err := os.Executable()
			if err != nil {
				t.Fatalf("resolve test binary: %v", err)
			}
			cmd := exec.Command(binary, "-test.run=^TestRecoverQEMUHelperProcess$")
			cmd.Env = append(os.Environ(),
				"GO_WANT_RECOVER_QEMU_HELPER=1",
				"RECOVER_QEMU_HELPER_CASE="+tt.helper,
			)
			output, err := cmd.CombinedOutput()
			exitCode := 0
			if err != nil {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Fatalf("run helper process: %v, output:\n%s", err, output)
				}
				exitCode = exitErr.ExitCode()
			}
			if exitCode != tt.wantExit {
				t.Fatalf("exit code = %d, want %d; output:\n%s", exitCode, tt.wantExit, output)
			}
		})
	}
}
