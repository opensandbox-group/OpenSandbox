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

// Copyright 2026 Alibaba Group Holding Ltd.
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

// Package checkpointagent contains the provider-neutral contracts and the
// node-side VM checkpoint adapter. Runtime-specific bindings stay isolated in
// shim.go and cri.go so the controller-facing metadata contracts do not leak
// containerd or CRI types.
package checkpointagent

import (
	"fmt"
	"net/url"
	"regexp"
	"time"
)

// OperationKind identifies the durable operation represented by a claim.
type OperationKind string

const (
	OperationCheckpoint OperationKind = "checkpoint"
	OperationRestore    OperationKind = "restore"
	OperationDelete     OperationKind = "delete"
	OperationWarm       OperationKind = "warm"
)

// SourceRef identifies the source workload without exposing a third-party
// runtime type. CRUID and Generation prevent a late result from a recreated
// Snapshot CR from being applied to the new object.
type SourceRef struct {
	Namespace        string
	SnapshotName     string
	CRUID            string
	Generation       int64
	PodUID           string
	NodeName         string
	ContainerID      string
	RuntimeClassName string
}

// TargetRef identifies the CRI-managed target workload for restore.
type TargetRef struct {
	Namespace   string
	PodUID      string
	NodeName    string
	ContainerID string
}

// ArtifactRef describes an immutable, content-addressed checkpoint archive.
type ArtifactRef struct {
	URI       string
	Digest    string
	SizeBytes int64
	// MediaType identifies the immutable bytes addressed by URI. Existing
	// archive callers leave it empty; OCI checkpoint layouts set it to the OCI
	// index media type so restore adapters can reject plain archives early.
	MediaType string
}

// OperationIdentity is persisted with a claim and every result write.
type OperationIdentity struct {
	CRUID       string
	Generation  int64
	Operation   OperationKind
	OperationID string
}

// Claim is the agent's lease over one operation. ResourceVersion is the
// Kubernetes CAS token observed while claiming the CR; it must be preserved
// when the result is written back.
type Claim struct {
	Identity        OperationIdentity
	AgentPodUID     string
	ResourceVersion string
	StartedAt       time.Time
	Deadline        time.Time
}

var sha256Digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ValidateOperationIdentity validates the fields that fence a late or
// ambiguous runtime result.
func ValidateOperationIdentity(identity OperationIdentity) error {
	if identity.CRUID == "" {
		return fmt.Errorf("operation identity requires CR UID")
	}
	if identity.Generation <= 0 {
		return fmt.Errorf("operation identity requires a positive generation")
	}
	if identity.OperationID == "" {
		return fmt.Errorf("operation identity requires operation ID")
	}
	switch identity.Operation {
	case OperationCheckpoint, OperationRestore, OperationDelete, OperationWarm:
		return nil
	default:
		return fmt.Errorf("unsupported operation kind %q", identity.Operation)
	}
}

// ValidateArtifact rejects placeholders and unverifiable artifacts before a
// controller can mark a VM snapshot ready.
func ValidateArtifact(artifact ArtifactRef) error {
	if artifact.URI == "" {
		return fmt.Errorf("artifact URI is required")
	}
	parsed, err := url.Parse(artifact.URI)
	if err != nil || parsed.Scheme == "" {
		return fmt.Errorf("artifact URI must include a scheme")
	}
	if !sha256Digest.MatchString(artifact.Digest) {
		return fmt.Errorf("artifact digest must be sha256:<64 lowercase hex>")
	}
	if artifact.SizeBytes <= 0 {
		return fmt.Errorf("artifact size must be positive")
	}
	return nil
}

// ValidateClaim verifies that a result is still owned by the same agent and
// the same CR generation, and that the lease has not expired. Callers should
// perform this check immediately before any status write.
func ValidateClaim(expected OperationIdentity, claim Claim, agentPodUID string, now time.Time) error {
	if err := ValidateOperationIdentity(expected); err != nil {
		return err
	}
	if claim.Identity != expected {
		return fmt.Errorf("claim identity no longer matches operation identity")
	}
	if claim.AgentPodUID == "" || claim.AgentPodUID != agentPodUID {
		return fmt.Errorf("claim belongs to another agent")
	}
	if claim.ResourceVersion == "" {
		return fmt.Errorf("claim resource version is required")
	}
	if claim.StartedAt.IsZero() || claim.Deadline.IsZero() || !claim.Deadline.After(claim.StartedAt) {
		return fmt.Errorf("claim must have a valid deadline")
	}
	if !now.Before(claim.Deadline) {
		return fmt.Errorf("claim has expired")
	}
	return nil
}
