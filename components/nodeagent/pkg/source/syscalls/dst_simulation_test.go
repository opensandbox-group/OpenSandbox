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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc64"
	"math/rand/v2"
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
	"github.com/alibaba/opensandbox/nodeagent/pkg/marker"
	"github.com/alibaba/opensandbox/nodeagent/pkg/pipeline"
	"github.com/alibaba/opensandbox/nodeagent/pkg/registry"
	sourcegroup "github.com/alibaba/opensandbox/nodeagent/pkg/source"
	checkpointstate "github.com/alibaba/opensandbox/nodeagent/pkg/state"
	"github.com/alibaba/opensandbox/nodeagent/pkg/store"
	"github.com/alibaba/opensandbox/nodeagent/pkg/streamformat"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

const (
	dstSeedCount = 56
	dstClusterID = "dst-cluster"
	dstNodeName  = "dst-node"
	dstNamespace = "dst-workloads"
)

// simBPFKernel models the host's eBPF tracked_cgroups map, per-handle
// lost_events overflow map, and asynchronous ring buffer with Flush() barriers.
type simBPFKernel struct {
	mu             sync.Mutex
	cgroupRoot     string
	inodesByPath   map[string]uint64
	nextInode      uint64
	trackedCgroups map[uint64]uint64
	lostEvents     map[uint64]uint64
	activeTracer   *simKernelTracer
	monotonicClock atomic.Uint64

	// Buggify fault injection knobs controlled per seed/step.
	failNextTrack  int
	failNextLost   int
	ringbufMaxSize int
}

func newSimBPFKernel(cgroupRoot string, ringbufMaxSize int) *simBPFKernel {
	k := &simBPFKernel{
		cgroupRoot:     cgroupRoot,
		inodesByPath:   make(map[string]uint64),
		nextInode:      1000,
		trackedCgroups: make(map[uint64]uint64),
		lostEvents:     make(map[uint64]uint64),
		ringbufMaxSize: ringbufMaxSize,
	}
	k.monotonicClock.Store(1_000_000)
	return k
}

func (k *simBPFKernel) createCgroup(podUID, containerID string) uint64 {
	k.mu.Lock()
	defer k.mu.Unlock()
	path := filepath.Join(k.cgroupRoot, "kubepods", "pod"+podUID, "cri-containerd-"+containerID+".scope")
	if err := os.MkdirAll(path, 0o755); err != nil {
		panic(err)
	}
	k.nextInode++
	id := k.nextInode
	k.inodesByPath[path] = id
	return id
}

func (k *simBPFKernel) removeCgroup(podUID, containerID string) {
	k.mu.Lock()
	path := filepath.Join(k.cgroupRoot, "kubepods", "pod"+podUID, "cri-containerd-"+containerID+".scope")
	delete(k.inodesByPath, path)
	k.mu.Unlock()
	_ = os.RemoveAll(path)
}

func (k *simBPFKernel) resolveInode(path string) (uint64, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	id, ok := k.inodesByPath[path]
	if !ok {
		return 0, os.ErrNotExist
	}
	return id, nil
}

func (k *simBPFKernel) isTracked(cgroupID uint64) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	_, ok := k.trackedCgroups[cgroupID]
	return ok
}

func (k *simBPFKernel) openTracer() (kernelTracer, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	// A newly loaded BPF program starts with fresh maps.
	k.trackedCgroups = make(map[uint64]uint64)
	k.lostEvents = make(map[uint64]uint64)
	tracer := newSimKernelTracer(k)
	k.activeTracer = tracer
	return tracer, nil
}

// emitSyscall simulates raw_syscalls/sys_enter firing inside cgroupID.
// Returns (tracked, overflowed).
func (k *simBPFKernel) emitSyscall(cgroupID uint64, syscallNR int64, comm string, forceOverflow bool) (bool, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	handle, tracked := k.trackedCgroups[cgroupID]
	if !tracked || k.activeTracer == nil || k.activeTracer.isClosed() {
		return false, false
	}
	if forceOverflow || (k.ringbufMaxSize > 0 && k.activeTracer.queuedCountLocked() >= k.ringbufMaxSize) {
		k.lostEvents[handle]++
		return true, true
	}
	ns := k.monotonicClock.Add(1_000)
	k.activeTracer.enqueueLocked(kernelMessage{
		Event: kernelEvent{
			MonotonicNS: ns,
			CgroupID:    cgroupID,
			Handle:      handle,
			HostPID:     100,
			HostTID:     101,
			SyscallNR:   syscallNR,
			Comm:        comm,
		},
	})
	return true, false
}

type simKernelTracer struct {
	kernel   *simBPFKernel
	queue    []kernelMessage
	wake     chan struct{}
	closing  chan struct{}
	messages chan kernelMessage
	errors   chan error
	closed   bool
	done     chan struct{}
}

func newSimKernelTracer(kernel *simBPFKernel) *simKernelTracer {
	t := &simKernelTracer{
		kernel:   kernel,
		wake:     make(chan struct{}, 1),
		closing:  make(chan struct{}),
		messages: make(chan kernelMessage, 16),
		errors:   make(chan error, 1),
		done:     make(chan struct{}),
	}
	go t.pump()
	return t
}

func (t *simKernelTracer) isClosed() bool {
	return t.closed
}

func (t *simKernelTracer) queuedCountLocked() int {
	count := 0
	for _, msg := range t.queue {
		if !msg.Drained {
			count++
		}
	}
	return count
}

func (t *simKernelTracer) enqueueLocked(msg kernelMessage) {
	t.queue = append(t.queue, msg)
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

func (t *simKernelTracer) pump() {
	defer close(t.done)
	for {
		t.kernel.mu.Lock()
		for len(t.queue) == 0 && !t.closed {
			k := t.kernel
			k.mu.Unlock()
			<-t.wake
			k.mu.Lock()
		}
		if t.closed {
			t.kernel.mu.Unlock()
			return
		}
		next := t.queue[0]
		t.queue[0] = kernelMessage{}
		t.queue = t.queue[1:]
		if len(t.queue) == 0 {
			t.queue = nil
		}
		t.kernel.mu.Unlock()

		select {
		case t.messages <- next:
		case <-t.closing:
			return
		}
	}
}

func (t *simKernelTracer) Track(cgroupID, handle uint64) error {
	t.kernel.mu.Lock()
	defer t.kernel.mu.Unlock()
	if t.kernel.failNextTrack > 0 {
		t.kernel.failNextTrack--
		return errors.New("buggify: transient BPF Track failure")
	}
	t.kernel.trackedCgroups[cgroupID] = handle
	return nil
}

func (t *simKernelTracer) Untrack(cgroupID uint64) error {
	t.kernel.mu.Lock()
	defer t.kernel.mu.Unlock()
	delete(t.kernel.trackedCgroups, cgroupID)
	return nil
}

func (t *simKernelTracer) Flush() error {
	t.kernel.mu.Lock()
	defer t.kernel.mu.Unlock()
	if t.closed {
		return errors.New("tracer closed")
	}
	t.enqueueLocked(kernelMessage{Drained: true})
	return nil
}

func (t *simKernelTracer) Forget(handle uint64) error {
	t.kernel.mu.Lock()
	defer t.kernel.mu.Unlock()
	delete(t.kernel.lostEvents, handle)
	return nil
}

func (t *simKernelTracer) Messages() <-chan kernelMessage { return t.messages }
func (t *simKernelTracer) Errors() <-chan error           { return t.errors }

func (t *simKernelTracer) Lost() (map[uint64]uint64, error) {
	t.kernel.mu.Lock()
	defer t.kernel.mu.Unlock()
	if t.kernel.failNextLost > 0 {
		t.kernel.failNextLost--
		return nil, errors.New("buggify: transient BPF Lost iteration failure")
	}
	out := make(map[uint64]uint64, len(t.kernel.lostEvents))
	for k, v := range t.kernel.lostEvents {
		out[k] = v
	}
	return out, nil
}

func (t *simKernelTracer) Close() error {
	t.kernel.mu.Lock()
	if !t.closed {
		t.closed = true
		close(t.closing)
		select {
		case t.wake <- struct{}{}:
		default:
		}
	}
	t.kernel.mu.Unlock()
	<-t.done
	return nil
}

// simObjectSink is a cross-platform durable recording Sink backed by on-disk
// object files, streamformat.EncodeBatch, and marker.Encode, with Buggify
// transient failure injection and idempotent retry semantics.
type simObjectSink struct {
	root           string
	mu             sync.Mutex
	objectsByRef   map[string][]checkpointstate.ClosedObject
	seenBatchFirst map[string]string // streamRef -> last appended first RecordID
	failConsume    int
	failFinalize   int
}

func newSimObjectSink(root string, failConsume, failFinalize int) *simObjectSink {
	return &simObjectSink{
		root:           root,
		objectsByRef:   make(map[string][]checkpointstate.ClosedObject),
		seenBatchFirst: make(map[string]string),
		failConsume:    failConsume,
		failFinalize:   failFinalize,
	}
}

func (s *simObjectSink) Capabilities() api.Capabilities {
	return api.Capabilities{RecordKinds: []api.RecordKind{api.RecordKindSyscall}}
}

func (s *simObjectSink) Guarantee() api.DeliveryGuarantee {
	return api.GuaranteeDurable
}

func (s *simObjectSink) Consume(_ context.Context, batch api.Batch) error {
	if len(batch.Items) == 0 {
		return nil
	}
	format, resource, data, err := streamformat.EncodeBatch(batch)
	if err != nil {
		return api.Permanent(err)
	}
	family, err := streamformat.ResolveFamily(format, "", batch.StreamRef, resource, batch.Metadata)
	if err != nil {
		return api.Permanent(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failConsume > 0 {
		s.failConsume--
		return errors.New("buggify: transient sink Consume failure")
	}
	firstRecordID := batch.Items[0].RecordID
	if s.seenBatchFirst[batch.StreamRef.ID] == firstRecordID {
		return nil
	}
	gen := uint64(len(s.objectsByRef[batch.StreamRef.ID]))
	key := family.DataKey(gen)
	fullPath := filepath.Join(s.root, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(fullPath, data, 0o600); err != nil {
		return err
	}
	checksum := crc64.Checksum(data, crc64.MakeTable(crc64.ECMA))
	s.objectsByRef[batch.StreamRef.ID] = append(s.objectsByRef[batch.StreamRef.ID], checkpointstate.ClosedObject{
		Key:        key,
		Generation: gen,
		Size:       int64(len(data)),
		CRC64:      strconv.FormatUint(checksum, 10),
	})
	s.seenBatchFirst[batch.StreamRef.ID] = firstRecordID
	return nil
}

func (s *simObjectSink) Finalize(_ context.Context, request api.FinalizeRequest) error {
	format, err := streamformat.Lookup(request.StreamRef.Kind)
	if err != nil {
		return api.Permanent(err)
	}
	family, err := streamformat.ResolveFamily(format, "", request.StreamRef, request.Resource, request.Metadata)
	if err != nil {
		return api.Permanent(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failFinalize > 0 {
		s.failFinalize--
		return errors.New("buggify: transient sink Finalize failure")
	}
	objects := slices.Clone(s.objectsByRef[request.StreamRef.ID])
	raw, err := marker.Encode(marker.New(request, objects))
	if err != nil {
		return api.Permanent(err)
	}
	markerPath := filepath.Join(s.root, filepath.FromSlash(family.MarkerKey(request.Revision)))
	if existing, readErr := os.ReadFile(markerPath); readErr == nil {
		if !bytes.Equal(existing, raw) {
			return api.Permanent(errors.New("conflicting finalization marker already exists"))
		}
		return nil
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	}
	if err := os.MkdirAll(filepath.Dir(markerPath), 0o750); err != nil {
		return err
	}
	return os.WriteFile(markerPath, raw, 0o600)
}

func (s *simObjectSink) Close(context.Context) error { return nil }

// buggifySourceState injects deterministic transient bbolt write failures.
type buggifySourceState struct {
	inner     registry.SourceState
	mu        sync.Mutex
	failQuota int
}

func (s *buggifySourceState) setFailQuota(n int) {
	s.mu.Lock()
	s.failQuota = n
	s.mu.Unlock()
}

func (s *buggifySourceState) View(fn func(checkpointstate.SourceStateReader) error) error {
	return s.inner.View(fn)
}

func (s *buggifySourceState) Update(fn func(checkpointstate.SourceStateWriter) error) error {
	s.mu.Lock()
	if s.failQuota > 0 {
		s.failQuota--
		s.mu.Unlock()
		return errors.New("buggify: transient bbolt Update failure")
	}
	s.mu.Unlock()
	return s.inner.Update(fn)
}

// interceptingSource records observed AckIntentionalDrop outcomes for the DST
// oracle and optionally intercepts AcknowledgeEnd on a designated stream to
// simulate a crash right between SinkDone=true and SourceDone=true.
type interceptingSource struct {
	inner api.Source

	mu                sync.Mutex
	dropReasonsByRef  map[string][]string
	ackedEnds         map[string]int
	blockAckEndStream string
	blockedAckEndHit  chan struct{}
}

func newInterceptingSource(inner api.Source, blockStream string) *interceptingSource {
	var hit chan struct{}
	if blockStream != "" {
		hit = make(chan struct{})
	}
	return &interceptingSource{
		inner:             inner,
		dropReasonsByRef:  make(map[string][]string),
		ackedEnds:         make(map[string]int),
		blockAckEndStream: blockStream,
		blockedAckEndHit:  hit,
	}
}

func (s *interceptingSource) Capabilities() api.Capabilities { return s.inner.Capabilities() }
func (s *interceptingSource) Start(ctx context.Context, out chan<- api.SourceEvent) error {
	return s.inner.Start(ctx, out)
}
func (s *interceptingSource) Stop(ctx context.Context) error { return s.inner.Stop(ctx) }

func (s *interceptingSource) Acknowledge(ctx context.Context, results []api.AckResult) error {
	err := s.inner.Acknowledge(ctx, results)
	if err == nil {
		s.mu.Lock()
		for _, r := range results {
			if r.Disposition == api.AckIntentionalDrop {
				reason := r.Reason
				if reason == "" {
					reason = defaultPolicyDropReason
				}
				id := r.Token.StreamRef.ID
				s.dropReasonsByRef[id] = api.AddLossReason(s.dropReasonsByRef[id], reason)
			}
		}
		s.mu.Unlock()
	}
	return err
}

func (s *interceptingSource) AcknowledgeEnd(ctx context.Context, token api.EndToken) error {
	s.mu.Lock()
	shouldBlock := s.blockAckEndStream != "" && token.StreamRef.ID == s.blockAckEndStream
	hit := s.blockedAckEndHit
	s.mu.Unlock()
	if shouldBlock {
		select {
		case <-hit:
		default:
			close(hit)
		}
		<-ctx.Done()
		return ctx.Err()
	}
	if err := s.inner.AcknowledgeEnd(ctx, token); err != nil {
		return err
	}
	s.mu.Lock()
	s.ackedEnds[token.StreamRef.ID]++
	s.mu.Unlock()
	return nil
}

func (s *interceptingSource) waitAckEndCount(t *testing.T, streamID string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		c := s.ackedEnds[streamID]
		s.mu.Unlock()
		if c > 0 {
			return
		}
		time.Sleep(3 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for AcknowledgeEnd on %s", streamID)
}

type sandboxExpectation struct {
	podUID             string
	sandboxID          string
	streamID           string
	expectMarker       bool
	expectRestartGap   bool
	expectOverflow     bool
	mustContainSyscall []int64
}

func TestDSTSyscallLifecycleBuggifySimulation(t *testing.T) {
	// Run 56 deterministic PRNG seeds exercising the full Store + syscalls +
	// Mux + Pipeline + bbolt state.DB + durable file Sink + marker.Decode stack.
	sem := make(chan struct{}, 8)
	for seed := uint64(1); seed <= dstSeedCount; seed++ {
		seed := seed
		t.Run(fmt.Sprintf("seed_%02d", seed), func(t *testing.T) {
			t.Parallel()
			sem <- struct{}{}
			defer func() { <-sem }()
			runDSTSeed(t, seed)
		})
	}
}

func runDSTSeed(t *testing.T, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	cgroupRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(cgroupRoot, "cgroup.controllers"), []byte("cpu memory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	sinkDir := t.TempDir()

	dropMode := rng.IntN(2) == 0
	dropPolicy := "block"
	rateLimit := 0.0
	perSandboxQueue := int64(256 << 10)
	if dropMode {
		dropPolicy = "drop"
		if rng.IntN(2) == 0 {
			rateLimit = float64(1 + rng.IntN(3)) // aggressive rate limit to trigger AckIntentionalDrop
		} else {
			perSandboxQueue = 900 // tight byte budget (~1 syscall event) to trigger queue-limit drops
		}
	}

	const targetID = "dst-target"
	memoryBudgetBytes := int64(1 << 20)
	db, err := checkpointstate.Open(stateDir, targetID, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Errorf("close state DB: %v", err)
		}
	}()

	rawSourceState, err := db.SourceState(sourceName)
	if err != nil {
		t.Fatal(err)
	}
	bugState := &buggifySourceState{inner: rawSourceState}
	sharedSink := newSimObjectSink(sinkDir, rng.IntN(2), rng.IntN(2))

	ringbufLimit := 0
	if rng.IntN(3) == 0 {
		ringbufLimit = 4 + rng.IntN(6)
	}
	kernel := newSimBPFKernel(cgroupRoot, ringbufLimit)
	if rng.IntN(3) == 0 {
		kernel.failNextTrack = 1
	}

	k8sClient := fake.NewSimpleClientset()
	expectations := make(map[string]*sandboxExpectation)
	allDropReasons := make(map[string][]string)

	makePod := func(uid, sbID, cid string, phase corev1.PodPhase, running, terminated bool, deleting bool, restartCount int32) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-" + uid,
				Namespace: dstNamespace,
				UID:       types.UID(uid),
				Labels:    map[string]string{"opensandbox.io/id": sbID},
			},
			Spec: corev1.PodSpec{
				NodeName:      dstNodeName,
				RestartPolicy: corev1.RestartPolicyNever,
				Containers:    []corev1.Container{{Name: "sandbox"}},
			},
			Status: corev1.PodStatus{Phase: phase},
		}
		if deleting {
			now := metav1.Now()
			pod.DeletionTimestamp = &now
		}
		var state corev1.ContainerState
		switch {
		case running:
			state.Running = &corev1.ContainerStateRunning{}
		case terminated:
			state.Terminated = &corev1.ContainerStateTerminated{ExitCode: 0}
		default:
			state.Waiting = &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}
		}
		fullCID := ""
		if cid != "" {
			fullCID = "containerd://" + cid
		}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:         "sandbox",
			ContainerID:  fullCID,
			RestartCount: restartCount,
			State:        state,
		}}
		return pod
	}

	// Pre-populate Epoch 1 Pods before Store.Start so initial informer sync is exercised!
	liveUID := fmt.Sprintf("u-live-%d", seed)
	liveStreamID := streamformat.SyscallStreamID(liveUID, "sandbox")
	liveCID0 := "cid-live-0"
	liveCgroup0 := kernel.createCgroup(liveUID, liveCID0)
	livePod := makePod(liveUID, "sb-live", liveCID0, corev1.PodRunning, true, false, false, 0)
	if _, err := k8sClient.CoreV1().Pods(dstNamespace).Create(context.Background(), livePod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectations[liveUID] = &sandboxExpectation{
		podUID:       liveUID,
		sandboxID:    "sb-live",
		streamID:     liveStreamID,
		expectMarker: true,
	}

	crashAckUID := fmt.Sprintf("u-crashack-%d", seed)
	crashAckStreamID := streamformat.SyscallStreamID(crashAckUID, "sandbox")
	crashAckCID := "cid-crashack"
	crashAckCgroup := kernel.createCgroup(crashAckUID, crashAckCID)
	crashAckPod := makePod(crashAckUID, "sb-crashack", crashAckCID, corev1.PodRunning, true, false, false, 0)
	if _, err := k8sClient.CoreV1().Pods(dstNamespace).Create(context.Background(), crashAckPod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectations[crashAckUID] = &sandboxExpectation{
		podUID:       crashAckUID,
		sandboxID:    "sb-crashack",
		streamID:     crashAckStreamID,
		expectMarker: true,
	}

	// Completed API-visible Pod in Epoch 1: finalizes + AcknowledgeEnd completes in Epoch 1,
	// remains API-visible (PodSucceeded) across Epoch 1 -> Epoch 2 restart, then deleted in Epoch 2!
	doneVisibleUID := fmt.Sprintf("u-donevis-%d", seed)
	doneVisibleStreamID := streamformat.SyscallStreamID(doneVisibleUID, "sandbox")
	doneVisiblePod := makePod(doneVisibleUID, "sb-donevis", "cid-donevis", corev1.PodSucceeded, false, true, false, 0)
	if _, err := k8sClient.CoreV1().Pods(dstNamespace).Create(context.Background(), doneVisiblePod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectations[doneVisibleUID] = &sandboxExpectation{
		podUID:       doneVisibleUID,
		sandboxID:    "sb-donevis",
		streamID:     doneVisibleStreamID,
		expectMarker: true,
	}

	// Unstarted deleting Pod (ContainerID == "") — must NOT emit stream or marker.
	unstartedUID := fmt.Sprintf("u-unstarted-%d", seed)
	unstartedPod := makePod(unstartedUID, "sb-unstarted", "", corev1.PodPending, false, false, true, 0)
	if _, err := k8sClient.CoreV1().Pods(dstNamespace).Create(context.Background(), unstartedPod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectations[unstartedUID] = &sandboxExpectation{
		podUID:       unstartedUID,
		sandboxID:    "sb-unstarted",
		streamID:     streamformat.SyscallStreamID(unstartedUID, "sandbox"),
		expectMarker: false,
	}

	log := logger.MustNew(logger.Config{Level: "error"})

	startEpoch := func(blockAckStream string, epochNow time.Time) (
		stopEpoch func(crash bool),
		interceptor *interceptingSource,
		sysSrc *source,
		view store.View,
		runtimeErrors *atomic.Int64,
	) {
		epochCtx, cancelEpoch := context.WithCancel(context.Background())
		runtimeErrors = &atomic.Int64{}
		onErr := func(err error) {
			if err != nil && !errors.Is(err, context.Canceled) {
				runtimeErrors.Add(1)
			}
		}

		identityStore := store.New(k8sClient, dstNodeName, dstClusterID)
		if err := identityStore.Start(epochCtx); err != nil {
			cancelEpoch()
			t.Fatalf("Store.Start failed: %v", err)
		}
		var err error
		view, err = identityStore.ForSource(sourceName)
		if err != nil {
			cancelEpoch()
			t.Fatalf("ForSource failed: %v", err)
		}

		sysSrc = &source{
			cgroupRoot:        cgroupRoot,
			store:             view,
			state:             bugState,
			log:               log.Named(sourceName),
			onError:           onErr,
			runID:             fmt.Sprintf("dst-run-%d-%d", seed, rng.Uint64()),
			reconcileInterval: 8 * time.Millisecond,
			newTracer:         kernel.openTracer,
			wallOffset:        func() (int64, error) { return 1_700_000_000_000_000_000, nil },
			inode:             kernel.resolveInode,
			now:               func() time.Time { return epochNow },
			done:              make(chan struct{}),
			durable:           make(map[string]*durableStream),
		}
		mux, err := sourcegroup.NewMux([]sourcegroup.Child{{Name: sourceName, Source: sysSrc}}, onErr)
		if err != nil {
			cancelEpoch()
			t.Fatalf("NewMux failed: %v", err)
		}
		interceptor = newInterceptingSource(mux, blockAckStream)

		pipe, err := pipeline.New(pipeline.Config{
			BatchMaxItems:        8,
			FlushInterval:        5 * time.Millisecond,
			SinkTimeout:          3 * time.Second,
			RetryMaxInterval:     15 * time.Millisecond,
			MemoryBudgetBytes:    memoryBudgetBytes,
			PerSandboxQueueBytes: perSandboxQueue,
			PerSandboxRateLimit:  rateLimit,
			DropPolicy:           dropPolicy,
		}, interceptor, sharedSink, db, targetID, log, onErr)
		if err != nil {
			cancelEpoch()
			t.Fatalf("pipeline.New failed: %v", err)
		}

		events := make(chan api.SourceEvent, 32)
		if err := interceptor.Start(epochCtx, events); err != nil {
			cancelEpoch()
			t.Fatalf("Mux.Start failed: %v", err)
		}
		pipeDone := make(chan error, 1)
		go func() {
			pipeDone <- pipe.Run(epochCtx, events)
		}()

		stopEpoch = func(crash bool) {
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutdownCancel()
			cancelEpoch()
			if err := interceptor.Stop(shutdownCtx); err != nil {
				t.Fatalf("Mux.Stop failed: %v", err)
			}
			runErr := <-pipeDone
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				t.Fatalf("Pipeline.Run failed with unexpected error: %v", runErr)
			}
			closeCtx := shutdownCtx
			if crash {
				crashedCtx, cancelCrash := context.WithCancel(context.Background())
				cancelCrash()
				closeCtx = crashedCtx
			}
			if err := pipe.Close(closeCtx); err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("Pipeline.Close failed: %v", err)
			}
			interceptor.mu.Lock()
			for streamID, reasons := range interceptor.dropReasonsByRef {
				for _, r := range reasons {
					allDropReasons[streamID] = api.AddLossReason(allDropReasons[streamID], r)
				}
			}
			interceptor.mu.Unlock()
		}
		return stopEpoch, interceptor, sysSrc, view, runtimeErrors
	}

	waitTracked := func(cgroupID uint64) {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if kernel.isTracked(cgroupID) {
				return
			}
			time.Sleep(3 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for cgroup %d attachment", cgroupID)
	}

	baseEpochTime := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	// ==================== EPOCH 1 ====================
	stopEpoch1, interceptor1, _, _, _ := startEpoch(crashAckStreamID, baseEpochTime)
	waitTracked(liveCgroup0)
	waitTracked(crashAckCgroup)

	// Emit burst of syscalls on livePod (triggers ringbuf overflow and/or pipeline drops under drop mode).
	burstCount := 12 + rng.IntN(20)
	for i := range burstCount {
		forceOverflow := rng.IntN(4) == 0
		tracked, overflowed := kernel.emitSyscall(liveCgroup0, int64(100+i), "python3", forceOverflow)
		if tracked && overflowed {
			expectations[liveUID].expectOverflow = true
		}
	}

	// Emit syscalls on crashAckPod, optionally inject overflow + transient bbolt/Lost failure during drain!
	for i := range 6 {
		tracked, overflowed := kernel.emitSyscall(crashAckCgroup, int64(200+i), "sh", i == 2 && rng.IntN(2) == 0)
		if tracked && overflowed {
			expectations[crashAckUID].expectOverflow = true
		}
	}
	if rng.IntN(2) == 0 {
		kernel.failNextLost = 1
	}
	if expectations[crashAckUID].expectOverflow && rng.IntN(2) == 0 {
		bugState.setFailQuota(1) // fails first overflow persist in handleDrain, recovers on next tick!
	}

	// Terminate crashAckPod in K8s (keeping Pod object in API server so Epoch 2 sees it in Store!).
	kernel.removeCgroup(crashAckUID, crashAckCID)
	crashAckTerm := makePod(crashAckUID, "sb-crashack", crashAckCID, corev1.PodSucceeded, false, true, false, 0)
	if _, err := k8sClient.CoreV1().Pods(dstNamespace).Update(context.Background(), crashAckTerm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Delete unstartedPod from K8s API server.
	if err := k8sClient.CoreV1().Pods(dstNamespace).Delete(context.Background(), unstartedPod.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	// Ensure doneVisiblePod completed full Finalize + AcknowledgeEnd in Epoch 1 while staying API-visible!
	interceptor1.waitAckEndCount(t, doneVisibleStreamID, 5*time.Second)

	// Wait until SinkDone=true has been committed for crashAckStreamID and Pipeline hits blocked AcknowledgeEnd!
	select {
	case <-interceptor1.blockedAckEndHit:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for crashAckPod to reach AcknowledgeEnd")
	}

	// Give Pipeline time to flush/drop Epoch 1 livePod events before crashing Epoch 1.
	time.Sleep(15 * time.Millisecond)
	bugState.setFailQuota(0)
	stopEpoch1(true)

	// Inspect quiescent bbolt checkpoint between Epoch 1 and Epoch 2 to set ground-truth restart expectations!
	if err := rawSourceState.View(func(reader checkpointstate.SourceStateReader) error {
		return reader.ForEach(func(key, value []byte) error {
			var p persistedStream
			if err := json.Unmarshal(value, &p); err != nil {
				return err
			}
			if exp := expectations[p.Resource.PodUID]; exp != nil && !p.EndEmitted && !p.EndAcked {
				exp.expectRestartGap = true
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	if !expectations[liveUID].expectRestartGap {
		t.Fatal("live sandbox across restart was not persisted as active before Epoch 1 shutdown")
	}

	// While Node Agent is down between Epoch 1 and Epoch 2, emit untracked outage syscalls on livePod.
	kernel.emitSyscall(liveCgroup0, 999, "outage", false)

	// ==================== EPOCH 2 ====================
	stopEpoch2, interceptor2, sysSrc2, view2, _ := startEpoch("", baseEpochTime.Add(10*time.Minute))

	// Verify startup recovery finishes AcknowledgeEnd for crashAckStreamID without resurrecting state!
	interceptor2.waitAckEndCount(t, crashAckStreamID, 5*time.Second)
	if err := k8sClient.CoreV1().Pods(dstNamespace).Delete(context.Background(), crashAckPod.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	// Re-attach livePod in Epoch 2; optionally simulate an in-place container restart (RestartCount=1)!
	waitTracked(liveCgroup0)
	activeLiveCgroup := liveCgroup0
	activeLiveCID := liveCID0
	activeRestartCount := int32(0)
	if rng.IntN(2) == 0 {
		kernel.removeCgroup(liveUID, liveCID0)
		activeLiveCID = "cid-live-1"
		activeRestartCount = 1
		activeLiveCgroup = kernel.createCgroup(liveUID, activeLiveCID)
		restartedPod := makePod(liveUID, "sb-live", activeLiveCID, corev1.PodRunning, true, false, false, activeRestartCount)
		restartedPod.Spec.RestartPolicy = corev1.RestartPolicyAlways
		if _, err := k8sClient.CoreV1().Pods(dstNamespace).Update(context.Background(), restartedPod, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		waitTracked(activeLiveCgroup)
	}

	// Create Fast-Exit Sandbox (exited with ContainerID != "" before cgroup ever attached).
	fastUID := fmt.Sprintf("u-fast-%d", seed)
	fastStreamID := streamformat.SyscallStreamID(fastUID, "sandbox")
	fastPod := makePod(fastUID, "sb-fast", "cid-fast", corev1.PodSucceeded, false, true, false, 0)
	if _, err := k8sClient.CoreV1().Pods(dstNamespace).Create(context.Background(), fastPod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectations[fastUID] = &sandboxExpectation{
		podUID:       fastUID,
		sandboxID:    "sb-fast",
		streamID:     fastStreamID,
		expectMarker: true,
	}

	// Create Grace-Period Sandbox: attaches while Running, gets DeletionTimestamp != nil while STILL Running,
	// emits shutdown syscalls, and only then transitions to State.Terminated != nil.
	graceUID := fmt.Sprintf("u-grace-%d", seed)
	graceStreamID := streamformat.SyscallStreamID(graceUID, "sandbox")
	graceCID := "cid-grace"
	graceCgroup := kernel.createCgroup(graceUID, graceCID)
	gracePod := makePod(graceUID, "sb-grace", graceCID, corev1.PodRunning, true, false, false, 0)
	if _, err := k8sClient.CoreV1().Pods(dstNamespace).Create(context.Background(), gracePod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectations[graceUID] = &sandboxExpectation{
		podUID:       graceUID,
		sandboxID:    "sb-grace",
		streamID:     graceStreamID,
		expectMarker: true,
	}
	waitTracked(graceCgroup)

	// Set DeletionTimestamp != nil while container is still State.Running!
	graceDeleting := makePod(graceUID, "sb-grace", graceCID, corev1.PodRunning, true, false, true, 0)
	if _, err := k8sClient.CoreV1().Pods(dstNamespace).Update(context.Background(), graceDeleting, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Allow reconcile to observe DeletionTimestamp != nil and verify cgroup remains tracked!
	time.Sleep(18 * time.Millisecond)
	if !kernel.isTracked(graceCgroup) {
		t.Fatal("grace-period deleting Pod untracked cgroup while container was still running")
	}
	const shutdownSyscallNR = int64(7777)
	// Temporarily pause forced ringbuf limit so under "block" policy shutdown syscall is guaranteed lossless.
	kernel.mu.Lock()
	savedLimit := kernel.ringbufMaxSize
	if dropPolicy == "block" {
		kernel.ringbufMaxSize = 0
	}
	kernel.mu.Unlock()
	tracked, overflowed := kernel.emitSyscall(graceCgroup, shutdownSyscallNR, "prestop", false)
	kernel.mu.Lock()
	kernel.ringbufMaxSize = savedLimit
	kernel.mu.Unlock()
	if !tracked {
		t.Fatal("shutdown syscall during grace period was not tracked")
	}
	if overflowed {
		expectations[graceUID].expectOverflow = true
	} else if dropPolicy == "block" {
		expectations[graceUID].mustContainSyscall = append(expectations[graceUID].mustContainSyscall, shutdownSyscallNR)
	}

	// Also emit post-restart syscalls on livePod, then terminate both gracePod and livePod!
	tracked, overflowed = kernel.emitSyscall(activeLiveCgroup, 4321, "after-restart", rng.IntN(3) == 0)
	if tracked && overflowed {
		expectations[liveUID].expectOverflow = true
	}

	kernel.removeCgroup(graceUID, graceCID)
	graceTerminated := makePod(graceUID, "sb-grace", graceCID, corev1.PodSucceeded, false, true, true, 0)
	if _, err := k8sClient.CoreV1().Pods(dstNamespace).Update(context.Background(), graceTerminated, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	kernel.removeCgroup(liveUID, activeLiveCID)
	liveTerminated := makePod(liveUID, "sb-live", activeLiveCID, corev1.PodSucceeded, false, true, false, activeRestartCount)
	if _, err := k8sClient.CoreV1().Pods(dstNamespace).Update(context.Background(), liveTerminated, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	interceptor2.waitAckEndCount(t, fastStreamID, 5*time.Second)
	interceptor2.waitAckEndCount(t, graceStreamID, 5*time.Second)
	interceptor2.waitAckEndCount(t, liveStreamID, 5*time.Second)

	// Delete finished Pods from K8s API so Store evicts all identities and prunes EndAcked tombstones.
	for _, podName := range []string{fastPod.Name, gracePod.Name, livePod.Name, doneVisiblePod.Name} {
		if err := k8sClient.CoreV1().Pods(dstNamespace).Delete(context.Background(), podName, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// Wait until source_private keys prune to 0 after Pod deletion notifications.
	pruneDeadline := time.Now().Add(3 * time.Second)
	for countSourcePrivateKeys(t, rawSourceState) != 0 && time.Now().Before(pruneDeadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// Assert BPF maps have 0 leaked tracked cgroups and 0 leaked lost_events handles before stopping Epoch 2.
	kernel.mu.Lock()
	leakedCgroups := len(kernel.trackedCgroups)
	leakedHandles := len(kernel.lostEvents)
	kernel.mu.Unlock()
	if leakedCgroups != 0 || leakedHandles != 0 {
		t.Fatalf("leaked BPF maps: trackedCgroups=%d lostEvents=%d", leakedCgroups, leakedHandles)
	}

	stopEpoch2(false)

	// ==================== HARD INVARIANT ORACLE ====================
	// 1. 0 leaked source_private keys in bbolt after AcknowledgeEnd.
	if got := countSourcePrivateKeys(t, rawSourceState); got != 0 {
		t.Fatalf("leaked %d source_private keys in bbolt after AcknowledgeEnd", got)
	}

	// 2. 0 leaked durable entries in syscalls Source memory.
	sysSrc2.stateMu.Lock()
	leakedRAM := len(sysSrc2.durable)
	sysSrc2.stateMu.Unlock()
	if leakedRAM != 0 {
		t.Fatalf("leaked %d durable stream entries in RAM", leakedRAM)
	}

	// 3. Store view released all deleted & forgotten Pods.
	if remaining := view2.List(); len(remaining) != 0 {
		t.Fatalf("Store view retained %d Pods after finalization and Forget: %+v", len(remaining), remaining)
	}

	// 4. Verify on-disk markers via marker.Decode and data files for every sandbox!
	format, err := streamformat.Lookup(api.RecordKindSyscall)
	if err != nil {
		t.Fatal(err)
	}
	for _, exp := range expectations {
		res := api.Resource{
			SandboxID:   exp.sandboxID,
			ClusterName: dstClusterID,
			Namespace:   dstNamespace,
			PodName:     "pod-" + exp.podUID,
			PodUID:      exp.podUID,
			NodeName:    dstNodeName,
			Container:   "sandbox",
		}
		streamRef := api.StreamRef{ID: exp.streamID, Kind: api.RecordKindSyscall}
		family, err := streamformat.ResolveFamily(format, "", streamRef, res, nil)
		if err != nil {
			t.Fatal(err)
		}
		markerPath := filepath.Join(sinkDir, filepath.FromSlash(family.MarkerKey(1)))
		rawMarker, readErr := os.ReadFile(markerPath)
		if !exp.expectMarker {
			if !errors.Is(readErr, os.ErrNotExist) {
				t.Fatalf("unstarted sandbox %s unexpectedly wrote marker (err=%v)", exp.sandboxID, readErr)
			}
			continue
		}
		if readErr != nil {
			t.Fatalf("missing marker for %s at %s: %v", exp.sandboxID, markerPath, readErr)
		}
		decoded, err := marker.Decode(rawMarker)
		if err != nil {
			t.Fatalf("marker.Decode failed for %s: %v\nraw=%s", exp.sandboxID, err, string(rawMarker))
		}
		if decoded.StreamRef != exp.streamID || decoded.Resource != res || decoded.Revision != 1 {
			t.Fatalf("marker identity mismatch for %s: %+v", exp.sandboxID, decoded)
		}
		if !decoded.HadSourceGaps || !slices.Contains(decoded.LossReasons, lossReasonLateAttach) {
			t.Fatalf("marker for %s missing late-attach gap: %+v", exp.sandboxID, decoded)
		}
		if exp.expectRestartGap && !slices.Contains(decoded.LossReasons, lossReasonRestart) {
			t.Fatalf("marker for %s missing restart gap: %+v", exp.sandboxID, decoded)
		}
		if !exp.expectRestartGap && slices.Contains(decoded.LossReasons, lossReasonRestart) {
			t.Fatalf("marker for %s falsely reported restart gap: %+v", exp.sandboxID, decoded)
		}
		if exp.expectOverflow && !slices.Contains(decoded.LossReasons, lossReasonOverflow) {
			t.Fatalf("marker for %s missing ring-buffer-overflow: %+v", exp.sandboxID, decoded)
		}
		expectedDrops := allDropReasons[exp.streamID]
		if (len(expectedDrops) > 0) != decoded.HadDrops {
			t.Fatalf("marker HadDrops=%t for %s, want %t (drops=%v, reasons=%v)", decoded.HadDrops, exp.sandboxID, len(expectedDrops) > 0, expectedDrops, decoded.LossReasons)
		}
		for _, dropReason := range expectedDrops {
			if !slices.Contains(decoded.LossReasons, dropReason) {
				t.Fatalf("marker for %s missing durable drop reason %q: got %v", exp.sandboxID, dropReason, decoded.LossReasons)
			}
		}

		// Parse all persisted NDJSON syscall objects referenced by the marker.
		var observedSyscalls []int64
		for _, obj := range decoded.Objects {
			objPath := filepath.Join(sinkDir, filepath.FromSlash(obj.Key))
			rawObj, err := os.ReadFile(objPath)
			if err != nil {
				t.Fatalf("read object %s: %v", objPath, err)
			}
			if int64(len(rawObj)) != obj.Size {
				t.Fatalf("object size mismatch for %s: disk=%d marker=%d", obj.Key, len(rawObj), obj.Size)
			}
			scanner := bufio.NewScanner(bytes.NewReader(rawObj))
			for scanner.Scan() {
				var rec syscallRecord
				if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
					t.Fatalf("invalid JSONL record in %s: %v", obj.Key, err)
				}
				observedSyscalls = append(observedSyscalls, rec.SyscallNR)
			}
			if err := scanner.Err(); err != nil {
				t.Fatalf("scan %s: %v", obj.Key, err)
			}
		}
		if exp.sandboxID == "sb-fast" && len(decoded.Objects) != 0 {
			t.Fatalf("fast-exit sandbox unexpectedly produced data objects: %+v", decoded.Objects)
		}
		for _, mustNR := range exp.mustContainSyscall {
			if !slices.Contains(observedSyscalls, mustNR) {
				t.Fatalf("sandbox %s lost required grace-period syscall %d (observed=%v)", exp.sandboxID, mustNR, observedSyscalls)
			}
		}
	}
}
