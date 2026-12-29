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
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A usable real directory must be measured; inventing a default capacity or
// ignoring filesystem errors would allow imports on an unreadable mount.
func TestWarmSpaceMeasuresRealFilesystemAndRejectsMissingPath(t *testing.T) {
	root := t.TempDir()
	available, err := availableDiskBytes(root)
	require.NoError(t, err)
	require.Positive(t, available)
	require.NoError(t, (&WarmAgent{}).checkWarmSpace(context.Background(), root, 1, 1))
	_, err = availableDiskBytes(filepath.Join(root, "missing"))
	require.Error(t, err)
}

// The OCI index descriptor can be tiny while its transitive content is large.
// Omitting the factor or measuring only the index breaks these boundaries.
func TestWarmSpaceUsesTwiceTheLargerVerifiedSize(t *testing.T) {
	for _, tc := range []struct {
		name            string
		artifact, total int64
		available       uint64
		wantError       bool
	}{
		{"content-low", 3, 12, 23, true}, {"content-boundary", 3, 12, 24, false},
		{"artifact-low", 12, 3, 23, true}, {"artifact-boundary", 12, 3, 24, false},
		{"zero-artifact", 0, 12, 100, true}, {"zero-total", 12, 0, 100, true},
		{"negative-total", 12, -1, 100, true}, {"no-overflow", math.MaxInt64, math.MaxInt64, math.MaxUint64 - 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &WarmAgent{AvailableBytes: func(path string) (uint64, error) { require.Equal(t, "checkpoint-tmp", path); return tc.available, nil }}
			err := w.checkWarmSpace(context.Background(), "checkpoint-tmp", tc.artifact, tc.total)
			if tc.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestWarmSpaceRejectsUnreadableAndCanceledMeasurement(t *testing.T) {
	w := &WarmAgent{AvailableBytes: func(string) (uint64, error) { return 0, errors.New("measurement denied") }}
	require.Error(t, w.checkWarmSpace(context.Background(), "checkpoint-tmp", 1, 12))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.AvailableBytes = func(string) (uint64, error) { t.Fatal("measured after cancellation"); return 100, nil }
	require.ErrorIs(t, w.checkWarmSpace(ctx, "checkpoint-tmp", 1, 12), context.Canceled)
	ctx, cancel = context.WithCancel(context.Background())
	w.AvailableBytes = func(string) (uint64, error) { cancel(); return 100, nil }
	require.ErrorIs(t, w.checkWarmSpace(ctx, "checkpoint-tmp", 1, 12), context.Canceled)
}

func TestWarmExecutorSpaceFailureHasNoRuntimeEffectsAndCanDelete(t *testing.T) {
	for _, mode := range []string{"insufficient", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			w, request, store := warmExecutorFixture(t)
			initialLeases, err := json.Marshal(store.leases)
			require.NoError(t, err)
			w.AvailableBytes = func(path string) (uint64, error) {
				require.Equal(t, w.Checkpoint.scratchDir(), path)
				if mode == "unreadable" {
					return 0, errors.New("space unavailable at private-storage-path")
				}
				return 0, nil
			}
			err = w.ProcessMapping(context.Background(), request)
			require.Error(t, err)
			current := executorMapping(t, w, client.ObjectKeyFromObject(request))
			require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, current.Status.Phase)
			require.Equal(t, "WARM_FAILED", current.Status.ErrorCode)
			require.True(t, strings.Contains(current.Status.ErrorMessage, "disk") || strings.Contains(current.Status.ErrorMessage, "space"), "failure: %v; status: %s", err, current.Status.ErrorMessage)
			require.NotContains(t, current.Status.ErrorMessage, "private-storage-path")
			require.False(t, current.Status.CleanupPending)
			record := executorRecord(t, w, current)
			require.False(t, record.MutationsStarted)
			require.Empty(t, store.images)
			leasesAfterFailure, err := json.Marshal(store.leases)
			require.NoError(t, err)
			require.JSONEq(t, string(initialLeases), string(leasesAfterFailure), "pre-existing source lease must be preserved")
			require.NoError(t, w.Checkpoint.Client.Delete(context.Background(), current))
			require.NoError(t, w.ProcessMapping(context.Background(), current))
			absent := &sandboxv1alpha1.WarmMapping{}
			require.Error(t, w.Checkpoint.Client.Get(context.Background(), client.ObjectKeyFromObject(current), absent))
			leasesAfterDeletion, err := json.Marshal(store.leases)
			require.NoError(t, err)
			require.JSONEq(t, string(initialLeases), string(leasesAfterDeletion))
		})
	}
}
