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

package syscalls

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/identity"
	"github.com/alibaba/opensandbox/nodeagent/pkg/pipeline"
	"github.com/alibaba/opensandbox/nodeagent/pkg/registry"
	sourcepkg "github.com/alibaba/opensandbox/nodeagent/pkg/source"
	checkpointstate "github.com/alibaba/opensandbox/nodeagent/pkg/state"
	"github.com/alibaba/opensandbox/nodeagent/pkg/store"
	"github.com/alibaba/opensandbox/nodeagent/pkg/streamformat"
)

type fakeTracer struct {
	lost        map[uint64]uint64
	lostErr     error
	trackErr    error
	trackCalls  int
	flushCalls  int
	forgetCalls []uint64
}

func (t *fakeTracer) Track(uint64, uint64) error       { t.trackCalls++; return t.trackErr }
func (*fakeTracer) Untrack(uint64) error               { return nil }
func (t *fakeTracer) Flush() error                     { t.flushCalls++; return nil }
func (t *fakeTracer) Forget(h uint64) error            { t.forgetCalls = append(t.forgetCalls, h); return nil }
func (*fakeTracer) Messages() <-chan kernelMessage     { return nil }
func (*fakeTracer) Errors() <-chan error               { return nil }
func (t *fakeTracer) Lost() (map[uint64]uint64, error) { return t.lost, t.lostErr }
func (*fakeTracer) Close() error                       { return nil }

type fakeStoreView struct {
	mu        sync.Mutex
	resources []store.Resource
	forgotten []string
	changes   chan struct{}
}

func (v *fakeStoreView) List() []store.Resource {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]store.Resource, 0, len(v.resources))
	for _, r := range v.resources {
		if !slices.Contains(v.forgotten, r.PodUID) {
			out = append(out, r)
		}
	}
	return out
}
func (v *fakeStoreView) GetByUID(uid string) (store.Resource, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if i := slices.IndexFunc(v.resources, func(r store.Resource) bool { return r.PodUID == uid && !slices.Contains(v.forgotten, uid) }); i >= 0 {
		return v.resources[i], true
	}
	return store.Resource{}, false
}
func (v *fakeStoreView) Forget(uid string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !slices.Contains(v.forgotten, uid) {
		v.forgotten = append(v.forgotten, uid)
	}
}
func (v *fakeStoreView) Changes() <-chan struct{} { return v.changes }

type deletionStoreView struct {
	fakeStoreView
	deleted map[string]bool
}

func (v *deletionStoreView) IsPodDeleted(uid string) bool { return v.deleted[uid] }

type instrumentedSourceState struct {
	inner     registry.SourceState
	updates   atomic.Int64
	updateErr error
}

func (s *instrumentedSourceState) View(fn func(checkpointstate.SourceStateReader) error) error {
	return s.inner.View(fn)
}
func (s *instrumentedSourceState) Update(fn func(checkpointstate.SourceStateWriter) error) error {
	if s.updates.Add(1); s.updateErr != nil {
		return s.updateErr
	}
	return s.inner.Update(fn)
}

func testSourceState(t *testing.T) *checkpointstate.SourceState {
	t.Helper()
	db, err := checkpointstate.Open(t.TempDir(), "target", 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	private, err := db.SourceState(sourceName)
	if err != nil {
		t.Fatal(err)
	}
	return private
}

func countSourcePrivateKeys(t *testing.T, st registry.SourceState) (count int) {
	t.Helper()
	if err := st.View(func(r checkpointstate.SourceStateReader) error {
		return r.ForEach(func(_, _ []byte) error { count++; return nil })
	}); err != nil {
		t.Fatal(err)
	}
	return count
}

func drainQueueEvents(q *eventQueue) (out []api.SourceEvent) {
	for ev, ok := q.peek(); ok; ev, ok = q.peek() {
		out = append(out, ev)
		q.pop()
	}
	return out
}

func testEndToken(streamID string) api.EndToken {
	ref := api.StreamRef{ID: streamID, Kind: api.RecordKindSyscall}
	val := make([]byte, 8)
	binary.LittleEndian.PutUint64(val, 1)
	return api.EndToken{ID: ref.ID + ":end:1", Source: sourceName, StreamRef: ref, Value: val}
}

func testAPIResource(podUID string) api.Resource {
	return api.Resource{SandboxID: "sb-1", ClusterName: "cluster", Namespace: "ns", PodName: "pod", PodUID: podUID, NodeName: "node", Container: "sandbox"}
}

func testStream(podUID string) *streamRuntime {
	return &streamRuntime{
		streamID:          streamformat.SyscallStreamID(podUID, "sandbox"),
		resource:          store.Resource{Resource: testAPIResource(podUID), ContainerID: "container-1", ContainerRuntime: "containerd"},
		coverageStartedAt: time.Unix(1, 0).UTC(),
		initialOutcome:    api.SourceOutcome{HadSourceGaps: true, LossReasons: []string{lossReasonLateAttach}},
	}
}

func TestCollectLossMarksSourceGapOnce(t *testing.T) {
	tracer := &fakeTracer{lost: map[uint64]uint64{7: 3}}
	counted := &instrumentedSourceState{inner: testSourceState(t)}
	source := &source{tracer: tracer, state: counted, log: logger.MustNew(logger.Config{Level: "error"})}
	stream := testStream("u1")
	stream.handle = 7
	stream.initialOutcome = api.SourceOutcome{}
	binding := &streamBinding{stream: stream}
	streams := map[uint64]*streamBinding{7: binding}
	if err := source.collectLoss(streams); err != nil {
		t.Fatal(err)
	}
	tracer.lost[7] = 5
	if err := source.collectLoss(streams); err != nil {
		t.Fatal(err)
	}
	outcome := source.outcomeFor(stream)
	if counted.updates.Load() != 1 || !outcome.HadSourceGaps || len(outcome.LossReasons) != 1 || outcome.LossReasons[0] != lossReasonOverflow || binding.lost != 5 {
		t.Fatalf("updates=%d outcome=%+v lost=%d", counted.updates.Load(), outcome, binding.lost)
	}
}

func TestValidateTokenRejectsForeignIdentity(t *testing.T) {
	ref := api.StreamRef{ID: "syscalls/u1/sandbox", Kind: api.RecordKindSyscall}
	if err := validateToken(sourceName, ref, make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	if err := validateToken("other", ref, make([]byte, 8)); err == nil {
		t.Fatal("foreign Source token was accepted")
	}
}

func TestReconcileRetriesReplacementAfterTrackFailure(t *testing.T) {
	root := t.TempDir()
	resource := store.Resource{
		Resource:         testAPIResource("u1"),
		ContainerRuntime: "containerd",
		ContainerID:      "new-container",
	}
	if err := os.MkdirAll(filepath.Join(root, "podu1", "cri-containerd-new-container.scope"), 0o755); err != nil {
		t.Fatal(err)
	}
	tracer := &fakeTracer{trackErr: errors.New("temporary track failure")}
	source := &source{cgroupRoot: root, store: &fakeStoreView{resources: []store.Resource{resource}}, state: testSourceState(t), tracer: tracer, log: logger.MustNew(logger.Config{Level: "error"}), inode: func(string) (uint64, error) { return 99, nil }}
	stream := testStream("u1")
	stream.resource.ContainerID = "old-container"
	stream.handle, stream.cgroupID = 1, 1
	if err := source.persistStream(stream); err != nil {
		t.Fatal(err)
	}
	streams := map[string]*streamRuntime{"u1": stream}
	bindings := map[uint64]*streamBinding{1: {stream: stream, cgroupID: 1}}
	nextHandle := uint64(1)
	drains := drainCoordinator{tracer: tracer}

	if err := source.reconcile(streams, bindings, &nextHandle, &drains); err == nil {
		t.Fatal("replacement track failure was not returned")
	}
	if stream.resource.ContainerID != "old-container" {
		t.Fatalf("failed replacement committed container ID %q", stream.resource.ContainerID)
	}

	pending := newEventQueue()
	source.handleDrain(streams, bindings, &drains, &pending)
	tracer.trackErr = nil
	if err := source.reconcile(streams, bindings, &nextHandle, &drains); err != nil {
		t.Fatal(err)
	}
	if stream.resource.ContainerID != "new-container" || tracer.trackCalls != 2 {
		t.Fatalf("replacement was not retried: resource=%+v trackCalls=%d", stream.resource, tracer.trackCalls)
	}
}

func TestRecoveredMissingStreamFinalizesUntilEndAcknowledged(t *testing.T) {
	private := testSourceState(t)
	active := testStream("u1")
	writer := &source{state: private}
	if err := writer.persistStream(active); err != nil {
		t.Fatal(err)
	}

	recovered := &source{state: private, store: &deletionStoreView{}, tracer: &fakeTracer{}}
	streams, err := recovered.loadStreams()
	if err != nil {
		t.Fatal(err)
	}
	stream := streams["u1"]
	if stream == nil || !slices.Contains(recovered.outcomeFor(stream).LossReasons, lossReasonRestart) {
		t.Fatalf("recovered stream=%+v", stream)
	}
	drains := drainCoordinator{tracer: recovered.tracer}
	if err := recovered.reconcile(streams, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil {
		t.Fatal(err)
	}
	pending := newEventQueue()
	if err := recovered.finishTerminated(streams, &pending); err != nil {
		t.Fatal(err)
	}
	events := drainQueueEvents(&pending)
	if len(events) != 1 {
		t.Fatalf("pending events=%d, want 1", len(events))
	}
	event := events[0]
	if event.End == nil || !slices.Contains(event.End.Outcome.LossReasons, lossReasonRestart) {
		t.Fatalf("end=%+v", event.End)
	}
	replayed, err := recovered.loadStreams()
	if err != nil {
		t.Fatal(err)
	}
	if got := replayed["u1"]; got == nil || !got.endReady || len(recovered.outcomeFor(got).LossReasons) != len(event.End.Outcome.LossReasons) {
		t.Fatalf("replayed stream=%+v", got)
	}
	if err := recovered.AcknowledgeEnd(context.Background(), event.End.EndToken); err != nil {
		t.Fatal(err)
	}
	remaining, err := recovered.loadStreams()
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 || countSourcePrivateKeys(t, private) != 0 {
		t.Fatalf("streams after end ACK=%v", remaining)
	}
}

func TestTerminatedStreamEmitsQueuedEventBeforeEnd(t *testing.T) {
	private := testSourceState(t)
	// Active container during DeletionTimestamp grace period stays Terminated=false and keeps tracing.
	resource := store.Resource{Resource: testAPIResource("u1"), Terminated: false, ContainerRuntime: "containerd", ContainerID: "container-1"}
	view := &fakeStoreView{resources: []store.Resource{resource}}
	tracer := &fakeTracer{}
	source := &source{store: view, state: private, tracer: tracer, runID: "run-1", log: logger.MustNew(logger.Config{Level: "error"})}
	stream := testStream("u1")
	stream.resource = resource
	stream.handle, stream.cgroupID = 1, 11
	if err := source.persistStream(stream); err != nil {
		t.Fatal(err)
	}
	streams := map[string]*streamRuntime{"u1": stream}
	bindings := map[uint64]*streamBinding{1: {stream: stream, cgroupID: 11}}
	drains := drainCoordinator{tracer: tracer}
	if err := source.reconcile(streams, bindings, new(uint64), &drains); err != nil || tracer.flushCalls != 0 || stream.endReady {
		t.Fatalf("grace-period stream ended early: err=%v flush=%d endReady=%t", err, tracer.flushCalls, stream.endReady)
	}
	view.resources[0].Terminated = true
	if err := source.reconcile(streams, bindings, new(uint64), &drains); err != nil {
		t.Fatal(err)
	}
	if tracer.flushCalls != 1 || stream.endReady {
		t.Fatalf("flushCalls=%d endReady=%t", tracer.flushCalls, stream.endReady)
	}
	full := newEventQueue()
	for range sourceQueueSize {
		full.pushDelivery(&api.Delivery{})
	}
	if err := source.enqueueEvent(&full, bindings[1], kernelEvent{CgroupID: 11, Handle: 1}, 0); err != nil {
		t.Fatal(err)
	}
	if full.deliveryLen() != sourceQueueSize || !slices.Contains(source.outcomeFor(stream).LossReasons, lossReasonSourceBackpressure) {
		t.Fatalf("full queue=%d outcome=%+v", full.deliveryLen(), source.outcomeFor(stream))
	}
	pending := newEventQueue()
	if err := source.finishTerminated(streams, &pending); err != nil {
		t.Fatal(err)
	}
	if pending.len() != 0 {
		t.Fatal("stream ended before the drain barrier")
	}
	if err := source.enqueueEvent(&pending, bindings[1], kernelEvent{MonotonicNS: 2, CgroupID: 11, Handle: 1, SyscallNR: 1}, 0); err != nil {
		t.Fatal(err)
	}
	source.handleDrain(streams, bindings, &drains, &pending)
	events := drainQueueEvents(&pending)
	if len(events) != 2 {
		t.Fatalf("pending events=%d, want 2", len(events))
	}
	first, second := events[0], events[1]
	if first.Delivery == nil || second.End == nil {
		t.Fatalf("events arrived out of order: first=%+v second=%+v", first, second)
	}
}

func TestShortLivedTerminatedContainerAndTombstoneLifecycle(t *testing.T) {
	counted := &instrumentedSourceState{inner: testSourceState(t)}
	unstarted := store.Resource{Resource: testAPIResource("u-never"), Terminated: true}
	fastExit := store.Resource{Resource: testAPIResource("u-fast"), Terminated: true, ContainerRuntime: "containerd", ContainerID: "cid-fast"}
	view := &deletionStoreView{fakeStoreView: fakeStoreView{resources: []store.Resource{unstarted, fastExit}}, deleted: map[string]bool{}}
	tracer, noInode := &fakeTracer{}, func(string) (uint64, error) { return 0, os.ErrNotExist }
	src := &source{cgroupRoot: t.TempDir(), store: view, state: counted, tracer: tracer, log: logger.MustNew(logger.Config{Level: "error"}), inode: noInode}
	streams, drains, pending := make(map[string]*streamRuntime), drainCoordinator{tracer: tracer}, newEventQueue()
	if err := src.reconcile(streams, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil || !slices.Contains(view.forgotten, "u-never") || streams["u-fast"] == nil || !streams["u-fast"].endReady {
		t.Fatalf("reconcile err=%v forgotten=%v fast=%+v", err, view.forgotten, streams["u-fast"])
	}
	if err := src.finishTerminated(streams, &pending); err != nil || counted.updates.Load() != 1 {
		t.Fatalf("finishTerminated err=%v updates=%d", err, counted.updates.Load())
	}
	evs := drainQueueEvents(&pending)
	if len(evs) != 1 || evs[0].End == nil || !slices.Equal(evs[0].End.Outcome.LossReasons, []string{lossReasonLateAttach}) {
		t.Fatalf("events=%+v", evs)
	}
	src.markEndSent(evs[0].End.StreamRef.ID)
	if err := src.AcknowledgeEnd(context.Background(), evs[0].End.EndToken); err != nil {
		t.Fatal(err)
	}
	rView := &deletionStoreView{fakeStoreView: fakeStoreView{resources: []store.Resource{fastExit}}, deleted: map[string]bool{}}
	restarted := &source{cgroupRoot: src.cgroupRoot, store: rView, state: counted.inner, tracer: tracer, log: src.log, inode: noInode}
	if rStreams, err := restarted.loadStreams(); err != nil || restarted.reconcile(rStreams, map[uint64]*streamBinding{}, new(uint64), &drains) != nil || restarted.finishTerminated(rStreams, &pending) != nil || pending.len() != 0 {
		t.Fatalf("restart re-emitted StreamEnd: err=%v pending=%d", err, pending.len())
	} else if rView.deleted["u-fast"] = true; restarted.reconcile(rStreams, map[uint64]*streamBinding{}, new(uint64), &drains) != nil || countSourcePrivateKeys(t, counted.inner) != 0 || !slices.Contains(rView.forgotten, "u-fast") {
		t.Fatalf("tombstone not GC'd: keys=%d forgotten=%v", countSourcePrivateKeys(t, counted.inner), rView.forgotten)
	}
}

func TestAcknowledgeDropsAndDrainFailureRetention(t *testing.T) {
	counted := &instrumentedSourceState{inner: testSourceState(t)}
	log := logger.MustNew(logger.Config{Level: "error"})
	src, stream := &source{state: counted, log: log}, testStream("u-drop")
	if err := src.persistStream(stream); err != nil {
		t.Fatal(err)
	}
	ref := api.StreamRef{ID: stream.id(), Kind: api.RecordKindSyscall}
	val := make([]byte, 8)
	binary.LittleEndian.PutUint64(val, 1)
	tok := api.AckToken{ID: ref.ID + ":run:1", Source: sourceName, StreamRef: ref, Value: val}
	before := counted.updates.Load()
	if err := src.Acknowledge(context.Background(), []api.AckResult{{Token: tok, Disposition: api.AckDelivered, Guarantee: "bad"}}); err == nil || api.IsRetryableError(err) {
		t.Fatalf("expected permanent error, got %v", err)
	}
	if err := src.Acknowledge(context.Background(), []api.AckResult{{Token: tok, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}); err != nil || counted.updates.Load() != before {
		t.Fatalf("AckDelivered err=%v updates=%d", err, counted.updates.Load())
	}
	drops := []api.AckResult{{Token: tok, Disposition: api.AckIntentionalDrop, Guarantee: api.GuaranteeDurable}, {Token: tok, Disposition: api.AckIntentionalDrop, Reason: "rate-limit", Guarantee: api.GuaranteeDurable}}
	if err := src.Acknowledge(context.Background(), drops); err != nil || counted.updates.Load() != before+1 {
		t.Fatalf("drop ack err=%v updates=%d", err, counted.updates.Load())
	}
	if err := src.Acknowledge(context.Background(), drops[1:]); err != nil || counted.updates.Load() != before+1 {
		t.Fatalf("duplicate drop reason mutated bbolt: err=%v updates=%d", err, counted.updates.Load())
	}
	recovered := &source{state: counted.inner, store: &deletionStoreView{}, tracer: &fakeTracer{}}
	if restored, err := recovered.loadStreams(); err != nil || restored["u-drop"] == nil || !recovered.outcomeFor(restored["u-drop"]).HadDrops || !slices.Contains(recovered.outcomeFor(restored["u-drop"]).LossReasons, defaultPolicyDropReason) || !slices.Contains(recovered.outcomeFor(restored["u-drop"]).LossReasons, "rate-limit") || !slices.Contains(recovered.outcomeFor(restored["u-drop"]).LossReasons, lossReasonRestart) {
		t.Fatalf("loadStreams err=%v restored=%+v", err, restored["u-drop"])
	}
	res := store.Resource{Resource: testAPIResource("u-ov"), Terminated: true, ContainerRuntime: "containerd", ContainerID: "cid-1"}
	tracer := &fakeTracer{lost: map[uint64]uint64{1: 7}, lostErr: errors.New("map err")}
	dSrc := &source{store: &deletionStoreView{fakeStoreView: fakeStoreView{resources: []store.Resource{res}}}, state: counted, tracer: tracer, log: log}
	ovStream := testStream("u-ov")
	ovStream.resource, ovStream.handle, ovStream.cgroupID = res, 1, 55
	_ = dSrc.persistStream(ovStream)
	streams, bindings, drains, pending := map[string]*streamRuntime{"u-ov": ovStream}, map[uint64]*streamBinding{1: {stream: ovStream, cgroupID: 55}}, drainCoordinator{tracer: tracer}, newEventQueue()
	_ = dSrc.reconcile(streams, bindings, new(uint64), &drains)
	if dSrc.handleDrain(streams, bindings, &drains, &pending); len(tracer.forgetCalls) != 0 || ovStream.endReady {
		t.Fatal("handle retired despite Lost() failure")
	}
	tracer.lostErr, counted.updateErr = nil, errors.New("disk full")
	if dSrc.collectAndRetireDrained(streams, bindings, drains.completed); len(tracer.forgetCalls) != 0 || ovStream.endReady {
		t.Fatal("handle retired despite bbolt Update failure")
	}
	counted.updateErr = nil
	dSrc.collectAndRetireDrained(streams, bindings, drains.completed)
	_ = dSrc.finishTerminated(streams, &pending)
	if evs := drainQueueEvents(&pending); !slices.Equal(tracer.forgetCalls, []uint64{1}) || len(evs) != 1 || !slices.Contains(evs[0].End.Outcome.LossReasons, lossReasonOverflow) {
		t.Fatalf("forget=%v evs=%+v", tracer.forgetCalls, evs)
	}
}

type hookListStoreView struct {
	*deletionStoreView
	afterList func()
}

func (v *hookListStoreView) List() []store.Resource {
	snap := v.deletionStoreView.List()
	if v.afterList != nil {
		v.afterList()
	}
	return snap
}

func TestStartupAndConcurrentAcknowledgeEndDoNotResurrect(t *testing.T) {
	private := testSourceState(t)
	res := store.Resource{Resource: testAPIResource("u-race"), Terminated: true, ContainerRuntime: "containerd", ContainerID: "cid-race"}
	prior := testStream("u-race")
	prior.resource, prior.endReady = res, true
	if err := (&source{state: private}).persistStream(prior); err != nil {
		t.Fatal(err)
	}
	view := &deletionStoreView{fakeStoreView: fakeStoreView{resources: []store.Resource{res}}, deleted: map[string]bool{"u-race": true}}
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	noInode := func(string) (uint64, error) { return 0, os.ErrNotExist }
	src := &source{cgroupRoot: t.TempDir(), state: private, store: view, tracer: &fakeTracer{}, cancel: cancel, done: make(chan struct{}), inode: noInode}
	streams, _ := src.loadStreams()
	drains, pending := drainCoordinator{tracer: src.tracer}, newEventQueue()
	if err := src.AcknowledgeEnd(context.Background(), testEndToken(prior.id())); err != nil || src.reconcile(streams, map[uint64]*streamBinding{}, new(uint64), &drains) != nil || src.finishTerminated(streams, &pending) != nil || pending.len() != 0 || countSourcePrivateKeys(t, private) != 0 {
		t.Fatalf("resurrected on startup race: err=%v pending=%d", err, pending.len())
	}
	stale := store.Resource{Resource: testAPIResource("u-stale"), Terminated: true, ContainerRuntime: "containerd", ContainerID: "cid-stale"}
	hv := &hookListStoreView{deletionStoreView: &deletionStoreView{fakeStoreView: fakeStoreView{resources: []store.Resource{stale}}, deleted: map[string]bool{"u-stale": true}}}
	src2, s2 := &source{cgroupRoot: src.cgroupRoot, store: hv, state: private, tracer: &fakeTracer{}, cancel: cancel, done: make(chan struct{}), inode: noInode}, make(map[string]*streamRuntime)
	_ = src2.reconcile(s2, map[uint64]*streamBinding{}, new(uint64), &drains)
	_ = src2.finishTerminated(s2, &pending)
	ev := drainQueueEvents(&pending)[0]
	src2.markEndSent(ev.End.StreamRef.ID)
	hv.afterList = func() { hv.afterList = nil; _ = src2.AcknowledgeEnd(context.Background(), ev.End.EndToken) }
	if err := src2.reconcile(s2, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil || src2.finishTerminated(s2, &pending) != nil || pending.len() != 0 || countSourcePrivateKeys(t, private) != 0 || len(src2.durable) != 0 {
		t.Fatalf("stale snapshot resurrected stream: err=%v pending=%d keys=%d", err, pending.len(), countSourcePrivateKeys(t, private))
	}
}

func TestLegacyUpgradeEmptyStateAcknowledgeEndFencesAndGCsTombstone(t *testing.T) {
	nowFn := func() time.Time { return time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC) }
	noInode := func(string) (uint64, error) { return 0, os.ErrNotExist }
	for _, tracksDeletion := range []bool{true, false} {
		t.Run("tracksDeletion="+strconv.FormatBool(tracksDeletion), func(t *testing.T) {
			private, root := testSourceState(t), t.TempDir()
			vis := store.Resource{Resource: testAPIResource("u-leg"), Terminated: true, ContainerRuntime: "containerd", ContainerID: "cid-leg"}
			makeView := func(pods ...store.Resource) (store.View, *deletionStoreView) {
				if tracksDeletion {
					dv := &deletionStoreView{fakeStoreView: fakeStoreView{resources: pods}, deleted: map[string]bool{}}
					return dv, dv
				}
				return &fakeStoreView{resources: pods}, nil
			}
			v1, _ := makeView(vis)
			_, cancel := context.WithCancel(context.Background())
			defer cancel()
			src := &source{cgroupRoot: root, store: v1, state: private, tracer: &fakeTracer{}, cancel: cancel, done: make(chan struct{}), now: nowFn, inode: noInode}
			streams, err := src.loadStreams()
			if err != nil || src.AcknowledgeEnd(context.Background(), testEndToken(streamformat.SyscallStreamID("u-leg", "sandbox"))) != nil || countSourcePrivateKeys(t, private) != 1 {
				t.Fatalf("load/AcknowledgeEnd err=%v keys=%d", err, countSourcePrivateKeys(t, private))
			}
			drains, pending := drainCoordinator{tracer: src.tracer}, newEventQueue()
			if err := src.reconcile(streams, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil || src.finishTerminated(streams, &pending) != nil || pending.len() != 0 {
				t.Fatalf("unexpected StreamEnd: err=%v pending=%d", err, pending.len())
			}
			v2, dv2 := makeView(vis)
			restarted := &source{cgroupRoot: root, store: v2, state: private, tracer: src.tracer, now: nowFn, inode: noInode}
			rStreams, _ := restarted.loadStreams()
			if err := restarted.reconcile(rStreams, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil || restarted.finishTerminated(rStreams, &pending) != nil || pending.len() != 0 {
				t.Fatalf("restarted source synthesized StreamEnd: err=%v pending=%d", err, pending.len())
			}
			if tracksDeletion {
				dv2.deleted["u-leg"] = true
			} else {
				v3, _ := makeView()
				restarted = &source{cgroupRoot: root, store: v3, state: private, tracer: src.tracer, now: nowFn, inode: noInode}
				rStreams, _ = restarted.loadStreams()
			}
			if _ = restarted.reconcile(rStreams, map[uint64]*streamBinding{}, new(uint64), &drains); countSourcePrivateKeys(t, private) != 0 || len(restarted.durable) != 0 {
				t.Fatalf("tombstone leaked: keys=%d durable=%d", countSourcePrivateKeys(t, private), len(restarted.durable))
			}
		})
	}
}

func TestFallbackRetainsAllVisiblePodTombstonesAcrossRestart(t *testing.T) {
	private := testSourceState(t)
	const previousLimit = 4096
	pods := make([]store.Resource, previousLimit+1)
	for i := range pods {
		uid := "u-" + strconv.Itoa(i)
		pods[i] = store.Resource{Resource: testAPIResource(uid), Terminated: true, ContainerRuntime: "containerd", ContainerID: "cid-" + uid}
	}
	// Seed the previous limit in one transaction to avoid thousands of fsyncs.
	if err := private.Update(func(w checkpointstate.SourceStateWriter) error {
		for _, pod := range pods[:previousLimit] {
			raw, err := json.Marshal(persistedStream{
				SchemaVersion: persistedStreamSchemaVersion, Resource: pod.Resource,
				CoverageStartedAt: time.Unix(1, 0).UTC(), EndEmitted: true, EndAcked: true,
				Outcome: api.SourceOutcome{HadSourceGaps: true, LossReasons: []string{lossReasonRestart}},
			})
			if err != nil {
				return err
			}
			if err := w.Put(persistedStreamKey(streamformat.SyscallStreamID(pod.PodUID, pod.Container)), raw); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	src := &source{store: &fakeStoreView{resources: pods}, state: private}
	if _, err := src.loadStreams(); err != nil {
		t.Fatal(err)
	}
	last := pods[previousLimit]
	token := testEndToken(streamformat.SyscallStreamID(last.PodUID, last.Container))
	if err := src.AcknowledgeEnd(context.Background(), token); err != nil {
		t.Fatal(err)
	}

	restarted := &source{store: &fakeStoreView{resources: pods}, state: private}
	streams, err := restarted.loadStreams()
	if err != nil {
		t.Fatal(err)
	}
	if got := len(restarted.durable); got != len(pods) {
		t.Errorf("restored %d tombstones, want %d", got, len(pods))
	}
	if err := restarted.reconcile(streams, map[uint64]*streamBinding{}, new(uint64), &drainCoordinator{}); err != nil {
		t.Fatal(err)
	}
	if len(streams) != 0 {
		t.Fatalf("expected no recreated streams after restart, got %d", len(streams))
	}
}

func TestEventQueueFIFOAndStateValidation(t *testing.T) {
	q, seq := newEventQueue(), 0
	var want, got []string
	popID := func(ev api.SourceEvent) string {
		if ev.Delivery != nil {
			return ev.Delivery.RecordID
		}
		return ev.End.StreamRef.ID
	}
	for round := range 4 {
		for range 400 {
			seq++
			id := "d-" + strconv.Itoa(seq)
			if !q.pushDelivery(&api.Delivery{RecordID: id}) {
				t.Fatal("data ring full")
			}
			want = append(want, id)
		}
		for e := range 25 {
			id := "e-" + strconv.Itoa(round*100+e)
			q.pushEnd(&api.StreamEnd{StreamRef: api.StreamRef{ID: id, Kind: api.RecordKindSyscall}})
			want = append(want, id)
		}
		for range 360 {
			ev, _ := q.peek()
			q.pop()
			got = append(got, popID(ev))
		}
	}
	for _, ev := range drainQueueEvents(&q) {
		got = append(got, popID(ev))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("FIFO mismatch: got %d want %d", len(got), len(want))
	}
	valid := persistedStream{SchemaVersion: persistedStreamSchemaVersion, Resource: testAPIResource("u-v"), CoverageStartedAt: time.Unix(10, 0).UTC(), Outcome: api.SourceOutcome{HadSourceGaps: true, LossReasons: []string{lossReasonLateAttach}}}
	key := persistedStreamKey(streamformat.SyscallStreamID("u-v", "sandbox"))
	if err := validatePersistedStream(key, valid); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*persistedStream){
		func(p *persistedStream) { p.SchemaVersion = 99 }, func(p *persistedStream) { p.Resource.SandboxID = "" },
		func(p *persistedStream) { p.CoverageStartedAt = time.Unix(10, 1).UTC() }, func(p *persistedStream) { p.Outcome.HadSourceGaps = false },
		func(p *persistedStream) { p.Outcome.LossReasons = nil }, func(p *persistedStream) { p.EndAcked, p.EndEmitted = true, false },
	} {
		c := valid
		c.Outcome = valid.Outcome.Clone()
		if mutate(&c); validatePersistedStream(key, c) == nil {
			t.Fatal("accepted corrupt persistedStream")
		}
	}
	if built, err := registry.BuildSource(sourceName, registry.SourceDependencies{Store: &fakeStoreView{}, State: testSourceState(t), Logger: logger.MustNew(logger.Config{Level: "error"})}); err != nil || built.Stop(context.Background()) != nil {
		t.Fatalf("BuildSource/Stop err=%v", err)
	}
}

type captureSyscallSink struct{ finalized chan api.FinalizeRequest }

func (*captureSyscallSink) Capabilities() api.Capabilities {
	return api.Capabilities{RecordKinds: []api.RecordKind{api.RecordKindSyscall}}
}
func (*captureSyscallSink) Guarantee() api.DeliveryGuarantee         { return api.GuaranteeDurable }
func (*captureSyscallSink) Consume(context.Context, api.Batch) error { return nil }
func (s *captureSyscallSink) Finalize(_ context.Context, r api.FinalizeRequest) error {
	s.finalized <- r
	return nil
}
func (*captureSyscallSink) Close(context.Context) error { return nil }

func TestPipelineStartupFencesLegacySyscallStreamEnd(t *testing.T) {
	t0, t1 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	for _, fencedOrder := range []bool{true, false} {
		t.Run("fencedOrder="+strconv.FormatBool(fencedOrder), func(t *testing.T) {
			db, err := checkpointstate.Open(t.TempDir(), "target", 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			private, _ := db.SourceState(sourceName)
			legStream, newStream := streamformat.SyscallStreamID("u-leg", "sandbox"), streamformat.SyscallStreamID("u-new", "sandbox")
			legRes, legTok := testAPIResource("u-leg"), testEndToken(legStream)
			legOut := api.SourceOutcome{HadSourceGaps: true, LossReasons: []string{lossReasonRestart}}
			if db.BindStreamKind(legTok.StreamRef) != nil || db.PutFinalizeIntent(checkpointstate.FinalizeIntent{FinalizeID: identity.FinalizeID(legStream, 1, "target"), TargetID: "target", StreamRef: legStream, StreamKind: api.RecordKindSyscall, Revision: 1, CoverageStartedAt: t0, FinalizedAt: t0, Resource: &legRes, Outcome: &legOut, EndToken: &legTok, SinkDone: true}) != nil {
				t.Fatal("seed finalize intent failed")
			}
			root := t.TempDir()
			_ = os.WriteFile(filepath.Join(root, "cgroup.controllers"), nil, 0o644)
			legPod := store.Resource{Resource: legRes, Terminated: true, ContainerRuntime: "containerd", ContainerID: "cid-leg"}
			newPod := store.Resource{Resource: testAPIResource("u-new"), Terminated: true, ContainerRuntime: "containerd", ContainerID: "cid-new"}
			initPods, listed, errCh := []store.Resource{legPod, newPod}, make(chan struct{}), make(chan error, 4)
			if !fencedOrder {
				initPods = []store.Resource{legPod}
			}
			hv := &hookListStoreView{deletionStoreView: &deletionStoreView{fakeStoreView: fakeStoreView{resources: initPods, changes: make(chan struct{}, 1)}, deleted: map[string]bool{}}, afterList: sync.OnceFunc(func() { close(listed) })}
			log, onErr := logger.MustNew(logger.Config{Level: "error"}), func(e error) { errCh <- e }
			src := &source{cgroupRoot: root, store: hv, state: private, log: log, onError: onErr, runID: "run", newTracer: func() (kernelTracer, error) { return &fakeTracer{}, nil }, wallOffset: func() (int64, error) { return 0, nil }, inode: func(string) (uint64, error) { return 0, os.ErrNotExist }, now: func() time.Time { return t1 }}
			mux, _ := sourcepkg.NewMux([]sourcepkg.Child{{Name: sourceName, Source: src}}, onErr)
			sink, events := &captureSyscallSink{finalized: make(chan api.FinalizeRequest, 4)}, make(chan api.SourceEvent)
			cfg := pipeline.Config{BatchMaxItems: 8, FlushInterval: 20 * time.Millisecond, SinkTimeout: 2 * time.Second, RetryMaxInterval: 50 * time.Millisecond, MemoryBudgetBytes: 1 << 20, PerSandboxQueueBytes: 1 << 19, DropPolicy: "block"}
			runCtx, cancelRun := context.WithCancel(context.Background())
			defer cancelRun()
			var p *pipeline.Pipeline
			if fencedOrder {
				p, _ = pipeline.New(cfg, mux, sink, db, "target", log, onErr)
				if err := mux.Start(runCtx, events); err != nil {
					t.Fatal(err)
				}
				if <-listed; countSourcePrivateKeys(t, private) != 0 {
					t.Fatal("fenced startup synthesized private key before replay")
				}
			} else {
				if err := mux.Start(runCtx, events); err != nil {
					t.Fatal(err)
				}
				for deadline := time.Now().Add(2 * time.Second); countSourcePrivateKeys(t, private) == 0 && time.Now().Before(deadline); {
					time.Sleep(5 * time.Millisecond)
				}
				p, _ = pipeline.New(cfg, mux, sink, db, "target", log, onErr)
			}
			runDone := make(chan error, 1)
			go func() { runDone <- p.Run(runCtx, events) }()
			if !fencedOrder {
				hv.mu.Lock()
				hv.resources = append(hv.resources, newPod)
				hv.mu.Unlock()
				hv.changes <- struct{}{}
			}
			select {
			case req := <-sink.finalized:
				if req.StreamRef.ID != newStream || !req.CoverageStartedAt.Equal(t1) {
					t.Fatalf("unexpected finalize request: %+v", req)
				}
			case runErr := <-runDone:
				t.Fatalf("Pipeline.Run failed early: %v", runErr)
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for u-new finalize")
			}
			if intent, found, err := db.GetFinalizeIntent(legStream, 1); err != nil || !found || !intent.SinkDone || !intent.SourceDone {
				t.Fatalf("legacy intent=%+v found=%t err=%v", intent, found, err)
			}
			cancelRun()
			if _ = mux.Stop(context.Background()); p.Close(context.Background()) != nil {
				t.Fatal("Pipeline.Close failed")
			}
			if runErr := <-runDone; (runErr != nil && !errors.Is(runErr, context.Canceled)) || len(errCh) != 0 {
				t.Fatalf("runErr=%v len(errCh)=%d", runErr, len(errCh))
			}
		})
	}
}
