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

//go:build linux

package checkpointagent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	criapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type warmMeasurementCRI struct {
	bindingRuntimeClient
	version *criapi.VersionResponse
}

func (c warmMeasurementCRI) Version(context.Context, *criapi.VersionRequest, ...grpc.CallOption) (*criapi.VersionResponse, error) {
	return c.version, c.err
}

// A live source PodSandbox is deliberately absent. This exercises the actual
// target measurement path, real file hashes and /proc CPU identity on Linux.
func TestWarmRuntimeMeasurementUsesLoadedHandlerAndNodeAssets(t *testing.T) {
	for _, mode := range []string{"valid", "handler", "config-drift", "kernel-drift", "declared-kernel", "missing-bom", "dropins", "namespace", "version", "cri-error", "architecture", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			root := t.TempDir()
			paths, digests := map[string]string{}, map[string]string{}
			for _, asset := range []string{"firecracker", "jailer", "kernel", "rootfs", "shim", "agent", "config"} {
				path := filepath.Join(root, asset)
				paths[asset] = path
				require.NoError(t, os.WriteFile(path, []byte("measured-"+asset), 0o600))
				var err error
				digests[asset], err = fileDigest(ctx, path)
				require.NoError(t, err)
			}
			for name, value := range map[string]string{
				"RUNTIME_HANDLER": "kata-canary", "RUNTIME_TYPE": "io.containerd.kata.v2", "KATA_SHIM_PATH": paths["shim"], "RUNTIME_CONFIG_PATH": paths["config"],
				"RUNTIME_SNAPSHOTTER": "devmapper", "RUNTIME_SANDBOXER": "podsandbox", "CONTAINERD_NAMESPACE": "k8s.io", "CONTAINERD_VERSION": "1.6.16",
				"KATA_COMMIT": "kata-build", "KATA_PATCH_SET_DIGEST": "sha256:" + strings.Repeat("a", 64), "FIRECRACKER_VERSION": "1.12.1",
				"GUEST_KERNEL_DIGEST": digests["kernel"], "GUEST_ROOTFS_DIGEST": digests["rootfs"], "KATA_AGENT_DIGEST": digests["agent"], "RUNTIME_CONFIG_DIGEST": digests["config"],
				"CPU_FEATURE_SET": "sha256:" + strings.Repeat("e", 64),
			} {
				t.Setenv(name, value)
			}
			loaded := map[string]any{"runtimeType": "io.containerd.kata.v2", "runtimePath": paths["shim"], "snapshotter": "devmapper", "sandboxer": "podsandbox", "options": map[string]any{"ConfigPath": paths["config"]}}
			cri := warmMeasurementCRI{bindingRuntimeClient: bindingRuntimeClient{status: &criapi.StatusResponse{Status: &criapi.RuntimeStatus{Conditions: []*criapi.RuntimeCondition{{Type: "RuntimeReady", Status: true}}}}}, version: &criapi.VersionResponse{RuntimeName: "containerd", RuntimeVersion: "1.6.16"}}
			w := &WarmAgent{Checkpoint: &Agent{}, BOM: NodeRestoreManifestInputProvider{FirecrackerPath: paths["firecracker"], JailerPath: paths["jailer"], KernelPath: paths["kernel"], RootfsPath: paths["rootfs"], ShimPath: paths["shim"], AgentPath: paths["agent"]}}
			switch mode {
			case "handler":
				loaded["runtimeType"] = "io.containerd.runc.v2"
			case "config-drift":
				writeFile(t, paths["config"], "changed-config")
			case "kernel-drift":
				writeFile(t, paths["kernel"], "changed-kernel")
			case "declared-kernel":
				t.Setenv("GUEST_KERNEL_DIGEST", "sha256:"+strings.Repeat("e", 64))
			case "missing-bom":
				w.BOM.JailerPath = ""
			case "dropins":
				require.NoError(t, os.Mkdir(filepath.Join(root, "config.d"), 0o700))
			case "namespace":
				t.Setenv("CONTAINERD_NAMESPACE", "diagnostic")
			case "version":
				cri.version.RuntimeVersion = "different"
			case "cri-error":
				cri.err = errors.New("CRI unavailable")
			case "architecture":
				w.BOM.Architecture = "foreign"
			case "canceled":
				cancel()
			}
			raw, err := json.Marshal(map[string]any{"containerd": map[string]any{"runtimes": map[string]any{"kata-canary": loaded}}})
			require.NoError(t, err)
			cri.status.Info = map[string]string{"config": string(raw)}
			w.CRI = cri
			measured, err := w.measureRuntime(ctx, "kata-canary")
			if mode != "valid" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, runtime.GOARCH, measured.Architecture)
			require.Equal(t, digests["kernel"], measured.BOM.Kernel)
			require.Equal(t, digests["firecracker"], measured.BOM.Firecracker)
			require.NotEqual(t, os.Getenv("CPU_FEATURE_SET"), measured.Fingerprint.CPUFeatureSet, "a declared CPU hash replaced physical measurement")
			require.NoError(t, validateRuntimeFingerprint(measured.Fingerprint, "kata-canary"))
		})
	}
}
