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
	"fmt"
	"strings"
)

// FullAcceptanceEvidence extends the P0 capability document. Local or mock
// results cannot stand in for the fixed set of required live stories.
type FullAcceptanceEvidence struct {
	Evidence
	Warm             Check `json:"warm"`
	CrossNode        Check `json:"crossNode"`
	BusinessBaseline Check `json:"businessBaseline"`
}

type AcceptanceGate struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type AcceptanceSummary struct {
	Status string           `json:"status"`
	Gates  []AcceptanceGate `json:"gates"`
}

func acceptanceGate(name string, check Check, kind string) AcceptanceGate {
	gate := AcceptanceGate{Name: name, Status: check.Status}
	switch check.Status {
	case "FAIL", "BLOCKED", "NOT_RUN":
		return gate
	case "":
		gate.Status, gate.Message = "NOT_RUN", "Required evidence is missing."
	case "PASS":
		if check.Kind != kind {
			gate.Status, gate.Message = "BLOCKED", "Required evidence kind is "+kind+"; got "+check.Kind+"."
		} else if len(check.References) == 0 {
			gate.Status, gate.Message = "NOT_RUN", "Evidence references are missing."
		} else {
			for _, reference := range check.References {
				if strings.TrimSpace(reference) == "" {
					gate.Status, gate.Message = "NOT_RUN", "Evidence reference is empty."
					break
				}
			}
		}
	default:
		gate.Status, gate.Message = "FAIL", "Invalid status: "+check.Status+". Use PASS/FAIL/BLOCKED/NOT_RUN."
	}
	return gate
}

// SummarizeAcceptance is deterministic and fail-closed. FAIL takes precedence
// over BLOCKED, then NOT_RUN; no caller-supplied required list can shrink it.
// It validates assertions and references, not the truth of the evidence files.
func SummarizeAcceptance(e FullAcceptanceEvidence) AcceptanceSummary {
	result := AcceptanceSummary{Status: "PASS", Gates: []AcceptanceGate{}}
	capabilityReady := true
	for _, name := range []string{"source-continues", "rw-consistency", "standard-pod", "archive-only", "independent-instances", "restart-reconcile"} {
		gate := acceptanceGate(name, e.Checks[name], "live")
		result.Gates = append(result.Gates, gate)
		capabilityReady = capabilityReady && gate.Status == "PASS"
	}
	if capabilityReady {
		gate := AcceptanceGate{Name: "capability-contract", Status: "PASS"}
		if err := ValidateCapability(e.Evidence); err != nil {
			gate.Status, gate.Message = "FAIL", err.Error()
		}
		result.Gates = append(result.Gates, gate)
	} else {
		result.Gates = append(result.Gates, AcceptanceGate{Name: "capability-contract", Status: "NOT_RUN", Message: "Live capability prerequisites have not passed."})
	}
	result.Gates = append(result.Gates,
		acceptanceGate("warm", e.Warm, "live"),
		acceptanceGate("cross-node", e.CrossNode, "live"),
		acceptanceGate("business-baseline", e.BusinessBaseline, "live"),
	)
	for _, required := range []struct{ name, kind string }{
		{"rootfs-regression", "local"}, {"consumers", "local"},
		{"s3-storage", "live"}, {"gcs-storage", "live"},
		{"warm-lease", "live"}, {"cold-restore", "live"},
		{"runtime-incompatible", "live"}, {"delete-race", "live"},
		{"artifact-gc", "live"}, {"server-restart", "live"},
		{"controller-restart", "live"}, {"agent-restart", "live"},
		{"rollback", "live"}, {"independent-review", "review"},
		{"performance", "live"},
	} {
		result.Gates = append(result.Gates, acceptanceGate(required.name, e.Checks[required.name], required.kind))
	}
	rank := map[string]int{"PASS": 0, "NOT_RUN": 1, "BLOCKED": 2, "FAIL": 3}
	for _, gate := range result.Gates {
		if rank[gate.Status] > rank[result.Status] {
			result.Status = gate.Status
		}
	}
	return result
}

func ValidateFullAcceptance(e FullAcceptanceEvidence) error {
	result := SummarizeAcceptance(e)
	if result.Status != "PASS" {
		return fmt.Errorf("full OSEP acceptance is %s; inspect required gates", result.Status)
	}
	return nil
}
