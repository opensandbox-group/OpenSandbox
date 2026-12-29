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

package checkpointagent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"google.golang.org/grpc"
	criapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// CRI is an external Unix socket. These responses retain the real Status
// config shape observed on node-221; all validation and file reads are real.
type bindingRuntimeClient struct {
	criapi.RuntimeServiceClient
	status  *criapi.StatusResponse
	sandbox *criapi.PodSandboxStatusResponse
	err     error
}

func (c bindingRuntimeClient) Status(context.Context, *criapi.StatusRequest, ...grpc.CallOption) (*criapi.StatusResponse, error) {
	return c.status, c.err
}

func (c bindingRuntimeClient) PodSandboxStatus(context.Context, *criapi.PodSandboxStatusRequest, ...grpc.CallOption) (*criapi.PodSandboxStatusResponse, error) {
	return c.sandbox, c.err
}

func TestCRIRuntimeBindingRejectsLoadedRuntimeDrift(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("source file ctime checks require Linux; run the Linux test binary")
	}
	for _, name := range []string{"valid", "handler", "config-path", "config-digest", "snapshotter", "sandboxer", "runtime-type", "runtime-path", "namespace", "pod-uid", "sandbox-id", "not-ready", "missing-config", "malformed-config", "cri-unavailable", "source-config-path", "source-runtime-type", "source-snapshotter", "missing-source-info", "malformed-source-info", "changed-config-after-creation", "missing-created-at", "missing-source-state", "wrong-source-state", "shared-source-state", "missing-source-share-setting", "empty-config-dropin-directory", "wrong-source-kernel", "wrong-source-image", "missing-initrd", "null-initrd", "missing-boot-from", "null-boot-from", "missing-boot-to", "null-boot-to"} {
		t.Run(name, func(t *testing.T) {
			_, pod := claimFixture()
			fp, _ := validTestFingerprint(context.Background(), pod)
			evidenceRoot := t.TempDir()
			t.Setenv("KATA_EVIDENCE_ROOT", evidenceRoot)
			path := filepath.Join(evidenceRoot, "configuration-noshare.toml")
			if err := os.WriteFile(path, []byte("vsock_fs_daemon = \"\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			fp.RuntimeConfigPath = path
			fp.RuntimeConfigDigest, _ = fileDigest(context.Background(), path)
			stateRoot := filepath.Join(evidenceRoot, "state")
			if err := os.Mkdir(stateRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("KATA_STATE_DIR", stateRoot)
			kernel := filepath.Join(stateRoot, "kernel")
			image := filepath.Join(stateRoot, "image")
			for _, p := range []string{kernel, image} {
				if err := os.WriteFile(p, []byte(p), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			fp.GuestKernelDigest, _ = fileDigest(context.Background(), kernel)
			fp.GuestRootfsDigest, _ = fileDigest(context.Background(), image)
			hypervisor := map[string]any{"KernelPath": kernel, "ImagePath": image, "InitrdPath": "", "HypervisorPath": "/opt/kata/bin/firecracker", "JailerPath": "/opt/kata/bin/jailer", "SharedFS": "", "VsockFSDaemon": "", "VirtioFSDaemon": "", "BootFromTemplate": false, "BootToBeTemplate": false}
			state := map[string]any{"SandboxContainer": "sandbox-123", "Config": map[string]any{"HypervisorType": "firecracker", "HypervisorConfig": hypervisor}}
			statePath := filepath.Join(stateRoot, "sandbox-123", "persist.json")
			if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
				t.Fatal(err)
			}
			sourceInfo := map[string]any{"runtimeType": "io.containerd.kata.v2", "snapshotter": "devmapper", "runtimeOptions": map[string]any{"config_path": path}}
			runtimeConfig := map[string]any{
				"runtimeType": "io.containerd.kata.v2", "runtimePath": "/opt/kata/bin/containerd-shim-kata-v2",
				"snapshotter": "devmapper", "sandboxer": "podsandbox",
				"options": map[string]any{"ConfigPath": path},
			}
			c := bindingRuntimeClient{
				status: &criapi.StatusResponse{Status: &criapi.RuntimeStatus{Conditions: []*criapi.RuntimeCondition{{Type: "RuntimeReady", Status: true}}}},
				sandbox: &criapi.PodSandboxStatusResponse{Status: &criapi.PodSandboxStatus{
					Id: "sandbox-123", State: criapi.PodSandboxState_SANDBOX_READY, RuntimeHandler: "kata-fc-restore-canary",
					Metadata:  &criapi.PodSandboxMetadata{Name: pod.Name, Namespace: pod.Namespace, Uid: string(pod.UID)},
					CreatedAt: time.Now().Add(2 * time.Second).UnixNano(),
				}},
			}
			namespace := "k8s.io"
			switch name {
			case "handler":
				c.sandbox.Status.RuntimeHandler = "kata-fc"
			case "config-path":
				runtimeConfig["options"] = map[string]any{"ConfigPath": "/opt/kata/shared.toml"}
			case "config-digest":
				if err := os.WriteFile(path, []byte("vsock_fs_daemon = \"diod\"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "snapshotter":
				runtimeConfig["snapshotter"] = "overlayfs"
			case "sandboxer":
				runtimeConfig["sandboxer"] = "other"
			case "runtime-type":
				runtimeConfig["runtimeType"] = "io.containerd.runc.v2"
			case "runtime-path":
				runtimeConfig["runtimePath"] = "/different/shim"
			case "namespace":
				namespace = "diagnostic"
			case "pod-uid":
				c.sandbox.Status.Metadata.Uid = "replacement-pod"
			case "sandbox-id":
				c.sandbox.Status.Id = "replacement-sandbox"
			case "not-ready":
				c.status.Status.Conditions[0].Status = false
			case "cri-unavailable":
				c.err = errors.New("CRI unavailable")
			case "source-config-path":
				sourceInfo["runtimeOptions"] = map[string]any{"config_path": "/previous/config.toml"}
			case "source-runtime-type":
				sourceInfo["runtimeType"] = "io.containerd.runc.v2"
			case "source-snapshotter":
				sourceInfo["snapshotter"] = "overlayfs"
			case "changed-config-after-creation":
				c.sandbox.Status.CreatedAt = time.Now().Add(-time.Hour).UnixNano()
			case "missing-created-at":
				c.sandbox.Status.CreatedAt = 0
			case "wrong-source-state":
				state["SandboxContainer"] = "previous-sandbox"
			case "shared-source-state":
				hypervisor["VsockFSDaemon"] = "/opt/kata/bin/diod"
			case "missing-source-share-setting":
				delete(hypervisor, "VsockFSDaemon")
			case "empty-config-dropin-directory":
				if err := os.Mkdir(filepath.Join(filepath.Dir(path), "config.d"), 0o700); err != nil {
					t.Fatal(err)
				}
			case "missing-initrd":
				delete(hypervisor, "InitrdPath")
			case "null-initrd":
				hypervisor["InitrdPath"] = nil
			case "missing-boot-from":
				delete(hypervisor, "BootFromTemplate")
			case "null-boot-from":
				hypervisor["BootFromTemplate"] = nil
			case "missing-boot-to":
				delete(hypervisor, "BootToBeTemplate")
			case "null-boot-to":
				hypervisor["BootToBeTemplate"] = nil
			case "wrong-source-kernel":
				hypervisor["KernelPath"] = image
			case "wrong-source-image":
				hypervisor["ImagePath"] = kernel
			}
			stateRaw, _ := json.Marshal(state)
			if name != "missing-source-state" {
				if err := os.WriteFile(statePath, stateRaw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			infoRaw, _ := json.Marshal(sourceInfo)
			c.sandbox.Info = map[string]string{"info": string(infoRaw)}
			if name == "missing-source-info" {
				c.sandbox.Info = nil
			}
			if name == "malformed-source-info" {
				c.sandbox.Info["info"] = "{"
			}
			raw, err := json.Marshal(map[string]any{"containerd": map[string]any{"runtimes": map[string]any{"kata-fc-restore-canary": runtimeConfig}}})
			if err != nil {
				t.Fatal(err)
			}
			c.status.Info = map[string]string{"config": string(raw)}
			if name == "missing-config" {
				c.status.Info = nil
			}
			if name == "malformed-config" {
				c.status.Info["config"] = "{"
			}
			err = validateCRIRuntimeBinding(context.Background(), c, pod, "sandbox-123", namespace, fp)
			if name == "valid" && err != nil {
				t.Fatalf("valid binding rejected: %v", err)
			}
			if name != "valid" && err == nil {
				t.Fatal("runtime drift admitted")
			}
		})
	}
}

func TestCRIRuntimeBindingRejectsNilResponses(t *testing.T) {
	_, pod := claimFixture()
	fp, _ := validTestFingerprint(context.Background(), pod)
	if err := validateCRIRuntimeBinding(context.Background(), bindingRuntimeClient{}, pod, "sandbox-123", "k8s.io", fp); err == nil {
		t.Fatal("nil CRI response admitted")
	}
}
