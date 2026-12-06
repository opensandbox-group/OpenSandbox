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
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/registry"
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

func (t *fakeTracer) Track(uint64, uint64) error {
	t.trackCalls++
	return t.trackErr
}
func (*fakeTracer) Untrack(uint64) error           { return nil }
func (t *fakeTracer) Flush() error                 { t.flushCalls++; return nil }
func (t *fakeTracer) Forget(h uint64) error        { t.forgetCalls = append(t.forgetCalls, h); return nil }
func (*fakeTracer) Messages() <-chan kernelMessage { return nil }
func (*fakeTracer) Errors() <-chan error           { return nil }
func (t *fakeTracer) Lost() (map[uint64]uint64, error) {
	if t.lostErr != nil {
		return nil, t.lostErr
	}
	return t.lost, nil
}
func (*fakeTracer) Close() error { return nil }

type fakeStoreView struct {
	resources []store.Resource
	forgotten []string
}

func (v *fakeStoreView) List() []store.Resource {
	out := make([]store.Resource, 0, len(v.resources))
	for _, r := range v.resources {
		if slices.Contains(v.forgotten, r.PodUID) {
			continue
		}
		out = append(out, r)
	}
	return out
}
func (v *fakeStoreView) GetByUID(uid string) (store.Resource, bool) {
	if slices.Contains(v.forgotten, uid) {
		return store.Resource{}, false
	}
	for _, r := range v.resources {
		if r.PodUID == uid {
			return r, true
		}
	}
	return store.Resource{}, false
}
func (v *fakeStoreView) Forget(uid string) {
	if !slices.Contains(v.forgotten, uid) {
		v.forgotten = append(v.forgotten, uid)
	}
}
func (*fakeStoreView) Changes() <-chan struct{} { return nil }

type instrumentedSourceState struct {
	inner     registry.SourceState
	updates   atomic.Int64
	updateErr error
}

func (s *instrumentedSourceState) View(fn func(checkpointstate.SourceStateReader) error) error {
	return s.inner.View(fn)
}

func (s *instrumentedSourceState) Update(fn func(checkpointstate.SourceStateWriter) error) error {
	s.updates.Add(1)
	if s.updateErr != nil {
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

func countSourcePrivateKeys(t *testing.T, st registry.SourceState) int {
	t.Helper()
	count := 0
	if err := st.View(func(reader checkpointstate.SourceStateReader) error {
		return reader.ForEach(func(_, _ []byte) error {
			count++
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	return count
}

func drainQueueEvents(q *eventQueue) []api.SourceEvent {
	var out []api.SourceEvent
	for {
		ev, ok := q.peek()
		if !ok {
			return out
		}
		out = append(out, ev)
		q.pop()
	}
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

func TestCollectLossMarksSourceGapOnceWithoutRedundantBoltWrites(t *testing.T) {
	tracer := &fakeTracer{lost: map[uint64]uint64{7: 3}}
	counted := &instrumentedSourceState{inner: testSourceState(t)}
	src := &source{tracer: tracer, state: counted, log: logger.MustNew(logger.Config{Level: "error"})}
	stream := testStream("u1")
	stream.handle = 7
	stream.initialOutcome = api.SourceOutcome{}
	binding := &streamBinding{stream: stream}
	streams := map[uint64]*streamBinding{7: binding}
	if err := src.collectLoss(streams); err != nil {
		t.Fatal(err)
	}
	if got := counted.updates.Load(); got != 1 {
		t.Fatalf("updates after first overflow=%d, want 1", got)
	}
	tracer.lost[7] = 5
	if err := src.collectLoss(streams); err != nil {
		t.Fatal(err)
	}
	tracer.lost[7] = 42
	if err := src.collectLoss(streams); err != nil {
		t.Fatal(err)
	}
	if got := counted.updates.Load(); got != 1 {
		t.Fatalf("redundant bbolt updates on repeated overflow=%d, want 1", got)
	}
	outcome := src.outcomeFor(stream)
	if !outcome.HadSourceGaps || len(outcome.LossReasons) != 1 || outcome.LossReasons[0] != lossReasonOverflow || binding.lost != 42 {
		t.Fatalf("outcome=%+v lost=%d", outcome, binding.lost)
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
	cgroupPath := filepath.Join(root, "podu1", "cri-containerd-new-container.scope")
	if err := os.MkdirAll(cgroupPath, 0o755); err != nil {
		t.Fatal(err)
	}
	tracer := &fakeTracer{trackErr: errors.New("temporary track failure")}
	src := &source{
		cgroupRoot: root,
		store:      &fakeStoreView{resources: []store.Resource{resource}},
		state:      testSourceState(t),
		tracer:     tracer,
		log:        logger.MustNew(logger.Config{Level: "error"}),
		inode:      func(string) (uint64, error) { return 99, nil },
	}
	stream := testStream("u1")
	stream.resource.ContainerID = "old-container"
	stream.handle, stream.cgroupID = 1, 1
	if err := src.persistStream(stream); err != nil {
		t.Fatal(err)
	}
	streams := map[string]*streamRuntime{"u1": stream}
	bindings := map[uint64]*streamBinding{1: {stream: stream, cgroupID: 1}}
	nextHandle := uint64(1)
	drains := drainCoordinator{tracer: tracer}

	if err := src.reconcile(streams, bindings, &nextHandle, &drains); err == nil {
		t.Fatal("replacement track failure was not returned")
	}
	if stream.resource.ContainerID != "old-container" {
		t.Fatalf("failed replacement committed container ID %q", stream.resource.ContainerID)
	}

	pending := newEventQueue()
	src.handleDrain(streams, bindings, &drains, &pending)
	tracer.trackErr = nil
	if err := src.reconcile(streams, bindings, &nextHandle, &drains); err != nil {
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

	recovered := &source{state: private, store: &fakeStoreView{}, tracer: &fakeTracer{}}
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
	resource := store.Resource{Resource: testAPIResource("u1"), Terminated: true, ContainerRuntime: "containerd", ContainerID: "container-1"}
	tracer := &fakeTracer{}
	src := &source{store: &fakeStoreView{resources: []store.Resource{resource}}, state: private, tracer: tracer, runID: "run-1", log: logger.MustNew(logger.Config{Level: "error"})}
	stream := testStream("u1")
	stream.resource = resource
	stream.handle, stream.cgroupID = 1, 11
	if err := src.persistStream(stream); err != nil {
		t.Fatal(err)
	}
	streams := map[string]*streamRuntime{"u1": stream}
	bindings := map[uint64]*streamBinding{1: {stream: stream, cgroupID: 11}}
	drains := drainCoordinator{tracer: tracer}
	if err := src.reconcile(streams, bindings, new(uint64), &drains); err != nil {
		t.Fatal(err)
	}
	if tracer.flushCalls != 1 || stream.endReady {
		t.Fatalf("flushCalls=%d endReady=%t", tracer.flushCalls, stream.endReady)
	}
	full := newEventQueue()
	for range sourceQueueSize {
		full.pushDelivery(&api.Delivery{})
	}
	if err := src.enqueueEvent(&full, bindings[1], kernelEvent{CgroupID: 11, Handle: 1}, 0); err != nil {
		t.Fatal(err)
	}
	if full.deliveryLen() != sourceQueueSize || !slices.Contains(src.outcomeFor(stream).LossReasons, lossReasonSourceBackpressure) {
		t.Fatalf("full queue=%d outcome=%+v", full.deliveryLen(), src.outcomeFor(stream))
	}
	pending := newEventQueue()
	if err := src.finishTerminated(streams, &pending); err != nil {
		t.Fatal(err)
	}
	if pending.len() != 0 {
		t.Fatal("stream ended before the drain barrier")
	}
	if err := src.enqueueEvent(&pending, bindings[1], kernelEvent{MonotonicNS: 2, CgroupID: 11, Handle: 1, SyscallNR: 1}, 0); err != nil {
		t.Fatal(err)
	}
	src.handleDrain(streams, bindings, &drains, &pending)
	events := drainQueueEvents(&pending)
	if len(events) != 2 {
		t.Fatalf("pending events=%d, want 2", len(events))
	}
	first, second := events[0], events[1]
	if first.Delivery == nil || second.End == nil {
		t.Fatalf("events arrived out of order: first=%+v second=%+v", first, second)
	}
}

func TestShortLivedTerminatedContainerEmitsIncompleteReceipt(t *testing.T) {
	counted := &instrumentedSourceState{inner: testSourceState(t)}
	unstarted := store.Resource{
		Resource:   api.Resource{SandboxID: "sb-never", ClusterName: "cluster", Namespace: "ns", PodName: "pod-never", PodUID: "u-never", NodeName: "node", Container: "sandbox"},
		Terminated: true,
	}
	fastExit := store.Resource{
		Resource:         api.Resource{SandboxID: "sb-fast", ClusterName: "cluster", Namespace: "ns", PodName: "pod-fast", PodUID: "u-fast", NodeName: "node", Container: "sandbox"},
		Terminated:       true,
		ContainerRuntime: "containerd",
		ContainerID:      "cid-fast",
	}
	view := &fakeStoreView{resources: []store.Resource{unstarted, fastExit}}
	tracer := &fakeTracer{}
	src := &source{
		cgroupRoot: t.TempDir(),
		store:      view,
		state:      counted,
		tracer:     tracer,
		log:        logger.MustNew(logger.Config{Level: "error"}),
		inode:      func(string) (uint64, error) { return 0, os.ErrNotExist },
	}

	streams := make(map[string]*streamRuntime)
	drains := drainCoordinator{tracer: tracer}
	if err := src.reconcile(streams, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(view.forgotten, "u-never") {
		t.Fatal("unstarted terminated Pod was not immediately forgotten")
	}
	if streams["u-fast"] == nil || !streams["u-fast"].endReady {
		t.Fatalf("fast-exit container stream=%+v", streams["u-fast"])
	}

	pending := newEventQueue()
	if err := src.finishTerminated(streams, &pending); err != nil {
		t.Fatal(err)
	}
	// Persist happened once at stream registration and was not duplicated in finishTerminated.
	if got := counted.updates.Load(); got != 1 {
		t.Fatalf("bbolt updates for fast-exit stream=%d, want 1", got)
	}
	events := drainQueueEvents(&pending)
	if len(events) != 1 || events[0].End == nil {
		t.Fatalf("events=%+v", events)
	}
	end := events[0].End
	if end.Resource.PodUID != "u-fast" || !end.Outcome.HadSourceGaps || end.Outcome.HadDrops || !slices.Equal(end.Outcome.LossReasons, []string{lossReasonLateAttach}) {
		t.Fatalf("unexpected fast-exit StreamEnd: %+v", end)
	}
	src.markEndSent(end.StreamRef.ID)
	if err := src.AcknowledgeEnd(context.Background(), end.EndToken); err != nil {
		t.Fatal(err)
	}
	// While u-fast remains API-visible (Deleted == false), completion tombstone survives restart without re-emitting StreamEnd!
	restarted := &source{
		cgroupRoot: src.cgroupRoot,
		store:      &fakeStoreView{resources: []store.Resource{fastExit}},
		state:      counted.inner,
		tracer:     tracer,
		log:        src.log,
		inode:      src.inode,
	}
	restartedStreams, err := restarted.loadStreams()
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.reconcile(restartedStreams, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil {
		t.Fatal(err)
	}
	restartedPending := newEventQueue()
	if err := restarted.finishTerminated(restartedStreams, &restartedPending); err != nil {
		t.Fatal(err)
	}
	if restartedPending.len() != 0 {
		t.Fatalf("restarted source re-synthesized StreamEnd for already-completed API-visible Pod: %+v", drainQueueEvents(&restartedPending))
	}

	// Once the Pod is deleted from the cluster, reconcile prunes source_private to 0 keys and calls Forget.
	deletedFast := fastExit
	deletedFast.Deleted = true
	restartedView := restarted.store.(*fakeStoreView)
	restartedView.resources = []store.Resource{deletedFast}
	if err := restarted.reconcile(restartedStreams, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil {
		t.Fatal(err)
	}
	if got := countSourcePrivateKeys(t, counted.inner); got != 0 {
		t.Fatalf("source_private keys after Pod deletion=%d, want 0", got)
	}
	if !slices.Contains(restartedView.forgotten, "u-fast") {
		t.Fatal("fast-exit Pod was not forgotten after Pod deletion")
	}
}

func TestAcknowledgePersistsIntentionalDropsAcrossRestart(t *testing.T) {
	counted := &instrumentedSourceState{inner: testSourceState(t)}
	src := &source{state: counted, log: logger.MustNew(logger.Config{Level: "error"})}
	stream := testStream("u-drop")
	if err := src.registerStream(stream); err != nil {
		t.Fatal(err)
	}
	ref := api.StreamRef{ID: stream.id(), Kind: api.RecordKindSyscall}
	val := make([]byte, 8)
	binary.LittleEndian.PutUint64(val, 1)
	tok := api.AckToken{ID: ref.ID + ":run:1", Source: sourceName, StreamRef: ref, Value: val}

	// Reject invalid guarantee & disposition without mutating state.
	writesBefore := counted.updates.Load()
	if err := src.Acknowledge(context.Background(), []api.AckResult{{Token: tok, Disposition: api.AckDelivered, Guarantee: "invalid"}}); err == nil || api.IsRetryableError(err) {
		t.Fatalf("expected permanent error for invalid guarantee, got %v", err)
	}
	if err := src.Acknowledge(context.Background(), []api.AckResult{{Token: tok, Disposition: "invalid", Guarantee: api.GuaranteeDurable}}); err == nil || api.IsRetryableError(err) {
		t.Fatalf("expected permanent error for invalid disposition, got %v", err)
	}
	if counted.updates.Load() != writesBefore {
		t.Fatal("rejected Acknowledge mutated bbolt state")
	}

	// AckDelivered is a fast no-op.
	if err := src.Acknowledge(context.Background(), []api.AckResult{{Token: tok, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}); err != nil {
		t.Fatal(err)
	}
	if counted.updates.Load() != writesBefore {
		t.Fatal("AckDelivered unexpectedly wrote bbolt state")
	}

	// AckIntentionalDrop with empty reason defaults to pipeline-policy-drop; custom reason also recorded.
	if err := src.Acknowledge(context.Background(), []api.AckResult{
		{Token: tok, Disposition: api.AckIntentionalDrop, Reason: "", Guarantee: api.GuaranteeDurable},
		{Token: tok, Disposition: api.AckIntentionalDrop, Reason: "pipeline-rate-limit", Guarantee: api.GuaranteeDurable},
	}); err != nil {
		t.Fatal(err)
	}
	afterFirstDrop := counted.updates.Load()
	if afterFirstDrop != writesBefore+1 {
		t.Fatalf("expected 1 bbolt update for batched drop ACK, got %d", afterFirstDrop-writesBefore)
	}
	// Repeating identical drop reason performs 0 additional bbolt updates.
	if err := src.Acknowledge(context.Background(), []api.AckResult{
		{Token: tok, Disposition: api.AckIntentionalDrop, Reason: "pipeline-rate-limit", Guarantee: api.GuaranteeDurable},
	}); err != nil {
		t.Fatal(err)
	}
	if counted.updates.Load() != afterFirstDrop {
		t.Fatal("duplicate drop reason caused redundant bbolt write")
	}

	// Simulate crash and restart recovery.
	recovered := &source{state: counted.inner, store: &fakeStoreView{}, tracer: &fakeTracer{}}
	streams, err := recovered.loadStreams()
	if err != nil {
		t.Fatal(err)
	}
	restored := streams["u-drop"]
	if restored == nil {
		t.Fatal("stream not restored")
	}
	outcome := recovered.outcomeFor(restored)
	if !outcome.HadDrops || !outcome.HadSourceGaps || !slices.Contains(outcome.LossReasons, defaultPolicyDropReason) || !slices.Contains(outcome.LossReasons, "pipeline-rate-limit") || !slices.Contains(outcome.LossReasons, lossReasonRestart) {
		t.Fatalf("restored outcome missing durable drops: %+v", outcome)
	}
}

func TestHandleDrainRetainsHandleWhenLossPersistenceFails(t *testing.T) {
	counted := &instrumentedSourceState{inner: testSourceState(t)}
	resource := store.Resource{Resource: testAPIResource("u-overflow"), Terminated: true, ContainerRuntime: "containerd", ContainerID: "cid-1"}
	tracer := &fakeTracer{lost: map[uint64]uint64{1: 7}}
	var reported []error
	src := &source{
		store:   &fakeStoreView{resources: []store.Resource{resource}},
		state:   counted,
		tracer:  tracer,
		log:     logger.MustNew(logger.Config{Level: "error"}),
		onError: func(err error) { reported = append(reported, err) },
	}
	stream := testStream("u-overflow")
	stream.resource = resource
	stream.handle, stream.cgroupID = 1, 55
	if err := src.registerStream(stream); err != nil {
		t.Fatal(err)
	}
	streams := map[string]*streamRuntime{"u-overflow": stream}
	bindings := map[uint64]*streamBinding{1: {stream: stream, cgroupID: 55}}
	drains := drainCoordinator{tracer: tracer}
	if err := src.reconcile(streams, bindings, new(uint64), &drains); err != nil {
		t.Fatal(err)
	}

	// 1. tracer.Lost() failure during handleDrain must keep handle and block StreamEnd.
	tracer.lostErr = errors.New("bpf map read failed")
	pending := newEventQueue()
	src.handleDrain(streams, bindings, &drains, &pending)
	if len(tracer.forgetCalls) != 0 || bindings[1] == nil || stream.endReady || pending.len() != 0 {
		t.Fatalf("handle forgotten or stream ended despite Lost() error: forget=%v endReady=%t pending=%d", tracer.forgetCalls, stream.endReady, pending.len())
	}

	// 2. bbolt Update failure during collectLoss must also keep handle and block StreamEnd.
	tracer.lostErr = nil
	counted.updateErr = errors.New("disk full")
	src.collectAndRetireDrained(streams, bindings, drains.completed)
	if err := src.finishTerminated(streams, &pending); err != nil {
		t.Fatal(err)
	}
	if len(tracer.forgetCalls) != 0 || bindings[1] == nil || bindings[1].lost != 0 || stream.endReady || pending.len() != 0 {
		t.Fatalf("handle forgotten or stream ended despite persist error: forget=%v binding=%+v endReady=%t", tracer.forgetCalls, bindings[1], stream.endReady)
	}

	// 3. Once persistence recovers, next reconcile tick persists overflow, forgets handle, and emits honest StreamEnd.
	counted.updateErr = nil
	src.collectAndRetireDrained(streams, bindings, drains.completed)
	if err := src.finishTerminated(streams, &pending); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tracer.forgetCalls, []uint64{1}) || len(bindings) != 0 {
		t.Fatalf("handle not cleaned up after recovery: forget=%v bindings=%v", tracer.forgetCalls, bindings)
	}
	events := drainQueueEvents(&pending)
	if len(events) != 1 || events[0].End == nil || !slices.Contains(events[0].End.Outcome.LossReasons, lossReasonOverflow) {
		t.Fatalf("recovered end missing overflow reason: %+v", events)
	}
}

func TestStartupAcknowledgeEndBeforeFinishTerminatedDoesNotResurrect(t *testing.T) {
	private := testSourceState(t)
	terminatedRes := store.Resource{
		Resource:         testAPIResource("u-race"),
		Terminated:       true,
		Deleted:          true,
		ContainerRuntime: "containerd",
		ContainerID:      "cid-race",
	}
	// Persist stream with EndEmitted: true as left by a crash right before AcknowledgeEnd.
	prior := &source{state: private}
	priorStream := testStream("u-race")
	priorStream.resource = terminatedRes
	priorStream.endReady = true
	if err := prior.registerStream(priorStream); err != nil {
		t.Fatal(err)
	}

	view := &fakeStoreView{resources: []store.Resource{terminatedRes}}
	tracer := &fakeTracer{}
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	recovered := &source{
		state:  private,
		store:  view,
		tracer: tracer,
		cancel: cancel, // simulate running state
		done:   make(chan struct{}),
	}
	streams, err := recovered.loadStreams()
	if err != nil {
		t.Fatal(err)
	}

	// Pipeline reconcileFinalizeIntents calls AcknowledgeEnd BEFORE run() executes reconcile / finishTerminated.
	ref := api.StreamRef{ID: priorStream.id(), Kind: api.RecordKindSyscall}
	val := make([]byte, 8)
	binary.LittleEndian.PutUint64(val, 1)
	endToken := api.EndToken{ID: ref.ID + ":end:1", Source: sourceName, StreamRef: ref, Value: val}
	if err := recovered.AcknowledgeEnd(context.Background(), endToken); err != nil {
		t.Fatal(err)
	}
	if got := countSourcePrivateKeys(t, private); got != 0 {
		t.Fatalf("source_private keys after AcknowledgeEnd=%d, want 0", got)
	}

	drains := drainCoordinator{tracer: tracer}
	if err := recovered.reconcile(streams, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil {
		t.Fatal(err)
	}
	pending := newEventQueue()
	if err := recovered.finishTerminated(streams, &pending); err != nil {
		t.Fatal(err)
	}
	if pending.len() != 0 {
		t.Fatalf("already-acknowledged stream emitted duplicate event: %+v", drainQueueEvents(&pending))
	}
	if got := countSourcePrivateKeys(t, private); got != 0 {
		t.Fatalf("finishTerminated resurrected %d source_private keys", got)
	}
	// Even a subsequent reconcile while Terminated Pod was not forgotten must not recreate it.
	if !slices.Contains(view.forgotten, "u-race") {
		t.Fatal("Pod was not forgotten from store view")
	}
	recovered.stateMu.Lock()
	leakedDurable := len(recovered.durable)
	recovered.stateMu.Unlock()
	if leakedDurable != 0 {
		t.Fatalf("leaked %d durable stream entries in RAM", leakedDurable)
	}
}

type hookListStoreView struct {
	inner     *fakeStoreView
	afterList func()
}

func (v *hookListStoreView) List() []store.Resource {
	snapshot := v.inner.List()
	if v.afterList != nil {
		v.afterList()
	}
	return snapshot
}
func (v *hookListStoreView) GetByUID(uid string) (store.Resource, bool) { return v.inner.GetByUID(uid) }
func (v *hookListStoreView) Forget(uid string)                          { v.inner.Forget(uid) }
func (v *hookListStoreView) Changes() <-chan struct{}                   { return v.inner.Changes() }

func TestReconcileStaleSnapshotConcurrentAcknowledgeEndDoesNotResurrect(t *testing.T) {
	private := testSourceState(t)
	deletedRes := store.Resource{
		Resource:         testAPIResource("u-stale"),
		Terminated:       true,
		Deleted:          true,
		ContainerRuntime: "containerd",
		ContainerID:      "cid-stale",
	}
	baseView := &fakeStoreView{resources: []store.Resource{deletedRes}}
	hookView := &hookListStoreView{inner: baseView}
	tracer := &fakeTracer{}
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &source{
		cgroupRoot: t.TempDir(),
		store:      hookView,
		state:      private,
		tracer:     tracer,
		cancel:     cancel,
		done:       make(chan struct{}),
		inode:      func(string) (uint64, error) { return 0, os.ErrNotExist },
	}

	// Step 1: Emit StreamEnd for u-stale.
	streams := make(map[string]*streamRuntime)
	drains := drainCoordinator{tracer: tracer}
	if err := src.reconcile(streams, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil {
		t.Fatal(err)
	}
	pending := newEventQueue()
	if err := src.finishTerminated(streams, &pending); err != nil {
		t.Fatal(err)
	}
	events := drainQueueEvents(&pending)
	if len(events) != 1 || events[0].End == nil {
		t.Fatalf("expected 1 StreamEnd, got %+v", events)
	}
	endToken := events[0].End.EndToken
	src.markEndSent(endToken.StreamRef.ID)

	// Step 2: During next reconcile, right AFTER List() snapshots deletedRes,
	// concurrent AcknowledgeEnd deletes persisted state and forgets u-stale!
	hookView.afterList = func() {
		hookView.afterList = nil
		if err := src.AcknowledgeEnd(context.Background(), endToken); err != nil {
			t.Errorf("concurrent AcknowledgeEnd failed: %v", err)
		}
	}
	if err := src.reconcile(streams, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil {
		t.Fatal(err)
	}
	if err := src.finishTerminated(streams, &pending); err != nil {
		t.Fatal(err)
	}
	if pending.len() != 0 || len(streams) != 0 {
		t.Fatalf("stale snapshot resurrected completed stream: streams=%+v pending=%+v", streams, drainQueueEvents(&pending))
	}
	if got := countSourcePrivateKeys(t, private); got != 0 {
		t.Fatalf("source_private keys=%d, want 0", got)
	}
	src.stateMu.Lock()
	leaked := len(src.durable)
	src.stateMu.Unlock()
	if leaked != 0 {
		t.Fatalf("leaked %d durable entries after pruneCompletedStreams", leaked)
	}
}

func TestEventQueueFIFOOrderingAndBoundedDataRing(t *testing.T) {
	q := newEventQueue()
	// Wrap around the ring buffer multiple times while interleaving StreamEnd events.
	var wantIDs []string
	var gotIDs []string
	seq := 0
	for round := range 5 {
		for range 400 {
			seq++
			id := "d-" + string(rune('0'+round)) + "-" + time.Duration(seq).String()
			if !q.pushDelivery(&api.Delivery{RecordID: id}) {
				t.Fatal("unexpected full data ring")
			}
			wantIDs = append(wantIDs, id)
		}
		// Enqueue multiple StreamEnd events (>64 across rounds to exercise end-ring growth too).
		for e := range 20 {
			endID := "end-" + time.Duration(round*100+e).String()
			q.pushEnd(&api.StreamEnd{StreamRef: api.StreamRef{ID: endID, Kind: api.RecordKindSyscall}})
			wantIDs = append(wantIDs, endID)
		}
		for range 350 {
			ev, ok := q.peek()
			if !ok {
				t.Fatal("expected queued event")
			}
			q.pop()
			if ev.Delivery != nil {
				gotIDs = append(gotIDs, ev.Delivery.RecordID)
			} else {
				gotIDs = append(gotIDs, ev.End.StreamRef.ID)
			}
		}
	}
	for {
		ev, ok := q.peek()
		if !ok {
			break
		}
		q.pop()
		if ev.Delivery != nil {
			gotIDs = append(gotIDs, ev.Delivery.RecordID)
		} else {
			gotIDs = append(gotIDs, ev.End.StreamRef.ID)
		}
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("FIFO order mismatch: got %d events, want %d", len(gotIDs), len(wantIDs))
	}

	// Also exercise end-ring capacity growth (>64 buffered StreamEnd events simultaneously).
	growQ := eventQueue{}
	for i := range 150 {
		id := "grow-end-" + time.Duration(i).String()
		growQ.pushEnd(&api.StreamEnd{StreamRef: api.StreamRef{ID: id, Kind: api.RecordKindSyscall}})
	}
	if growQ.len() != 150 {
		t.Fatalf("growQ.len()=%d, want 150", growQ.len())
	}
	for i := range 150 {
		ev, ok := growQ.peek()
		if !ok || ev.End == nil || ev.End.StreamRef.ID != "grow-end-"+time.Duration(i).String() {
			t.Fatalf("growQ[%d]=%+v ok=%t", i, ev, ok)
		}
		growQ.pop()
	}
}

func TestSourceLifecycleAndValidationErrors(t *testing.T) {
	private := testSourceState(t)
	log := logger.MustNew(logger.Config{Level: "error"})
	built, err := registry.BuildSource(sourceName, registry.SourceDependencies{
		Store:  &fakeStoreView{},
		State:  private,
		Logger: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := built.Capabilities(); !slices.Equal(got.RecordKinds, []api.RecordKind{api.RecordKindSyscall}) {
		t.Fatalf("Capabilities()=%+v", got)
	}
	if err := built.Stop(context.Background()); err != nil {
		t.Fatalf("Stop before Start failed: %v", err)
	}
	// Missing cgroup.controllers fails Start.
	if err := built.Start(context.Background(), make(chan api.SourceEvent, 1)); err == nil {
		t.Fatal("expected Start to fail without cgroup.controllers")
	}

	// Tracer open failure cleans up durable state.
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := &source{
		cgroupRoot: root,
		store:      &fakeStoreView{},
		state:      private,
		log:        log,
		newTracer:  func() (kernelTracer, error) { return nil, errors.New("bpf disabled") },
	}
	if err := src.Start(context.Background(), make(chan api.SourceEvent, 1)); err == nil {
		t.Fatal("expected Start to fail on tracer error")
	}

	// Token and EndToken validation failures.
	ref := api.StreamRef{ID: "syscalls/u1/sandbox", Kind: api.RecordKindSyscall}
	if err := validateToken(sourceName, ref, []byte{1, 2}); err == nil {
		t.Fatal("accepted short token value")
	}
	badEnd := api.EndToken{ID: "wrong-id", Source: sourceName, StreamRef: ref, Value: make([]byte, 8)}
	if err := src.AcknowledgeEnd(context.Background(), badEnd); err == nil || api.IsRetryableError(err) {
		t.Fatalf("expected permanent error on invalid EndToken, got %v", err)
	}

	// Acknowledge(AckIntentionalDrop) lazy-loads persisted stream or rejects unknown stream.
	stream := testStream("u-lazy")
	writer := &source{state: private}
	if err := writer.registerStream(stream); err != nil {
		t.Fatal(err)
	}
	lazyRef := api.StreamRef{ID: stream.id(), Kind: api.RecordKindSyscall}
	val := make([]byte, 8)
	binary.LittleEndian.PutUint64(val, 1)
	if err := (&source{state: private}).Acknowledge(context.Background(), []api.AckResult{{
		Token:       api.AckToken{ID: lazyRef.ID + ":r:1", Source: sourceName, StreamRef: lazyRef, Value: val},
		Disposition: api.AckIntentionalDrop,
		Reason:      "pipeline-queue-limit",
		Guarantee:   api.GuaranteeDurable,
	}}); err != nil {
		t.Fatalf("lazy Acknowledge failed: %v", err)
	}
	unknownRef := api.StreamRef{ID: "syscalls/u-missing/sandbox", Kind: api.RecordKindSyscall}
	if err := (&source{state: private}).Acknowledge(context.Background(), []api.AckResult{{
		Token:       api.AckToken{ID: unknownRef.ID + ":r:1", Source: sourceName, StreamRef: unknownRef, Value: val},
		Disposition: api.AckIntentionalDrop,
		Reason:      "pipeline-queue-limit",
		Guarantee:   api.GuaranteeDurable,
	}}); err == nil || api.IsRetryableError(err) {
		t.Fatalf("expected permanent error for unknown stream drop ACK, got %v", err)
	}
}

func TestValidatePersistedStreamRejectsCorruptRecords(t *testing.T) {
	valid := persistedStream{
		SchemaVersion:     persistedStreamSchemaVersion,
		Resource:          testAPIResource("u-val"),
		CoverageStartedAt: time.Unix(10, 0).UTC(),
		Outcome:           api.SourceOutcome{HadSourceGaps: true, LossReasons: []string{lossReasonLateAttach}},
	}
	validKey := persistedStreamKey(streamformat.SyscallStreamID("u-val", "sandbox"))
	if err := validatePersistedStream(validKey, valid); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		key    []byte
		mutate func(*persistedStream)
	}{
		{"wrong schema", validKey, func(p *persistedStream) { p.SchemaVersion = 99 }},
		{"empty sandbox id", validKey, func(p *persistedStream) { p.Resource.SandboxID = "" }},
		{"subsecond coverage", validKey, func(p *persistedStream) { p.CoverageStartedAt = time.Unix(10, 500).UTC() }},
		{"missing source gap flag", validKey, func(p *persistedStream) { p.Outcome.HadSourceGaps = false }},
		{"empty loss reasons", validKey, func(p *persistedStream) { p.Outcome.LossReasons = nil }},
		{"empty loss reason item", validKey, func(p *persistedStream) { p.Outcome.LossReasons = []string{""} }},
		{"mismatched key", persistedStreamKey("syscalls/other/sandbox"), func(*persistedStream) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := valid
			candidate.Outcome = valid.Outcome.Clone()
			tc.mutate(&candidate)
			if err := validatePersistedStream(tc.key, candidate); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestLegacyUpgradeEmptyStateAcknowledgeEndFencesAndGCsTombstone(t *testing.T) {
	private := testSourceState(t)
	terminatedVisible := store.Resource{
		Resource:         testAPIResource("u-legacy"),
		Terminated:       true,
		Deleted:          false,
		ContainerRuntime: "containerd",
		ContainerID:      "cid-legacy",
	}
	view := &fakeStoreView{resources: []store.Resource{terminatedVisible}}
	tracer := &fakeTracer{}
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &source{
		cgroupRoot: t.TempDir(),
		store:      view,
		state:      private,
		tracer:     tracer,
		cancel:     cancel,
		done:       make(chan struct{}),
		now:        func() time.Time { return time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC) },
		inode:      func(string) (uint64, error) { return 0, os.ErrNotExist },
	}

	// Simulate upgrade/restart after legacy binary deleted source_private in AcknowledgeEnd
	// before Pipeline.completeFinalize persisted SourceDone: loadStreams sees 0 keys.
	streams, err := src.loadStreams()
	if err != nil {
		t.Fatal(err)
	}
	if len(streams) != 0 || countSourcePrivateKeys(t, private) != 0 {
		t.Fatalf("expected empty initial state, got streams=%d keys=%d", len(streams), countSourcePrivateKeys(t, private))
	}

	// Pipeline replays AcknowledgeEnd on startup before reconcile runs.
	ref := api.StreamRef{ID: streamformat.SyscallStreamID("u-legacy", "sandbox"), Kind: api.RecordKindSyscall}
	val := make([]byte, 8)
	binary.LittleEndian.PutUint64(val, 1)
	endToken := api.EndToken{ID: ref.ID + ":end:1", Source: sourceName, StreamRef: ref, Value: val}
	if err := src.AcknowledgeEnd(context.Background(), endToken); err != nil {
		t.Fatal(err)
	}
	if got := countSourcePrivateKeys(t, private); got != 1 {
		t.Fatalf("expected 1 durable EndAcked tombstone while Pod is API-visible, got %d", got)
	}

	// Reconcile while the terminated Pod is still API-visible must NOT synthesize a fresh StreamEnd.
	drains := drainCoordinator{tracer: tracer}
	if err := src.reconcile(streams, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil {
		t.Fatal(err)
	}
	pending := newEventQueue()
	if err := src.finishTerminated(streams, &pending); err != nil {
		t.Fatal(err)
	}
	if pending.len() != 0 || len(streams) != 0 {
		t.Fatalf("unexpected synthetic StreamEnd for fenced legacy stream: streams=%+v pending=%+v", streams, drainQueueEvents(&pending))
	}

	// Another restart while the Pod remains API-visible must still honor the persisted EndAcked fence.
	restartedView := &fakeStoreView{resources: []store.Resource{terminatedVisible}}
	restarted := &source{
		cgroupRoot: src.cgroupRoot,
		store:      restartedView,
		state:      private,
		tracer:     tracer,
		now:        func() time.Time { return time.Date(2026, 12, 6, 0, 5, 0, 0, time.UTC) },
		inode:      src.inode,
	}
	restartedStreams, err := restarted.loadStreams()
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.reconcile(restartedStreams, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil {
		t.Fatal(err)
	}
	if err := restarted.finishTerminated(restartedStreams, &pending); err != nil {
		t.Fatal(err)
	}
	if pending.len() != 0 {
		t.Fatalf("restarted source synthesized StreamEnd despite persisted fence: %+v", drainQueueEvents(&pending))
	}

	// Once the Pod disappears from local sandbox Pods, a subsequent reconcile GCs the EndAcked tombstone cleanly.
	deletedPod := terminatedVisible
	deletedPod.Deleted = true
	restartedView.resources = []store.Resource{deletedPod}
	if err := restarted.reconcile(restartedStreams, map[uint64]*streamBinding{}, new(uint64), &drains); err != nil {
		t.Fatal(err)
	}
	if got := countSourcePrivateKeys(t, private); got != 0 {
		t.Fatalf("source_private keys after Pod disappearance=%d, want 0", got)
	}
	if !slices.Contains(restartedView.forgotten, "u-legacy") {
		t.Fatal("disappeared Pod was not forgotten from store view")
	}
	restarted.stateMu.Lock()
	leakedDurable := len(restarted.durable)
	restarted.stateMu.Unlock()
	if leakedDurable != 0 {
		t.Fatalf("leaked %d durable stream entries after GC", leakedDurable)
	}
}
