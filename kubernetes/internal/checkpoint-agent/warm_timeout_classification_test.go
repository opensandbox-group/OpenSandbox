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
	"errors"
	"fmt"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestWarmFailureClassifiesDeadlineWithoutChangingOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		cause      error
	}{
		{"context", "WARM_TIMEOUT", context.DeadlineExceeded},
		{"wrapped-context", "WARM_TIMEOUT", fmt.Errorf("private-path: %w", context.DeadlineExceeded)},
		{"grpc", "WARM_TIMEOUT", status.Error(codes.DeadlineExceeded, "private-runtime-path")},
		{"wrapped-grpc", "WARM_TIMEOUT", fmt.Errorf("private-path: %w", status.Error(codes.DeadlineExceeded, "private-runtime-path"))},
		{"joined-context", "WARM_TIMEOUT", errors.Join(errors.New("private-path"), context.DeadlineExceeded)},
		{"joined-grpc", "WARM_TIMEOUT", errors.Join(errors.New("private-path"), status.Error(codes.DeadlineExceeded, "private-runtime-path"))},
		{"uncertain-context", "WARM_OPERATION_UNCERTAIN", errors.Join(errWarmUncertain, context.DeadlineExceeded)},
		{"uncertain-grpc", "WARM_OPERATION_UNCERTAIN", errors.Join(errWarmUncertain, status.Error(codes.DeadlineExceeded, "private-runtime-path"))},
		{"ordinary", "WARM_FAILED", errors.New("private-path")},
		{"deadline-text-only", "WARM_FAILED", errors.New("private-path: deadline exceeded")},
		{"context-canceled", "WARM_FAILED", context.Canceled},
		{"grpc-canceled", "WARM_FAILED", status.Error(codes.Canceled, "private-runtime-path")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, pending := range []bool{false, true} {
				t.Run(fmt.Sprint(pending), func(t *testing.T) {
					w, request, _ := warmExecutorFixture(t)
					claimed, err := w.claimOperation(context.Background(), request)
					require.NoError(t, err)
					before := claimed.DeepCopy()
					record := executorRecord(t, w, claimed)
					err = w.failMapping(context.Background(), claimed, tc.cause, pending)
					require.ErrorIs(t, err, tc.cause)
					failed := executorMapping(t, w, client.ObjectKeyFromObject(claimed))
					require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, failed.Status.Phase)
					require.Equal(t, tc.code, failed.Status.ErrorCode)
					require.NotContains(t, failed.Status.ErrorMessage, "private")
					if tc.code == "WARM_TIMEOUT" {
						require.Equal(t, "Snapshot preparation exceeded its absolute deadline.", failed.Status.ErrorMessage)
					}
					require.Equal(t, pending, failed.Status.CleanupPending)
					require.Equal(t, before.Status.Deadline, failed.Status.Deadline)
					require.Equal(t, before.Status.Binding, failed.Status.Binding)
					require.Equal(t, before.Status.OperationID, failed.Status.OperationID)
					require.Equal(t, before.Finalizers, failed.Finalizers)
					require.Equal(t, record, executorRecord(t, w, failed))
					require.Nil(t, failed.Status.CompletionTime)
				})
			}
		})
	}
}

func TestWarmFinalFenceDeadlineHasTypedCause(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprint(missing), func(t *testing.T) {
			w, request, _ := warmExecutorFixture(t)
			claimed, err := w.claimOperation(context.Background(), request)
			require.NoError(t, err)
			w.Checkpoint.Now = func() time.Time { return claimed.Status.Deadline.Add(time.Second) }
			if missing {
				claimed.Status.Deadline = nil
				require.NoError(t, w.Checkpoint.Client.Status().Update(context.Background(), claimed))
			}
			_, err = w.fenceActiveMapping(context.Background(), claimed, true)
			require.ErrorContains(t, err, "warm operation absolute deadline expired")
			if missing {
				require.NotErrorIs(t, err, context.DeadlineExceeded)
			} else {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			}
		})
	}
}

func TestWarmPrepareExpiredDeadlineHasTypedCause(t *testing.T) {
	x, record, layout, _ := warmRuntimeFixture(t)
	record.Owner.StartedAt = time.Now().UTC().Add(-30 * time.Minute)
	record.Owner.Deadline = record.Owner.StartedAt.Add(15 * time.Minute)
	err := x.Prepare(context.Background(), record, layout)
	require.ErrorContains(t, err, "warm import absolute deadline expired")
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
