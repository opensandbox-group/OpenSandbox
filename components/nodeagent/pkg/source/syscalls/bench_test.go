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
	"fmt"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	checkpointstate "github.com/alibaba/opensandbox/nodeagent/pkg/state"
	"github.com/alibaba/opensandbox/nodeagent/pkg/store"
	"github.com/alibaba/opensandbox/nodeagent/pkg/streamformat"
)

func BenchmarkEventQueueSteadyStateBatch1024(b *testing.B) {
	b.Run("legacy_slice_reslice", func(b *testing.B) {
		pending := make([]api.SourceEvent, 0, sourceQueueSize)
		sample := api.SourceEvent{Delivery: &api.Delivery{RecordID: "ev"}}
		for range 64 {
			pending = append(pending, sample)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			for range 1024 {
				pending = append(pending, sample)
				pending[0] = api.SourceEvent{}
				if len(pending) == 1 {
					pending = pending[:0]
				} else {
					pending = pending[1:]
				}
			}
		}
	})

	b.Run("circular_event_queue", func(b *testing.B) {
		q := newEventQueue()
		sample := &api.Delivery{RecordID: "ev"}
		for range 64 {
			q.pushDelivery(sample)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			for range 1024 {
				q.pushDelivery(sample)
				_, _ = q.peek()
				q.pop()
			}
		}
	})
}

func BenchmarkCollectLoss500OverflowingSandboxes(b *testing.B) {
	db, err := checkpointstate.Open(b.TempDir(), "target", 0)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	private, err := db.SourceState(sourceName)
	if err != nil {
		b.Fatal(err)
	}
	counted := &instrumentedSourceState{inner: private}
	const sandboxCount = 500
	lost := make(map[uint64]uint64, sandboxCount)
	byHandle := make(map[uint64]*streamBinding, sandboxCount)
	tracer := &fakeTracer{lost: lost}
	src := &source{tracer: tracer, state: counted, log: logger.MustNew(logger.Config{Level: "error"})}
	for i := uint64(1); i <= sandboxCount; i++ {
		podUID := fmt.Sprintf("pod-%d", i)
		res := api.Resource{
			SandboxID:   fmt.Sprintf("sb-%d", i),
			ClusterName: "cluster",
			Namespace:   "ns",
			PodName:     podUID,
			PodUID:      podUID,
			NodeName:    "node",
			Container:   "sandbox",
		}
		st := &streamRuntime{
			streamID:          streamformat.SyscallStreamID(podUID, "sandbox"),
			resource:          store.Resource{Resource: res, ContainerID: "cid", ContainerRuntime: "containerd"},
			handle:            i,
			coverageStartedAt: time.Unix(1, 0).UTC(),
			initialOutcome:    api.SourceOutcome{HadSourceGaps: true, LossReasons: []string{lossReasonLateAttach}},
		}
		if err := src.registerStream(st); err != nil {
			b.Fatal(err)
		}
		byHandle[i] = &streamBinding{stream: st, cgroupID: i}
		lost[i] = 1
	}
	// Initial overflow flag persisted once per sandbox; steady-state overflow ticks should perform 0 bbolt writes.
	if err := src.collectLoss(byHandle); err != nil {
		b.Fatal(err)
	}
	writesBefore := counted.updates.Load()
	b.ReportAllocs()
	b.ResetTimer()
	for iter := range b.N {
		nextTotal := uint64(iter + 2)
		for i := uint64(1); i <= sandboxCount; i++ {
			lost[i] = nextTotal
		}
		if err := src.collectLoss(byHandle); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	if redundant := counted.updates.Load() - writesBefore; redundant != 0 {
		b.Fatalf("expected 0 redundant bbolt Updates, got %d", redundant)
	}
}
