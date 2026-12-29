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

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// WarmMappingPhase reports artifact preparation; Ready never implies a running VM.
// +kubebuilder:validation:Enum=Pending;Ready;Failed
type WarmMappingPhase string

const (
	WarmMappingPhasePending WarmMappingPhase = "Pending"
	WarmMappingPhaseReady   WarmMappingPhase = "Ready"
	WarmMappingPhaseFailed  WarmMappingPhase = "Failed"
)

// WarmMappingSpec selects a snapshot and a node. The node-local implementation
// accepts only the snapshot's source node and never creates a workload.
type WarmMappingSpec struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SnapshotName string `json:"snapshotName"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	NodeName string `json:"nodeName"`
}

// WarmSnapshotBinding is the immutable source identity for one warm operation.
// It remains recorded until that operation's side effects are accounted for,
// including when spec changes or the source name is reused by a new CR UID.
type WarmSnapshotBinding struct {
	// +kubebuilder:validation:MinLength=1
	SnapshotName string `json:"snapshotName"`
	// +kubebuilder:validation:MinLength=1
	SnapshotUID string `json:"snapshotUID"`
	// +kubebuilder:validation:Minimum=1
	SnapshotGeneration int64 `json:"snapshotGeneration"`
	// +kubebuilder:validation:MinLength=1
	SourceNodeName string `json:"sourceNodeName"`
	// +kubebuilder:validation:MinLength=1
	RuntimeClassName string `json:"runtimeClassName"`
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	ManifestDigest string `json:"manifestDigest"`
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	ArtifactDigest string `json:"artifactDigest"`
	// ArtifactSizeBytes is the OCI index descriptor size, not total warm content size.
	// +kubebuilder:validation:Minimum=1
	ArtifactSizeBytes int64 `json:"artifactSizeBytes"`
}

type WarmMappingStatus struct {
	// +optional
	Phase WarmMappingPhase `json:"phase,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// OperationGeneration and Binding describe the active or cleanup-pending
	// attempt. They are not overwritten merely because spec changed.
	// +optional
	OperationGeneration int64 `json:"operationGeneration,omitempty"`
	// +optional
	OperationID string `json:"operationID,omitempty"`
	// +optional
	AgentPodUID string `json:"agentPodUID,omitempty"`
	// NodeName retains the operation's owner when spec.nodeName changes.
	// +optional
	NodeName string `json:"nodeName,omitempty"`
	// +optional
	Binding *WarmSnapshotBinding `json:"binding,omitempty"`
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`
	// Deadline is absolute and is never extended by reconcile or agent replacement.
	// +optional
	Deadline *metav1.Time `json:"deadline,omitempty"`
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`
	// +optional
	ImageRef string `json:"imageRef,omitempty"`
	// +optional
	LeaseID string `json:"leaseID,omitempty"`
	// SizeBytes is the total verified content protected by the warm lease.
	// +kubebuilder:validation:Minimum=0
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// +optional
	ErrorCode string `json:"errorCode,omitempty"`
	// +optional
	ErrorMessage string `json:"errorMessage,omitempty"`
	// CleanupPending retains explicit evidence when owned assets cannot be removed.
	// +optional
	CleanupPending bool `json:"cleanupPending,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=warm
// +kubebuilder:printcolumn:name="Snapshot",type=string,JSONPath=`.spec.snapshotName`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.nodeName`
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type WarmMapping struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              WarmMappingSpec `json:"spec"`
	// +optional
	Status WarmMappingStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type WarmMappingList struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WarmMapping `json:"items"`
}

func init() { SchemeBuilder.Register(&WarmMapping{}, &WarmMappingList{}) }
