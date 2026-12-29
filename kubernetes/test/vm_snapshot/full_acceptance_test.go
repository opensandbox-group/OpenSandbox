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

import "testing"

func TestMockEvidenceCannotPassRealAcceptance(t *testing.T) {
	e := completeFullEvidence()
	e.Warm.Kind = "mock"
	if err := ValidateFullAcceptance(e); err == nil {
		t.Fatal("mock warm evidence was accepted as full OSEP acceptance")
	}
}

func TestSkippedCanaryBlocksCompletion(t *testing.T) {
	e := completeFullEvidence()
	e.CrossNode.Status = "SKIP"
	if err := ValidateFullAcceptance(e); err == nil {
		t.Fatal("skipped cross-node evidence was accepted as complete")
	}
}

func TestMissingWarmOrCrossNodeEvidenceBlocksFullOSEP(t *testing.T) {
	e := completeFullEvidence()
	e.Warm = Check{}
	if err := ValidateFullAcceptance(e); err == nil {
		t.Fatal("missing warm evidence was accepted")
	}
	e = completeFullEvidence()
	e.CrossNode = Check{}
	if err := ValidateFullAcceptance(e); err == nil {
		t.Fatal("missing cross-node evidence was accepted")
	}
}

func TestBusinessBaselineChangeFailsRelease(t *testing.T) {
	e := completeFullEvidence()
	e.BusinessBaseline.Status = "FAIL"
	if err := ValidateFullAcceptance(e); err == nil {
		t.Fatal("changed business baseline was accepted")
	}
}

func TestAcceptanceRequiresStorageDeletionRecoveryConsumersAndPerformance(t *testing.T) {
	for _, name := range []string{"rootfs-regression", "consumers", "s3-storage", "gcs-storage", "warm-lease", "cold-restore", "runtime-incompatible", "delete-race", "artifact-gc", "server-restart", "controller-restart", "agent-restart", "rollback", "independent-review", "performance"} {
		t.Run(name, func(t *testing.T) {
			e := completeFullEvidence()
			delete(e.Checks, name)
			if err := ValidateFullAcceptance(e); err == nil {
				t.Fatalf("missing %s evidence was accepted", name)
			}
		})
	}
}

func TestAcceptanceSummaryPreservesIncompleteAndInvalidResults(t *testing.T) {
	for _, tc := range []struct{ status, kind, want string }{
		{"BLOCKED", "live", "BLOCKED"},
		{"NOT_RUN", "live", "NOT_RUN"},
		{"SKIP", "live", "FAIL"},
		{"PASS", "mock", "BLOCKED"},
		{"PASS", "local", "BLOCKED"},
		{"FAIL", "live", "FAIL"},
	} {
		t.Run(tc.status+"/"+tc.kind, func(t *testing.T) {
			e := completeFullEvidence()
			e.Warm.Status, e.Warm.Kind = tc.status, tc.kind
			report := SummarizeAcceptance(e)
			if report.Status != tc.want {
				t.Fatalf("summary = %s, want %s", report.Status, tc.want)
			}
		})
	}
	if report := SummarizeAcceptance(FullAcceptanceEvidence{}); report.Status != "NOT_RUN" {
		t.Fatalf("empty evidence = %s, want NOT_RUN", report.Status)
	}
}

func TestAcceptanceSummaryPassesOnlyCompleteEvidence(t *testing.T) {
	e := completeFullEvidence()
	if err := ValidateFullAcceptance(e); err != nil {
		t.Fatal(err)
	}
	if report := SummarizeAcceptance(e); report.Status != "PASS" {
		t.Fatalf("complete synthetic gate fixture failed: %+v", report)
	}
	check := e.Checks["source-continues"]
	check.Status = "BLOCKED"
	e.Checks["source-continues"] = check
	if report := SummarizeAcceptance(e); report.Status != "BLOCKED" {
		t.Fatalf("capability blocker = %s, want BLOCKED", report.Status)
	}
}

func completeFullEvidence() FullAcceptanceEvidence {
	e := FullAcceptanceEvidence{
		Evidence:         completeEvidence(),
		Warm:             Check{Status: "PASS", Kind: "live", References: []string{"warm/live.json"}},
		CrossNode:        Check{Status: "PASS", Kind: "live", References: []string{"cross-node/live.json"}},
		BusinessBaseline: Check{Status: "PASS", Kind: "live", References: []string{"baseline/live.json"}},
	}
	for _, name := range []string{"rootfs-regression", "consumers"} {
		e.Checks[name] = Check{Status: "PASS", Kind: "local", References: []string{"fixture/local.json"}}
	}
	e.Checks["independent-review"] = Check{Status: "PASS", Kind: "review", References: []string{"fixture/review.json"}}
	for _, name := range []string{"s3-storage", "gcs-storage", "warm-lease", "cold-restore", "runtime-incompatible", "delete-race", "artifact-gc", "server-restart", "controller-restart", "agent-restart", "rollback", "performance"} {
		e.Checks[name] = Check{Status: "PASS", Kind: "live", References: []string{"fixture/live.json"}}
	}
	return e
}
