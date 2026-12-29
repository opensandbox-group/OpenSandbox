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

package vm_snapshot

import (
	"strings"
	"testing"
)

// Removing a required runtime operation must never let a guest boot count as
// snapshot support. The fixture is synthetic and validates only the gate.
func TestCapabilityProbeDoesNotTreatGuestBootAsSnapshotSupport(t *testing.T) {
	e := completeEvidence()
	e.CheckpointRPC = false
	e.StandardPodRestore = false
	if err := ValidateCapability(e); err == nil {
		t.Fatal("guest boot without checkpoint and standard Pod restore was accepted")
	}
}

func TestCapabilityRequiresEveryLiveCanary(t *testing.T) {
	for _, name := range []string{"source-continues", "rw-consistency", "standard-pod", "archive-only", "independent-instances", "restart-reconcile"} {
		for _, result := range []string{"FAIL", "BLOCKED", "NOT_RUN", "SKIP", ""} {
			t.Run(name+"/"+result, func(t *testing.T) {
				e := completeEvidence()
				check := e.Checks[name]
				check.Status = result
				e.Checks[name] = check
				if err := ValidateCapability(e); err == nil {
					t.Fatal("incomplete canary was accepted")
				}
			})
		}
	}
	e := completeEvidence()
	check := e.Checks["standard-pod"]
	check.Kind = "mock"
	e.Checks["standard-pod"] = check
	if err := ValidateCapability(e); err == nil {
		t.Fatal("mock restore was accepted as live evidence")
	}
}

func TestCapabilityRequiresBOMArchiveAndEvidenceReferences(t *testing.T) {
	for _, mutate := range []func(*Evidence){
		func(e *Evidence) { delete(e.BOM, "guest-agent") },
		func(e *Evidence) { e.BOM["config"] = "unknown" },
		func(e *Evidence) { e.Archive.Digest = "sha256:invalid" },
		func(e *Evidence) { e.Archive.SizeBytes = 0 },
		func(e *Evidence) { e.Archive.URI = "" },
		func(e *Evidence) { e.Archive.CompleteContent = false },
		func(e *Evidence) { e.RestartEnvironment = "shared-business-node" },
		func(e *Evidence) {
			check := e.Checks["rw-consistency"]
			check.References = nil
			e.Checks["rw-consistency"] = check
		},
	} {
		e := completeEvidence()
		mutate(&e)
		if err := ValidateCapability(e); err == nil {
			t.Fatal("missing capability evidence was accepted")
		}
	}
}

func TestCapabilityAcceptsCompleteEvidence(t *testing.T) {
	if err := ValidateCapability(completeEvidence()); err != nil {
		t.Fatal(err)
	}
}

func completeEvidence() Evidence {
	e := Evidence{
		CheckpointRPC: true, StandardPodRestore: true,
		RestartEnvironment: "disposable",
		BOM:                map[string]string{}, Checks: map[string]Check{},
		Archive: Artifact{URI: "s3://test-only/archive.tar", Digest: "sha256:" + strings.Repeat("a", 64), SizeBytes: 1024, CompleteContent: true},
		Continuity: Continuity{
			MemoryOnlyNonce: true,
			Before:          observation("source", 10), SourceAfter: observation("source", 20),
			Restored: []Observation{observation("target-a", 11), observation("target-b", 12)},
		},
	}
	e.Continuity.Restored[1].AfterSourceDeletion = true
	for _, key := range []string{"containerd", "kata-shim", "firecracker", "guest-kernel", "guest-rootfs", "guest-agent", "config"} {
		e.BOM[key] = "sha256:" + strings.Repeat("b", 64)
	}
	for _, name := range []string{"source-continues", "rw-consistency", "standard-pod", "archive-only", "independent-instances", "restart-reconcile"} {
		e.Checks[name] = Check{Status: "PASS", Kind: "live", References: []string{"test-fixture-only/" + name + ".json"}}
	}
	return e
}

func observation(id string, counter uint64) Observation {
	return Observation{
		Nonce: "synthetic-memory-nonce", Counter: counter, JournalCounter: counter,
		Identity:     Identity{PodUID: id, SandboxID: id, ContainerID: id, TaskID: id, Hostname: id, IP: id, MAC: id},
		ExecdHealthy: true,
	}
}
