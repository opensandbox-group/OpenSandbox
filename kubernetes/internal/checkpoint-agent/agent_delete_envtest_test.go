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
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The fake client does not bump metadata.generation for a finalizer DELETE.
func TestSnapshotCleanupKubernetesDeleteGeneration(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Skip("requires Kubernetes envtest binaries in KUBEBUILDER_ASSETS")
	}
	e := &envtest.Environment{BinaryAssetsDirectory: assets, CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	cfg, err := e.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "snapshot-cleanup-delete-generation"}}
	require.NoError(t, c.Create(ctx, ns))
	for _, tc := range []struct {
		name                string
		mutated, unfinished bool
	}{{name: "finished"}, {name: "unfinished", unfinished: true}, {name: "changed-spec", mutated: true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := claimFixture()
			s.ObjectMeta = metav1.ObjectMeta{Namespace: ns.Name, Name: tc.name, Finalizers: []string{nodeSnapshotCleanupFinalizer}}
			require.NoError(t, c.Create(ctx, s))
			gen := s.Generation
			require.Positive(t, gen)
			s.Annotations = map[string]string{ClaimAgentAnnotation: "previous-agent", ClaimNodeAnnotation: "node-221", ClaimOperationAnnotation: fmt.Sprintf("%s-%d", s.UID, gen), ClaimDeadlineAnnotation: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)}
			require.NoError(t, c.Update(ctx, s))
			require.Equal(t, gen, s.Generation)
			a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "replacement-agent", ScratchDir: t.TempDir(), Namespace: ns.Name, RuntimeClassAllowList: []string{"kata-fc"}}
			j, r, err := a.publicationIntent(s, NewFileArtifactStore(a.ScratchDir))
			require.NoError(t, err)
			r.PublisherFinished = !tc.unfinished
			require.NoError(t, j.Save(ctx, r))
			owned := filepath.Join(a.ScratchDir, string(s.UID), "checkpoint", "memory")
			writeFile(t, owned, "checkpoint fixture")
			if tc.mutated {
				s.Spec.SandboxName = "changed-source"
				require.NoError(t, c.Update(ctx, s))
				require.Equal(t, gen+1, s.Generation)
			}
			before := s.Generation
			key := client.ObjectKeyFromObject(s)
			require.NoError(t, c.Delete(ctx, s))
			require.NoError(t, c.Get(ctx, key, s))
			require.Equal(t, before+1, s.Generation)
			require.False(t, s.DeletionTimestamp.IsZero())
			err = a.ProcessSnapshot(ctx, s)
			if tc.mutated || tc.unfinished {
				require.Error(t, err)
				if tc.unfinished {
					require.ErrorIs(t, err, errSnapshotCleanupPending)
				}
				require.FileExists(t, owned)
				require.NoError(t, c.Get(ctx, key, s))
				require.Empty(t, s.Annotations[snapshotuse.CleanupAckAnnotation])
				return
			}
			require.NoError(t, err)
			require.NoFileExists(t, owned)
			require.NoError(t, c.Get(ctx, key, s))
			require.True(t, snapshotuse.CleanupAcknowledged(s, time.Now()))
			require.Contains(t, s.Finalizers, nodeSnapshotCleanupFinalizer)
			got, err := j.Load(ctx, r.Owner.Identity)
			require.NoError(t, err)
			require.True(t, got.CleanupComplete)
			require.NoError(t, a.ProcessSnapshot(ctx, s))
		})
	}
}
