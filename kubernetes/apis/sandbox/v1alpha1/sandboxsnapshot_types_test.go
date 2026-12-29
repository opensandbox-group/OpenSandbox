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

package v1alpha1

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSandboxSnapshotSpec_DecodesLegacyRootfsObjectWithoutPolicy(t *testing.T) {
	var snapshot SandboxSnapshot
	require.NoError(t, json.Unmarshal([]byte(`{
		"apiVersion":"sandbox.opensandbox.io/v1alpha1",
		"kind":"SandboxSnapshot",
		"metadata":{"name":"legacy-snapshot"},
		"spec":{"sandboxName":"sandbox-001"}
	}`), &snapshot))

	require.Equal(t, "sandbox-001", snapshot.Spec.SandboxName)
	require.Empty(t, snapshot.Spec.Policy.Type)
	require.Empty(t, snapshot.Spec.RuntimeClassName)
}

func TestSandboxSnapshot_VMSnapshotMetadataRoundTripsAndDeepCopies(t *testing.T) {
	snapshot := SandboxSnapshot{
		Spec: SandboxSnapshotSpec{
			SandboxName:      "sandbox-vm-001",
			Policy:           SnapshotPolicy{Type: SnapshotPolicyTypeVMSnapshot},
			RuntimeClassName: "kata-firecracker",
		},
		Status: SandboxSnapshotStatus{
			ArtifactURI:       "s3://snapshots/sandbox-vm-001",
			ArtifactSizeBytes: 4096,
			ArchiveSha256:     "sha256:abc123",
			ArtifactMediaType: "application/vnd.oci.image.index.v1+json",
			RuntimeFingerprint: &RuntimeFingerprint{
				RuntimeClassName:    "kata-firecracker",
				KataCommit:          "kata-commit",
				KataPatchSetDigest:  "sha256:patches",
				FirecrackerVersion:  "v1.8.0",
				GuestKernelDigest:   "sha256:kernel",
				GuestRootfsDigest:   "sha256:rootfs",
				KataAgentDigest:     "sha256:agent",
				ContainerdVersion:   "2.2.0",
				RuntimeConfigDigest: "sha256:config",
				CPUFeatureSet:       "x86_64-avx2-pool",
			},
			Resources: &ResourceSpec{CPU: 2000, Memory: 4096},
			ErrorCode: "CHECKPOINT_TIMEOUT",
		},
	}

	encoded, err := json.Marshal(snapshot)
	require.NoError(t, err)

	var decoded SandboxSnapshot
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, snapshot.Spec.Policy.Type, decoded.Spec.Policy.Type)
	require.Equal(t, snapshot.Spec.RuntimeClassName, decoded.Spec.RuntimeClassName)
	require.Equal(t, snapshot.Status.ArtifactURI, decoded.Status.ArtifactURI)
	require.Equal(t, snapshot.Status.ArtifactSizeBytes, decoded.Status.ArtifactSizeBytes)
	require.Equal(t, snapshot.Status.ArchiveSha256, decoded.Status.ArchiveSha256)
	require.Equal(t, snapshot.Status.ArtifactMediaType, decoded.Status.ArtifactMediaType)
	require.Equal(t, snapshot.Status.RuntimeFingerprint, decoded.Status.RuntimeFingerprint)
	require.Equal(t, snapshot.Status.Resources, decoded.Status.Resources)
	require.Equal(t, snapshot.Status.ErrorCode, decoded.Status.ErrorCode)

	copy := snapshot.DeepCopy()
	require.NotSame(t, &snapshot, copy)
	require.NotSame(t, snapshot.Status.RuntimeFingerprint, copy.Status.RuntimeFingerprint)
	require.NotSame(t, snapshot.Status.Resources, copy.Status.Resources)
	copy.Status.RuntimeFingerprint.KataCommit = "changed"
	copy.Status.Resources.CPU = 1000
	require.Equal(t, "kata-commit", snapshot.Status.RuntimeFingerprint.KataCommit)
	require.Equal(t, int64(2000), snapshot.Status.Resources.CPU)
}

func TestSandboxSnapshotCRDSchema_ContainsVMSnapshotContract(t *testing.T) {
	crdPath := filepath.Join("..", "..", "..", "config", "crd", "bases", "sandbox.opensandbox.io_sandboxsnapshots.yaml")
	contents, err := os.ReadFile(crdPath)
	require.NoError(t, err)
	crd := string(contents)

	for _, field := range []string{
		"policy:",
		"runtimeClassName:",
		"artifactUri:",
		"artifactSizeBytes:",
		"archiveSha256:",
		"artifactMediaType:",
		"runtimeFingerprint:",
		"resources:",
		"errorCode:",
	} {
		require.Contains(t, crd, field)
	}
}
