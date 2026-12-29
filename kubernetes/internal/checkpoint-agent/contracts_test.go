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
	"testing"
	"time"
)

func TestValidateArtifactRequiresContentAddressedPositiveArtifact(t *testing.T) {
	tests := []struct {
		name string
		ref  ArtifactRef
		ok   bool
	}{
		{
			name: "valid",
			ref: ArtifactRef{
				URI:       "s3://bucket/vm-snapshots/snap/archive.tar",
				Digest:    "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				SizeBytes: 4096,
			},
			ok: true,
		},
		{name: "missing uri", ref: ArtifactRef{Digest: "sha256:" + repeatedHex, SizeBytes: 1}},
		{name: "bad digest", ref: ArtifactRef{URI: "s3://bucket/a", Digest: "sha256:bad", SizeBytes: 1}},
		{name: "zero size", ref: ArtifactRef{URI: "s3://bucket/a", Digest: "sha256:" + repeatedHex}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ValidateArtifact(tt.ref) == nil; got != tt.ok {
				t.Fatalf("ValidateArtifact(%+v) valid=%v, want %v", tt.ref, got, tt.ok)
			}
		})
	}
}

func TestClaimMatchesRejectsStaleIdentityAndExpiredClaim(t *testing.T) {
	now := time.Date(2026, 11, 17, 0, 5, 0, 0, time.UTC)
	identity := OperationIdentity{
		CRUID:       "cr-uid-1",
		Generation:  3,
		Operation:   OperationCheckpoint,
		OperationID: "op-1",
	}
	claim := Claim{
		Identity:        identity,
		AgentPodUID:     "agent-uid-1",
		ResourceVersion: "17",
		StartedAt:       now.Add(-time.Minute),
		Deadline:        now.Add(time.Minute),
	}

	if err := ValidateClaim(identity, claim, "agent-uid-1", now); err != nil {
		t.Fatalf("valid claim rejected: %v", err)
	}
	if err := ValidateClaim(identity, claim, "other-agent", now); err == nil {
		t.Fatal("claim from another agent was accepted")
	}
	if err := ValidateClaim(identity, claim, "agent-uid-1", now.Add(2*time.Minute)); err == nil {
		t.Fatal("expired claim was accepted")
	}
	stale := identity
	stale.Generation = 2
	if err := ValidateClaim(stale, claim, "agent-uid-1", now); err == nil {
		t.Fatal("stale generation was accepted")
	}
}

func TestValidateOperationIdentityRejectsIncompleteOrUnknownOperation(t *testing.T) {
	valid := OperationIdentity{CRUID: "cr-uid-1", Generation: 1, Operation: OperationRestore, OperationID: "op-1"}
	if err := ValidateOperationIdentity(valid); err != nil {
		t.Fatalf("valid identity rejected: %v", err)
	}
	for _, invalid := range []OperationIdentity{
		{Generation: 1, Operation: OperationRestore, OperationID: "op-1"},
		{CRUID: "cr-uid-1", Operation: OperationRestore, OperationID: "op-1"},
		{CRUID: "cr-uid-1", Generation: 1, Operation: "unknown", OperationID: "op-1"},
		{CRUID: "cr-uid-1", Generation: 1, Operation: OperationRestore},
	} {
		if err := ValidateOperationIdentity(invalid); err == nil {
			t.Fatalf("invalid identity accepted: %+v", invalid)
		}
	}
}

const repeatedHex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
