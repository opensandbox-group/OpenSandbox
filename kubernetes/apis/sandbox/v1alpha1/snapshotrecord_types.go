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
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// SnapshotRecordState is owned by the Server metadata repository.
// +kubebuilder:validation:Enum=Creating;Ready;Failed;Deleting
type SnapshotRecordState string

// SnapshotSubmissionPhase coordinates submission across Server replicas.
// +kubebuilder:validation:Enum=Submitting;Bound
type SnapshotSubmissionPhase string

// SnapshotRecordArtifact contains references only, never archive bytes or credentials.
type SnapshotRecordArtifact struct {
	URI string `json:"uri"`
	// +optional
	Digest string `json:"digest,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=0
	SizeBytes *int64 `json:"sizeBytes,omitempty"`
}

// SnapshotRecordResources freezes CPU millicores and memory MiB for restore checks.
type SnapshotRecordResources struct {
	// +kubebuilder:validation:Minimum=1
	CPU int64 `json:"cpu"`
	// +kubebuilder:validation:Minimum=1
	Memory int64 `json:"memory"`
}

// SnapshotRecordRestore retains runtime identity separately from metadata identity.
type SnapshotRecordRestore struct {
	// +optional
	Image string `json:"image,omitempty"`
	// +optional
	TeamID string `json:"teamId,omitempty"`
	// +optional
	Artifact *SnapshotRecordArtifact `json:"artifact,omitempty"`
	// +optional
	RuntimeFingerprint map[string]string `json:"runtimeFingerprint,omitempty"`
	// +optional
	Resources *SnapshotRecordResources `json:"resources,omitempty"`
	// +optional
	RuntimeClassName string `json:"runtimeClassName,omitempty"`
	// +optional
	RuntimeUID string `json:"runtimeUid,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	RuntimeGeneration *int64 `json:"runtimeGeneration,omitempty"`
}

// SnapshotRecordStatus is part of spec and is written only by the Server.
type SnapshotRecordStatus struct {
	State SnapshotRecordState `json:"state"`
	// +optional
	Reason string `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// +optional
	ErrorCode string `json:"errorCode,omitempty"`
	// +optional
	LastTransitionAt *metav1.Time `json:"lastTransitionAt,omitempty"`
}

// SnapshotRecordSubmission persists intent before any runtime CR is created.
type SnapshotRecordSubmission struct {
	// +kubebuilder:validation:MinLength=1
	Token string `json:"token"`
	// +kubebuilder:validation:MinLength=1
	RuntimeName string `json:"runtimeName"`
	Deadline metav1.Time `json:"deadline"`
	Phase SnapshotSubmissionPhase `json:"phase"`
}

// SnapshotRecordRestoreReference prevents artifact deletion while a restored
// sandbox still depends on the snapshot.
type SnapshotRecordRestoreReference struct {
	// +kubebuilder:validation:MinLength=1
	SandboxID string `json:"sandboxId"`
	AcquiredAt metav1.Time `json:"acquiredAt"`
}

// SnapshotRecordSpec is a complete Server snapshot record, without archive bytes.
type SnapshotRecordSpec struct {
	// +kubebuilder:validation:MinLength=1
	ID string `json:"id"`
	// +kubebuilder:validation:MinLength=1
	SourceSandboxID string `json:"sourceSandboxId"`
	// +optional
	Name string `json:"name,omitempty"`
	// +optional
	Description string `json:"description,omitempty"`
	SnapshotType SnapshotPolicyType `json:"snapshotType"`
	RestoreConfig SnapshotRecordRestore `json:"restoreConfig"`
	Status SnapshotRecordStatus `json:"status"`
	CreatedAt metav1.Time `json:"createdAt"`
	UpdatedAt metav1.Time `json:"updatedAt"`
	// +optional
	Submission *SnapshotRecordSubmission `json:"submission,omitempty"`
	// +optional
	ActiveRestoreReferences []SnapshotRecordRestoreReference `json:"activeRestoreReferences,omitempty"`
}

// SnapshotRecord is Server metadata; the runtime controller does not reconcile it.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=snaprecord
// +kubebuilder:printcolumn:name="STATE",type="string",JSONPath=".spec.status.state"
// +kubebuilder:printcolumn:name="TYPE",type="string",JSONPath=".spec.snapshotType"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
type SnapshotRecord struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec SnapshotRecordSpec `json:"spec"`
}

// SnapshotRecordList contains Server snapshot metadata.
// +kubebuilder:object:root=true
type SnapshotRecordList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items []SnapshotRecord `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SnapshotRecord{}, &SnapshotRecordList{})
}
