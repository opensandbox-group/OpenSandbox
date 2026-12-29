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
	"encoding/json"
	"os"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A real metav1.Time API round trip discards fractional seconds. The claim's
// durable intent must still match the persisted operation and reach Ready.
func TestWarmExecutorSubsecondClockSurvivesStatusRoundTrip(t *testing.T) {
	w, request, _ := warmExecutorFixture(t)
	now := request.CreationTimestamp.Add(5*time.Minute + 145319154*time.Nanosecond)
	w.Checkpoint.Now = func() time.Time { return now }
	base := w.Checkpoint.Client.(client.WithWatch)
	w.Checkpoint.Client = interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if m, ok := obj.(*sandboxv1alpha1.WarmMapping); ok && sub == "status" {
			raw, err := json.Marshal(m)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, m))
		}
		return c.SubResource(sub).Update(ctx, obj, opts...)
	}})
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, ready.Status.Phase)
	require.False(t, ready.Status.CleanupPending)
	record := executorRecord(t, w, ready)
	require.True(t, record.MutationsFinished)
	require.True(t, record.Owner.StartedAt.Equal(ready.Status.StartTime.Time))
	require.NoError(t, w.Runtime.Verify(context.Background(), record))
}

// Historical unstarted intent may differ solely by API timestamp precision.
// It can release its consumer on deletion, never authorize replay or a foreign
// operation. Sealed/started records retain their strict ownership fence.
func TestWarmExecutorDeletesLegacySubsecondPreparationOnly(t *testing.T) {
	for _, mode := range []string{"preparation", "foreign-binding", "foreign-runtime", "other-second", "sealed", "started"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			w, request, store := warmExecutorFixture(t)
			claimed, err := w.claimOperation(ctx, request)
			require.NoError(t, err)
			record := executorRecord(t, w, claimed)
			record.Owner.StartedAt = record.Owner.StartedAt.Add(145319154 * time.Nanosecond)
			switch mode {
			case "foreign-binding":
				record.Owner.Binding.SnapshotUID = "foreign-snapshot"
			case "foreign-runtime":
				record.Owner.Runtime.Namespace = "foreign-runtime"
			case "other-second":
				record.Owner.StartedAt = record.Owner.StartedAt.Add(time.Second)
			case "sealed", "started":
				publication, err := w.verifyPublication(ctx, record.Owner)
				require.NoError(t, err)
				record.Content, record.PreparationOnly = publication.Content, false
				record.MutationsStarted = mode == "started"
			}
			journal := WarmJournal{RootDir: w.Checkpoint.scratchDir() + string(os.PathSeparator) + ".warm-journals"}
			path, err := journal.recordPath(record.Owner.Identity)
			require.NoError(t, err)
			raw, err := json.Marshal(record)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, raw, 0o600))
			claimed.Status.Phase = sandboxv1alpha1.WarmMappingPhaseFailed
			claimed.Status.CleanupPending = true
			require.NoError(t, w.Checkpoint.Client.Status().Update(ctx, claimed))
			require.NoError(t, w.Checkpoint.Client.Delete(ctx, claimed))
			err = w.ProcessMapping(ctx, claimed)
			got := &sandboxv1alpha1.WarmMapping{}
			getErr := w.Checkpoint.APIReader.Get(ctx, client.ObjectKeyFromObject(claimed), got)
			if mode == "preparation" {
				require.NoError(t, err)
				require.True(t, apierrors.IsNotFound(getErr))
			} else {
				require.Error(t, err)
				require.NoError(t, getErr)
				require.Contains(t, got.Finalizers, snapshotuse.WarmConsumerFinalizer)
			}
			require.Empty(t, store.images)
			require.Len(t, store.leases, 1, "source retention lease must remain intact")
			retained, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, raw, retained, "historical audit intent must remain unchanged")
		})
	}
}
