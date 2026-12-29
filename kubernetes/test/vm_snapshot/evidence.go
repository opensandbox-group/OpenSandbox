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

// Package vm_snapshot validates OSEP-0015 capability evidence. It does not
// execute runtime operations or certify the truth of an operator's report.
package vm_snapshot

import (
	"fmt"
	"regexp"
	"strings"
)

type Check struct {
	Status     string   `json:"status"`
	Kind       string   `json:"kind"`
	References []string `json:"references"`
}

type Artifact struct {
	URI             string `json:"uri"`
	Digest          string `json:"digest"`
	SizeBytes       int64  `json:"sizeBytes"`
	CompleteContent bool   `json:"completeContent"`
}

type Identity struct {
	PodUID      string `json:"podUID"`
	SandboxID   string `json:"sandboxID"`
	ContainerID string `json:"containerID"`
	TaskID      string `json:"taskID"`
	Hostname    string `json:"hostname"`
	IP          string `json:"ip"`
	MAC         string `json:"mac"`
}

type Observation struct {
	Nonce               string   `json:"nonce"`
	Counter             uint64   `json:"counter"`
	JournalCounter      uint64   `json:"journalCounter"`
	Identity            Identity `json:"identity"`
	ExecdHealthy        bool     `json:"execdHealthy"`
	AfterSourceDeletion bool     `json:"afterSourceDeletion"`
}

type Continuity struct {
	MemoryOnlyNonce bool          `json:"memoryOnlyNonce"`
	Before          Observation   `json:"before"`
	SourceAfter     Observation   `json:"sourceAfter"`
	Restored        []Observation `json:"restored"`
}

type Evidence struct {
	CheckpointRPC      bool              `json:"checkpointRPC"`
	StandardPodRestore bool              `json:"standardPodRestore"`
	RestartEnvironment string            `json:"restartEnvironment"`
	BOM                map[string]string `json:"bom"`
	Archive            Artifact          `json:"archive"`
	Checks             map[string]Check  `json:"checks"`
	Continuity         Continuity        `json:"continuity"`
}

var sha256Digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ValidateCapability rejects partial, mock and skipped runs. References are
// pointers for a reviewer: passing this structural gate is not a live canary.
func ValidateCapability(e Evidence) error {
	if !e.CheckpointRPC || !e.StandardPodRestore {
		return fmt.Errorf("checkpoint RPC and standard Kubernetes Pod restore are required; guest boot alone is insufficient")
	}
	for _, key := range []string{"containerd", "kata-shim", "firecracker", "guest-kernel", "guest-rootfs", "guest-agent", "config"} {
		if !sha256Digest.MatchString(e.BOM[key]) {
			return fmt.Errorf("missing measured BOM digest: %s", key)
		}
	}
	if strings.TrimSpace(e.Archive.URI) == "" || !sha256Digest.MatchString(e.Archive.Digest) || e.Archive.SizeBytes <= 0 || !e.Archive.CompleteContent {
		return fmt.Errorf("complete archive URI, sha256 and positive size are required")
	}
	for _, name := range []string{"source-continues", "rw-consistency", "standard-pod", "archive-only", "independent-instances", "restart-reconcile"} {
		check := e.Checks[name]
		if check.Status != "PASS" || check.Kind != "live" || len(check.References) == 0 {
			return fmt.Errorf("%s requires PASS with live evidence references (got %q, %q)", name, check.Status, check.Kind)
		}
		for _, reference := range check.References {
			if strings.TrimSpace(reference) == "" {
				return fmt.Errorf("%s has an empty evidence reference", name)
			}
		}
	}
	if e.RestartEnvironment != "disposable" {
		return fmt.Errorf("restart reconciliation must be verified in a disposable environment")
	}
	return ValidateContinuity(e.Continuity)
}

func ValidateContinuity(e Continuity) error {
	if !e.MemoryOnlyNonce || e.Before.Nonce == "" {
		return fmt.Errorf("random nonce must originate in memory and never be persisted by the canary")
	}
	if e.SourceAfter.Nonce != e.Before.Nonce || e.SourceAfter.Counter <= e.Before.Counter || e.SourceAfter.Identity != e.Before.Identity {
		return fmt.Errorf("source process must continue with its original nonce, identity and increasing counter")
	}
	if len(e.Restored) < 2 {
		return fmt.Errorf("at least two independent restored instances are required")
	}
	identities := []Identity{e.Before.Identity}
	archiveOnly := false
	for _, restored := range e.Restored {
		if restored.Nonce != e.Before.Nonce || restored.Counter <= e.Before.Counter {
			return fmt.Errorf("restored process did not continue past the capture counter")
		}
		if restored.JournalCounter != restored.Counter {
			return fmt.Errorf("restored memory and writable journal are inconsistent")
		}
		if !restored.ExecdHealthy {
			return fmt.Errorf("restored Task without healthy execd is insufficient")
		}
		identities = append(identities, restored.Identity)
		archiveOnly = archiveOnly || restored.AfterSourceDeletion
	}
	if !archiveOnly {
		return fmt.Errorf("archive-only restore after test source deletion is required")
	}
	// Compare each kind separately: containerd Container and Task IDs may be
	// equal within one instance, but must differ between instances.
	seen := make([]map[string]bool, 7)
	for i := range seen {
		seen[i] = make(map[string]bool)
	}
	for _, id := range identities {
		for i, value := range []string{id.PodUID, id.SandboxID, id.ContainerID, id.TaskID, id.Hostname, id.IP, id.MAC} {
			if strings.TrimSpace(value) == "" || seen[i][value] {
				return fmt.Errorf("missing or reused Pod, sandbox, container, task or network identity")
			}
			seen[i][value] = true
		}
	}
	return nil
}
