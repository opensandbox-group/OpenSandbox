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
	"context"
	"os"
	"strings"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestWarmConsumerPreventsNodePublicationCleanup(t *testing.T) {
	for _, phase := range []sandboxv1alpha1.WarmMappingPhase{"", sandboxv1alpha1.WarmMappingPhasePending, sandboxv1alpha1.WarmMappingPhaseReady, sandboxv1alpha1.WarmMappingPhaseFailed} {
		t.Run(string(phase), func(t *testing.T) {
			a, snapshot, journal, record, path := cleanupAgentFixture(t)
			mapping := &sandboxv1alpha1.WarmMapping{ObjectMeta: metav1.ObjectMeta{Name: "warm", Namespace: snapshot.Namespace, UID: "warm-uid", Generation: 1}, Spec: sandboxv1alpha1.WarmMappingSpec{SnapshotName: snapshot.Name, NodeName: "node-221"}, Status: sandboxv1alpha1.WarmMappingStatus{Phase: phase}}
			if phase != "" {
				mapping.Status.Binding = &sandboxv1alpha1.WarmSnapshotBinding{SnapshotName: snapshot.Name, SnapshotUID: string(snapshot.UID), SnapshotGeneration: snapshot.Generation, SourceNodeName: "node-221", RuntimeClassName: "kata-fc", ManifestDigest: "sha256:" + strings.Repeat("a", 64), ArtifactDigest: "sha256:" + strings.Repeat("b", 64), ArtifactSizeBytes: 123}
			}
			require.NoError(t, a.Client.Create(context.Background(), mapping))
			require.ErrorIs(t, a.ProcessSnapshot(context.Background(), snapshot), errSnapshotCleanupPending)
			_, err := os.Stat(path)
			require.NoError(t, err, "warm consumer lost source publication")
			current := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
			require.False(t, snapshotuse.CleanupAcknowledged(current, time.Now()))
			persisted, err := journal.Load(context.Background(), record.Owner.Identity)
			require.NoError(t, err)
			require.False(t, persisted.CleanupStarted)
		})
	}
}
