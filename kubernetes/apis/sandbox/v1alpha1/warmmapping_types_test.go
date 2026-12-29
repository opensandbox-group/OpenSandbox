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

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestWarmMappingSchemeAndJSONContract(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"WarmMapping", "WarmMappingList"} {
		if _, err := scheme.New(GroupVersion.WithKind(kind)); err != nil {
			t.Fatalf("%s is not registered: %v", kind, err)
		}
	}
	now := metav1.NewTime(time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC))
	mapping := &WarmMapping{
		TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "WarmMapping"},
		ObjectMeta: metav1.ObjectMeta{Name: "warm-snapshot-node-221", Namespace: "test", UID: "mapping-uid", Generation: 2},
		Spec:       WarmMappingSpec{SnapshotName: "snapshot", NodeName: "node-221"},
		Status: WarmMappingStatus{Phase: WarmMappingPhasePending, ObservedGeneration: 2, OperationGeneration: 2, OperationID: "operation", AgentPodUID: "agent-uid", NodeName: "node-221", StartTime: &now, Deadline: &now,
			Binding:    &WarmSnapshotBinding{SnapshotName: "snapshot", SnapshotUID: "snapshot-uid", SnapshotGeneration: 3, SourceNodeName: "node-221", RuntimeClassName: "kata-fc", ManifestDigest: "sha256:" + strings.Repeat("a", 64), ArtifactDigest: "sha256:" + strings.Repeat("b", 64), ArtifactSizeBytes: 123},
			Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "ImportPending", Message: "Waiting for node import", LastTransitionTime: now}},
		},
	}
	raw, err := json.Marshal(mapping)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	spec := decoded["spec"].(map[string]any)
	status := decoded["status"].(map[string]any)
	if spec["snapshotName"] != "snapshot" || spec["nodeName"] != "node-221" || status["operationGeneration"] != float64(2) || status["binding"].(map[string]any)["snapshotUID"] != "snapshot-uid" {
		t.Fatalf("public JSON shape changed: %s", raw)
	}
	for _, phase := range []WarmMappingPhase{WarmMappingPhasePending, WarmMappingPhaseReady, WarmMappingPhaseFailed} {
		if phase != "Pending" && phase != "Ready" && phase != "Failed" {
			t.Fatalf("unexpected phase %s", phase)
		}
	}
}

func TestWarmMappingDeepCopyRetainsIndependentOwnership(t *testing.T) {
	now := metav1.Now()
	original := &WarmMapping{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"owner": "original"}}, Status: WarmMappingStatus{Binding: &WarmSnapshotBinding{SnapshotUID: "snapshot-uid"}, StartTime: &now, Deadline: &now, CompletionTime: &now, Conditions: []metav1.Condition{{Type: "Ready", Reason: "Original"}}}}
	copy := original.DeepCopy()
	copy.Labels["owner"] = "changed"
	copy.Status.Binding.SnapshotUID = "changed"
	copy.Status.StartTime.Time = copy.Status.StartTime.Add(time.Minute)
	copy.Status.Deadline.Time = copy.Status.Deadline.Add(time.Minute)
	copy.Status.CompletionTime.Time = copy.Status.CompletionTime.Add(time.Minute)
	copy.Status.Conditions[0].Reason = "Changed"
	if original.Labels["owner"] != "original" || original.Status.Binding.SnapshotUID != "snapshot-uid" || !original.Status.StartTime.Equal(&now) || !original.Status.Deadline.Equal(&now) || !original.Status.CompletionTime.Equal(&now) || original.Status.Conditions[0].Reason != "Original" {
		t.Fatal("copy aliases operation ownership or status")
	}
	list := &WarmMappingList{Items: []WarmMapping{*original}}
	listCopy := list.DeepCopyObject().(*WarmMappingList)
	listCopy.Items[0].Status.Binding.SnapshotUID = "other"
	if list.Items[0].Status.Binding.SnapshotUID != "snapshot-uid" {
		t.Fatal("list deepcopy aliases binding")
	}
}
