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
	"errors"
	"os"
	"path/filepath"
	"runtime"

	corev1 "k8s.io/api/core/v1"
	criapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func (w *WarmAgent) measureRuntime(ctx context.Context, class string) (WarmRuntimeMeasurement, error) {
	if w == nil || w.Checkpoint == nil {
		return WarmRuntimeMeasurement{}, errors.New("warm node runtime configuration is required")
	}
	fp, err := collectRuntimeFingerprint(ctx, &corev1.Pod{Spec: corev1.PodSpec{RuntimeClassName: &class}})
	if err != nil {
		return WarmRuntimeMeasurement{}, err
	}
	// Always measure the current CPU. A deployment-declared feature hash cannot
	// establish the target node's physical compatibility.
	cpu, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return WarmRuntimeMeasurement{}, err
	}
	fp.CPUFeatureSet, err = cpuFingerprint(cpu)
	if err != nil {
		return WarmRuntimeMeasurement{}, err
	}
	if err := validateRuntimeFingerprint(fp, class); err != nil {
		return WarmRuntimeMeasurement{}, err
	}
	cri := w.CRI
	if cri == nil {
		resolver, err := dialCRISandboxResolver(ctx, w.Checkpoint.containerdSocket())
		if err != nil {
			return WarmRuntimeMeasurement{}, err
		}
		defer resolver.Close()
		cri = resolver.client
	}
	if err := validateLoadedCRIRuntime(ctx, cri, w.Checkpoint.containerdNamespace(), fp); err != nil {
		return WarmRuntimeMeasurement{}, err
	}
	version, err := cri.Version(ctx, &criapi.VersionRequest{Version: "0.1.0"})
	if err != nil {
		return WarmRuntimeMeasurement{}, err
	}
	if version.GetRuntimeName() != "containerd" || version.GetRuntimeVersion() != fp.ContainerdVersion {
		return WarmRuntimeMeasurement{}, errors.New("warm node containerd version differs from the runtime fingerprint")
	}
	if _, err := os.ReadDir(filepath.Join(filepath.Dir(fp.RuntimeConfigPath), "config.d")); !os.IsNotExist(err) {
		return WarmRuntimeMeasurement{}, errors.New("warm runtime drop-ins are unsupported or cannot be inspected")
	}
	bom, err := w.BOM.measureBOM(ctx, fp, restorePersistHypervisor{})
	if err != nil {
		return WarmRuntimeMeasurement{}, err
	}
	if bom.Kernel != fp.GuestKernelDigest || bom.Rootfs != fp.GuestRootfsDigest || bom.Agent != fp.KataAgentDigest {
		return WarmRuntimeMeasurement{}, errors.New("warm runtime assets differ from the deployment fingerprint")
	}
	architecture := w.BOM.Architecture
	if architecture == "" {
		architecture = runtime.GOARCH
	}
	if architecture != runtime.GOARCH {
		return WarmRuntimeMeasurement{}, errors.New("warm architecture differs from the current node architecture")
	}
	return WarmRuntimeMeasurement{Fingerprint: fp, BOM: bom, Architecture: architecture}, contextError(ctx)
}
