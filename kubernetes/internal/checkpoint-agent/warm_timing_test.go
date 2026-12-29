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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func warmTimingContext() (context.Context, *bytes.Buffer) {
	var output bytes.Buffer
	var mu sync.Mutex
	logger := funcr.NewJSON(func(line string) {
		mu.Lock()
		defer mu.Unlock()
		output.WriteString(line + "\n")
	}, funcr.Options{})
	return log.IntoContext(context.Background(), logger), &output
}

func TestWarmTimingWaitingChild(t *testing.T) {
	if os.Getenv("OSB_TEST_WARM_TIMING_CHILD") != "1" {
		t.Skip("subprocess used to observe cancellation of an external command")
	}
	for {
		time.Sleep(time.Hour)
	}
}

// exec.CommandContext returns an ExitError when it kills a running importer,
// rather than wrapping ctx.Err. The span must retain the cancellation reason.
func TestWarmTimingClassifiesKilledExternalProcess(t *testing.T) {
	for _, outcome := range []string{"canceled", "deadline_exceeded"} {
		t.Run(outcome, func(t *testing.T) {
			w, request, _ := warmExecutorFixture(t)
			claimed, err := w.claimOperation(context.Background(), request)
			require.NoError(t, err)
			owner, err := w.recordedOwner(claimed)
			require.NoError(t, err)
			logged, output := warmTimingContext()
			var ctx context.Context
			var cancel context.CancelFunc
			if outcome == "canceled" {
				ctx, cancel = context.WithCancel(logged)
			} else {
				ctx, cancel = context.WithTimeout(logged, 500*time.Millisecond)
			}
			defer cancel()
			finish := beginWarmStage(ctx, owner, "runtime_import")
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWarmTimingWaitingChild$", "-test.timeout=1m")
			cmd.Env = append(os.Environ(), "OSB_TEST_WARM_TIMING_CHILD=1")
			require.NoError(t, cmd.Start())
			if outcome == "canceled" {
				cancel()
			}
			err = cmd.Wait()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.NotErrorIs(t, err, ctx.Err(), "exercise the external-command error shape")
			finish(err)
			events := warmTimingEvents(t, output, claimed)
			require.Len(t, events, 2)
			require.Equal(t, outcome, events[1]["outcome"])
		})
	}
}

func warmTimingEvents(t *testing.T, output *bytes.Buffer, mapping *sandboxv1alpha1.WarmMapping) []map[string]any {
	t.Helper()
	var events []map[string]any
	open := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		if line == "" {
			continue
		}
		var event map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		if event["msg"] != "warm stage started" && event["msg"] != "warm stage finished" {
			continue
		}
		require.Equal(t, mapping.Namespace, event["namespace"])
		require.Equal(t, mapping.Name, event["mapping"])
		require.Equal(t, string(mapping.UID), event["mappingUID"])
		require.Equal(t, float64(mapping.Status.OperationGeneration), event["generation"])
		require.Equal(t, mapping.Status.OperationID, event["operationID"])
		require.Equal(t, mapping.Status.Binding.SnapshotUID, event["sourceSnapshotUID"])
		require.Equal(t, mapping.Status.NodeName, event["node"])
		_, err := time.Parse(time.RFC3339Nano, event["startedAtUTC"].(string))
		require.NoError(t, err)
		require.IsType(t, float64(0), event["originalDeadlineRemainingSeconds"])
		key := event["startedAtUTC"].(string) + ":" + event["stage"].(string)
		if event["msg"] == "warm stage started" {
			require.NotContains(t, open, key)
			open[key] = event["stage"].(string)
		} else {
			require.Contains(t, open, key, "stage finished without its matching start")
			delete(open, key)
			require.GreaterOrEqual(t, event["elapsedSeconds"].(float64), float64(0))
		}
		events = append(events, event)
	}
	require.NotEmpty(t, events, "warm operations expose no stage timing evidence")
	require.Empty(t, open, "completed executor call left an unfinished timing span")
	return events
}

// Removing any production span must hide a real gate in this complete flow.
// The fixture executes file verification, durable journals and runtime RPCs.
func TestWarmTimingCoversReadyGatesWithOperationIdentity(t *testing.T) {
	w, request, _ := warmExecutorFixture(t)
	ctx, output := warmTimingContext()
	require.NoError(t, w.ProcessMapping(ctx, request))
	ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, ready.Status.Phase)
	require.True(t, request.CreationTimestamp.Add(15*time.Minute).Equal(ready.Status.Deadline.Time))
	events := warmTimingEvents(t, output, ready)
	var starts, finishes []string
	for _, event := range events {
		if event["msg"] == "warm stage started" {
			starts = append(starts, event["stage"].(string))
		} else {
			finishes = append(finishes, event["stage"].(string))
			require.Equal(t, "succeeded", event["outcome"])
		}
	}
	want := []string{"publication_initial", "publication_files", "publication_measurement", "runtime_prepare", "runtime_transport", "runtime_content_existing", "runtime_import", "runtime_content_imported", "runtime_metadata", "runtime_completion", "publication_revalidate", "publication_files", "publication_measurement", "runtime_verify", "source_final_fence", "mapping_final_fence", "ready_status_update"}
	for range 2 {
		want = append(want, "publication_resolver_inventory", "publication_archive_inventory", "publication_oci_inventory")
	}
	require.ElementsMatch(t, want, starts)
	// Prepare and final fences remain ordered; the two final read-only checks
	// may interleave but both must finish before the authoritative source fence.
	var outerStarts []string
	for _, stage := range starts {
		if stage != "publication_resolver_inventory" && stage != "publication_archive_inventory" && stage != "publication_oci_inventory" {
			outerStarts = append(outerStarts, stage)
		}
	}
	require.Equal(t, want[:4], outerStarts[:4])
	require.ElementsMatch(t, []string{"runtime_transport", "runtime_content_existing"}, outerStarts[4:6])
	require.Equal(t, want[6:10], outerStarts[6:10])
	open := map[string]int{}
	for _, event := range events {
		stage := event["stage"].(string)
		if event["msg"] == "warm stage started" {
			if stage == "runtime_import" {
				require.Zero(t, open["runtime_transport"])
				require.Zero(t, open["runtime_content_existing"])
			}
			if stage == "source_final_fence" {
				require.Zero(t, open["publication_revalidate"])
				require.Zero(t, open["runtime_verify"])
			}
			open[stage]++
		} else {
			open[stage]--
		}
	}
	require.Equal(t, []string{"source_final_fence", "mapping_final_fence", "ready_status_update"}, starts[len(starts)-3:])
	require.ElementsMatch(t, want, finishes)
	require.True(t, executorRecord(t, w, ready).MutationsFinished)
}

// Failed import evidence must identify the unfinished write boundary without
// creating a positive completion receipt or beginning the Ready gates.
func TestWarmTimingReportsImportFailureWithoutCompletion(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	store.reject = "import"
	ctx, output := warmTimingContext()
	require.Error(t, w.ProcessMapping(ctx, request))
	failed := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, failed.Status.Phase)
	require.True(t, failed.Status.CleanupPending)
	r := executorRecord(t, w, failed)
	require.True(t, r.MutationsStarted)
	require.False(t, r.MutationsFinished)
	var failures []string
	for _, event := range warmTimingEvents(t, output, failed) {
		require.NotEqual(t, "publication_revalidate", event["stage"])
		require.NotEqual(t, "ready_status_update", event["stage"])
		if event["outcome"] == "failed" {
			failures = append(failures, event["stage"].(string))
		}
	}
	require.Equal(t, []string{"runtime_import", "runtime_prepare"}, failures)
}

// Error messages may contain paths or credentials. Timing classifies errors
// without serializing them, while the executor still returns the same cause.
func TestWarmTimingClassifiesFailuresWithoutLoggingPrivateErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		outcome string
	}{
		{"error", errors.New("measurement failed"), "failed"},
		{"canceled", context.Canceled, "canceled"},
		{"deadline", context.DeadlineExceeded, "deadline_exceeded"},
		{"grpc-canceled", status.Error(codes.Canceled, "private-runtime-path"), "canceled"},
		{"grpc-deadline", status.Error(codes.DeadlineExceeded, "private-runtime-path"), "deadline_exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, request, store := warmExecutorFixture(t)
			cause := fmt.Errorf("private-token-and-path: %w", tc.err)
			w.MeasureRuntime = func(context.Context, string) (WarmRuntimeMeasurement, error) { return WarmRuntimeMeasurement{}, cause }
			ctx, output := warmTimingContext()
			err := w.ProcessMapping(ctx, request)
			require.ErrorIs(t, err, cause)
			current := executorMapping(t, w, client.ObjectKeyFromObject(request))
			require.NotEqual(t, sandboxv1alpha1.WarmMappingPhaseReady, current.Status.Phase)
			require.Empty(t, store.images)
			require.NotContains(t, output.String(), "private-token-and-path")
			var failures []string
			for _, event := range warmTimingEvents(t, output, current) {
				if event["msg"] == "warm stage finished" && event["outcome"] != "succeeded" {
					require.Equal(t, tc.outcome, event["outcome"])
					failures = append(failures, event["stage"].(string))
				}
			}
			require.Equal(t, []string{"publication_measurement", "publication_initial"}, failures)
		})
	}
}
