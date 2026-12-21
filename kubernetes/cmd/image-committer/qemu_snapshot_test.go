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
	"slices"
	"strings"
	"testing"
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
			sidecarInspect:    `[{"State":{"Status":"paused","Running":true,"Paused":true}}]`,
			wantErr:           true,
		},
		{
			name:              "sidecar already running",
			sidecarUnpauseErr: true,
			sidecarInspect:    `[{"State":{"Status":"running","Running":true,"Paused":false}}]`,
			wantErr:           false,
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
			original := commandCombinedOutput
			t.Cleanup(func() { commandCombinedOutput = original })
			t.Setenv("SOURCE_POD_UID", "")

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
					if containerID == "qemu-id" || (containerID == "sidecar-id" && tt.sidecarUnpauseErr) {
						return []byte("container " + containerID + " is not paused"), errors.New("exit status 1")
					}
					return []byte(containerID + "\n"), nil
				case slices.Contains(args, "inspect"):
					containerID := args[len(args)-1]
					if containerID == "qemu-id" {
						return []byte(`[{"State":{"Status":"running","Running":true,"Paused":false}}]`), nil
					}
					if containerID != "sidecar-id" {
						t.Fatalf("unexpected inspect for %q: %v", containerID, args)
					}
					if tt.inspectErr != nil {
						return []byte(tt.inspectErr.Error()), tt.inspectErr
					}
					return []byte(tt.sidecarInspect), nil
				case slices.Contains(args, "cp"), slices.Contains(args, "exec"):
					return nil, nil
				default:
					t.Fatalf("unexpected nerdctl args: %v", args)
				}
				return nil, nil
			}

			err := recoverQEMU([]string{"pod-1", "default", "qemu", "/run/qemu/qmp.sock", "qemu", "sidecar"})
			if (err != nil) != tt.wantErr {
				t.Fatalf("recoverQEMU() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
