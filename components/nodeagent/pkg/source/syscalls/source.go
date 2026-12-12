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
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/registry"
	"github.com/alibaba/opensandbox/nodeagent/pkg/store"
	"github.com/alibaba/opensandbox/nodeagent/pkg/streamformat"
	"github.com/google/uuid"
)

const (
	sourceName = api.SourceNameSyscalls
	// reconcileInterval is this Source's own cadence, faster than the
	// container-log reconcile interval, because cgroup attachment latency
	// directly extends the unobservable coverage gap at container start.
	reconcileInterval            = 5 * time.Second
	sourceQueueSize              = 1024
	initialEndQueueSize          = 64
	defaultPolicyDropReason      = "pipeline-policy-drop"
	lossReasonOverflow           = "ring-buffer-overflow"
	lossReasonSourceBackpressure = "syscall-source-backpressure"
	lossReasonLateAttach         = "syscall-attach-after-container-start"
	lossReasonRestart            = "syscall-agent-restart"
)

type kernelEvent struct {
	MonotonicNS uint64
	CgroupID    uint64
	Handle      uint64
	HostPID     uint32
	HostTID     uint32
	SyscallNR   int64
	Comm        string
}

type kernelMessage struct {
	Event   kernelEvent
	Drained bool
}

type kernelTracer interface {
	Track(cgroupID, handle uint64) error
	Untrack(cgroupID uint64) error
	Flush() error
	Forget(handle uint64) error
	Messages() <-chan kernelMessage
	Errors() <-chan error
	Lost() (map[uint64]uint64, error)
	Close() error
}

type syscallRecord struct {
	SchemaVersion         int       `json:"schema_version"`
	Timestamp             time.Time `json:"timestamp"`
	MonotonicNS           uint64    `json:"monotonic_ns"`
	SyscallNR             int64     `json:"syscall_nr"`
	NodeArch              string    `json:"node_arch"`
	HostPID               uint32    `json:"host_pid"`
	HostTID               uint32    `json:"host_tid"`
	Comm                  string    `json:"comm"`
	ContainerRestartCount int32     `json:"container_restart_count"`
}

type streamRuntime struct {
	streamID          string
	resource          store.Resource
	handle            uint64
	cgroupID          uint64
	sequence          uint64
	coverageStartedAt time.Time
	initialOutcome    api.SourceOutcome
	endDrain          uint64
	endReady          bool
}

func (r *streamRuntime) id() string {
	if r.streamID != "" {
		return r.streamID
	}
	return streamformat.SyscallStreamID(r.resource.PodUID, r.resource.Container)
}

type streamBinding struct {
	stream       *streamRuntime
	cgroupID     uint64
	restartCount int32
	lost         uint64
	drainAfter   uint64
}

type queuedEnd struct {
	afterSeq uint64
	end      *api.StreamEnd
}

// eventQueue stores up to sourceQueueSize pending data deliveries and a
// circular ring of StreamEnd events in exact FIFO order.
type eventQueue struct {
	deliveries                   []*api.Delivery
	ends                         []queuedEnd
	head, count, endHead, endLen int
	enqueued, popped             uint64
}

func newEventQueue() eventQueue {
	return eventQueue{deliveries: make([]*api.Delivery, sourceQueueSize), ends: make([]queuedEnd, initialEndQueueSize)}
}

func (q *eventQueue) ensureInitialized() {
	if len(q.deliveries) == 0 {
		q.deliveries, q.ends = make([]*api.Delivery, sourceQueueSize), make([]queuedEnd, initialEndQueueSize)
	}
}

func (q *eventQueue) deliveryLen() int { return q.count }
func (q *eventQueue) len() int         { return q.count + q.endLen }

func (q *eventQueue) pushDelivery(delivery *api.Delivery) bool {
	if q.count >= sourceQueueSize {
		return false
	}
	q.ensureInitialized()
	q.deliveries[(q.head+q.count)%len(q.deliveries)] = delivery
	q.count++
	q.enqueued++
	return true
}

func (q *eventQueue) pushEnd(end *api.StreamEnd) {
	q.ensureInitialized()
	if q.endLen == len(q.ends) {
		grown := make([]queuedEnd, len(q.ends)*2)
		n := copy(grown, q.ends[q.endHead:])
		copy(grown[n:], q.ends[:q.endHead])
		q.ends, q.endHead = grown, 0
	}
	q.ends[(q.endHead+q.endLen)%len(q.ends)] = queuedEnd{afterSeq: q.enqueued, end: end}
	q.endLen++
}

func (q *eventQueue) peek() (api.SourceEvent, bool) {
	if q.endLen > 0 && q.ends[q.endHead].afterSeq <= q.popped {
		return api.SourceEvent{End: q.ends[q.endHead].end}, true
	}
	if q.count > 0 {
		return api.SourceEvent{Delivery: q.deliveries[q.head]}, true
	}
	return api.SourceEvent{}, false
}

func (q *eventQueue) pop() {
	if q.endLen > 0 && q.ends[q.endHead].afterSeq <= q.popped {
		q.ends[q.endHead] = queuedEnd{}
		q.endHead = (q.endHead + 1) % len(q.ends)
		q.endLen--
		return
	}
	if q.count > 0 {
		q.deliveries[q.head] = nil
		q.head = (q.head + 1) % len(q.deliveries)
		q.count--
		q.popped++
	}
}

type source struct {
	cgroupRoot                   string
	store                        store.View
	state                        registry.SourceState
	log                          logger.Logger
	onError                      func(error)
	runID                        string
	reconcileInterval            time.Duration
	newTracer                    func() (kernelTracer, error)
	wallOffset                   func() (int64, error)
	inode                        func(string) (uint64, error)
	now                          func() time.Time
	mu, stateMu                  sync.Mutex
	cancel                       context.CancelFunc
	done, replayFence, ackNotify chan struct{}
	out                          chan<- api.SourceEvent
	tracer                       kernelTracer
	durable                      map[string]*durableStream
	forgottenInRun               map[string]bool
}

func init() {
	registry.RegisterSource(sourceName, func(dependencies registry.SourceDependencies) (api.Source, error) {
		return &source{cgroupRoot: dependencies.Config.SyscallCgroupRoot, store: dependencies.Store, state: dependencies.State, log: dependencies.Logger.Named(sourceName), onError: dependencies.OnError, runID: uuid.NewString(), done: make(chan struct{})}, nil
	})
}

func (s *source) Capabilities() api.Capabilities {
	return api.Capabilities{RecordKinds: []api.RecordKind{api.RecordKindSyscall}}
}

func (s *source) Start(ctx context.Context, out chan<- api.SourceEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return errors.New("syscalls source already started")
	}
	if _, err := os.Stat(filepath.Join(s.cgroupRoot, "cgroup.controllers")); err != nil {
		return fmt.Errorf("syscalls source requires a cgroup v2 root at %s: %w", s.cgroupRoot, err)
	}
	streams, err := s.loadStreams()
	if err != nil {
		return fmt.Errorf("restore syscall streams: %w", err)
	}
	openTracer := s.newTracer
	if openTracer == nil {
		openTracer = newKernelTracer
	}
	tracer, err := openTracer()
	if err != nil {
		s.stateMu.Lock()
		s.durable = nil
		s.forgottenInRun = nil
		s.stateMu.Unlock()
		return fmt.Errorf("start syscall tracer: %w", err)
	}
	if s.done == nil {
		s.done = make(chan struct{})
	}
	if s.ackNotify == nil {
		s.ackNotify = make(chan struct{}, 1)
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.out = out
	s.tracer = tracer
	go s.run(runCtx, streams)
	return nil
}

func (s *source) Stop(ctx context.Context) error {
	s.mu.Lock()
	cancel := s.cancel
	done := s.done
	s.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *source) isRunning() bool {
	s.mu.Lock()
	started, done := s.cancel != nil, s.done
	s.mu.Unlock()
	if !started || done == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

func (s *source) Acknowledge(_ context.Context, results []api.AckResult) error {
	var dropReasons map[string][]string
	for _, result := range results {
		if err := validateToken(result.Token.Source, result.Token.StreamRef, result.Token.Value); err != nil {
			return api.Permanent(err)
		}
		if result.Guarantee != api.GuaranteeDurable && result.Guarantee != api.GuaranteeBestEffort {
			return api.Permanent(fmt.Errorf("unsupported delivery guarantee %q", result.Guarantee))
		}
		if result.Disposition != api.AckDelivered && result.Disposition != api.AckIntentionalDrop {
			return api.Permanent(fmt.Errorf("unsupported acknowledgement disposition %q", result.Disposition))
		}
		if result.Disposition == api.AckIntentionalDrop {
			if dropReasons == nil {
				dropReasons = make(map[string][]string)
			}
			reason := result.Reason
			if reason == "" {
				reason = defaultPolicyDropReason
			}
			streamID := result.Token.StreamRef.ID
			dropReasons[streamID] = api.AddLossReason(dropReasons[streamID], reason)
		}
	}
	if len(dropReasons) == 0 {
		return nil
	}
	return s.recordIntentionalDrops(dropReasons)
}

func (s *source) HoldFinalizeReplay() func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return func() {}
	}
	if s.replayFence == nil {
		s.replayFence = make(chan struct{})
	}
	ch := s.replayFence
	return sync.OnceFunc(func() { close(ch) })
}

func (s *source) finalizeReplayWait() <-chan struct{} {
	s.mu.Lock()
	ch := s.replayFence
	s.mu.Unlock()
	if ch == nil {
		return nil
	}
	select {
	case <-ch:
		return nil
	default:
		return ch
	}
}

func (s *source) AcknowledgeEnd(_ context.Context, token api.EndToken) error {
	if err := validateEndToken(token); err != nil {
		return api.Permanent(err)
	}
	if err := s.acknowledgeStreamEnd(token.StreamRef, s.isRunning()); err != nil {
		return err
	}
	s.mu.Lock()
	notify := s.ackNotify
	s.mu.Unlock()
	select {
	case notify <- struct{}{}:
	default:
	}
	return nil
}

func (s *source) IsEndAcknowledged(token api.EndToken) bool {
	if validateEndToken(token) != nil {
		return false
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.durable[token.StreamRef.ID] != nil && s.durable[token.StreamRef.ID].ackedEnd
}

func validateToken(source string, streamRef api.StreamRef, value []byte) error {
	if source != sourceName || streamRef.Kind != api.RecordKindSyscall || !strings.HasPrefix(streamRef.ID, sourceName+"/") {
		return errors.New("syscalls token identity is invalid")
	}
	if len(value) != 8 {
		return errors.New("syscalls token value is invalid")
	}
	return nil
}

func parseSyscallStreamID(streamID string) (string, string, bool) {
	rest, ok := strings.CutPrefix(streamID, sourceName+"/")
	if !ok {
		return "", "", false
	}
	podUID, container, ok := strings.Cut(rest, "/")
	if !ok || podUID == "" || container == "" || strings.Contains(container, "/") || streamformat.SyscallStreamID(podUID, container) != streamID {
		return "", "", false
	}
	return podUID, container, true
}

func validateEndToken(token api.EndToken) error {
	if err := validateToken(token.Source, token.StreamRef, token.Value); err != nil {
		return err
	}
	if _, _, ok := parseSyscallStreamID(token.StreamRef.ID); !ok || binary.LittleEndian.Uint64(token.Value) != 1 || token.ID != token.StreamRef.ID+":end:1" {
		return errors.New("syscalls end token is invalid")
	}
	return nil
}

func (s *source) run(ctx context.Context, streams map[string]*streamRuntime) {
	defer close(s.done)
	defer close(s.out)
	defer func() { _ = s.pruneCompletedStreams(nil) }()
	defer func() {
		if err := s.tracer.Close(); err != nil && s.onError != nil {
			s.onError(fmt.Errorf("close syscall tracer: %w", err))
		}
	}()

	byHandle := make(map[uint64]*streamBinding)
	drains := drainCoordinator{tracer: s.tracer}
	pending := newEventQueue()
	var nextHandle uint64
	readWallOffset := s.wallOffset
	if readWallOffset == nil {
		readWallOffset = monotonicWallOffset
	}
	clockOffset, err := readWallOffset()
	if err != nil {
		s.reportError(fmt.Errorf("read monotonic clock: %w", err))
		return
	}
	s.mu.Lock()
	replayWait, ackNotify := s.replayFence, s.ackNotify
	s.mu.Unlock()
	if err := s.reconcile(streams, byHandle, &nextHandle, &drains); err != nil {
		s.reportError(err)
	}
	if err := s.finishTerminated(streams, &pending); err != nil {
		s.reportError(err)
	}

	interval := s.reconcileInterval
	if interval <= 0 {
		interval = reconcileInterval
	}
	reconcileTicker := time.NewTicker(interval)
	defer reconcileTicker.Stop()
	for {
		var output chan<- api.SourceEvent
		var next api.SourceEvent
		for {
			candidate, ok := pending.peek()
			if !ok {
				break
			}
			if candidate.End != nil {
				outcome, alreadyAcked := s.peekQueuedEnd(candidate.End.StreamRef.ID)
				if alreadyAcked {
					pending.pop()
					continue
				}
				endCopy := *candidate.End
				endCopy.Outcome = outcome
				candidate.End = &endCopy
			}
			output, next = s.out, candidate
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-ackNotify:
		case <-replayWait:
			replayWait = nil
			if err := s.reconcile(streams, byHandle, &nextHandle, &drains); err != nil {
				s.reportError(err)
			}
			if err := s.finishTerminated(streams, &pending); err != nil {
				s.reportError(err)
			}
		case output <- next:
			pending.pop()
			if next.End != nil {
				s.markEndSent(next.End.StreamRef.ID)
			}
		case message, ok := <-s.tracer.Messages():
			if !ok {
				s.reportError(errors.New("syscall tracer event stream closed"))
				return
			}
			if message.Drained {
				s.handleDrain(streams, byHandle, &drains, &pending)
				continue
			}
			if err := s.enqueueEvent(&pending, byHandle[message.Event.Handle], message.Event, clockOffset); err != nil {
				s.reportError(err)
			}
		case err, ok := <-s.tracer.Errors():
			if !ok {
				s.reportError(errors.New("syscall tracer error stream closed"))
				return
			}
			if err != nil {
				s.reportError(fmt.Errorf("read syscall tracer: %w", err))
				return
			}
		case <-s.store.Changes():
			if err := s.reconcile(streams, byHandle, &nextHandle, &drains); err != nil {
				s.reportError(err)
			}
			if err := s.finishTerminated(streams, &pending); err != nil {
				s.reportError(err)
			}
		case <-reconcileTicker.C:
			if err := s.reconcile(streams, byHandle, &nextHandle, &drains); err != nil {
				s.reportError(err)
			}
			s.collectAndRetireDrained(streams, byHandle, drains.completed)
			if nextOffset, err := readWallOffset(); err != nil {
				s.reportError(fmt.Errorf("refresh monotonic clock: %w", err))
			} else {
				clockOffset = nextOffset
			}
			if err := s.finishTerminated(streams, &pending); err != nil {
				s.reportError(err)
			}
			if err := drains.start(); err != nil {
				s.reportError(fmt.Errorf("flush syscall ring buffer: %w", err))
			}
		}
	}
}

// drainCoordinator serializes ring-buffer drains against the tracer. schedule
// queues a request and returns the drain generation it will complete under;
// start issues at most one tracer Flush at a time; complete consumes the
// tracer's Drained message for the in-flight generation.
type drainCoordinator struct {
	tracer     kernelTracer
	generation uint64
	inFlight   uint64
	completed  uint64
	queued     bool
}

func (d *drainCoordinator) schedule() (uint64, error) {
	target := d.generation + 1
	d.queued = true
	if err := d.start(); err != nil {
		return target, err
	}
	return target, nil
}

func (d *drainCoordinator) start() error {
	if d.inFlight != 0 || !d.queued {
		return nil
	}
	if err := d.tracer.Flush(); err != nil {
		return err
	}
	d.generation++
	d.inFlight = d.generation
	d.queued = false
	return nil
}

func (d *drainCoordinator) complete() (uint64, error) {
	if d.inFlight == 0 {
		return 0, errors.New("unexpected syscall drain barrier")
	}
	completed := d.inFlight
	d.inFlight = 0
	d.completed = completed
	return completed, nil
}

func (s *source) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// reconcile aligns the tracked stream set with the Store view: it resolves
// cgroups for containers needing attachment, attaches new streams, hot-swaps
// the tracer binding when a container's cgroup or restart count changes,
// prepares ends for terminated or vanished Pods, and releases Pod identities
// that never became streams.
func (s *source) reconcile(streams map[string]*streamRuntime, byHandle map[uint64]*streamBinding, nextHandle *uint64, drains *drainCoordinator) error {
	resources := s.store.List()
	seen := make(map[string]bool, len(resources))
	toResolve := make([]store.Resource, 0, len(resources))
	for _, resource := range resources {
		seen[resource.PodUID] = true
		stream := streams[resource.PodUID]
		if !resource.Terminated && resource.ContainerID != "" && (stream == nil || !stream.endReady && (stream.handle == 0 || stream.resource.ContainerID != resource.ContainerID || stream.resource.ContainerRestartCount != resource.ContainerRestartCount)) {
			toResolve = append(toResolve, resource)
		}
	}
	var resolved map[string]resolvedCgroup
	var resolveErr error
	if s.inode == nil {
		resolved, resolveErr = resolveCgroups(s.cgroupRoot, toResolve)
	} else {
		resolved, resolveErr = resolveCgroupsWithInode(s.cgroupRoot, toResolve, s.inode)
	}
	for _, resource := range resources {
		stream := streams[resource.PodUID]
		if stream != nil && stream.endReady {
			continue
		}
		if resource.Terminated {
			if stream == nil {
				streamID := streamformat.SyscallStreamID(resource.PodUID, resource.Container)
				if resource.ContainerID == "" {
					s.store.Forget(resource.PodUID)
					continue
				}
				if s.finalizeReplayWait() != nil {
					continue
				}
				if s.hasDurableStream(streamID) {
					s.releaseCompletedFallbackPod(streamID, resource.PodUID)
					continue
				}
				stream = &streamRuntime{streamID: streamID, resource: resource, coverageStartedAt: s.currentTime().UTC().Truncate(time.Second), initialOutcome: api.SourceOutcome{HadSourceGaps: true, LossReasons: []string{lossReasonLateAttach}}, endReady: true}
				registered, err := s.registerReconciledStream(stream)
				if err != nil {
					return errors.Join(resolveErr, err)
				}
				if registered {
					streams[resource.PodUID] = stream
				}
				continue
			}
			if err := s.prepareEnd(stream, byHandle[stream.handle], drains); err != nil {
				return errors.Join(resolveErr, err)
			}
			continue
		}
		if resource.ContainerID == "" {
			continue
		}
		if stream != nil && stream.handle != 0 && stream.resource.ContainerID == resource.ContainerID && stream.resource.ContainerRestartCount == resource.ContainerRestartCount {
			stream.resource = resource
			continue
		}
		cgroup, found := resolved[resource.PodUID]
		if !found {
			continue
		}
		cgroupID := cgroup.id
		if stream == nil {
			streamID := streamformat.SyscallStreamID(resource.PodUID, resource.Container)
			if s.hasDurableStream(streamID) {
				continue
			}
			stream = &streamRuntime{
				streamID:          streamID,
				resource:          resource,
				coverageStartedAt: s.currentTime().UTC().Truncate(time.Second),
				initialOutcome: api.SourceOutcome{
					HadSourceGaps: true,
					LossReasons:   []string{lossReasonLateAttach},
				},
			}
			registered, err := s.registerReconciledStream(stream)
			if err != nil {
				return errors.Join(resolveErr, err)
			}
			if !registered {
				continue
			}
			streams[resource.PodUID] = stream
		}
		if stream.handle == 0 {
			if err := s.attach(stream, resource, cgroupID, nextHandle, byHandle); err != nil {
				return errors.Join(resolveErr, err)
			}
			continue
		}
		previousContainerID := stream.resource.ContainerID
		previousRestartCount := stream.resource.ContainerRestartCount
		if stream.cgroupID != cgroupID || previousContainerID != resource.ContainerID || previousRestartCount != resource.ContainerRestartCount {
			previousBinding := byHandle[stream.handle]
			if previousBinding != nil && previousBinding.drainAfter != 0 {
				continue
			}
			if err := s.tracer.Untrack(stream.cgroupID); err != nil {
				return errors.Join(resolveErr, fmt.Errorf("untrack replaced cgroup %d: %w", stream.cgroupID, err))
			}
			generation, err := drains.schedule()
			if previousBinding != nil {
				previousBinding.drainAfter = generation
			}
			if err != nil {
				return errors.Join(resolveErr, fmt.Errorf("flush replaced cgroup %d: %w", stream.cgroupID, err))
			}
			(*nextHandle)++
			if err := s.tracer.Track(cgroupID, *nextHandle); err != nil {
				return errors.Join(resolveErr, fmt.Errorf("track replacement cgroup %d: %w", cgroupID, err))
			}
			stream.handle = *nextHandle
			stream.cgroupID = cgroupID
			byHandle[stream.handle] = &streamBinding{stream: stream, cgroupID: cgroupID, restartCount: resource.ContainerRestartCount}
		}
		stream.resource = resource
	}
	for podUID, stream := range streams {
		if seen[podUID] || stream.endReady || stream.endDrain != 0 {
			continue
		}
		if err := s.prepareEnd(stream, byHandle[stream.handle], drains); err != nil {
			return errors.Join(resolveErr, err)
		}
	}
	if err := s.pruneCompletedStreams(seen); err != nil {
		return errors.Join(resolveErr, err)
	}
	return resolveErr
}

func (s *source) attach(stream *streamRuntime, resource store.Resource, cgroupID uint64, nextHandle *uint64, byHandle map[uint64]*streamBinding) error {
	(*nextHandle)++
	stream.resource = resource
	stream.handle = *nextHandle
	stream.cgroupID = cgroupID
	if err := s.tracer.Track(cgroupID, stream.handle); err != nil {
		stream.handle = 0
		stream.cgroupID = 0
		return fmt.Errorf("track cgroup %d: %w", cgroupID, err)
	}
	byHandle[stream.handle] = &streamBinding{stream: stream, cgroupID: cgroupID, restartCount: resource.ContainerRestartCount}
	return nil
}

// prepareEnd begins closing a stream: it untracks the cgroup and schedules a
// drain so in-flight events land before the StreamEnd is emitted. It is
// a no-op while a drain for this stream is already pending.
func (s *source) prepareEnd(stream *streamRuntime, binding *streamBinding, drains *drainCoordinator) error {
	if stream.endDrain != 0 || binding != nil && binding.drainAfter != 0 {
		return nil
	}
	if stream.handle == 0 {
		stream.endReady = true
		return nil
	}
	if err := s.tracer.Untrack(stream.cgroupID); err != nil {
		return fmt.Errorf("untrack cgroup %d before stream end: %w", stream.cgroupID, err)
	}
	generation, err := drains.schedule()
	if binding != nil {
		binding.drainAfter = generation
	}
	stream.endDrain = generation
	if err != nil {
		return fmt.Errorf("flush cgroup %d before stream end: %w", stream.cgroupID, err)
	}
	return nil
}

func (s *source) enqueueEvent(pending *eventQueue, binding *streamBinding, event kernelEvent, clockOffset int64) error {
	if binding == nil || binding.cgroupID != event.CgroupID {
		return nil
	}
	if pending.deliveryLen() >= sourceQueueSize {
		stream := binding.stream
		firstGap, err := s.recordSourceGap(stream, lossReasonSourceBackpressure)
		if firstGap && s.log != nil {
			s.log.Warnf("syscall source queue is full; dropping events for sandbox %s", stream.resource.SandboxID)
		}
		return err
	}
	stream := binding.stream
	stream.sequence++
	timestamp := time.Unix(0, clockOffset+int64(event.MonotonicNS)).UTC()
	body, err := json.Marshal(syscallRecord{SchemaVersion: 1, Timestamp: timestamp, MonotonicNS: event.MonotonicNS, SyscallNR: event.SyscallNR, NodeArch: runtime.GOARCH, HostPID: event.HostPID, HostTID: event.HostTID, Comm: event.Comm, ContainerRestartCount: binding.restartCount})
	if err != nil {
		return fmt.Errorf("encode syscall record: %w", err)
	}
	streamRef := api.StreamRef{ID: stream.id(), Kind: api.RecordKindSyscall}
	value := make([]byte, 8)
	binary.LittleEndian.PutUint64(value, stream.sequence)
	eventID := streamRef.ID + ":" + s.runID + ":" + strconv.FormatUint(stream.sequence, 10)
	pending.pushDelivery(&api.Delivery{
		Record:    api.Record{Kind: api.RecordKindSyscall, Timestamp: timestamp, Body: body, Resource: stream.resource.Resource},
		StreamRef: streamRef,
		AckToken:  api.AckToken{ID: eventID, Source: sourceName, StreamRef: streamRef, Value: value},
		RecordID:  eventID,
	})
	return nil
}

func (s *source) handleDrain(streams map[string]*streamRuntime, byHandle map[uint64]*streamBinding, drains *drainCoordinator, pending *eventQueue) {
	completed, err := drains.complete()
	if err != nil {
		s.reportError(err)
		return
	}
	s.collectAndRetireDrained(streams, byHandle, completed)
	if err := s.finishTerminated(streams, pending); err != nil {
		s.reportError(err)
	}
	if err := drains.start(); err != nil {
		s.reportError(fmt.Errorf("flush queued syscall ring buffer: %w", err))
	}
}

func (s *source) collectAndRetireDrained(streams map[string]*streamRuntime, byHandle map[uint64]*streamBinding, completed uint64) {
	failedHandles, lostReadFailed, err := s.collectLossWithStatus(byHandle)
	if err != nil {
		s.reportError(err)
	}
	if lostReadFailed || completed == 0 {
		return
	}
	var blockedStreams map[*streamRuntime]bool
	for handle, binding := range byHandle {
		if binding.drainAfter == 0 || binding.drainAfter > completed {
			continue
		}
		if failedHandles[handle] {
			if blockedStreams == nil {
				blockedStreams = make(map[*streamRuntime]bool)
			}
			blockedStreams[binding.stream] = true
			continue
		}
		if err := s.tracer.Forget(handle); err != nil {
			s.reportError(fmt.Errorf("forget drained syscall handle %d: %w", handle, err))
		}
		delete(byHandle, handle)
		if binding.stream.handle == handle {
			binding.stream.handle = 0
			binding.stream.cgroupID = 0
		}
	}
	for _, stream := range streams {
		if stream.endDrain != 0 && stream.endDrain <= completed && !blockedStreams[stream] {
			stream.endDrain = 0
			stream.endReady = true
		}
	}
}

func (s *source) collectLoss(byHandle map[uint64]*streamBinding) error {
	_, _, err := s.collectLossWithStatus(byHandle)
	return err
}

func (s *source) collectLossWithStatus(byHandle map[uint64]*streamBinding) (map[uint64]bool, bool, error) {
	lost, err := s.tracer.Lost()
	if err != nil {
		return nil, true, fmt.Errorf("read syscall loss counters: %w", err)
	}
	var failedHandles map[uint64]bool
	var errs []error
	for handle, total := range lost {
		binding := byHandle[handle]
		if binding == nil || total <= binding.lost {
			continue
		}
		stream := binding.stream
		delta := total - binding.lost
		if s.log != nil {
			s.log.Warnf("syscall ring buffer dropped %d events for sandbox %s", delta, stream.resource.SandboxID)
		}
		if _, persistErr := s.recordSourceGap(stream, lossReasonOverflow); persistErr != nil {
			if failedHandles == nil {
				failedHandles = make(map[uint64]bool)
			}
			failedHandles[handle] = true
			errs = append(errs, persistErr)
			continue
		}
		binding.lost = total
	}
	return failedHandles, false, errors.Join(errs...)
}

func (s *source) finishTerminated(streams map[string]*streamRuntime, pending *eventQueue) error {
	if s.finalizeReplayWait() != nil {
		return nil
	}
	for podUID, stream := range streams {
		if !stream.endReady {
			continue
		}
		outcome, alreadyAcked, err := s.prepareStreamEnd(stream)
		if err != nil {
			return err
		}
		if alreadyAcked {
			delete(streams, podUID)
			continue
		}
		streamRef := api.StreamRef{ID: stream.id(), Kind: api.RecordKindSyscall}
		value := make([]byte, 8)
		binary.LittleEndian.PutUint64(value, 1)
		end := &api.StreamEnd{StreamRef: streamRef, EndToken: api.EndToken{ID: streamRef.ID + ":end:1", Source: sourceName, StreamRef: streamRef, Value: value}, Revision: 1, CoverageStartedAt: stream.coverageStartedAt, Resource: stream.resource.Resource, Outcome: outcome}
		pending.pushEnd(end)
		delete(streams, podUID)
	}
	return nil
}

func (s *source) reportError(err error) {
	if s.onError != nil {
		s.onError(err)
	}
}
