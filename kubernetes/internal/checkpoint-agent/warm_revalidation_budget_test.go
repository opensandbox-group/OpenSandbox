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
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A retained 21-GiB publication cannot always finish full validation in thirty
// seconds. Exercise a real longer-running node measurement, under a shorter
// caller deadline, while ensuring it neither renews the import nor replays it.
func TestWarmExecutorRetainedVerificationCanExceedThirtySeconds(t *testing.T) {
	w, request, _ := warmExecutorFixture(t)
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
	original := ready.Status.DeepCopy()
	w.Checkpoint.Now = func() time.Time { return request.CreationTimestamp.Add(time.Hour) }
	measure := w.MeasureRuntime
	w.MeasureRuntime = func(ctx context.Context, class string) (WarmRuntimeMeasurement, error) {
		timer := time.NewTimer(31 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return WarmRuntimeMeasurement{}, ctx.Err()
		case <-timer.C:
			return measure(ctx, class)
		}
	}
	w.Runtime.Importer.Runner = func(context.Context, string, ...string) ([]byte, error) {
		t.Error("retained verification replayed import")
		return nil, context.Canceled
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	require.NoError(t, w.ProcessMapping(ctx, ready))
	current := executorMapping(t, w, client.ObjectKeyFromObject(ready))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, current.Status.Phase)
	require.Equal(t, original.OperationID, current.Status.OperationID)
	require.Equal(t, original.StartTime, current.Status.StartTime)
	require.Equal(t, original.Deadline, current.Status.Deadline)
	require.Equal(t, original.CompletionTime, current.Status.CompletionTime)
}

func TestWarmExecutorRetainedVerificationHonorsCallerCancellation(t *testing.T) {
	w, request, _ := warmExecutorFixture(t)
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
	before := executorRecord(t, w, ready)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.MeasureRuntime = func(ctx context.Context, _ string) (WarmRuntimeMeasurement, error) {
		cancel()
		<-ctx.Done()
		return WarmRuntimeMeasurement{}, ctx.Err()
	}
	w.Runtime.Importer.Runner = func(context.Context, string, ...string) ([]byte, error) {
		t.Error("canceled retained verification replayed import")
		return nil, context.Canceled
	}
	require.ErrorIs(t, w.ProcessMapping(ctx, ready), context.Canceled)
	require.Equal(t, before, executorRecord(t, w, ready), "caller cancellation changed the sealed operation")
}
