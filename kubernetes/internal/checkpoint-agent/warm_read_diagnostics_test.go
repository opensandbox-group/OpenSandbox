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
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func warmReadEvents(t *testing.T, output *bytes.Buffer) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		if line == "" {
			continue
		}
		var event map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		events = append(events, event)
	}
	return events
}

// Missing executor scope, a shared counter, or a missing read boundary must
// break the evidence for this complete file/journal/RPC fixture.
func TestWarmReadDiagnosticsExecutorPasses(t *testing.T) {
	w, request, _ := warmExecutorFixture(t)
	ctx, output := warmTimingContext()
	require.NoError(t, w.ProcessMapping(ctx, request))
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	events := warmReadEvents(t, output)
	counts := map[string]map[string]float64{"initial": {}, "revalidate": {}}
	open := map[string]bool{}
	joined := map[string]bool{}
	for _, event := range events {
		stage, _ := event["stage"].(string)
		pass, _ := event["publicationPass"].(string)
		if strings.HasPrefix(stage, "runtime_") {
			require.Empty(t, pass, "runtime inherited publication scope")
			require.NotContains(t, event, "instrumentedReadBytes")
		}
		if stage == "publication_resolver_inventory" || stage == "publication_archive_inventory" || stage == "publication_oci_inventory" {
			require.Contains(t, counts, pass)
			require.Equal(t, current.Status.OperationID, event["operationID"])
			require.Equal(t, string(current.UID), event["mappingUID"])
			require.Equal(t, current.Status.Binding.SnapshotUID, event["sourceSnapshotUID"])
			key := pass + ":" + stage
			if event["msg"] == "warm stage started" {
				require.False(t, open[key])
				open[key] = true
			} else if event["msg"] == "warm stage finished" {
				require.True(t, open[key])
				delete(open, key)
				require.NotContains(t, counts[pass], stage)
				require.Equal(t, "succeeded", event["outcome"])
				require.Greater(t, event["instrumentedReadBytes"].(float64), float64(0))
				require.GreaterOrEqual(t, event["admissionDelaySeconds"].(float64), float64(0))
				counts[pass][stage] = event["instrumentedReadBytes"].(float64)
			}
		}
		if event["msg"] == "warm publication branches joined" {
			require.Empty(t, open, "summary preceded a reader exit")
			require.Len(t, event["startedBranches"], 3)
			require.Empty(t, event["unstartedBranches"])
			joined[pass] = true
		}
		if stage == "publication_files" && event["msg"] == "warm stage finished" {
			require.True(t, joined[pass], "parent finished before join summary")
		}
	}
	require.Len(t, counts["initial"], 3, "missing publication branch diagnostics")
	require.Equal(t, counts["initial"], counts["revalidate"], "pass counters accumulated or runtime bytes leaked")
	require.Len(t, joined, 2)
	require.Empty(t, open)
}

func TestWarmReadDiagnosticsDirectCallWithoutScope(t *testing.T) {
	w, owner, _, _, _, _ := warmPublicationFixture(t)
	ctx, output := warmTimingContext()
	_, err := w.verifyPublication(ctx, owner)
	require.NoError(t, err)
	for _, event := range warmReadEvents(t, output) {
		require.NotContains(t, event, "publicationPass")
		require.NotContains(t, event, "instrumentedReadBytes")
		require.NotEqual(t, "warm publication branches joined", event["msg"])
	}
	_, err = w.verifyPublication(context.Background(), owner)
	require.NoError(t, err)
}

type warmReadResultReader struct {
	data  string
	err   error
	calls int
}

func (r *warmReadResultReader) Read(p []byte) (int, error) {
	r.calls++
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, r.err
}

// Returning the input reader without the wrapper, counting len(p), or losing
// n on a simultaneous error breaks these reader boundary contracts.
func TestWarmReadDiagnosticsReaderSemantics(t *testing.T) {
	sentinel := errors.New("private-read-error")
	for _, tc := range []struct {
		name string
		data string
		err  error
	}{
		{"data", "abc", nil}, {"eof-data", "abc", io.EOF},
		{"error-data", "abc", sentinel}, {"empty", "", nil},
		{"empty-eof", "", io.EOF}, {"empty-error", "", sentinel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var counter atomic.Uint64
			ctx := context.WithValue(context.Background(), warmPublicationCounterKey{}, &counter)
			underlying := &warmReadResultReader{data: tc.data, err: tc.err}
			reader := warmPublicationReader(ctx, underlying)
			buffer := make([]byte, 10)
			n, err := reader.Read(buffer)
			require.Equal(t, len(tc.data), n)
			require.Equal(t, tc.err, err)
			require.Equal(t, tc.data, string(buffer[:n]))
			require.EqualValues(t, n, counter.Load())
			require.Equal(t, 1, underlying.calls)
		})
	}
	t.Run("short-reads-and-cancel", func(t *testing.T) {
		var counter atomic.Uint64
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ctx = context.WithValue(ctx, warmPublicationCounterKey{}, &counter)
		underlying := &warmReadResultReader{data: "abcdef"}
		reader := &contextReader{ctx: ctx, reader: warmPublicationReader(ctx, underlying)}
		for range 3 {
			n, err := reader.Read(make([]byte, 2))
			require.NoError(t, err)
			require.Equal(t, 2, n)
		}
		require.EqualValues(t, 6, counter.Load())
		cancel()
		n, err := reader.Read(make([]byte, 2))
		require.Zero(t, n)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 3, underlying.calls, "cancellation triggered an underlying read")
		require.EqualValues(t, 6, counter.Load())
	})
	underlying := strings.NewReader("plain")
	require.Same(t, underlying, warmPublicationReader(context.Background(), underlying))
}

// Counts are derived from fixture files and OCI descriptors, not from the
// instrumented reader itself. A second count of decoded tar or missing object
// wrapper will change the expected totals.
func TestWarmReadDiagnosticsFileByteAttribution(t *testing.T) {
	_, owner, _, _, record, _ := warmPublicationFixture(t)
	hex := strings.TrimPrefix(record.ManifestDigest, "sha256:")
	manifestInfo, err := os.Stat(filepath.Join(record.Owner.ResolverRoot, "restore-manifests", hex))
	require.NoError(t, err)
	resolverBytes := manifestInfo.Size()
	entries, err := os.ReadDir(filepath.Join(record.Owner.ResolverRoot, "artifacts", hex))
	require.NoError(t, err)
	for _, entry := range entries {
		info, err := entry.Info()
		require.NoError(t, err)
		resolverBytes += info.Size()
	}
	indexPath, err := FileArtifactPath(*record.OCI)
	require.NoError(t, err)
	indexRaw, err := os.ReadFile(indexPath)
	require.NoError(t, err)
	var index struct {
		Manifests []struct{ Size int64 }
	}
	require.NoError(t, json.Unmarshal(indexRaw, &index))
	markerInfo, err := os.Stat(filepath.Join(filepath.Dir(indexPath), "oci-layout"))
	require.NoError(t, err)
	ociBytes := 2*int64(len(indexRaw)) + markerInfo.Size()
	for _, descriptor := range index.Manifests {
		ociBytes += descriptor.Size
	}
	ctx, output := warmTimingContext()
	ctx = withWarmPublicationDiagnostics(ctx, owner, "initial")
	_, _, err = verifyWarmPublicationFiles(ctx, record)
	require.NoError(t, err)
	want := map[string]int64{
		"publication_resolver_inventory": resolverBytes,
		"publication_archive_inventory":  record.Archive.SizeBytes,
		"publication_oci_inventory":      ociBytes,
	}
	for _, event := range warmReadEvents(t, output) {
		if event["msg"] == "warm stage finished" {
			stage := event["stage"].(string)
			require.Equal(t, float64(want[stage]), event["instrumentedReadBytes"], stage)
			delete(want, stage)
		}
	}
	require.Empty(t, want)
}

func warmReadWait[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("diagnostic reader did not make progress")
		var zero T
		return zero
	}
}

func TestWarmReadDiagnosticsAdmissionPreservesTwoReaders(t *testing.T) {
	owner := WarmOwner{Deadline: time.Now().Add(15 * time.Minute)}
	ctx, output := warmTimingContext()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ctx = withWarmPublicationDiagnostics(ctx, owner, "revalidate")
	started := make(chan int, 3)
	releases := []chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
	check := func(id int) func(context.Context) error {
		return func(ctx context.Context) error {
			started <- id
			select {
			case <-releases[id]:
				_, err := io.Copy(io.Discard, warmPublicationReader(ctx, strings.NewReader("123")))
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	done := make(chan error, 1)
	go func() { done <- runWarmPublicationInventoryChecks(ctx, check(0), check(1), check(2)) }()
	t.Cleanup(func() { cancel() })
	first, second := warmReadWait(t, started), warmReadWait(t, started)
	require.ElementsMatch(t, []int{0, 1}, []int{first, second})
	waitStart := time.Now()
	// Hold both slots through an observable interval. A timer sampled only
	// after admission must not satisfy the queue-delay lower bound below.
	timer := time.NewTimer(20 * time.Millisecond)
	defer timer.Stop()
	select {
	case id := <-started:
		t.Fatalf("reader %d exceeded two slots", id)
	case <-timer.C:
	}
	minimumWait := time.Since(waitStart).Seconds()
	close(releases[1])
	require.Equal(t, 2, warmReadWait(t, started))
	close(releases[0])
	close(releases[2])
	require.NoError(t, warmReadWait(t, done))
	var found bool
	for _, event := range warmReadEvents(t, output) {
		if event["stage"] == "publication_oci_inventory" && event["msg"] == "warm stage started" {
			found = true
			require.GreaterOrEqual(t, event["admissionDelaySeconds"].(float64), minimumWait)
		}
	}
	require.True(t, found)
	require.NoError(t, ctx.Err())
}

func TestWarmReadDiagnosticsCancellationJoinsAndListsUnstarted(t *testing.T) {
	for _, mode := range []string{"failure", "canceled", "deadline", "pre-canceled"} {
		t.Run(mode, func(t *testing.T) {
			owner := WarmOwner{Deadline: time.Now().Add(15 * time.Minute)}
			ctx, output := warmTimingContext()
			var cancel context.CancelFunc
			if mode == "deadline" {
				ctx, cancel = context.WithTimeout(ctx, 200*time.Millisecond)
			} else {
				ctx, cancel = context.WithCancel(ctx)
			}
			defer cancel()
			ctx = withWarmPublicationDiagnostics(ctx, owner, "revalidate")
			started := make(chan struct{}, 2)
			canceled, release := make(chan struct{}), make(chan struct{})
			var queued atomic.Bool
			cause := errors.New("private-path-and-token")
			resolver := func(ctx context.Context) error {
				started <- struct{}{}
				<-ctx.Done()
				close(canceled)
				<-release
				return ctx.Err()
			}
			archive := func(ctx context.Context) error {
				started <- struct{}{}
				if mode == "failure" {
					// Ensure the resolver has entered before failing.
					<-started
					<-started
					return cause
				}
				<-ctx.Done()
				return ctx.Err()
			}
			if mode == "pre-canceled" {
				cancel()
			}
			done := make(chan error, 1)
			go func() {
				done <- runWarmPublicationInventoryChecks(ctx, resolver, archive, func(context.Context) error { queued.Store(true); return nil })
			}()
			if mode != "pre-canceled" {
				if mode != "failure" {
					warmReadWait(t, started)
					warmReadWait(t, started)
					if mode == "canceled" {
						cancel()
					}
				}
				warmReadWait(t, canceled)
				select {
				case err := <-done:
					t.Fatalf("returned before reader exit: %v", err)
				default:
				}
			}
			close(release)
			err := warmReadWait(t, done)
			wantErr, wantOutcome := error(context.Canceled), "canceled"
			if mode == "failure" {
				wantErr = cause
			} else if mode == "deadline" {
				wantErr, wantOutcome = context.DeadlineExceeded, "deadline_exceeded"
			}
			require.ErrorIs(t, err, wantErr)
			require.False(t, queued.Load())
			require.NotContains(t, output.String(), cause.Error())
			starts, finishes := map[string]int{}, map[string]int{}
			var joined bool
			for _, event := range warmReadEvents(t, output) {
				stage, _ := event["stage"].(string)
				switch event["msg"] {
				case "warm stage started":
					starts[stage]++
				case "warm stage finished":
					finishes[stage]++
					outcome := wantOutcome
					if mode == "failure" && stage == "publication_archive_inventory" {
						outcome = "failed"
					}
					require.Equal(t, outcome, event["outcome"])
				case "warm publication branches joined":
					joined = true
					require.Equal(t, starts, finishes)
					if mode == "pre-canceled" {
						require.Empty(t, event["startedBranches"])
						require.Len(t, event["unstartedBranches"], 3)
					} else {
						require.Len(t, event["startedBranches"], 2)
						require.Equal(t, []any{"publication_oci_inventory"}, event["unstartedBranches"])
					}
				}
			}
			require.True(t, joined)
			for _, count := range starts {
				require.Equal(t, 1, count)
			}
		})
	}
}

func TestWarmReadDiagnosticsConcurrentOperationsStayIndependent(t *testing.T) {
	owner := WarmOwner{Deadline: time.Now().Add(15 * time.Minute)}
	ctx, output := warmTimingContext()
	done := make(chan error, 2)
	for i, pass := range []string{"initial", "revalidate"} {
		go func() {
			localOwner := owner
			localOwner.Identity.OperationID = pass + "-operation"
			ctx := withWarmPublicationDiagnostics(ctx, localOwner, pass)
			check := func(ctx context.Context) error {
				_, err := io.Copy(io.Discard, warmPublicationReader(ctx, strings.NewReader(strings.Repeat("x", i+3))))
				return err
			}
			done <- runWarmPublicationInventoryChecks(ctx, check, check, check)
		}()
	}
	for range 2 {
		require.NoError(t, warmReadWait(t, done))
	}
	finished := 0
	for _, event := range warmReadEvents(t, output) {
		if event["msg"] == "warm stage finished" {
			finished++
			pass := event["publicationPass"].(string)
			require.Equal(t, pass+"-operation", event["operationID"])
			want := float64(3)
			if pass == "revalidate" {
				want = 4
			}
			require.Equal(t, want, event["instrumentedReadBytes"])
		}
	}
	require.Equal(t, 6, finished)
}
