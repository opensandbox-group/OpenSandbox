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

package file

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/marker"
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
	"github.com/alibaba/opensandbox/nodeagent/pkg/streamformat"
)

var errInjectedIO = errors.New("injected I/O error")

type testFSController struct {
	mu           sync.Mutex
	inodes       []os.FileInfo
	syncHook     func(path string) error
	openReadHook func(path string)
}

func (c *testFSController) ops() fsOps {
	base := fsOps{
		openNoFollow:            func(p string) (*os.File, error) { return os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o640) },
		openNoFollowRead:        os.Open,
		openNoFollowExisting:    func(p string) (*os.File, error) { return os.OpenFile(p, os.O_RDWR, 0) },
		createNoFollowExclusive: func(p string) (*os.File, error) { return os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640) },
		mkdirAllNoFollow:        os.MkdirAll,
		syncData:                func(f *os.File) error { return f.Sync() },
		renameNoReplace: func(oldPath, newPath string) error {
			if _, err := os.Lstat(newPath); err == nil {
				return api.Permanent(os.ErrExist)
			}
			return os.Rename(oldPath, newPath)
		},
		removeFile: os.Remove, syncDir: func(string) error { return nil },
		fileIdentity: func(info os.FileInfo) (uint64, uint64, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if i := slices.IndexFunc(c.inodes, func(p os.FileInfo) bool { return os.SameFile(p, info) }); i >= 0 {
				return 1, uint64(i + 1), nil
			}
			c.inodes = append(c.inodes, info)
			return 1, uint64(len(c.inodes)), nil
		},
	}
	if runtime.GOOS == "linux" {
		base = defaultFSOps()
	}
	origRead, origSync := base.openNoFollowRead, base.syncData
	hooks := func() (func(string), func(string) error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.openReadHook, c.syncHook
	}
	base.openNoFollowRead = func(path string) (*os.File, error) {
		if h, _ := hooks(); h != nil {
			h(path)
		}
		return origRead(path)
	}
	base.syncData = func(f *os.File) error {
		if _, h := hooks(); h != nil {
			if err := h(f.Name()); err != nil {
				return err
			}
		}
		return origSync(f)
	}
	return base
}

type hookedStateStore struct {
	*state.DB
	putHook func(stream state.SinkStream, commit func() error) error
	getErr  error
}

func (s *hookedStateStore) PutSinkStream(sinkName string, stream state.SinkStream) error {
	commit := func() error { return s.DB.PutSinkStream(sinkName, stream) }
	if s.putHook != nil {
		return s.putHook(stream, commit)
	}
	return commit()
}
func (s *hookedStateStore) GetSinkStream(sinkName, streamRef string) (state.SinkStream, bool, error) {
	if s.getErr != nil {
		return state.SinkStream{}, false, s.getErr
	}
	return s.DB.GetSinkStream(sinkName, streamRef)
}

func recStreamRef(uid string) api.StreamRef {
	return api.StreamRef{ID: streamformat.ContainerLogStreamID(uid, "sandbox"), Kind: api.RecordKindContainerLog}
}
func recBatch(uid, recordID, body string, ts time.Time) api.Batch {
	res := api.Resource{SandboxID: "sb-" + uid, ClusterName: "prod-a", Namespace: "team-a", PodName: "pod-" + uid, PodUID: uid, NodeName: "node-1", Container: "sandbox"}
	return api.Batch{StreamRef: recStreamRef(uid), Metadata: api.StreamMetadata{streamformat.ContainerLogDirectoryMetadata: "/var/log/pods/team-a_pod_uid/sandbox"}, Items: []api.BatchItem{{RecordID: recordID, Record: api.Record{Kind: api.RecordKindContainerLog, Timestamp: ts.UTC(), Body: []byte(body), Resource: res, Attributes: map[string]string{"stream": "stdout"}}}}}
}
func recEncodedBytes(b api.Batch) []byte { _, _, raw, _ := streamformat.EncodeBatch(b); return raw }
func recFinalizeReq(uid string, rev uint64, ts time.Time) api.FinalizeRequest {
	res := api.Resource{SandboxID: "sb-" + uid, ClusterName: "prod-a", Namespace: "team-a", PodName: "pod-" + uid, PodUID: uid, NodeName: "node-1", Container: "sandbox"}
	return api.FinalizeRequest{FinalizeID: fmt.Sprintf("fin-%s-%d", uid, rev), TargetID: "target", StreamRef: recStreamRef(uid), Revision: rev, CoverageStartedAt: ts.UTC().Truncate(time.Second), Resource: res, Metadata: api.StreamMetadata{streamformat.ContainerLogDirectoryMetadata: "/var/log/pods/team-a_pod_uid/sandbox"}, FinalizedAt: ts.Add(time.Minute).UTC().Truncate(time.Second)}
}
func openTestDB(t *testing.T) *state.DB {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
func testCfg(t *testing.T, maxFile, maxTotal int64) fileConfig {
	return fileConfig{Root: filepath.Join(t.TempDir(), "durable"), ClusterID: "prod-a", MaxFileBytes: maxFile, MaxFiles: 8, MaxTotalBytes: maxTotal}
}
func decodeMarkerFile(t *testing.T, path string) marker.Marker {
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m, err := marker.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestPlatformDefaultFSOpsContract(t *testing.T) {
	db := openTestDB(t)
	if s, err := newFileSink(fileConfig{ClusterID: "prod-a", MaxFileBytes: 1 << 20, MaxFiles: 2}, db); err != nil || s.Guarantee() != api.GuaranteeBestEffort {
		t.Fatalf("stdout sink err=%v guarantee=%v", err, s.Guarantee())
	}
	if sink, err := newFileSink(testCfg(t, 1<<20, 1<<24), db); runtime.GOOS != "linux" {
		if err == nil || api.IsRetryableError(err) {
			t.Fatalf("expected permanent non-Linux error, got %v", err)
		}
	} else if err != nil || sink.Close(context.Background()) != nil {
		t.Fatalf("linux newFileSink/Close err=%v", err)
	}
}

func TestEmptyGenerationZeroAndRolloverCrashFinalize(t *testing.T) {
	ts := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	encLen := int64(len(recEncodedBytes(recBatch("u-g1", "r1", "gen0-full", ts))))
	for _, tc := range []struct {
		uid, emptyFile string
		maxFile        int64
		targetGen      uint64
	}{{"u-g0", "sandbox.log", 1 << 20, 0}, {"u-g1", "sandbox.1.log", encLen*2 - 2, 1}} {
		t.Run(tc.uid, func(t *testing.T) {
			fsc, store, cfg := &testFSController{}, &hookedStateStore{DB: openTestDB(t)}, testCfg(t, tc.maxFile, 1<<24)
			sink, _ := newFileSinkWithFS(cfg, store, fsc.ops())
			if tc.targetGen == 1 && sink.Consume(context.Background(), recBatch(tc.uid, "r0", "gen0-full", ts)) != nil {
				t.Fatal("initial gen-0 Consume failed")
			}
			store.putHook = func(st state.SinkStream, commit func() error) error {
				if st.Generation == tc.targetGen && st.AppendIntent != nil {
					return errInjectedIO
				}
				return commit()
			}
			if err := sink.Consume(context.Background(), recBatch(tc.uid, "r1", "gen0-full", ts.Add(time.Second))); !errors.Is(err, errInjectedIO) {
				t.Fatalf("Consume err=%v", err)
			}
			_ = sink.Close(context.Background())
			store.putHook = nil
			recovered, _ := newFileSinkWithFS(cfg, store, fsc.ops())
			defer func() { _ = recovered.Close(context.Background()) }()
			dir := filepath.Join(recovered.cfg.Root, "prod-a", "team-a", "sb-"+tc.uid, tc.uid)
			if err := recovered.Finalize(context.Background(), recFinalizeReq(tc.uid, 1, ts)); err != nil {
				t.Fatalf("Finalize(%s) failed: %v", tc.uid, err)
			}
			if _, err := os.Stat(filepath.Join(dir, tc.emptyFile)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("0-byte %s remained: %v", tc.emptyFile, err)
			}
			if m1 := decodeMarkerFile(t, filepath.Join(dir, "sandbox.finalized.1.json")); len(m1.Objects) != int(tc.targetGen) {
				t.Fatalf("rev-1 marker=%+v", m1)
			}
			if tc.targetGen == 0 {
				if err := errors.Join(recovered.Consume(context.Background(), recBatch(tc.uid, "r2", "late", ts.Add(2*time.Second))), recovered.Finalize(context.Background(), recFinalizeReq(tc.uid, 2, ts))); err != nil {
					t.Fatalf("late rev-2 Consume/Finalize err=%v", err)
				}
				if m2 := decodeMarkerFile(t, filepath.Join(dir, "sandbox.finalized.2.json")); len(m2.Objects) != 1 || m2.Objects[0].Generation != 0 {
					t.Fatalf("rev-2 marker=%+v", m2)
				}
			}
		})
	}
}

func TestAmbiguousCheckpointAndReceiptDeduplicationAcrossRestart(t *testing.T) {
	ts := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	fsc, store, cfg := &testFSController{}, &hookedStateStore{DB: openTestDB(t)}, testCfg(t, 1<<20, 1<<24)
	sink, _ := newFileSinkWithFS(cfg, store, fsc.ops())
	b0, bA, b1, b2 := recBatch("u-r", "rec-0", "prefix", ts), recBatch("u-r", "rec-a", "adopted", ts.Add(time.Second)), recBatch("u-r", "rec-1", "same", ts.Add(2*time.Second)), recBatch("u-r", "rec-2", "same", ts.Add(2*time.Second))
	_ = sink.Consume(context.Background(), b0)
	adopted := false
	store.putHook = func(st state.SinkStream, commit func() error) error {
		if err := commit(); err != nil {
			return err
		}
		if st.AppendIntent == nil && (!adopted || store.getErr != nil) {
			adopted = true
			return errInjectedIO
		}
		return nil
	}
	if err := sink.Consume(context.Background(), bA); err != nil || !adopted {
		t.Fatalf("in-process adopt err=%v adopted=%t", err, adopted)
	}
	if store.getErr = errInjectedIO; !errors.Is(sink.Consume(context.Background(), b1), errInjectedIO) {
		t.Fatal("expected double-fault error")
	}
	_ = sink.Close(context.Background())
	store.putHook, store.getErr = nil, nil
	recovered, _ := newFileSinkWithFS(cfg, store, fsc.ops())
	if err := recovered.Consume(context.Background(), b1); err != nil || recovered.Close(context.Background()) != nil {
		t.Fatalf("replay after restart failed: %v", err)
	}
	third, _ := newFileSinkWithFS(cfg, store, fsc.ops())
	defer func() { _ = third.Close(context.Background()) }()
	if err := third.Consume(context.Background(), b2); err != nil {
		t.Fatalf("distinct RecordID Consume failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(third.cfg.Root, "prod-a", "team-a", "sb-u-r", "u-r", "sandbox.log"))
	if want := slices.Concat(recEncodedBytes(b0), recEncodedBytes(bA), recEncodedBytes(b1), recEncodedBytes(b2)); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("err=%v log bytes=%d (%q), want %d (%q)", err, len(got), got, len(want), want)
	}

	vmBatch := func(recID string, wall time.Time) api.Batch {
		res := api.Resource{SandboxID: "sb-u-vm", ClusterName: "prod-a", Namespace: "team-a", PodName: "pod-u-vm", PodUID: "u-vm", NodeName: "node-1"}
		return api.Batch{StreamRef: api.StreamRef{ID: "vm-console/u-vm", Kind: api.RecordKindVMConsole}, Metadata: api.StreamMetadata{"sandbox-uid": "u-vm"}, Items: []api.BatchItem{{RecordID: recID, Record: api.Record{Kind: api.RecordKindVMConsole, Timestamp: wall.UTC(), Body: []byte("booting...\r\n"), Resource: res}}}}
	}
	if err := third.Consume(context.Background(), vmBatch("vm-console:u-vm:1:12", ts)); err != nil || third.Close(context.Background()) != nil {
		t.Fatalf("initial vm-console Consume failed: %v", err)
	}
	fourth, _ := newFileSinkWithFS(cfg, store, fsc.ops())
	defer func() { _ = fourth.Close(context.Background()) }()
	if fourth.Consume(context.Background(), vmBatch("vm-console:u-vm:1:12", ts.Add(5*time.Minute))) != nil || fourth.Consume(context.Background(), vmBatch("vm-console:u-vm:1:24", ts.Add(6*time.Minute))) != nil {
		t.Fatal("vm-console replay or next chunk failed")
	}
	if vmGot, err := os.ReadFile(filepath.Join(fourth.cfg.Root, "prod-a", "_streams", string(api.RecordKindVMConsole), "team-a", "sb-u-vm", "u-vm", "console.log")); err != nil || string(vmGot) != "booting...\r\nbooting...\r\n" {
		t.Fatalf("vm-console err=%v got=%q", err, vmGot)
	}
}

func TestTornTemporaryMarkerRepairLiveAndAcrossRestart(t *testing.T) {
	ts := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	for _, mode := range []string{"live-partial", "restart-full-torn"} {
		t.Run(mode, func(t *testing.T) {
			fsc, store, cfg := &testFSController{}, &hookedStateStore{DB: openTestDB(t)}, testCfg(t, 1<<20, 1<<24)
			sink, _ := newFileSinkWithFS(cfg, store, fsc.ops())
			uid, req, b1 := "u-"+mode, recFinalizeReq("u-"+mode, 1, ts), recBatch("u-"+mode, "r1", "marker-payload", ts)
			_ = sink.Consume(context.Background(), b1)
			var tmpPath string
			fsc.syncHook = func(path string) error {
				if strings.HasSuffix(path, ".tmp") {
					tmpPath = path
					if orig, err := os.ReadFile(path); err == nil && len(orig) > 4 {
						if mode == "live-partial" {
							orig = orig[:len(orig)/2]
						} else {
							clear(orig[len(orig)/2:])
						}
						_ = os.WriteFile(path, orig, 0o640)
					}
					return errInjectedIO
				}
				return nil
			}
			if err := sink.Finalize(context.Background(), req); !errors.Is(err, errInjectedIO) || tmpPath == "" {
				t.Fatalf("first Finalize err=%v tmp=%q", err, tmpPath)
			}
			fsc.syncHook = nil
			target := sink
			if mode == "restart-full-torn" {
				_ = sink.Close(context.Background())
				st, _, _ := store.GetSinkStream(name, recStreamRef(uid).ID)
				rawMarker, _ := marker.Encode(marker.New(req, st.ClosedObjects))
				cfg.MaxTotalBytes = int64(len(recEncodedBytes(b1)) + len(rawMarker))
				target, _ = newFileSinkWithFS(cfg, store, fsc.ops())
			}
			defer func() { _ = target.Close(context.Background()) }()
			if err := target.Finalize(context.Background(), req); err != nil || target.lookupWriter(recStreamRef(uid).ID) != nil {
				t.Fatalf("repaired Finalize(%s) err=%v", mode, err)
			}
			if _, err := os.Stat(tmpPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("temporary marker remained: %v", err)
			}
		})
	}
}

func TestShardedStreamConcurrencyAndCapacityBudget(t *testing.T) {
	ts := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	fsc := &testFSController{}
	sink, _ := newFileSinkWithFS(testCfg(t, 1<<20, 1<<25), openTestDB(t), fsc.ops())
	defer func() { _ = sink.Close(context.Background()) }()
	uidA, uidB := "u-a", "u-b"
	for i := 0; sink.streamLock(recStreamRef(uidA).ID) == sink.streamLock(recStreamRef(uidB).ID); i++ {
		uidB = fmt.Sprintf("u-b-%d", i)
	}
	_ = sink.Consume(context.Background(), recBatch(uidA, "a1", "data-a", ts))
	enteredA, releaseA, errA, doneB := make(chan struct{}), make(chan struct{}), make(chan error, 1), make(chan error, 1)
	var once sync.Once
	fsc.openReadHook = func(path string) {
		if strings.Contains(path, uidA) && strings.HasSuffix(path, "sandbox.log") {
			once.Do(func() { close(enteredA); <-releaseA })
		}
	}
	go func() { errA <- sink.Finalize(context.Background(), recFinalizeReq(uidA, 1, ts)) }()
	<-enteredA
	go func() {
		for i := range 3 {
			if err := sink.Consume(context.Background(), recBatch(uidB, fmt.Sprintf("b-%d", i), "fast-b", ts)); err != nil {
				doneB <- err
				return
			}
		}
		doneB <- sink.Finalize(context.Background(), recFinalizeReq(uidB, 1, ts))
	}()
	if err := <-doneB; err != nil {
		close(releaseA)
		t.Fatalf("Stream B failed while Stream A was parked: %v", err)
	}
	close(releaseA)
	if err := <-errA; err != nil {
		t.Fatal(err)
	}
	maxTotal := int64(len(recEncodedBytes(recBatch("u-00", "r-0", strings.Repeat("p", 120), ts))) * 8)
	capped, _ := newFileSinkWithFS(testCfg(t, 1<<20, maxTotal), openTestDB(t), (&testFSController{}).ops())
	defer func() { _ = capped.Close(context.Background()) }()
	var wg sync.WaitGroup
	var okCount atomic.Int64
	for i := range 12 {
		wg.Go(func() {
			for j := range 3 {
				if err := capped.Consume(context.Background(), recBatch(fmt.Sprintf("u-%02d", i), fmt.Sprintf("r-%d", j), strings.Repeat("p", 120), ts)); err == nil {
					okCount.Add(1)
				} else if !api.IsRetryableError(err) {
					t.Errorf("unexpected permanent error: %v", err)
				}
			}
		})
	}
	wg.Wait()
	if used, err := measureCapacity(capped.cfg.Root); err != nil || used > maxTotal || okCount.Load() == 0 {
		t.Fatalf("capacity overshoot or 0 writes: used=%d limit=%d ok=%d err=%v", used, maxTotal, okCount.Load(), err)
	}
}

func TestReceiptDeduplicatesAcrossChangedBatchBoundaries(t *testing.T) {
	ts := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	merge := func(bs ...api.Batch) api.Batch {
		out := bs[0]
		out.Items = slices.Clone(bs[0].Items)
		for _, b := range bs[1:] {
			out.Items = append(out.Items, b.Items...)
		}
		return out
	}
	// [A,B] is committed but the ACK is lost; the restart replays with different boundaries.
	for _, mode := range []string{"split", "merged", "partial-overlap", "merged-sync-failure", "merged-crash", "merged-lost-ack", "second-restart"} {
		t.Run(mode, func(t *testing.T) {
			uid := "u-" + mode
			fsc, store, cfg := &testFSController{}, &hookedStateStore{DB: openTestDB(t)}, testCfg(t, 1<<20, 1<<24)
			sink, _ := newFileSinkWithFS(cfg, store, fsc.ops())
			a, b, c := recBatch(uid, "rec-a", "alpha", ts), recBatch(uid, "rec-b", "beta", ts), recBatch(uid, "rec-c", "gamma", ts)
			if err := sink.Consume(context.Background(), merge(a, b)); err != nil || sink.Close(context.Background()) != nil {
				t.Fatalf("initial Consume err=%v", err)
			}
			restarted, _ := newFileSinkWithFS(cfg, store, fsc.ops())
			defer func() { _ = restarted.Close(context.Background()) }()
			replay, want := []api.Batch{a, b}, slices.Concat(recEncodedBytes(a), recEncodedBytes(b))
			if mode == "merged" || strings.HasPrefix(mode, "merged-") {
				replay, want = []api.Batch{merge(a, b, c)}, slices.Concat(want, recEncodedBytes(c))
			} else if mode == "second-restart" { // only A is ACKed before the agent restarts again
				replay, want = []api.Batch{b, c}, slices.Concat(want, recEncodedBytes(c))
				if err := restarted.Consume(context.Background(), a); err != nil || restarted.Close(context.Background()) != nil {
					t.Fatalf("first replay err=%v", err)
				}
				restarted, _ = newFileSinkWithFS(cfg, store, fsc.ops())
			} else if mode == "partial-overlap" { // diverges after the first committed record
				replay, want = []api.Batch{a, c}, slices.Concat(want, recEncodedBytes(c))
			}
			if mode == "merged-lost-ack" {
				if err := restarted.Consume(context.Background(), replay[0]); err != nil {
					t.Fatalf("merged Consume err=%v", err)
				}
			} else if mode == "merged-sync-failure" || mode == "merged-crash" {
				failed := false
				fsc.syncHook = func(path string) error {
					if failed || filepath.Base(path) != "sandbox.log" {
						return nil
					}
					failed = true
					return errInjectedIO
				}
				if err := restarted.Consume(context.Background(), replay[0]); !errors.Is(err, errInjectedIO) {
					t.Fatalf("expected injected sync failure, got %v", err)
				}
			}
			if mode == "merged-crash" || mode == "merged-lost-ack" {
				_ = restarted.Close(context.Background())
				restarted, _ = newFileSinkWithFS(cfg, store, fsc.ops())
			}
			for _, batch := range replay {
				if err := restarted.Consume(context.Background(), batch); err != nil {
					t.Fatalf("replay err=%v", err)
				}
			}
			if got, err := os.ReadFile(filepath.Join(restarted.cfg.Root, "prod-a", "team-a", "sb-"+uid, uid, "sandbox.log")); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("err=%v log=%q want=%q", err, got, want)
			}
		})
	}
}
