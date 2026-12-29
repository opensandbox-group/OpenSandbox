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

package snapshotuse

import (
	"encoding/json"
	"io"
	"strings"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

const (
	CleanupAckAnnotation          = "sandbox.opensandbox.io/artifact-cleanup-ack"
	CheckpointNodeAnnotation      = "sandbox.opensandbox.io/checkpoint-node"
	CheckpointOperationAnnotation = "sandbox.opensandbox.io/checkpoint-operation"
	CheckpointDeadlineAnnotation  = "sandbox.opensandbox.io/checkpoint-deadline"
)

type CleanupAcknowledgment struct {
	SnapshotUID string `json:"snapshotUID"`
	Generation  int64  `json:"generation"`
	NodeName    string `json:"nodeName"`
	OperationID string `json:"operationID"`
}

// A missing success status is not proof of no runtime publication. Claims are
// persisted before the first side effect and also require node acknowledgment.
func RequiresNodeCleanup(snapshot *sandboxv1alpha1.SandboxSnapshot) bool {
	for key, value := range snapshot.Annotations {
		if strings.HasPrefix(key, "sandbox.opensandbox.io/checkpoint-") && value != "" {
			return true
		}
	}
	status := snapshot.Status
	return status.ArtifactURI != "" || status.ArchiveSha256 != "" || status.ArtifactSizeBytes != 0 || status.RestoreManifestDigest != "" || status.RestoreImageRef != "" || status.SourceNodeName != ""
}

// CleanupAcknowledged only accepts an acknowledgment for this exact claim,
// after the persisted checkpoint deadline. Invalid or legacy metadata waits
// for explicit verified adoption; it does not authorize finalizer removal.
func CleanupAcknowledged(snapshot *sandboxv1alpha1.SandboxSnapshot, now time.Time) bool {
	raw := snapshot.Annotations[CleanupAckAnnotation]
	if len(raw) == 0 || len(raw) > 4096 || snapshot.UID == "" || snapshot.Generation <= 0 {
		return false
	}
	var ack CleanupAcknowledgment
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&ack) != nil || decoder.Decode(new(interface{})) != io.EOF {
		return false
	}
	node := snapshot.Annotations[CheckpointNodeAnnotation]
	if node == "" || (snapshot.Status.SourceNodeName != "" && snapshot.Status.SourceNodeName != node) {
		return false
	}
	op := snapshot.Annotations[CheckpointOperationAnnotation]
	deadline, err := time.Parse(time.RFC3339Nano, snapshot.Annotations[CheckpointDeadlineAnnotation])
	return err == nil && !deadline.IsZero() && !now.Before(deadline) && op != "" && ack.SnapshotUID == string(snapshot.UID) && ack.Generation == snapshot.Generation && ack.NodeName == node && ack.OperationID == op
}
