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
	"fmt"
	"path/filepath"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	criapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// validateCRIRuntimeBinding compares deployment expectations with the live CRI
// inventory and the specific source sandbox, before any checkpoint RPC. An env
// value alone is never evidence that containerd loaded that handler or config.
func validateCRIRuntimeBinding(ctx context.Context, runtime criapi.RuntimeServiceClient, pod *corev1.Pod, sandboxID, namespace string, fp *sandboxv1alpha1.RuntimeFingerprint) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if pod == nil || fp == nil || sandboxID == "" || pod.UID == "" {
		return fmt.Errorf("runtime binding requires source Pod, sandbox identity and fingerprint")
	}
	if err := validateLoadedCRIRuntime(ctx, runtime, namespace, fp); err != nil {
		return err
	}
	sandbox, err := runtime.PodSandboxStatus(ctx, &criapi.PodSandboxStatusRequest{PodSandboxId: sandboxID, Verbose: true})
	if err != nil {
		return fmt.Errorf("read source CRI sandbox binding: %w", err)
	}
	status := sandbox.GetStatus()
	metadata := status.GetMetadata()
	if status == nil || metadata == nil || status.GetId() != sandboxID || status.GetState() != criapi.PodSandboxState_SANDBOX_READY || metadata.GetUid() != string(pod.UID) || metadata.GetName() != pod.Name || metadata.GetNamespace() != pod.Namespace {
		return fmt.Errorf("source CRI sandbox no longer matches the claimed ready Pod")
	}
	if status.GetRuntimeHandler() != fp.RuntimeHandler {
		return fmt.Errorf("source CRI sandbox handler %q differs from expected %q", status.GetRuntimeHandler(), fp.RuntimeHandler)
	}
	return validateSourceRuntimeConfiguration(ctx, sandbox, pod, fp)
}

// validateLoadedCRIRuntime is shared by source checkpoint and target warm
// measurement. Unlike source verification, target warming must not require a
// live source PodSandbox, and this helper never starts one.
func validateLoadedCRIRuntime(ctx context.Context, runtime criapi.RuntimeServiceClient, namespace string, fp *sandboxv1alpha1.RuntimeFingerprint) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if runtime == nil || fp == nil {
		return fmt.Errorf("loaded runtime and fingerprint are required")
	}
	if namespace != "k8s.io" || fp.ContainerdNamespace != namespace {
		return fmt.Errorf("CRI source requires containerd namespace k8s.io")
	}
	response, err := runtime.Status(ctx, &criapi.StatusRequest{Verbose: true})
	if err != nil {
		return fmt.Errorf("read loaded CRI runtime inventory: %w", err)
	}
	ready := false
	for _, condition := range response.GetStatus().GetConditions() {
		if condition.GetType() == "RuntimeReady" && condition.GetStatus() {
			ready = true
		}
	}
	if !ready {
		return fmt.Errorf("CRI runtime is not ready")
	}
	var config struct {
		Containerd struct {
			Runtimes map[string]struct {
				RuntimeType string `json:"runtimeType"`
				RuntimePath string `json:"runtimePath"`
				Snapshotter string `json:"snapshotter"`
				Sandboxer   string `json:"sandboxer"`
				Options     struct {
					ConfigPath string `json:"ConfigPath"`
				} `json:"options"`
			} `json:"runtimes"`
		} `json:"containerd"`
	}
	if err := json.Unmarshal([]byte(response.GetInfo()["config"]), &config); err != nil {
		return fmt.Errorf("loaded CRI runtime inventory is missing or invalid: %w", err)
	}
	loaded, ok := config.Containerd.Runtimes[fp.RuntimeHandler]
	if !ok || fp.RuntimeHandler == "" {
		return fmt.Errorf("expected runtime handler %q is not loaded", fp.RuntimeHandler)
	}
	if loaded.RuntimeType != "io.containerd.kata.v2" || loaded.RuntimeType != fp.RuntimeType || loaded.RuntimePath == "" || loaded.RuntimePath != fp.RuntimePath {
		return fmt.Errorf("loaded handler runtime type/path differs from expected Kata runtime")
	}
	if loaded.Options.ConfigPath == "" || loaded.Options.ConfigPath != fp.RuntimeConfigPath || !filepath.IsAbs(loaded.Options.ConfigPath) {
		return fmt.Errorf("loaded handler ConfigPath differs from the measured runtime configuration")
	}
	if loaded.Snapshotter == "" || loaded.Snapshotter != fp.RuntimeSnapshotter || loaded.Sandboxer == "" || loaded.Sandboxer != fp.RuntimeSandboxer {
		return fmt.Errorf("loaded handler snapshotter/sandboxer differs from expected runtime binding")
	}
	actualDigest, err := fileDigest(ctx, loaded.Options.ConfigPath)
	if err != nil {
		return fmt.Errorf("measure loaded handler configuration: %w", err)
	}
	if actualDigest != fp.RuntimeConfigDigest {
		return fmt.Errorf("loaded handler configuration digest differs from the runtime fingerprint")
	}
	return nil
}
