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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

// FileRestoreManifestInputProvider reads node-owned evidence emitted beside a
// checkpoint. It intentionally requires an explicit evidence file for profile,
// BOM, resources, and disk ownership; the adapter never guesses those values.
// The checkpoint agent can therefore be deployed before the runtime evidence
// producer without risking a trusted manifest made from incomplete facts.
type FileRestoreManifestInputProvider struct {
	EvidenceFileName string
}

type restoreManifestEvidence struct {
	LogicalTemplate string           `json:"logical_template"`
	ProfileID       string           `json:"profile_id"`
	Architecture    string           `json:"architecture"`
	CPUTemplate     string           `json:"cpu_template"`
	ProfileStatus   string           `json:"status"`
	ProfileEvidence string           `json:"evidence"`
	BOM             RestoreBOM       `json:"bom"`
	Resources       RestoreResources `json:"resources"`
	Source          RestoreSource    `json:"source"`
	Disks           []RestoreDisk    `json:"disks"`
	MemoryPath      string           `json:"memory_path"`
	StatePath       string           `json:"state_path"`
	ConfigDumpPath  string           `json:"config_dump_path"`
}

func (p FileRestoreManifestInputProvider) Provide(ctx context.Context, checkpointDir string, _ *sandboxv1alpha1.SandboxSnapshot, _ *corev1.Pod, _ *sandboxv1alpha1.RuntimeFingerprint) (RestoreManifestInput, error) {
	if err := contextError(ctx); err != nil {
		return RestoreManifestInput{}, err
	}
	name := strings.TrimSpace(p.EvidenceFileName)
	if name == "" {
		name = "restore-manifest-input.json"
	}
	evidencePath := name
	if !filepath.IsAbs(evidencePath) {
		evidencePath = filepath.Join(checkpointDir, evidencePath)
	}
	raw, err := os.ReadFile(evidencePath)
	if err != nil {
		return RestoreManifestInput{}, fmt.Errorf("restore manifest evidence: %w", err)
	}
	var evidence restoreManifestEvidence
	if err := json.Unmarshal(raw, &evidence); err != nil {
		return RestoreManifestInput{}, fmt.Errorf("decode restore manifest evidence: %w", err)
	}
	if strings.TrimSpace(evidence.LogicalTemplate) == "" || strings.TrimSpace(evidence.ProfileID) == "" || strings.TrimSpace(evidence.Architecture) == "" || strings.TrimSpace(evidence.CPUTemplate) == "" || strings.TrimSpace(evidence.ProfileStatus) == "" || strings.TrimSpace(evidence.ProfileEvidence) == "" || len(evidence.Disks) == 0 {
		return RestoreManifestInput{}, errors.New("restore manifest evidence is incomplete")
	}
	memoryPath, err := evidencePathWithin(checkpointDir, evidence.MemoryPath, "memory")
	if err != nil {
		return RestoreManifestInput{}, err
	}
	statePath, err := evidencePathWithin(checkpointDir, evidence.StatePath, "state")
	if err != nil {
		return RestoreManifestInput{}, err
	}
	configPath, err := evidencePathWithin(checkpointDir, evidence.ConfigDumpPath, "config.dump")
	if err != nil {
		return RestoreManifestInput{}, err
	}
	if evidence.Source.SandboxID == "" {
		evidence.Source, err = LoadRestoreSourceFromConfigDump(configPath)
		if err != nil {
			return RestoreManifestInput{}, err
		}
	}
	return RestoreManifestInput{LogicalTemplate: evidence.LogicalTemplate, ProfileID: evidence.ProfileID, Architecture: evidence.Architecture, CPUTemplate: evidence.CPUTemplate, ProfileStatus: evidence.ProfileStatus, ProfileEvidence: evidence.ProfileEvidence, BOM: evidence.BOM, Resources: evidence.Resources, Source: evidence.Source, Disks: evidence.Disks, MemoryPath: memoryPath, StatePath: statePath, ConfigDumpPath: configPath}, nil
}

func evidencePathWithin(root, requested, fallback string) (string, error) {
	value := strings.TrimSpace(requested)
	if value == "" {
		value = fallback
	}
	path := value
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	if !pathWithinRoot(path, root) {
		return "", fmt.Errorf("restore evidence path escapes checkpoint directory: %s", value)
	}
	if err := regularFile(path); err != nil {
		return "", err
	}
	return path, nil
}
