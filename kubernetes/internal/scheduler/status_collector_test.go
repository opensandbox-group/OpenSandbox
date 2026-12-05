// Copyright 2025 The OpenSandbox Authors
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

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

type testTaskStatusClient struct {
	task *api.Task
	err  error
}

func (c *testTaskStatusClient) Get(context.Context) (*api.Task, error) {
	return c.task, c.err
}

func (c *testTaskStatusClient) Set(context.Context, *api.Task) (*api.Task, error) {
	return nil, nil
}

func TestDefaultTaskStatusCollectorCollectDistinguishesEmptyAndError(t *testing.T) {
	queryErr := errors.New("executor unavailable")
	activeTask := &api.Task{Name: "task-1"}
	collector := &defaultTaskStatusCollector{
		creator: func(ip string) taskClient {
			switch ip {
			case "10.0.0.1":
				return &testTaskStatusClient{}
			case "10.0.0.2":
				return &testTaskStatusClient{task: activeTask}
			default:
				return &testTaskStatusClient{err: queryErr}
			}
		},
		logger: testLogger,
	}

	tasks, err := collector.Collect(context.Background(), []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"})
	if !errors.Is(err, queryErr) {
		t.Fatalf("Collect() error = %v, want wrapped query error", err)
	}
	if !strings.Contains(err.Error(), "10.0.0.3") {
		t.Fatalf("Collect() error = %v, want IP context", err)
	}
	if task, ok := tasks["10.0.0.1"]; !ok || task != nil {
		t.Fatalf("Collect() empty result = (%v, %t), want explicit nil entry", task, ok)
	}
	if task, ok := tasks["10.0.0.2"]; !ok || task != activeTask {
		t.Fatalf("Collect() active result = (%v, %t), want active task", task, ok)
	}
	if _, ok := tasks["10.0.0.3"]; ok {
		t.Fatal("Collect() should omit the result for a failed query")
	}
}

func TestDefaultTaskStatusCollectorCollectWithoutErrors(t *testing.T) {
	collector := &defaultTaskStatusCollector{
		creator: func(string) taskClient {
			return &testTaskStatusClient{}
		},
		logger: testLogger,
	}

	tasks, err := collector.Collect(context.Background(), []string{"10.0.0.1"})
	if err != nil {
		t.Fatalf("Collect() error = %v, want nil", err)
	}
	if task, ok := tasks["10.0.0.1"]; !ok || task != nil {
		t.Fatalf("Collect() empty result = (%v, %t), want explicit nil entry", task, ok)
	}
}

type barrierTaskClient struct {
	ip           string
	task         *api.Task
	inFlight     *atomic.Int64
	peakInFlight *atomic.Int64
	getCalls     *atomic.Int64
	onEnter      func(ctx context.Context, cur int64) error
}

func (c *barrierTaskClient) Get(ctx context.Context) (*api.Task, error) {
	c.getCalls.Add(1)
	cur := c.inFlight.Add(1)
	for {
		prev := c.peakInFlight.Load()
		if cur <= prev || c.peakInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer c.inFlight.Add(-1)

	if c.onEnter != nil {
		if err := c.onEnter(ctx, cur); err != nil {
			return nil, err
		}
	}
	return c.task, nil
}

func (c *barrierTaskClient) Set(context.Context, *api.Task) (*api.Task, error) {
	return nil, nil
}

func TestDefaultTaskStatusCollector_BoundedConcurrencyAndDeduplication(t *testing.T) {
	const (
		uniqueCount    = 256
		duplicateCount = 64
		totalInputs    = uniqueCount + duplicateCount
	)

	uniqueIPs := make([]string, uniqueCount)
	ipList := make([]string, 0, totalInputs)
	expectedTasks := make(map[string]*api.Task, uniqueCount)
	for i := range uniqueCount {
		ip := fmt.Sprintf("10.20.%d.%d", i/256, i%256)
		uniqueIPs[i] = ip
		ipList = append(ipList, ip)
		if i%4 == 0 {
			// Every 4th pod reports an explicit empty (nil) task.
			expectedTasks[ip] = nil
		} else {
			expectedTasks[ip] = &api.Task{Name: fmt.Sprintf("task-%d", i)}
		}
	}
	for i := range duplicateCount {
		ipList = append(ipList, uniqueIPs[i])
	}

	var (
		inFlight     atomic.Int64
		peakInFlight atomic.Int64
		creatorCalls atomic.Int64
		getCalls     atomic.Int64
		firstWave    = make(chan struct{})
		releaseOnce  sync.Once
	)

	collector := newTaskStatusCollector(func(ip string) taskClient {
		creatorCalls.Add(1)
		return &barrierTaskClient{
			ip:           ip,
			task:         expectedTasks[ip],
			inFlight:     &inFlight,
			peakInFlight: &peakInFlight,
			getCalls:     &getCalls,
			onEnter: func(_ context.Context, cur int64) error {
				if cur == defaultMaxConcurrentCollects {
					// Hold all 32 workers briefly so any 33rd unthrottled goroutine would enter and raise peakInFlight.
					time.Sleep(2 * time.Millisecond)
					releaseOnce.Do(func() { close(firstWave) })
				}
				<-firstWave
				return nil
			},
		}
	}, testLogger)

	tasks, err := collector.Collect(context.Background(), ipList)
	if err != nil {
		t.Fatalf("Collect() unexpected error = %v", err)
	}
	if got := peakInFlight.Load(); got > defaultMaxConcurrentCollects || got != defaultMaxConcurrentCollects {
		t.Fatalf("peak concurrent in-flight HTTP calls = %d, want exactly %d (<= %d)", got, defaultMaxConcurrentCollects, defaultMaxConcurrentCollects)
	}
	if got := creatorCalls.Load(); got != uniqueCount {
		t.Fatalf("creator calls = %d, want %d (duplicates must be coalesced)", got, uniqueCount)
	}
	if got := getCalls.Load(); got != uniqueCount {
		t.Fatalf("HTTP Get calls = %d, want %d (duplicates must be coalesced)", got, uniqueCount)
	}
	if len(tasks) != uniqueCount {
		t.Fatalf("len(tasks) = %d, want %d", len(tasks), uniqueCount)
	}
	for _, ip := range ipList {
		gotTask, ok := tasks[ip]
		if !ok {
			t.Fatalf("missing result entry for IP %s", ip)
		}
		if gotTask != expectedTasks[ip] {
			t.Fatalf("tasks[%s] = %v, want %v", ip, gotTask, expectedTasks[ip])
		}
	}
}

func TestDefaultTaskStatusCollector_ContextCanceledWhileQueued(t *testing.T) {
	const (
		inFlightLimit = defaultMaxConcurrentCollects // 32
		queuedRemain  = 200
		totalUnique   = inFlightLimit + queuedRemain // 232
	)

	ips := make([]string, totalUnique)
	for i := range totalUnique {
		ips[i] = fmt.Sprintf("10.30.0.%d", i+1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		inFlight     atomic.Int64
		peakInFlight atomic.Int64
		creatorCalls atomic.Int64
		getCalls     atomic.Int64
		entered      atomic.Int64
		all32In      = make(chan struct{})
	)

	collector := newTaskStatusCollector(func(ip string) taskClient {
		creatorCalls.Add(1)
		return &barrierTaskClient{
			ip:           ip,
			task:         &api.Task{Name: "active-" + ip},
			inFlight:     &inFlight,
			peakInFlight: &peakInFlight,
			getCalls:     &getCalls,
			onEnter: func(reqCtx context.Context, _ int64) error {
				if entered.Add(1) == inFlightLimit {
					close(all32In)
				}
				<-reqCtx.Done()
				return reqCtx.Err()
			},
		}
	}, testLogger)

	go func() {
		<-all32In
		// Cancel parent context while all 32 workers are occupied and 200 IPs remain queued.
		cancel()
	}()

	tasks, err := collector.Collect(ctx, ips)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Collect() error = %v, want context.Canceled", err)
	}
	if got := getCalls.Load(); got != inFlightLimit {
		t.Fatalf("HTTP Get calls = %d, want %d (remaining %d queued IPs must not be queried)", got, inFlightLimit, queuedRemain)
	}
	if got := creatorCalls.Load(); got != inFlightLimit {
		t.Fatalf("creator calls = %d, want %d (remaining %d queued IPs must not instantiate clients)", got, inFlightLimit, queuedRemain)
	}
	if len(tasks) != 0 {
		t.Fatalf("len(tasks) = %d, want 0 (unqueried and canceled IPs must be omitted, never nil-mapped)", len(tasks))
	}

	// Verify end-to-end scheduler invariant: unqueried IPs omitted from Collect() result
	// preserve existing Running task status and are never misclassified as empty (nil) tasks.
	now := metav1.Now()
	allPods := make([]*corev1.Pod, totalUnique)
	taskNodes := make([]*taskNode, totalUnique)
	for i, ip := range ips {
		podName := fmt.Sprintf("pod-%d", i)
		allPods[i] = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podName},
			Status:     corev1.PodStatus{PodIP: ip},
		}
		taskNodes[i] = &taskNode{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("task-%d", i)},
			IP:         ip,
			PodName:    podName,
			Status: &api.Task{
				Name: fmt.Sprintf("task-%d", i),
				ProcessStatus: &api.ProcessStatus{
					Running: &api.Running{StartedAt: now},
				},
			},
			tState: RunningTaskState,
		}
	}
	canceledCtx, cancelImmediate := context.WithCancel(context.Background())
	cancelImmediate()
	var zeroCalls atomic.Int64
	sch := &defaultTaskScheduler{
		allPods:   allPods,
		taskNodes: taskNodes,
		taskStatusCollector: &ctxBoundCollectorAdapter{
			ctx: canceledCtx,
			inner: newTaskStatusCollector(func(string) taskClient {
				zeroCalls.Add(1)
				return &testTaskStatusClient{}
			}, testLogger),
		},
		logger: testLogger,
	}
	sch.collectTaskStatus(taskNodes)
	if got := zeroCalls.Load(); got != 0 {
		t.Fatalf("pre-canceled Collect() invoked creator %d times, want 0", got)
	}
	for i, node := range taskNodes {
		if node.Status == nil || node.tState != RunningTaskState {
			t.Fatalf("taskNodes[%d] state=(%v, %v), want preserved RunningTaskState with non-nil Status", i, node.tState, node.Status)
		}
	}
}

type ctxBoundCollectorAdapter struct {
	ctx   context.Context
	inner taskStatusCollector
}

func (a *ctxBoundCollectorAdapter) Collect(_ context.Context, ipList []string) (map[string]*api.Task, error) {
	return a.inner.Collect(a.ctx, ipList)
}

func TestDefaultTaskStatusCollector_EmptyInput(t *testing.T) {
	var called atomic.Int64
	collector := newTaskStatusCollector(func(string) taskClient {
		called.Add(1)
		return &testTaskStatusClient{}
	}, testLogger)

	tasks, err := collector.Collect(context.Background(), nil)
	if err != nil {
		t.Fatalf("Collect(nil) error = %v, want nil", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("len(tasks) = %d, want 0", len(tasks))
	}
	if called.Load() != 0 {
		t.Fatalf("creator called %d times for empty ipList, want 0", called.Load())
	}
}

func TestDefaultTaskStatusCollector_CollectionWideDeadlineBoundsTotalDuration(t *testing.T) {
	const (
		totalBlackholed = 128
		workers         = 8
		collectTimeout  = 100 * time.Millisecond
		// Without a collection-wide deadline, 16 sequential waves of 8 hanging workers
		// would stall Collect(context.Background(), ips) for 16 * 100ms = 1.6s.
		maxAllowedElapsed = 600 * time.Millisecond
	)

	ips := make([]string, totalBlackholed)
	for i := range totalBlackholed {
		ips[i] = fmt.Sprintf("10.40.%d.%d", i/256, i%256)
	}

	var (
		inFlight     atomic.Int64
		peakInFlight atomic.Int64
		creatorCalls atomic.Int64
		getCalls     atomic.Int64
	)

	collector := &defaultTaskStatusCollector{
		maxConcurrency: workers,
		timeout:        collectTimeout,
		logger:         testLogger,
		creator: func(ip string) taskClient {
			creatorCalls.Add(1)
			return &barrierTaskClient{
				ip:           ip,
				inFlight:     &inFlight,
				peakInFlight: &peakInFlight,
				getCalls:     &getCalls,
				onEnter: func(reqCtx context.Context, _ int64) error {
					<-reqCtx.Done()
					return reqCtx.Err()
				},
			}
		},
	}

	start := time.Now()
	tasks, err := collector.Collect(context.Background(), ips)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Collect() error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed >= maxAllowedElapsed {
		t.Fatalf("Collect() took %v across %d hanging endpoints (workers=%d, timeout=%v); want bounded by single %v deadline (< %v, not %v)",
			elapsed, totalBlackholed, workers, collectTimeout, collectTimeout, maxAllowedElapsed, (totalBlackholed/workers)*collectTimeout)
	}
	if got := getCalls.Load(); got != workers {
		t.Fatalf("HTTP Get calls = %d, want %d (queued waves must not be dispatched after collection deadline)", got, workers)
	}
	if got := creatorCalls.Load(); got != workers {
		t.Fatalf("creator calls = %d, want %d (queued waves must not instantiate clients after collection deadline)", got, workers)
	}
	if len(tasks) != 0 {
		t.Fatalf("len(tasks) = %d, want 0 (timed-out and unqueried IPs must be omitted)", len(tasks))
	}
}

type rttBenchTaskClient struct {
	rtt          time.Duration
	task         *api.Task
	inFlight     *atomic.Int64
	peakInFlight *atomic.Int64
}

func (c *rttBenchTaskClient) Get(ctx context.Context) (*api.Task, error) {
	cur := c.inFlight.Add(1)
	for {
		prev := c.peakInFlight.Load()
		if cur <= prev || c.peakInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer c.inFlight.Add(-1)

	timer := time.NewTimer(c.rtt)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return c.task, nil
	}
}

func (c *rttBenchTaskClient) Set(context.Context, *api.Task) (*api.Task, error) {
	return nil, nil
}

func BenchmarkDefaultTaskStatusCollector_Collect(b *testing.B) {
	for _, podCount := range []int{500, 2000} {
		b.Run(fmt.Sprintf("Pods=%d", podCount), func(b *testing.B) {
			ips := make([]string, podCount)
			for i := range podCount {
				ips[i] = fmt.Sprintf("10.%d.%d.%d", (i>>16)&0xff, (i>>8)&0xff, i&0xff)
			}
			var inFlight, peakInFlight atomic.Int64
			sharedClient := &rttBenchTaskClient{
				rtt:          2 * time.Millisecond,
				task:         &api.Task{Name: "bench-task"},
				inFlight:     &inFlight,
				peakInFlight: &peakInFlight,
			}
			collector := newTaskStatusCollector(func(string) taskClient {
				return sharedClient
			}, testLogger)

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				tasks, err := collector.Collect(context.Background(), ips)
				if err != nil {
					b.Fatalf("Collect() error = %v", err)
				}
				if len(tasks) != podCount {
					b.Fatalf("len(tasks) = %d, want %d", len(tasks), podCount)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(peakInFlight.Load()), "peak-inflight")
		})
	}
}
