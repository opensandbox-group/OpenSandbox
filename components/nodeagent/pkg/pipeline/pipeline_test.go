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

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/identity"
	sourcepkg "github.com/alibaba/opensandbox/nodeagent/pkg/source"
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"golang.org/x/time/rate"
)

var pipelineTestCoverageStartedAt = time.Date(2026, 7, 23, 9, 58, 0, 0, time.UTC)

func testStreamRef() api.StreamRef {
	return api.StreamRef{ID: "stream", Kind: api.RecordKindContainerLog}
}

type fakeSource struct {
	acked         chan []api.AckResult
	ackMu         sync.Mutex
	ackErrs       []error
	ackCalls      int
	ended         chan api.EndToken
	endMu         sync.Mutex
	endErrs       []error
	endCalls      int
	endGate       <-chan struct{}
	endGateOnce   sync.Once
	endAckStarted chan api.EndToken
	endMutator    func(*api.EndToken)
}

type multiKindSource struct {
	*fakeSource
	kinds []api.RecordKind
}

func (s *multiKindSource) Capabilities() api.Capabilities {
	return api.Capabilities{RecordKinds: append([]api.RecordKind(nil), s.kinds...)}
}

func (*fakeSource) Capabilities() api.Capabilities {
	return api.Capabilities{RecordKinds: []api.RecordKind{api.RecordKindContainerLog}}
}
func (*fakeSource) Start(context.Context, chan<- api.SourceEvent) error { return nil }
func (s *fakeSource) Acknowledge(_ context.Context, results []api.AckResult) error {
	s.ackMu.Lock()
	s.ackCalls++
	if len(s.ackErrs) > 0 {
		err := s.ackErrs[0]
		s.ackErrs = s.ackErrs[1:]
		s.ackMu.Unlock()
		return err
	}
	s.ackMu.Unlock()
	s.acked <- results
	return nil
}
func (s *fakeSource) AcknowledgeEnd(ctx context.Context, token api.EndToken) error {
	s.endMu.Lock()
	s.endCalls++
	if len(s.endErrs) > 0 {
		err := s.endErrs[0]
		s.endErrs = s.endErrs[1:]
		s.endMu.Unlock()
		return err
	}
	s.endMu.Unlock()
	if s.endMutator != nil {
		s.endMutator(&token)
	}
	wait := false
	s.endGateOnce.Do(func() { wait = s.endGate != nil })
	if wait {
		if s.endAckStarted != nil {
			s.endAckStarted <- token
		}
		select {
		case <-s.endGate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.ended <- token
	return nil
}
func (*fakeSource) Stop(context.Context) error { return nil }

type fakeSink struct {
	mu           sync.Mutex
	batches      []api.Batch
	finalized    []api.FinalizeRequest
	consumeErr   error
	consumeErrs  []error
	finalizeErrs []error
	finalizeWait time.Duration
	consumeCalls int
	consumeStart chan struct{}
	consumeHook  func(context.Context, api.Batch) error
}

type multiKindSink struct {
	*fakeSink
	kinds []api.RecordKind
}

func (s *multiKindSink) Capabilities() api.Capabilities {
	return api.Capabilities{RecordKinds: append([]api.RecordKind(nil), s.kinds...)}
}

type muxPipelineSource struct {
	kind   api.RecordKind
	events chan<- api.SourceEvent
	acked  chan []api.AckResult
	ended  chan api.EndToken
}

func (s *muxPipelineSource) Capabilities() api.Capabilities {
	return api.Capabilities{RecordKinds: []api.RecordKind{s.kind}}
}

func (s *muxPipelineSource) Start(_ context.Context, events chan<- api.SourceEvent) error {
	s.events = events
	return nil
}

func (s *muxPipelineSource) Acknowledge(ctx context.Context, results []api.AckResult) error {
	select {
	case s.acked <- append([]api.AckResult(nil), results...):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *muxPipelineSource) AcknowledgeEnd(ctx context.Context, token api.EndToken) error {
	select {
	case s.ended <- token.Clone():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (*muxPipelineSource) Stop(context.Context) error { return nil }

type nonRetryableTestError struct{}

func (nonRetryableTestError) Error() string   { return "permanent sink failure" }
func (nonRetryableTestError) Retryable() bool { return false }

type nonRetryableAckError struct{}

func (nonRetryableAckError) Error() string   { return "permanent source acknowledgement failure" }
func (nonRetryableAckError) Retryable() bool { return false }

type nonRetryableAckSource struct {
	fakeSource
	mu    sync.Mutex
	calls int
}

func (s *nonRetryableAckSource) Acknowledge(context.Context, []api.AckResult) error {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return nonRetryableAckError{}
}

func (*fakeSink) Capabilities() api.Capabilities {
	return api.Capabilities{RecordKinds: []api.RecordKind{api.RecordKindContainerLog}}
}
func (*fakeSink) Guarantee() api.DeliveryGuarantee { return api.GuaranteeDurable }
func (s *fakeSink) Consume(ctx context.Context, batch api.Batch) error {
	if s.consumeHook != nil {
		return s.consumeHook(ctx, batch)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.consumeCalls++
	if s.consumeStart != nil {
		select {
		case s.consumeStart <- struct{}{}:
		default:
		}
	}
	if s.consumeErr != nil {
		return s.consumeErr
	}
	if len(s.consumeErrs) > 0 {
		err := s.consumeErrs[0]
		s.consumeErrs = s.consumeErrs[1:]
		return err
	}
	s.batches = append(s.batches, batch)
	return nil
}
func (s *fakeSink) Finalize(ctx context.Context, request api.FinalizeRequest) error {
	if s.finalizeWait > 0 {
		select {
		case <-time.After(s.finalizeWait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finalized = append(s.finalized, request)
	if len(s.finalizeErrs) > 0 {
		err := s.finalizeErrs[0]
		s.finalizeErrs = s.finalizeErrs[1:]
		return err
	}
	return nil
}

func TestPipelineFinalizeIsNotBoundedBySingleRequestTimeout(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
	sink := &fakeSink{finalizeWait: 50 * time.Millisecond}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	cfg := testConfig()
	cfg.SinkTimeout = 10 * time.Millisecond
	p, err := New(cfg, source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan api.SourceEvent, 1)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	streamRef := testStreamRef()
	events <- api.SourceEvent{End: &api.StreamEnd{StreamRef: streamRef, EndToken: api.EndToken{ID: "end", Source: "fake", StreamRef: streamRef}, Revision: 1, CoverageStartedAt: pipelineTestCoverageStartedAt, Resource: api.Resource{SandboxID: "sb"}}}
	select {
	case <-source.ended:
	case <-time.After(2 * time.Second):
		t.Fatal("Finalize remained limited by the per-request Sink timeout")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.finalized) != 1 {
		t.Fatalf("finalize calls=%d, want 1", len(sink.finalized))
	}
}
func (*fakeSink) Close(context.Context) error { return nil }

func TestPipelineAcknowledgesOnlyAfterSink(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
	sink := &fakeSink{}
	log, err := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(testConfig(), source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan api.SourceEvent, 2)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	streamRef := testStreamRef()
	token := api.AckToken{ID: "ack", Source: "fake", StreamRef: streamRef}
	events <- api.SourceEvent{Delivery: &api.Delivery{StreamRef: streamRef, AckToken: token, RecordID: "record", Record: api.Record{Kind: api.RecordKindContainerLog, Resource: api.Resource{SandboxID: "sb"}}}}
	select {
	case results := <-source.acked:
		if len(results) != 1 || results[0].Token.ID != token.ID || results[0].Guarantee != api.GuaranteeDurable {
			t.Fatalf("results=%+v", results)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("acknowledgement timed out")
	}
	events <- api.SourceEvent{End: &api.StreamEnd{StreamRef: streamRef, EndToken: api.EndToken{ID: "end", Source: "fake", StreamRef: streamRef}, Revision: 1, CoverageStartedAt: pipelineTestCoverageStartedAt, Resource: api.Resource{SandboxID: "sb"}}}
	select {
	case <-source.ended:
	case <-time.After(2 * time.Second):
		t.Fatal("end acknowledgement timed out")
	}
	cancel()
	close(events)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.batches) != 1 || len(sink.finalized) != 1 {
		t.Fatalf("batches=%d finalized=%d", len(sink.batches), len(sink.finalized))
	}
}

func TestMuxPipelineRoutesTwoKinds(t *testing.T) {
	const (
		logKind     api.RecordKind = "test-log"
		syscallKind api.RecordKind = "test-syscall"
	)
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	logs := &muxPipelineSource{kind: logKind, acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
	syscalls := &muxPipelineSource{kind: syscallKind, acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
	mux, err := sourcepkg.NewMux([]sourcepkg.Child{
		{Name: "logs", Source: logs},
		{Name: "syscalls", Source: syscalls},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	baseSink := &fakeSink{}
	sink := &multiKindSink{fakeSink: baseSink, kinds: []api.RecordKind{logKind, syscallKind}}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	p, err := New(testConfig(), mux, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan api.SourceEvent)
	if err := mux.Start(ctx, events); err != nil {
		cancel()
		t.Fatal(err)
	}
	runDone := make(chan error, 1)
	go func() { runDone <- p.Run(ctx, events) }()

	logRef := api.StreamRef{ID: "logs/stream", Kind: logKind}
	syscallRef := api.StreamRef{ID: "syscalls/stream", Kind: syscallKind}
	logs.events <- api.SourceEvent{Delivery: &api.Delivery{
		Record:    api.Record{Kind: logKind, Body: []byte("log"), Resource: api.Resource{SandboxID: "logs"}},
		StreamRef: logRef,
		AckToken:  api.AckToken{ID: "log-ack", Source: "logs", StreamRef: logRef},
		RecordID:  "log-record",
	}}
	syscalls.events <- api.SourceEvent{Delivery: &api.Delivery{
		Record:    api.Record{Kind: syscallKind, Body: []byte("syscall"), Resource: api.Resource{SandboxID: "syscalls"}},
		StreamRef: syscallRef,
		AckToken:  api.AckToken{ID: "syscall-ack", Source: "syscalls", StreamRef: syscallRef},
		RecordID:  "syscall-record",
	}}

	select {
	case results := <-logs.acked:
		if len(results) != 1 || results[0].Token.Source != "logs" || results[0].Token.StreamRef != logRef {
			t.Fatalf("log ACK results = %+v", results)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("log ACK was not routed to the log Source")
	}
	select {
	case results := <-syscalls.acked:
		if len(results) != 1 || results[0].Token.Source != "syscalls" || results[0].Token.StreamRef != syscallRef {
			t.Fatalf("syscall ACK results = %+v", results)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("syscall ACK was not routed to the syscall Source")
	}

	cancel()
	if err := <-runDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("Pipeline Run error = %v", err)
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopCancel()
	if err := mux.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(stopCtx); err != nil {
		t.Fatal(err)
	}
	baseSink.mu.Lock()
	defer baseSink.mu.Unlock()
	if len(baseSink.batches) != 2 || baseSink.batches[0].StreamRef.Kind == baseSink.batches[1].StreamRef.Kind {
		t.Fatalf("batches = %+v", baseSink.batches)
	}
}

func TestPipelineRejectsStreamIDReusedWithAnotherKind(t *testing.T) {
	const (
		firstKind  api.RecordKind = "first-kind"
		secondKind api.RecordKind = "second-kind"
	)
	kinds := []api.RecordKind{firstKind, secondKind}
	for _, test := range []struct {
		name      string
		persisted bool
	}{
		{name: "after worker retirement"},
		{name: "after restart", persisted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, err := state.Open(t.TempDir(), "target", 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			first := api.StreamRef{ID: "source/shared", Kind: firstKind}
			resource := api.Resource{SandboxID: "sb"}
			outcome := api.SourceOutcome{LossReasons: []string{}}
			endToken := api.EndToken{ID: "end", Source: "source", StreamRef: first}
			if test.persisted {
				if err := db.PutFinalizeIntent(state.FinalizeIntent{FinalizeID: identity.FinalizeID(first.ID, 1, "target"), TargetID: "target", StreamRef: first.ID, StreamKind: first.Kind, Revision: 1, CoverageStartedAt: pipelineTestCoverageStartedAt, FinalizedAt: pipelineTestCoverageStartedAt.Add(time.Minute), Resource: &resource, Outcome: &outcome, EndToken: &endToken, SinkDone: true, SourceDone: true}); err != nil {
					t.Fatal(err)
				}
			}
			baseSource := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
			baseSink := &fakeSink{}
			log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
			p, err := New(testConfig(), &multiKindSource{fakeSource: baseSource, kinds: kinds}, &multiKindSink{fakeSink: baseSink, kinds: kinds}, db, "target", log, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !test.persisted {
				if err := db.BindStreamKind(first); err != nil {
					t.Fatal(err)
				}
			}
			second := api.StreamRef{ID: first.ID, Kind: secondKind}
			events := make(chan api.SourceEvent, 1)
			events <- api.SourceEvent{Delivery: &api.Delivery{StreamRef: second, AckToken: api.AckToken{ID: "ack", Source: "source", StreamRef: second}, RecordID: "record", Record: api.Record{Kind: secondKind, Resource: resource}}}
			if err := p.Run(context.Background(), events); err == nil || !strings.Contains(err.Error(), "changed record kind") {
				t.Fatalf("Pipeline.Run() error = %v", err)
			}
			baseSink.mu.Lock()
			consumeCalls := baseSink.consumeCalls
			baseSink.mu.Unlock()
			if consumeCalls != 0 {
				t.Fatalf("Sink.Consume() calls = %d, want 0", consumeCalls)
			}
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer closeCancel()
			if err := p.Close(closeCtx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPipelineRetriesSourceAcknowledgeWithoutReconsuming(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &fakeSource{
		acked:   make(chan []api.AckResult, 1),
		ackErrs: []error{errors.New("retry one"), errors.New("retry two")},
		ended:   make(chan api.EndToken, 1),
	}
	sink := &fakeSink{}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	cfg := testConfig()
	cfg.RetryMaxInterval = 10 * time.Millisecond
	p, err := New(cfg, source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan api.SourceEvent, 1)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	streamRef := testStreamRef()
	events <- api.SourceEvent{Delivery: &api.Delivery{StreamRef: streamRef, AckToken: api.AckToken{ID: "ack", Source: "fake", StreamRef: streamRef}, RecordID: "record", Record: api.Record{Kind: api.RecordKindContainerLog, Resource: api.Resource{SandboxID: "sb"}}}}
	select {
	case <-source.acked:
	case <-time.After(2 * time.Second):
		t.Fatal("source acknowledgement retry timed out")
	}
	source.ackMu.Lock()
	ackCalls := source.ackCalls
	source.ackMu.Unlock()
	sink.mu.Lock()
	consumeCalls := sink.consumeCalls
	sink.mu.Unlock()
	if ackCalls != 3 || consumeCalls != 1 {
		t.Fatalf("acknowledge calls=%d consume calls=%d, want 3 and 1", ackCalls, consumeCalls)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineDropPolicyRecordsOutcomeWithoutCallingSink(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
	sink := &fakeSink{}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	cfg := testConfig()
	cfg.DropPolicy = "drop"
	cfg.MemoryBudgetBytes = 1024
	cfg.PerSandboxQueueBytes = 1024
	p, err := New(cfg, source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan api.SourceEvent)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	streamRef := testStreamRef()
	events <- api.SourceEvent{Delivery: &api.Delivery{StreamRef: streamRef, AckToken: api.AckToken{ID: "large", Source: "fake", StreamRef: streamRef}, RecordID: "large", Record: api.Record{Kind: api.RecordKindContainerLog, Body: make([]byte, 2048), Resource: api.Resource{SandboxID: "sb"}}}}
	select {
	case results := <-source.acked:
		if len(results) != 1 || results[0].Disposition != api.AckIntentionalDrop || results[0].Reason != "pipeline-record-too-large" {
			t.Fatalf("results=%+v", results)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("drop acknowledgement timed out")
	}
	events <- api.SourceEvent{End: &api.StreamEnd{StreamRef: streamRef, EndToken: api.EndToken{ID: "end", Source: "fake", StreamRef: streamRef}, Revision: 1, CoverageStartedAt: pipelineTestCoverageStartedAt, Resource: api.Resource{SandboxID: "sb"}}}
	select {
	case <-source.ended:
	case <-time.After(2 * time.Second):
		t.Fatal("end acknowledgement timed out")
	}
	cancel()
	close(events)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.batches) != 0 || len(sink.finalized) != 1 || !sink.finalized[0].Outcome.HadDrops {
		t.Fatalf("batches=%d finalized=%+v", len(sink.batches), sink.finalized)
	}
}

func TestPipelineRetriesFinalizeWithStableIntent(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
	sink := &fakeSink{finalizeErrs: []error{errors.New("retry one"), errors.New("retry two")}}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	cfg := testConfig()
	cfg.RetryMaxInterval = 10 * time.Millisecond
	p, err := New(cfg, source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan api.SourceEvent, 1)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	streamRef := testStreamRef()
	endToken := api.EndToken{ID: "end", Source: "fake", StreamRef: streamRef}
	coverageStartedAt := time.Date(2026, 7, 23, 9, 58, 0, 0, time.UTC)
	events <- api.SourceEvent{End: &api.StreamEnd{StreamRef: streamRef, EndToken: endToken, Revision: 1, CoverageStartedAt: coverageStartedAt}}
	select {
	case <-source.ended:
	case <-time.After(2 * time.Second):
		t.Fatal("end acknowledgement timed out")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.finalized) != 3 {
		t.Fatalf("finalize calls=%d, want 3", len(sink.finalized))
	}
	first := sink.finalized[0]
	if !first.CoverageStartedAt.Equal(coverageStartedAt) {
		t.Fatalf("coverage boundary=%v want=%v", first.CoverageStartedAt, coverageStartedAt)
	}
	for _, request := range sink.finalized[1:] {
		if request.FinalizeID != first.FinalizeID || request.Revision != first.Revision || !request.CoverageStartedAt.Equal(coverageStartedAt) || !request.FinalizedAt.Equal(first.FinalizedAt) {
			t.Fatalf("finalize request changed across retry: first=%+v retry=%+v", first, request)
		}
	}
}

func TestPipelineRejectsMissingCoverageBoundaryBeforeFinalize(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
	sink := &fakeSink{}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	p, err := New(testConfig(), source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	streamRef := testStreamRef()
	err = p.finalize(context.Background(), &worker{streamRef: streamRef}, &api.StreamEnd{StreamRef: streamRef, Revision: 1})
	if err == nil || !strings.Contains(err.Error(), "coverage boundary") {
		t.Fatalf("finalize error=%v", err)
	}
	if len(sink.finalized) != 0 {
		t.Fatalf("sink received invalid finalize: %+v", sink.finalized)
	}
}

func TestPipelineRetriesSourceEndAcknowledgement(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1), endErrs: []error{errors.New("retry one"), errors.New("retry two")}}
	sink := &fakeSink{}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	cfg := testConfig()
	cfg.RetryMaxInterval = 10 * time.Millisecond
	p, err := New(cfg, source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan api.SourceEvent, 1)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	streamRef := testStreamRef()
	events <- api.SourceEvent{End: &api.StreamEnd{StreamRef: streamRef, EndToken: api.EndToken{ID: "end", Source: "fake", StreamRef: streamRef}, Revision: 1, CoverageStartedAt: pipelineTestCoverageStartedAt}}
	select {
	case <-source.ended:
	case <-time.After(2 * time.Second):
		t.Fatal("end acknowledgement timed out")
	}
	source.endMu.Lock()
	endCalls := source.endCalls
	source.endMu.Unlock()
	if endCalls != 3 {
		t.Fatalf("end acknowledgement calls=%d, want 3", endCalls)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineStopsOnNonRetryableFinalizeFailure(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
	sink := &fakeSink{finalizeErrs: []error{nonRetryableTestError{}}}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	p, err := New(testConfig(), source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan api.SourceEvent, 1)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	streamRef := testStreamRef()
	events <- api.SourceEvent{End: &api.StreamEnd{StreamRef: streamRef, EndToken: api.EndToken{ID: "end", Source: "fake", StreamRef: streamRef}, Revision: 1, CoverageStartedAt: pipelineTestCoverageStartedAt}}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "non-retryable sink finalize failure") {
			t.Fatalf("Run() error=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pipeline did not stop after non-retryable finalize failure")
	}
	select {
	case token := <-source.ended:
		t.Fatalf("source end was acknowledged after failed finalize: %+v", token)
	default:
	}
	intent, found, err := db.GetFinalizeIntent(streamRef.ID, 1)
	if err != nil || !found || intent.SinkDone || intent.SourceDone {
		t.Fatalf("intent=%+v found=%v err=%v", intent, found, err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineKeepsDropOutcomeOnSuccessorWorker(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	endGate := make(chan struct{})
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 2), endGate: endGate, endAckStarted: make(chan api.EndToken, 1)}
	sink := &fakeSink{}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	cfg := testConfig()
	cfg.DropPolicy = "drop"
	cfg.MemoryBudgetBytes = 1024
	cfg.PerSandboxQueueBytes = 1024
	p, err := New(cfg, source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan api.SourceEvent, 3)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	streamRef := testStreamRef()
	firstEnd := api.EndToken{ID: "end-1", Source: "fake", StreamRef: streamRef}
	events <- api.SourceEvent{End: &api.StreamEnd{StreamRef: streamRef, EndToken: firstEnd, Revision: 1, CoverageStartedAt: pipelineTestCoverageStartedAt, Resource: api.Resource{SandboxID: "sb"}}}
	select {
	case <-source.endAckStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("revision 1 end acknowledgement did not start")
	}
	delivery := &api.Delivery{StreamRef: streamRef, AckToken: api.AckToken{ID: "drop", Source: "fake", StreamRef: streamRef}, RecordID: "drop", Record: api.Record{Kind: api.RecordKindContainerLog, Body: make([]byte, 2048), Resource: api.Resource{SandboxID: "sb"}}}
	events <- api.SourceEvent{Delivery: delivery}
	select {
	case results := <-source.acked:
		if len(results) != 1 || results[0].Disposition != api.AckIntentionalDrop {
			t.Fatalf("drop results=%+v", results)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("successor drop acknowledgement timed out")
	}
	close(endGate)
	select {
	case ended := <-source.ended:
		if ended.ID != firstEnd.ID {
			t.Fatalf("first end=%q", ended.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("revision 1 end acknowledgement timed out")
	}
	secondEnd := api.EndToken{ID: "end-2", Source: "fake", StreamRef: streamRef}
	events <- api.SourceEvent{End: &api.StreamEnd{StreamRef: streamRef, EndToken: secondEnd, Revision: 2, CoverageStartedAt: pipelineTestCoverageStartedAt, Resource: api.Resource{SandboxID: "sb"}}}
	select {
	case ended := <-source.ended:
		if ended.ID != secondEnd.ID {
			t.Fatalf("second end=%q", ended.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("revision 2 end acknowledgement timed out")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.finalized) != 2 || sink.finalized[0].Outcome.HadDrops || !sink.finalized[1].Outcome.HadDrops || !containsReason(sink.finalized[1].Outcome.LossReasons, "pipeline-record-too-large") {
		t.Fatalf("finalized=%+v", sink.finalized)
	}
}

func TestPipelineStopsOnNonRetryableSinkFailure(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
	sink := &fakeSink{consumeErr: nonRetryableTestError{}}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	runtimeErrors := make(chan error, 1)
	p, err := New(testConfig(), source, sink, db, "target", log, func(err error) { runtimeErrors <- err })
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan api.SourceEvent, 1)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	streamRef := testStreamRef()
	events <- api.SourceEvent{Delivery: &api.Delivery{StreamRef: streamRef, AckToken: api.AckToken{ID: "ack", Source: "fake", StreamRef: streamRef}, RecordID: "record", Record: api.Record{Kind: api.RecordKindContainerLog, Resource: api.Resource{SandboxID: "sb"}}}}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "non-retryable sink consume failure") {
			t.Fatalf("run error=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pipeline kept retrying a non-retryable sink failure")
	}
	select {
	case err := <-runtimeErrors:
		if !strings.Contains(err.Error(), "permanent sink failure") {
			t.Fatalf("runtime error=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("non-retryable sink failure was not reported")
	}
	select {
	case results := <-source.acked:
		t.Fatalf("source was acknowledged after sink failure: %+v", results)
	default:
	}
	sink.mu.Lock()
	consumeCalls := sink.consumeCalls
	sink.mu.Unlock()
	if consumeCalls != 1 {
		t.Fatalf("consume calls=%d", consumeCalls)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineKeepsRetryStateAcrossSinkAndSourceRecovery(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ackErrs: []error{errors.New("temporary source failure")}, ended: make(chan api.EndToken, 1)}
	sink := &fakeSink{consumeErrs: []error{errors.New("temporary sink failure")}}
	states := make(chan bool, 4)
	cfg := testConfig()
	cfg.OnRetryStateChange = func(active bool) { states <- active }
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	p, err := New(cfg, source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan api.SourceEvent, 1)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	streamRef := testStreamRef()
	events <- api.SourceEvent{Delivery: &api.Delivery{StreamRef: streamRef, AckToken: api.AckToken{ID: "ack", Source: "fake", StreamRef: streamRef}, RecordID: "record", Record: api.Record{Kind: api.RecordKindContainerLog, Resource: api.Resource{SandboxID: "sb"}}}}
	select {
	case active := <-states:
		if !active {
			t.Fatal("retry state cleared before it became active")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("retry state did not become active")
	}
	select {
	case <-source.acked:
	case <-time.After(2 * time.Second):
		t.Fatal("sink and source retries did not recover")
	}
	select {
	case active := <-states:
		if active {
			t.Fatal("retry state remained active after recovery")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("retry state was not cleared")
	}
	select {
	case active := <-states:
		t.Fatalf("retry state oscillated between sink and source recovery: %t", active)
	default:
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineRetryStateTracksConcurrentOperations(t *testing.T) {
	states := make(chan bool, 2)
	p := &Pipeline{cfg: Config{OnRetryStateChange: func(active bool) { states <- active }}}
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var operations sync.WaitGroup
	operations.Add(2)
	for range 2 {
		go func() {
			defer operations.Done()
			endRetry := p.beginRetry()
			started <- struct{}{}
			<-release
			endRetry()
		}()
	}
	<-started
	<-started
	if active := <-states; !active {
		t.Fatal("retry state did not become active")
	}
	select {
	case active := <-states:
		t.Fatalf("retry state changed to %v while another operation was retrying", active)
	default:
	}
	close(release)
	operations.Wait()
	if active := <-states; active {
		t.Fatal("retry state remained active after all operations recovered")
	}
}

func TestPipelineRetryStateCallbackCanReenter(t *testing.T) {
	states := make(chan bool, 2)
	var p *Pipeline
	var nested sync.Once
	p = &Pipeline{cfg: Config{OnRetryStateChange: func(active bool) {
		states <- active
		if active {
			nested.Do(func() {
				endNested := p.beginRetry()
				endNested()
			})
		}
	}}}
	done := make(chan struct{})
	go func() {
		endRetry := p.beginRetry()
		endRetry()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reentrant retry-state callback deadlocked")
	}
	if active := <-states; !active {
		t.Fatal("retry state did not become active")
	}
	if active := <-states; active {
		t.Fatal("retry state remained active")
	}
}

func TestPipelineStopsOnNonRetryableSourceAcknowledgeFailure(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &nonRetryableAckSource{fakeSource: fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}}
	sink := &fakeSink{}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	runtimeErrors := make(chan error, 1)
	p, err := New(testConfig(), source, sink, db, "target", log, func(err error) { runtimeErrors <- err })
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan api.SourceEvent, 1)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	streamRef := testStreamRef()
	events <- api.SourceEvent{Delivery: &api.Delivery{StreamRef: streamRef, AckToken: api.AckToken{ID: "ack", Source: "fake", StreamRef: streamRef}, RecordID: "record", Record: api.Record{Kind: api.RecordKindContainerLog, Resource: api.Resource{SandboxID: "sb"}}}}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "non-retryable source acknowledge failure") {
			t.Fatalf("run error=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pipeline kept retrying a non-retryable source acknowledgement failure")
	}
	select {
	case err := <-runtimeErrors:
		if !strings.Contains(err.Error(), "permanent source acknowledgement failure") {
			t.Fatalf("runtime error=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("non-retryable source acknowledgement failure was not reported")
	}
	source.mu.Lock()
	ackCalls := source.calls
	source.mu.Unlock()
	if ackCalls != 1 {
		t.Fatalf("acknowledge calls=%d", ackCalls)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
}

func TestPipelinePrefersQueuedWorkerErrorOverWorkerCancellation(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
	sink := &fakeSink{}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	p, err := New(testConfig(), source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	workerErr := errors.New("worker failed")
	p.workerErrors <- workerErr
	p.cancelWorkers()
	if err := p.Run(context.Background(), make(chan api.SourceEvent)); !errors.Is(err, workerErr) {
		t.Fatalf("Run() error = %v, want queued worker error", err)
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineRetiresFinalizedWorkerAndRecreatesForLateRevision(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	endGate := make(chan struct{})
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 2), endGate: endGate, endAckStarted: make(chan api.EndToken, 1)}
	sink := &fakeSink{}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	p, err := New(testConfig(), source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan api.SourceEvent, 2)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	streamRef := testStreamRef()

	first := api.EndToken{ID: "1", Source: "fake", StreamRef: streamRef}
	second := api.EndToken{ID: "2", Source: "fake", StreamRef: streamRef}
	events <- api.SourceEvent{End: &api.StreamEnd{StreamRef: streamRef, EndToken: first, Revision: 1, CoverageStartedAt: pipelineTestCoverageStartedAt}}
	select {
	case started := <-source.endAckStarted:
		if started.ID != first.ID {
			t.Fatalf("started end token=%s want=%s", started.ID, first.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("revision 1 end acknowledgement did not start")
	}
	events <- api.SourceEvent{End: &api.StreamEnd{StreamRef: streamRef, EndToken: second, Revision: 2, CoverageStartedAt: pipelineTestCoverageStartedAt}}
	select {
	case ended := <-source.ended:
		t.Fatalf("revision %s passed its predecessor", ended.ID)
	case <-time.After(50 * time.Millisecond):
	}
	close(endGate)

	for revision, token := range []api.EndToken{first, second} {
		select {
		case ended := <-source.ended:
			if ended.ID != token.ID {
				t.Fatalf("end token=%s want=%s", ended.ID, token.ID)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("revision %d acknowledgement timed out", revision+1)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		workerCount := len(p.workers)
		handoffCount := len(p.handoffs)
		p.mu.Unlock()
		if workerCount == 0 && handoffCount == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("workers=%d handoffs=%d", workerCount, handoffCount)
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	close(events)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.finalized) != 2 {
		t.Fatalf("finalized=%d", len(sink.finalized))
	}
}

func TestPipelineReleasesQueuedSuccessorWhenPredecessorIsCanceled(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	endGate := make(chan struct{})
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1), endGate: endGate, endAckStarted: make(chan api.EndToken, 1)}
	sink := &fakeSink{}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	p, err := New(testConfig(), source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan api.SourceEvent, 2)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	streamRef := testStreamRef()
	events <- api.SourceEvent{End: &api.StreamEnd{StreamRef: streamRef, EndToken: api.EndToken{ID: "1", Source: "fake", StreamRef: streamRef}, Revision: 1, CoverageStartedAt: pipelineTestCoverageStartedAt}}
	select {
	case <-source.endAckStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("predecessor end acknowledgement did not start")
	}
	events <- api.SourceEvent{Delivery: &api.Delivery{StreamRef: streamRef, AckToken: api.AckToken{ID: "late", Source: "fake", StreamRef: streamRef}, RecordID: "late", Record: api.Record{Kind: api.RecordKindContainerLog, Body: []byte("late"), Resource: api.Resource{SandboxID: "sb"}}}}
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.budgetMu.Lock()
		queuedBytes := p.globalBytes
		p.budgetMu.Unlock()
		if queuedBytes > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("successor event was not admitted")
		}
		time.Sleep(time.Millisecond)
	}

	p.cancelWorkers()
	deadline = time.Now().Add(2 * time.Second)
	for {
		p.budgetMu.Lock()
		queuedBytes := p.globalBytes
		p.budgetMu.Unlock()
		if queuedBytes == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queued bytes leaked: %d", queuedBytes)
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	close(events)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineReconcilesSourceDoneFinalizeIntentAfterRestart(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	streamRef := "stream"
	intent := state.FinalizeIntent{FinalizeID: "", TargetID: "target", StreamRef: streamRef, Revision: 1, CoverageStartedAt: pipelineTestCoverageStartedAt, FinalizedAt: time.Now().UTC().Truncate(time.Second), SinkDone: true}
	intent.FinalizeID = identity.FinalizeID(streamRef, intent.Revision, intent.TargetID)
	if err := db.PutFinalizeIntent(intent); err != nil {
		t.Fatal(err)
	}
	if err := db.PutSourceStream(state.SourceStream{StreamRef: streamRef, Resource: state.FrozenResource{SandboxID: "sb", ClusterName: "cluster", Namespace: "ns", PodName: "pod", PodUID: "uid", NodeName: "node", Container: "sandbox", LogDirectory: "/var/log/pods/ns_pod_uid/sandbox"}, Revision: 1, AcknowledgedRevision: 1, Ended: true}); err != nil {
		t.Fatal(err)
	}
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
	sink := &fakeSink{}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	p, err := New(testConfig(), source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan api.SourceEvent)
	close(events)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Run(ctx, events); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	got, found, err := db.GetFinalizeIntent(streamRef, 1)
	if err != nil || !found || !got.SourceDone {
		t.Fatalf("intent=%+v found=%v err=%v", got, found, err)
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineReplaysSelfContainedFinalizeIntentAfterRestart(t *testing.T) {
	for _, test := range []struct {
		name              string
		sinkDone          bool
		wantFinalizeCalls int
	}{
		{name: "before sink completion", wantFinalizeCalls: 1},
		{name: "after sink completion", sinkDone: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, err := state.Open(t.TempDir(), "target", 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ref := testStreamRef()
			resource := api.Resource{SandboxID: "sb", ClusterName: "cluster", Namespace: "ns", PodName: "pod", PodUID: "uid", NodeName: "node", Container: "sandbox"}
			metadata := api.StreamMetadata{"test.format": "value"}
			outcome := api.SourceOutcome{HadDrops: true, LossReasons: []string{"test-drop"}}
			token := api.EndToken{ID: "end", Source: "fake", StreamRef: ref, Value: []byte("opaque")}
			intent := state.FinalizeIntent{
				FinalizeID:        identity.FinalizeID(ref.ID, 1, "target"),
				TargetID:          "target",
				StreamRef:         ref.ID,
				StreamKind:        ref.Kind,
				Revision:          1,
				CoverageStartedAt: pipelineTestCoverageStartedAt,
				FinalizedAt:       pipelineTestCoverageStartedAt.Add(time.Minute),
				Resource:          &resource,
				Metadata:          metadata,
				Outcome:           &outcome,
				EndToken:          &token,
				SinkDone:          test.sinkDone,
			}
			if err := db.PutFinalizeIntent(intent); err != nil {
				t.Fatal(err)
			}
			source := &fakeSource{
				acked: make(chan []api.AckResult, 1),
				ended: make(chan api.EndToken, 1),
				endMutator: func(token *api.EndToken) {
					token.Value[0] = 'X'
				},
			}
			sink := &fakeSink{}
			log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
			p, err := New(testConfig(), source, sink, db, "target", log, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- p.Run(ctx, make(chan api.SourceEvent)) }()
			select {
			case got := <-source.ended:
				if string(got.Value) != "Xpaque" {
					t.Fatalf("mutated EndToken value = %q, want %q", got.Value, "Xpaque")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("replayed end acknowledgement timed out")
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			got, found, err := db.GetFinalizeIntent(ref.ID, 1)
			if err != nil || !found || !got.SinkDone || !got.SourceDone || got.EndToken == nil || string(got.EndToken.Value) != "opaque" {
				t.Fatalf("finalize intent = %+v found=%v err=%v", got, found, err)
			}
			sink.mu.Lock()
			if len(sink.finalized) != test.wantFinalizeCalls {
				t.Fatalf("Finalize calls = %d, want %d", len(sink.finalized), test.wantFinalizeCalls)
			}
			if len(sink.finalized) == 1 {
				replayed := sink.finalized[0]
				if replayed.StreamRef != ref || replayed.Resource != resource || !replayed.Metadata.Equal(metadata) || !replayed.Outcome.Equal(outcome) {
					t.Fatalf("replayed finalize request = %+v", replayed)
				}
			}
			sink.mu.Unlock()
			if err := p.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPipelineEnrichesLegacyFinalizeIntentWhenSourceReplaysEnd(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ref := testStreamRef()
	legacy := state.FinalizeIntent{FinalizeID: identity.FinalizeID(ref.ID, 1, "target"), TargetID: "target", StreamRef: ref.ID, Revision: 1, CoverageStartedAt: pipelineTestCoverageStartedAt, FinalizedAt: pipelineTestCoverageStartedAt.Add(time.Minute), SinkDone: true}
	if err := db.PutFinalizeIntent(legacy); err != nil {
		t.Fatal(err)
	}
	if err := db.PutSourceStream(state.SourceStream{StreamRef: ref.ID, Resource: state.FrozenResource{SandboxID: "sb", ClusterName: "cluster", Namespace: "ns", PodName: "pod", PodUID: "uid", NodeName: "node", Container: "sandbox", LogDirectory: "/var/log/pods/ns_pod_uid/sandbox"}, Revision: 1, FinalizingRevision: 1, FinalizingOutcome: &state.OutcomeSnapshot{LossReasons: []string{}}}); err != nil {
		t.Fatal(err)
	}
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
	sink := &fakeSink{}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	p, err := New(testConfig(), source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan api.SourceEvent, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	resource := api.Resource{SandboxID: "sb"}
	outcome := api.SourceOutcome{LossReasons: []string{}}
	token := api.EndToken{ID: "end", Source: "fake", StreamRef: ref, Value: []byte("opaque")}
	events <- api.SourceEvent{End: &api.StreamEnd{StreamRef: ref, EndToken: token, Revision: 1, CoverageStartedAt: pipelineTestCoverageStartedAt, Resource: resource, Outcome: outcome}}
	select {
	case <-source.ended:
	case <-time.After(2 * time.Second):
		t.Fatal("legacy end acknowledgement timed out")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, found, err := db.GetFinalizeIntent(ref.ID, 1)
	if err != nil || !found || !got.SourceDone || got.StreamKind != ref.Kind || got.Resource == nil || *got.Resource != resource || got.Outcome == nil || !got.Outcome.Equal(outcome) || got.EndToken == nil || !got.EndToken.Equal(token) {
		t.Fatalf("enriched finalize intent = %+v found=%v err=%v", got, found, err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.finalized) != 0 {
		t.Fatalf("Finalize calls = %d, want 0 for legacy SinkDone intent", len(sink.finalized))
	}
}

func TestPipelineCloseWhileRunIsSending(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &fakeSource{acked: make(chan []api.AckResult, 128), ended: make(chan api.EndToken, 1)}
	sink := &fakeSink{}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	p, err := New(testConfig(), source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan api.SourceEvent, 128)
	streamRef := testStreamRef()
	for index := 0; index < 100; index++ {
		id := string(rune(index + 1))
		events <- api.SourceEvent{Delivery: &api.Delivery{StreamRef: streamRef, AckToken: api.AckToken{ID: id, Source: "fake", StreamRef: streamRef}, RecordID: id, Record: api.Record{Kind: api.RecordKindContainerLog, Body: []byte("record"), Resource: api.Resource{SandboxID: "sb"}}}}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, events) }()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := p.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pipeline Run did not stop")
	}
	p.budgetMu.Lock()
	defer p.budgetMu.Unlock()
	if p.globalBytes != 0 || len(p.sandboxBytes) != 0 {
		t.Fatalf("queue budget leaked: global=%d sandboxes=%v", p.globalBytes, p.sandboxBytes)
	}
}

func TestPipelineCloseTimeoutCancelsStalledSendAndRun(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source := &fakeSource{acked: make(chan []api.AckResult, 1), ended: make(chan api.EndToken, 1)}
	sink := &fakeSink{consumeErr: errors.New("retryable failure"), consumeStart: make(chan struct{}, 1)}
	log, _ := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	p, err := New(testConfig(), source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan api.SourceEvent, 4)
	runDone := make(chan error, 1)
	go func() { runDone <- p.Run(context.Background(), events) }()
	streamRef := testStreamRef()
	delivery := api.Delivery{StreamRef: streamRef, AckToken: api.AckToken{Source: "fake", StreamRef: streamRef}, Record: api.Record{Kind: api.RecordKindContainerLog, Body: []byte("record"), Resource: api.Resource{SandboxID: "sb"}}}
	for index := 0; index < 3; index++ {
		eventDelivery := delivery
		eventDelivery.AckToken.ID = fmt.Sprintf("ack-%d", index)
		eventDelivery.RecordID = fmt.Sprintf("record-%d", index)
		events <- api.SourceEvent{Delivery: &eventDelivery}
	}
	select {
	case <-sink.consumeStart:
	case <-time.After(2 * time.Second):
		t.Fatal("sink consume did not start")
	}
	wantQueued := int64(0)
	for index := 0; index < 3; index++ {
		eventDelivery := delivery
		eventDelivery.AckToken.ID = fmt.Sprintf("ack-%d", index)
		eventDelivery.RecordID = fmt.Sprintf("record-%d", index)
		wantQueued += eventBytes(&eventDelivery)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.budgetMu.Lock()
		queued := p.globalBytes
		p.budgetMu.Unlock()
		if queued == wantQueued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("third send did not stall: queued=%d want=%d", queued, wantQueued)
		}
		time.Sleep(time.Millisecond)
	}

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer closeCancel()
	closeDone := make(chan error, 1)
	go func() { closeDone <- p.Close(closeCtx) }()
	select {
	case err := <-closeDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("close error=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pipeline Close remained blocked after its context expired")
	}
	select {
	case err := <-runDone:
		if err == nil {
			t.Fatal("pipeline Run unexpectedly succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pipeline Run remained active after Close canceled workers")
	}
	p.budgetMu.Lock()
	defer p.budgetMu.Unlock()
	if p.globalBytes != 0 || len(p.sandboxBytes) != 0 {
		t.Fatalf("queue budget leaked: global=%d sandboxes=%v", p.globalBytes, p.sandboxBytes)
	}
}

func TestCapabilitiesRequireEverySourceKind(t *testing.T) {
	first := api.RecordKind("first")
	second := api.RecordKind("second")
	if !compatible(
		api.Capabilities{RecordKinds: []api.RecordKind{first, second}},
		api.Capabilities{RecordKinds: []api.RecordKind{second, first}},
	) {
		t.Fatal("compatible() rejected a Sink that accepts every Source kind")
	}
	if compatible(
		api.Capabilities{RecordKinds: []api.RecordKind{first, second}},
		api.Capabilities{RecordKinds: []api.RecordKind{first}},
	) {
		t.Fatal("compatible() accepted a Sink missing a Source kind")
	}
}

func TestEventBytesIncludesStreamMetadata(t *testing.T) {
	delivery := &api.Delivery{Metadata: api.StreamMetadata{"format-key": "format-value"}}
	withoutMetadata := *delivery
	withoutMetadata.Metadata = nil
	if got, want := eventBytes(delivery)-eventBytes(&withoutMetadata), int64(len("format-key")+len("format-value")); got != want {
		t.Fatalf("metadata bytes = %d, want %d", got, want)
	}
}

func TestPipelineKeepsLimiterWhileSandboxHasAnotherWorker(t *testing.T) {
	p := &Pipeline{
		cfg:          Config{PerSandboxRateLimit: 1},
		limiters:     make(map[string]*rate.Limiter),
		limiterUsers: make(map[string]int),
	}
	p.retainLimiter("sandbox")
	p.retainLimiter("sandbox")
	want := p.limiter("sandbox")

	p.releaseLimiter("sandbox")
	if got := p.limiter("sandbox"); got != want {
		t.Fatal("finishing one stream reset another stream's sandbox limiter")
	}

	p.releaseLimiter("sandbox")
	if _, found := p.limiters["sandbox"]; found {
		t.Fatal("limiter remained after the sandbox's final worker stopped")
	}
}

func TestValidateSourceEventChecksStreamKindAndToken(t *testing.T) {
	ref := testStreamRef()
	valid := api.SourceEvent{Delivery: &api.Delivery{
		Record:    api.Record{Kind: ref.Kind},
		StreamRef: ref,
		AckToken:  api.AckToken{StreamRef: ref},
	}}
	if err := validateSourceEvent(valid); err != nil {
		t.Fatalf("validateSourceEvent() error = %v", err)
	}

	mismatchedKind := valid
	record := *valid.Delivery
	record.Record.Kind = "different"
	mismatchedKind.Delivery = &record
	if err := validateSourceEvent(mismatchedKind); err == nil {
		t.Fatal("validateSourceEvent() accepted a mismatched record kind")
	}

	mismatchedToken := valid
	record = *valid.Delivery
	record.AckToken.StreamRef.ID = "other"
	mismatchedToken.Delivery = &record
	if err := validateSourceEvent(mismatchedToken); err == nil {
		t.Fatal("validateSourceEvent() accepted a mismatched ack token")
	}

	end := api.SourceEvent{End: &api.StreamEnd{StreamRef: ref, EndToken: api.EndToken{StreamRef: api.StreamRef{ID: ref.ID, Kind: "different"}}}}
	if err := validateSourceEvent(end); err == nil {
		t.Fatal("validateSourceEvent() accepted a mismatched end token")
	}
}

func newMetricsTestPipeline(t *testing.T) (*Pipeline, *fakeSource, *fakeSink, *sdkmetric.ManualReader) {
	t.Helper()
	previous := otel.GetMeterProvider()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
		if err := provider.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source := &fakeSource{acked: make(chan []api.AckResult, 8), ended: make(chan api.EndToken, 8)}
	sink := &fakeSink{}
	log, err := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	cfg.RetryMaxInterval = time.Millisecond
	p, err := New(cfg, source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return p, source, sink, reader
}

func collectPipelineMetrics(t *testing.T, reader *sdkmetric.ManualReader) map[string]metricdata.Metrics {
	t.Helper()
	var data metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &data); err != nil {
		t.Fatal(err)
	}
	metrics := make(map[string]metricdata.Metrics)
	for _, scope := range data.ScopeMetrics {
		if scope.Scope.Name != "github.com/alibaba/opensandbox/nodeagent/pipeline" {
			continue
		}
		for _, metric := range scope.Metrics {
			metrics[strings.TrimPrefix(metric.Name, "opensandbox.nodeagent.")] = metric
		}
	}
	return metrics
}

func assertPipelineSum(t *testing.T, metrics map[string]metricdata.Metrics, name string, want int64, attrs ...attribute.KeyValue) {
	t.Helper()
	metric, found := metrics[name]
	if !found && want == 0 {
		return
	}
	sum, ok := metric.Data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("%s aggregation = %T, want int64 Sum", name, metric.Data)
	}
	set := attribute.NewSet(attrs...)
	var got int64
	for _, point := range sum.DataPoints {
		if point.Attributes.Equals(&set) {
			got += point.Value
		}
	}
	if got != want {
		t.Errorf("%s %v = %d, want %d", name, attrs, got, want)
	}
}

func metricTestDelivery(id string) *api.Delivery {
	ref := testStreamRef()
	return &api.Delivery{
		StreamRef: ref, AckToken: api.AckToken{ID: id, Source: "fake", StreamRef: ref}, RecordID: id,
		Record: api.Record{Kind: ref.Kind, Body: []byte("record"), Resource: api.Resource{SandboxID: "sb"}},
	}
}

func admitMetricTestRecord(t *testing.T, p *Pipeline, w *worker, id string) admittedEvent {
	t.Helper()
	admitted, err := p.admit(context.Background(), w, api.SourceEvent{Delivery: metricTestDelivery(id)})
	if err != nil || admitted == nil {
		t.Fatalf("admit(%q) = %v, %v", id, admitted, err)
	}
	return *admitted
}

func TestPipelineMetricFamiliesAndDelivery(t *testing.T) {
	p, source, sink, reader := newMetricsTestPipeline(t)
	p.cfg.BatchMaxItems = 2
	w := &worker{streamRef: testStreamRef(), input: make(chan admittedEvent, 2)}
	var queued int64
	for _, id := range []string{"first", "second"} {
		admitted := admitMetricTestRecord(t, p, w, id)
		queued += admitted.bytes
		w.input <- admitted
	}
	metrics := collectPipelineMetrics(t, reader)
	assertPipelineSum(t, metrics, "records", 2)
	assertPipelineSum(t, metrics, "queue.bytes", queued)
	assertPipelineSum(t, metrics, "delivered.records", 0)

	sink.consumeErrs = []error{errors.New("consume retry")}
	source.ackErrs = []error{errors.New("ack retry")}
	close(w.input)
	started := time.Now()
	if err := p.runWorker(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	elapsedMillis := float64(time.Since(started)) / float64(time.Millisecond)
	if sink.consumeCalls != 2 || source.ackCalls != 2 {
		t.Fatalf("consume calls=%d ack calls=%d, want 2 each", sink.consumeCalls, source.ackCalls)
	}
	metrics = collectPipelineMetrics(t, reader)
	assertPipelineSum(t, metrics, "delivered.records", 2)
	assertPipelineSum(t, metrics, "queue.bytes", 0)
	histogram, ok := metrics["sink.consume.duration"].Data.(metricdata.Histogram[float64])
	if !ok || len(histogram.DataPoints) != 1 {
		t.Fatalf("consume histogram = %+v", metrics["sink.consume.duration"])
	}
	if point := histogram.DataPoints[0]; point.Count != 2 || point.Sum >= elapsedMillis/2 {
		t.Fatalf("consume histogram count=%d sum=%fms, total=%fms; must exclude ACK and retry backoff", point.Count, point.Sum, elapsedMillis)
	}

	p.cfg.DropPolicy = "drop"
	p.cfg.PerSandboxQueueBytes = 1
	if admitted, err := p.admit(context.Background(), w, api.SourceEvent{Delivery: metricTestDelivery("drop")}); err != nil || admitted != nil {
		t.Fatalf("drop admission = %v, %v", admitted, err)
	}
	ref := testStreamRef()
	if err := p.finalize(context.Background(), w, &api.StreamEnd{
		StreamRef: ref, EndToken: api.EndToken{ID: "end", Source: "fake", StreamRef: ref},
		Revision: 1, CoverageStartedAt: pipelineTestCoverageStartedAt,
	}); err != nil {
		t.Fatal(err)
	}
	metrics = collectPipelineMetrics(t, reader)
	assertPipelineSum(t, metrics, "records", 2)
	assertPipelineSum(t, metrics, "delivered.records", 2)
	assertPipelineSum(t, metrics, "drops", 1, attribute.String("reason", "pipeline-record-too-large"))
	for _, operation := range []string{"sink.consume", "source.acknowledge"} {
		assertPipelineSum(t, metrics, "operation.errors", 1, attribute.String("operation", operation), attribute.String("error_type", "retryable"))
	}
	units := map[string]string{"records": "", "delivered.records": "", "drops": "", "queue.bytes": "By", "sink.consume.duration": "ms", "operation.errors": ""}
	if len(metrics) != len(units) {
		t.Fatalf("metric families = %v, want exactly six (no bytes or retries)", metrics)
	}
	for name, unit := range units {
		metric, found := metrics[name]
		if !found || metric.Unit != unit {
			t.Errorf("%s found=%t unit=%q, want %q", name, found, metric.Unit, unit)
		}
		var sets []attribute.Set
		if name == "sink.consume.duration" {
			hist, ok := metric.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("%s aggregation = %T", name, metric.Data)
			}
			for _, point := range hist.DataPoints {
				sets = append(sets, point.Attributes)
			}
		} else {
			sum, ok := metric.Data.(metricdata.Sum[int64])
			if !ok || sum.IsMonotonic != (name != "queue.bytes") {
				t.Fatalf("%s aggregation = %+v", name, metric.Data)
			}
			for _, point := range sum.DataPoints {
				sets = append(sets, point.Attributes)
			}
		}
		for _, set := range sets {
			switch name {
			case "drops":
				value, found := set.Value("reason")
				if set.Len() != 1 || !found || value.AsString() != "pipeline-record-too-large" {
					t.Errorf("drop attributes = %v", set)
				}
			case "operation.errors":
				operation, _ := set.Value("operation")
				errorType, _ := set.Value("error_type")
				if set.Len() != 2 || (operation.AsString() != "sink.consume" && operation.AsString() != "source.acknowledge") || errorType.AsString() != "retryable" {
					t.Errorf("operation error attributes = %v", set)
				}
			default:
				if set.Len() != 0 {
					t.Errorf("%s unexpected attributes = %v", name, set)
				}
			}
		}
	}
}

func TestPipelineMetricsFailedBatchCleanup(t *testing.T) {
	for _, operation := range []string{"sink.consume", "source.acknowledge"} {
		t.Run(operation, func(t *testing.T) {
			p, source, sink, reader := newMetricsTestPipeline(t)
			p.cfg.BatchMaxItems = 2
			if operation == "sink.consume" {
				sink.consumeErr = nonRetryableTestError{}
			} else {
				source.ackErrs = []error{nonRetryableAckError{}}
			}
			w := &worker{streamRef: testStreamRef(), input: make(chan admittedEvent, 3)}
			for _, id := range []string{"first", "second", "queued"} {
				w.input <- admitMetricTestRecord(t, p, w, id)
			}
			close(w.input)
			if err := p.runWorker(context.Background(), w); err == nil {
				t.Fatal("failed batch unexpectedly succeeded")
			}
			metrics := collectPipelineMetrics(t, reader)
			assertPipelineSum(t, metrics, "records", 3)
			assertPipelineSum(t, metrics, "queue.bytes", 0)
			assertPipelineSum(t, metrics, "delivered.records", 0)
			assertPipelineSum(t, metrics, "operation.errors", 1, attribute.String("operation", operation), attribute.String("error_type", "non_retryable"))
			if p.globalBytes != 0 || len(p.sandboxBytes) != 0 {
				t.Fatalf("queue budget leaked: %d, %v", p.globalBytes, p.sandboxBytes)
			}
		})
	}
}

func TestPipelineMetricsDrops(t *testing.T) {
	for _, reason := range []string{"pipeline-record-too-large", "pipeline-rate-limit", "pipeline-queue-limit"} {
		for _, ackFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ackFails=%t", reason, ackFails), func(t *testing.T) {
				p, source, sink, reader := newMetricsTestPipeline(t)
				p.cfg.DropPolicy = "drop"
				w := &worker{streamRef: testStreamRef()}
				delivery := metricTestDelivery("drop")
				var held *admittedEvent
				switch reason {
				case "pipeline-record-too-large":
					p.cfg.PerSandboxQueueBytes = eventBytes(delivery) - 1
				case "pipeline-rate-limit":
					p.cfg.PerSandboxRateLimit = 0.000001
					if !p.limiter("sb").Allow() {
						t.Fatal("initial rate limit budget missing")
					}
				case "pipeline-queue-limit":
					p.cfg.PerSandboxQueueBytes = eventBytes(delivery)
					admitted := admitMetricTestRecord(t, p, w, "held")
					held = &admitted
				}
				if ackFails {
					source.ackErrs = []error{nonRetryableAckError{}}
				} else {
					source.ackErrs = []error{errors.New("retry drop acknowledgement")}
				}
				admitted, err := p.admit(context.Background(), w, api.SourceEvent{Delivery: delivery})
				if admitted != nil || (err != nil) != ackFails {
					t.Fatalf("drop admission = %v, %v", admitted, err)
				}
				var records int64
				if held != nil {
					records = 1
					p.release(held.bytes, held.sandboxID)
				}
				metrics := collectPipelineMetrics(t, reader)
				assertPipelineSum(t, metrics, "records", records)
				assertPipelineSum(t, metrics, "queue.bytes", 0)
				assertPipelineSum(t, metrics, "delivered.records", 0)
				var drops int64
				if !ackFails {
					drops = 1
					results := <-source.acked
					if len(results) != 1 || results[0].Disposition != api.AckIntentionalDrop || results[0].Reason != reason {
						t.Fatalf("drop acknowledgement = %+v", results)
					}
				}
				assertPipelineSum(t, metrics, "drops", drops, attribute.String("reason", reason))
				if sink.consumeCalls != 0 {
					t.Fatalf("drop consumed %d batches", sink.consumeCalls)
				}
			})
		}
	}
}

func TestPipelineMetricsOperationErrors(t *testing.T) {
	for _, operation := range []string{"sink.consume", "source.acknowledge", "sink.finalize", "source.acknowledge_end"} {
		for _, outcome := range []string{"success", "retryable", "non_retryable"} {
			t.Run(operation+"/"+outcome, func(t *testing.T) {
				p, source, sink, reader := newMetricsTestPipeline(t)
				var failures []error
				switch outcome {
				case "retryable":
					failures = []error{errors.New("first"), fmt.Errorf("wrapped: %w", errors.New("second"))}
				case "non_retryable":
					failures = []error{fmt.Errorf("wrapped: %w", nonRetryableTestError{})}
				}
				var err error
				switch operation {
				case "sink.consume":
					sink.consumeErrs = failures
					err = p.consumeWithRetry(context.Background(), testStreamRef(), nil, []pending{{}})
				case "source.acknowledge":
					source.ackErrs = failures
					err = p.acknowledgeWithRetry(context.Background(), nil, nil)
				case "sink.finalize":
					sink.finalizeErrs = failures
					err = p.finalizeSinkWithRetry(context.Background(), api.FinalizeRequest{})
				case "source.acknowledge_end":
					source.endErrs = failures
					err = p.acknowledgeEndWithRetry(context.Background(), api.EndToken{})
				}
				if (err != nil) != (outcome == "non_retryable") {
					t.Fatalf("operation error = %v", err)
				}
				metrics := collectPipelineMetrics(t, reader)
				for _, name := range []string{"sink.consume", "source.acknowledge", "sink.finalize", "source.acknowledge_end"} {
					for _, errorType := range []string{"retryable", "non_retryable"} {
						var want int64
						if name == operation && errorType == outcome {
							want = int64(len(failures))
						}
						assertPipelineSum(t, metrics, "operation.errors", want, attribute.String("operation", name), attribute.String("error_type", errorType))
					}
				}
			})
		}
	}
}

func TestPipelineMetricsParentContextErrors(t *testing.T) {
	for _, operation := range []string{"sink.consume", "source.acknowledge", "sink.finalize", "source.acknowledge_end"} {
		for _, deadline := range []bool{false, true} {
			for _, matching := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/deadline=%t/matching=%t", operation, deadline, matching), func(t *testing.T) {
					p, _, _, reader := newMetricsTestPipeline(t)
					var ctx context.Context
					var cancel context.CancelFunc
					if deadline {
						ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
					} else {
						ctx, cancel = context.WithCancel(context.Background())
						cancel()
					}
					defer cancel()
					calls := 0
					err := p.retry(ctx, retryOperation{name: operation, call: func(context.Context) error {
						calls++
						if matching {
							return fmt.Errorf("operation canceled: %w", ctx.Err())
						}
						return errors.New("independent operation failure")
					}})
					if !errors.Is(err, ctx.Err()) || calls != 1 {
						t.Fatalf("retry error=%v calls=%d", err, calls)
					}
					var want int64
					if !matching {
						want = 1
					}
					assertPipelineSum(t, collectPipelineMetrics(t, reader), "operation.errors", want, attribute.String("operation", operation), attribute.String("error_type", "retryable"))
				})
			}
		}
	}
}

func TestPipelineMetricsConsumeAttemptTimeout(t *testing.T) {
	p, _, sink, reader := newMetricsTestPipeline(t)
	p.cfg.SinkTimeout = time.Millisecond
	calls := 0
	sink.consumeHook = func(ctx context.Context, _ api.Batch) error {
		calls++
		if calls == 1 {
			<-ctx.Done()
			return fmt.Errorf("attempt timeout: %w", ctx.Err())
		}
		return nil
	}
	ctx := context.Background()
	if err := p.consumeWithRetry(ctx, testStreamRef(), nil, []pending{{}, {}}); err != nil {
		t.Fatal(err)
	}
	metrics := collectPipelineMetrics(t, reader)
	assertPipelineSum(t, metrics, "operation.errors", 1, attribute.String("operation", "sink.consume"), attribute.String("error_type", "retryable"))
	assertPipelineSum(t, metrics, "delivered.records", 2)
	histogram, ok := metrics["sink.consume.duration"].Data.(metricdata.Histogram[float64])
	if !ok || len(histogram.DataPoints) != 1 || histogram.DataPoints[0].Count != 2 || calls != 2 {
		t.Fatalf("consume attempts=%d histogram=%+v", calls, histogram)
	}
}

func testConfig() Config {
	return Config{BatchMaxItems: 1, FlushInterval: time.Second, SinkTimeout: time.Second, RetryMaxInterval: time.Second, MemoryBudgetBytes: 1 << 20, PerSandboxQueueBytes: 1 << 19, DropPolicy: "block"}
}

func containsReason(reasons []string, want string) bool {
	for _, reason := range reasons {
		if reason == want {
			return true
		}
	}
	return false
}

func TestPipelineSlowStreamDoesNotBlockHealthyNeighbors(t *testing.T) {
	const (
		logKind      api.RecordKind = "test-container-log"
		consoleKind  api.RecordKind = "test-vm-console"
		slowCount                   = 160
		healthyCount                = 500
	)
	db, err := state.Open(t.TempDir(), "target", 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	slowSource := &muxPipelineSource{
		kind:  logKind,
		acked: make(chan []api.AckResult, slowCount),
		ended: make(chan api.EndToken, 1),
	}
	healthySource := &muxPipelineSource{
		kind:  consoleKind,
		acked: make(chan []api.AckResult, healthyCount),
		ended: make(chan api.EndToken, 1),
	}
	mux, err := sourcepkg.NewMux([]sourcepkg.Child{
		{Name: "logs", Source: slowSource},
		{Name: "console", Source: healthySource},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	slowRef := api.StreamRef{ID: "logs/sb-slow", Kind: logKind}
	healthyRef := api.StreamRef{ID: "console/sb-healthy", Kind: consoleKind}
	slowFirstStarted := make(chan struct{})
	var slowFirstOnce sync.Once
	releaseSlow := make(chan struct{})

	var sinkMu sync.Mutex
	var slowDelivered []string
	var healthyDelivered []string

	baseSink := &fakeSink{
		consumeHook: func(ctx context.Context, batch api.Batch) error {
			if batch.StreamRef.ID == slowRef.ID {
				slowFirstOnce.Do(func() { close(slowFirstStarted) })
				select {
				case <-releaseSlow:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			sinkMu.Lock()
			for _, item := range batch.Items {
				if batch.StreamRef.ID == slowRef.ID {
					slowDelivered = append(slowDelivered, item.RecordID)
				} else {
					healthyDelivered = append(healthyDelivered, item.RecordID)
				}
			}
			sinkMu.Unlock()
			return nil
		},
	}
	sink := &multiKindSink{fakeSink: baseSink, kinds: []api.RecordKind{logKind, consoleKind}}
	log, err := logger.New(logger.Config{Level: "error", OutputPaths: []string{"stdout"}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		BatchMaxItems:        16,
		FlushInterval:        time.Millisecond,
		SinkTimeout:          5 * time.Second,
		RetryMaxInterval:     time.Second,
		MemoryBudgetBytes:    8 << 20,
		PerSandboxQueueBytes: 2 << 20,
		DropPolicy:           "block",
	}
	p, err := New(cfg, mux, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Pre-bind stream kinds so measurement isolates pipeline dispatch from one-time DB setup.
	if err := db.BindStreamKind(slowRef); err != nil {
		t.Fatal(err)
	}
	if err := db.BindStreamKind(healthyRef); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan api.SourceEvent, 64)
	if err := mux.Start(ctx, events); err != nil {
		t.Fatal(err)
	}
	runDone := make(chan error, 1)
	go func() { runDone <- p.Run(ctx, events) }()

	// Warm healthy worker before timing the 500-record burst while Stream A blocks.
	warmID := "warm"
	healthySource.events <- api.SourceEvent{Delivery: &api.Delivery{
		StreamRef: healthyRef,
		AckToken:  api.AckToken{ID: warmID, Source: "console", StreamRef: healthyRef},
		RecordID:  warmID,
		Record:    api.Record{Kind: consoleKind, Body: []byte("warm"), Resource: api.Resource{SandboxID: "sb-healthy"}},
	}}
	select {
	case <-healthySource.acked:
	case <-time.After(2 * time.Second):
		t.Fatal("warm healthy record timed out")
	}

	// Fill Stream A's first batch so Stream A's worker enters Sink.Consume and blocks on releaseSlow,
	// then keep emitting slowCount additional records on Stream A within its PerSandboxQueueBytes.
	go func() {
		for i := range slowCount {
			id := fmt.Sprintf("slow-%d", i)
			slowSource.events <- api.SourceEvent{Delivery: &api.Delivery{
				StreamRef: slowRef,
				AckToken:  api.AckToken{ID: id, Source: "logs", StreamRef: slowRef},
				RecordID:  id,
				Record:    api.Record{Kind: logKind, Body: []byte("slow-payload"), Resource: api.Resource{SandboxID: "sb-slow"}},
			}}
		}
	}()

	select {
	case <-slowFirstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("slow stream did not enter Sink.Consume")
	}

	// Stream B now emits 500 records while Stream A is completely blocked on its first batch.
	healthyStart := time.Now()
	go func() {
		for i := range healthyCount {
			id := fmt.Sprintf("healthy-%d", i)
			healthySource.events <- api.SourceEvent{Delivery: &api.Delivery{
				StreamRef: healthyRef,
				AckToken:  api.AckToken{ID: id, Source: "console", StreamRef: healthyRef},
				RecordID:  id,
				Record:    api.Record{Kind: consoleKind, Body: []byte("healthy-payload"), Resource: api.Resource{SandboxID: "sb-healthy"}},
			}}
		}
	}()

	ackedHealthy := 0
	for ackedHealthy < healthyCount {
		select {
		case batchAck := <-healthySource.acked:
			for _, res := range batchAck {
				wantID := fmt.Sprintf("healthy-%d", ackedHealthy)
				if res.Token.ID != wantID || res.Disposition != api.AckDelivered {
					t.Fatalf("healthy ack[%d] = %+v, want ID %q delivered", ackedHealthy, res, wantID)
				}
				ackedHealthy++
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("healthy stream stalled behind slow stream after %d/%d records", ackedHealthy, healthyCount)
		}
	}
	healthyElapsed := time.Since(healthyStart)
	// Confirm Stream A is still blocked on its very first batch when all 500 healthy records finish.
	sinkMu.Lock()
	gotSlowWhileBlocked := len(slowDelivered)
	sinkMu.Unlock()
	if gotSlowWhileBlocked != 0 {
		t.Fatalf("slow stream unexpectedly completed %d records before barrier release", gotSlowWhileBlocked)
	}
	if healthyElapsed > 250*time.Millisecond {
		t.Fatalf("healthy stream 500 records took %v while neighbor was stalled", healthyElapsed)
	}

	// Unblock Stream A, finalize both streams, and verify strict per-stream FIFO order and zero budget leak.
	close(releaseSlow)
	ackedSlow := 0
	for ackedSlow < slowCount {
		select {
		case batchAck := <-slowSource.acked:
			for _, res := range batchAck {
				wantID := fmt.Sprintf("slow-%d", ackedSlow)
				if res.Token.ID != wantID || res.Disposition != api.AckDelivered {
					t.Fatalf("slow ack[%d] = %+v, want ID %q delivered", ackedSlow, res, wantID)
				}
				ackedSlow++
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("slow stream drain timed out at %d/%d", ackedSlow, slowCount)
		}
	}

	slowSource.events <- api.SourceEvent{End: &api.StreamEnd{
		StreamRef:         slowRef,
		EndToken:          api.EndToken{ID: "end-slow", Source: "logs", StreamRef: slowRef},
		Revision:          1,
		CoverageStartedAt: pipelineTestCoverageStartedAt,
		Resource:          api.Resource{SandboxID: "sb-slow"},
	}}
	healthySource.events <- api.SourceEvent{End: &api.StreamEnd{
		StreamRef:         healthyRef,
		EndToken:          api.EndToken{ID: "end-healthy", Source: "console", StreamRef: healthyRef},
		Revision:          1,
		CoverageStartedAt: pipelineTestCoverageStartedAt,
		Resource:          api.Resource{SandboxID: "sb-healthy"},
	}}
	for range 2 {
		select {
		case <-slowSource.ended:
		case <-healthySource.ended:
		case <-time.After(2 * time.Second):
			t.Fatal("stream finalization timed out")
		}
	}

	cancel()
	if err := <-runDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v", err)
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopCancel()
	if err := mux.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(stopCtx); err != nil {
		t.Fatal(err)
	}

	sinkMu.Lock()
	defer sinkMu.Unlock()
	if len(slowDelivered) != slowCount {
		t.Fatalf("slowDelivered = %d, want %d", len(slowDelivered), slowCount)
	}
	for i, id := range slowDelivered {
		if want := fmt.Sprintf("slow-%d", i); id != want {
			t.Fatalf("slowDelivered[%d] = %q, want %q", i, id, want)
		}
	}
	if len(healthyDelivered) != healthyCount+1 {
		t.Fatalf("healthyDelivered = %d, want %d", len(healthyDelivered), healthyCount+1)
	}
	for i := range healthyCount {
		if want := fmt.Sprintf("healthy-%d", i); healthyDelivered[i+1] != want {
			t.Fatalf("healthyDelivered[%d] = %q, want %q", i+1, healthyDelivered[i+1], want)
		}
	}
	p.budgetMu.Lock()
	defer p.budgetMu.Unlock()
	if p.globalBytes != 0 || len(p.sandboxBytes) != 0 {
		t.Fatalf("budget leaked: global=%d sandboxes=%v", p.globalBytes, p.sandboxBytes)
	}
}

func TestPipelinePerSandboxRateLimitIsolatesHealthyStreams(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	source := &fakeSource{
		acked: make(chan []api.AckResult, 64),
		ended: make(chan api.EndToken, 2),
	}
	sink := &fakeSink{}
	log, err := logger.New(logger.Config{Level: "error", OutputPaths: []string{"stdout"}})
	if err != nil {
		t.Fatal(err)
	}
	// Rate limit = 5 rec/s (burst 5). Emitting 10 records on sb-throttled requires
	// ~1.0s of rate-limit pacing for records 5..9, while sb-fast-0..3 stay within burst.
	cfg := Config{
		BatchMaxItems:        4,
		FlushInterval:        5 * time.Millisecond,
		SinkTimeout:          time.Second,
		RetryMaxInterval:     time.Second,
		MemoryBudgetBytes:    2 << 20,
		PerSandboxQueueBytes: 512 << 10,
		PerSandboxRateLimit:  5,
		DropPolicy:           "block",
	}
	p, err := New(cfg, source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}

	throttledRef := api.StreamRef{ID: "logs/throttled", Kind: api.RecordKindContainerLog}
	fastRefs := make([]api.StreamRef, 4)
	for i := range fastRefs {
		fastRefs[i] = api.StreamRef{ID: fmt.Sprintf("logs/fast-%d", i), Kind: api.RecordKindContainerLog}
		if err := db.BindStreamKind(fastRefs[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.BindStreamKind(throttledRef); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan api.SourceEvent, 64)
	runDone := make(chan error, 1)
	go func() { runDone <- p.Run(ctx, events) }()

	// Push 10 records for sb-throttled first, then 20 records across 4 healthy sandboxes (5 each <= burst 5).
	for i := range 10 {
		id := fmt.Sprintf("throttled-%d", i)
		events <- api.SourceEvent{Delivery: &api.Delivery{
			StreamRef: throttledRef,
			AckToken:  api.AckToken{ID: id, Source: "fake", StreamRef: throttledRef},
			RecordID:  id,
			Record:    api.Record{Kind: api.RecordKindContainerLog, Body: []byte("throttled"), Resource: api.Resource{SandboxID: "sb-throttled"}},
		}}
	}
	started := time.Now()
	const wantFast = 20
	for i := range wantFast {
		sIdx := i % len(fastRefs)
		ref := fastRefs[sIdx]
		id := fmt.Sprintf("fast-%d", i)
		events <- api.SourceEvent{Delivery: &api.Delivery{
			StreamRef: ref,
			AckToken:  api.AckToken{ID: id, Source: "fake", StreamRef: ref},
			RecordID:  id,
			Record:    api.Record{Kind: api.RecordKindContainerLog, Body: []byte("fast"), Resource: api.Resource{SandboxID: fmt.Sprintf("sb-fast-%d", sIdx)}},
		}}
	}

	gotFast := 0
	gotThrottledBurst := 0
	for gotFast < wantFast || gotThrottledBurst < 5 {
		select {
		case batch := <-source.acked:
			for _, res := range batch {
				if strings.HasPrefix(res.Token.ID, "fast-") {
					gotFast++
				} else if strings.HasPrefix(res.Token.ID, "throttled-") {
					gotThrottledBurst++
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for unthrottled streams: fast=%d/%d throttled=%d", gotFast, wantFast, gotThrottledBurst)
		}
	}
	// All 20 healthy records AND sb-throttled's 5th partial-batch burst item (flushed via timer.C while
	// record 6 waits on rateTimer.C!) must complete well before sb-throttled's 1.0s rate-limit tail.
	if elapsed := time.Since(started); elapsed > 200*time.Millisecond {
		t.Fatalf("healthy streams stalled behind per-sandbox rate limiter: elapsed=%v", elapsed)
	}

	// Cancel while sb-throttled still holds queued rate-limited items; verify 0 budget leak.
	cancel()
	if err := <-runDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v", err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer closeCancel()
	_ = p.Close(closeCtx)

	p.budgetMu.Lock()
	defer p.budgetMu.Unlock()
	if p.globalBytes != 0 || len(p.sandboxBytes) != 0 {
		t.Fatalf("rate-limited cancellation leaked budget: global=%d sandboxes=%v", p.globalBytes, p.sandboxBytes)
	}
}

func TestPipelineCancelReturnsQueuedBytesAcrossMultipleStreams(t *testing.T) {
	p, _, sink, reader := newMetricsTestPipeline(t)
	p.cfg.BatchMaxItems = 8
	p.cfg.MemoryBudgetBytes = 8 << 20
	p.cfg.PerSandboxQueueBytes = 1 << 20

	blockSink := make(chan struct{})
	firstEntered := make(chan struct{})
	var enterOnce sync.Once
	sink.consumeHook = func(ctx context.Context, _ api.Batch) error {
		enterOnce.Do(func() { close(firstEntered) })
		select {
		case <-blockSink:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan api.SourceEvent, 128)
	runDone := make(chan error, 1)
	go func() { runDone <- p.Run(ctx, events) }()

	// Push 80 records per stream across 4 streams (>64 exercises ring growth and drain).
	const streams = 4
	const perStream = 80
	for i := range streams * perStream {
		sIdx := i % streams
		ref := api.StreamRef{ID: fmt.Sprintf("logs/stream-%d", sIdx), Kind: api.RecordKindContainerLog}
		id := fmt.Sprintf("rec-%d", i)
		events <- api.SourceEvent{Delivery: &api.Delivery{
			StreamRef: ref,
			AckToken:  api.AckToken{ID: id, Source: "fake", StreamRef: ref},
			RecordID:  id,
			Record:    api.Record{Kind: api.RecordKindContainerLog, Body: []byte("queued-payload"), Resource: api.Resource{SandboxID: fmt.Sprintf("sb-%d", sIdx)}},
		}}
	}

	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("workers did not enter Sink.Consume")
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		p.budgetMu.Lock()
		activeSandboxes := len(p.sandboxBytes)
		global := p.globalBytes
		p.budgetMu.Unlock()
		if activeSandboxes == streams && global > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected all %d sandboxes queued, got %d (global=%d)", streams, activeSandboxes, global)
		}
		time.Sleep(time.Millisecond)
	}

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer closeCancel()
	if err := p.Close(closeCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close() error = %v, want DeadlineExceeded", err)
	}
	cancel()
	<-runDone

	p.budgetMu.Lock()
	globalAfter := p.globalBytes
	sandboxesAfter := len(p.sandboxBytes)
	p.budgetMu.Unlock()
	if globalAfter != 0 || sandboxesAfter != 0 {
		t.Fatalf("budget leaked after multi-stream cancel: global=%d sandboxes=%d", globalAfter, sandboxesAfter)
	}
	metrics := collectPipelineMetrics(t, reader)
	assertPipelineSum(t, metrics, "queue.bytes", 0)
}

func TestPipelineEventQueueWrapShrinkAndDropIsolation(t *testing.T) {
	q := newEventQueue()
	// Exercise circular wrap-around, growth past 64, full pop shrink, and push-after-close rejection.
	for i := range 10 {
		if !q.push(admittedEvent{bytes: int64(i + 1)}) {
			t.Fatal("push failed on open queue")
		}
	}
	for i := range 5 {
		got, ok, closed := q.pop()
		if !ok || closed || got.bytes != int64(i+1) {
			t.Fatalf("pop[%d] = (%+v, %t, %t)", i, got, ok, closed)
		}
	}
	for i := 10; i < 90; i++ {
		if !q.push(admittedEvent{bytes: int64(i + 1)}) {
			t.Fatal("push failed during growth")
		}
	}
	for i := 5; i < 90; i++ {
		got, ok, closed := q.pop()
		if !ok || closed || got.bytes != int64(i+1) {
			t.Fatalf("pop[%d] = (%+v, %t, %t)", i, got, ok, closed)
		}
	}
	if _, ok, closed := q.pop(); ok || closed {
		t.Fatalf("empty open pop = (%t, %t), want (false, false)", ok, closed)
	}
	if cap(q.buf) != 0 {
		t.Fatalf("oversized backing buffer retained after drain: cap=%d", cap(q.buf))
	}
	if drained := q.drain(); drained != nil {
		t.Fatalf("empty drain = %v, want nil", drained)
	}
	q.close()
	if q.push(admittedEvent{bytes: 1}) {
		t.Fatal("push succeeded after close")
	}
	if _, ok, closed := q.pop(); ok || !closed {
		t.Fatalf("closed empty pop = (%t, %t), want (false, true)", ok, closed)
	}

	// Verify OverflowDrop isolates a stalled over-budget sandbox while healthy neighbor delivers cleanly.
	db, err := state.Open(t.TempDir(), "target", 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source := &fakeSource{acked: make(chan []api.AckResult, 32), ended: make(chan api.EndToken, 2)}
	releaseSlow := make(chan struct{})
	slowStarted := make(chan struct{})
	var slowOnce sync.Once
	sink := &fakeSink{
		consumeHook: func(ctx context.Context, batch api.Batch) error {
			if batch.StreamRef.ID == "logs/noisy" {
				slowOnce.Do(func() { close(slowStarted) })
				select {
				case <-releaseSlow:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
	}
	log, _ := logger.New(logger.Config{Level: "error", OutputPaths: []string{"stdout"}})
	sample := metricTestDelivery("noisy-0")
	recBytes := eventBytes(sample)
	cfg := Config{
		BatchMaxItems:        1,
		FlushInterval:        5 * time.Millisecond,
		SinkTimeout:          time.Second,
		RetryMaxInterval:     time.Second,
		MemoryBudgetBytes:    recBytes * 10,
		PerSandboxQueueBytes: recBytes * 2,
		DropPolicy:           "drop",
	}
	p, err := New(cfg, source, sink, db, "target", log, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan api.SourceEvent, 16)
	runDone := make(chan error, 1)
	go func() { runDone <- p.Run(ctx, events) }()

	noisyRef := api.StreamRef{ID: "logs/noisy", Kind: api.RecordKindContainerLog}
	healthyRef := api.StreamRef{ID: "logs/clean", Kind: api.RecordKindContainerLog}
	// Send 3 records on noisy (budget holds 2 -> 3rd drops with pipeline-queue-limit), then 2 on clean.
	for i := range 3 {
		id := fmt.Sprintf("noisy-%d", i)
		events <- api.SourceEvent{Delivery: &api.Delivery{
			StreamRef: noisyRef,
			AckToken:  api.AckToken{ID: id, Source: "fake", StreamRef: noisyRef},
			RecordID:  id,
			Record:    api.Record{Kind: api.RecordKindContainerLog, Body: []byte("record"), Resource: api.Resource{SandboxID: "sb-noisy"}},
		}}
	}
	<-slowStarted
	for i := range 2 {
		id := fmt.Sprintf("clean-%d", i)
		events <- api.SourceEvent{Delivery: &api.Delivery{
			StreamRef: healthyRef,
			AckToken:  api.AckToken{ID: id, Source: "fake", StreamRef: healthyRef},
			RecordID:  id,
			Record:    api.Record{Kind: api.RecordKindContainerLog, Body: []byte("record"), Resource: api.Resource{SandboxID: "sb-clean"}},
		}}
	}

	gotDrop := false
	gotClean := 0
	for !gotDrop || gotClean < 2 {
		select {
		case batch := <-source.acked:
			for _, res := range batch {
				if res.Disposition == api.AckIntentionalDrop && res.Reason == "pipeline-queue-limit" {
					gotDrop = true
				}
				if strings.HasPrefix(res.Token.ID, "clean-") && res.Disposition == api.AckDelivered {
					gotClean++
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for drop/clean acks: gotDrop=%t gotClean=%d", gotDrop, gotClean)
		}
	}
	close(releaseSlow)
	cancel()
	<-runDone
	_ = p.Close(context.Background())
}

type benchSource struct {
	onAck func([]api.AckResult)
}

func (*benchSource) Capabilities() api.Capabilities {
	return api.Capabilities{RecordKinds: []api.RecordKind{api.RecordKindContainerLog}}
}
func (*benchSource) Start(context.Context, chan<- api.SourceEvent) error { return nil }
func (*benchSource) AcknowledgeEnd(context.Context, api.EndToken) error  { return nil }
func (*benchSource) Stop(context.Context) error                          { return nil }
func (s *benchSource) Acknowledge(_ context.Context, r []api.AckResult) error {
	s.onAck(r)
	return nil
}

type benchLatencySink struct {
	slowStreamID   string
	slowLatency    time.Duration
	healthyLatency time.Duration
}

func (*benchLatencySink) Capabilities() api.Capabilities {
	return api.Capabilities{RecordKinds: []api.RecordKind{api.RecordKindContainerLog}}
}
func (*benchLatencySink) Guarantee() api.DeliveryGuarantee                    { return api.GuaranteeDurable }
func (*benchLatencySink) Finalize(context.Context, api.FinalizeRequest) error { return nil }
func (*benchLatencySink) Close(context.Context) error                         { return nil }
func (s *benchLatencySink) Consume(ctx context.Context, batch api.Batch) error {
	delay := s.healthyLatency
	if batch.StreamRef.ID == s.slowStreamID {
		delay = s.slowLatency
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func percentileMillis(samples []time.Duration, q float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	idx := int(q * float64(len(sorted)-1))
	if idx < 0 {
		idx = 0
	} else if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return float64(sorted[idx].Microseconds()) / 1000.0
}

func BenchmarkPipelineSlowNeighborIsolation(b *testing.B) {
	const healthyStreamCount = 15
	db, err := state.Open(b.TempDir(), "target", 4<<20)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })

	slowRef := api.StreamRef{ID: "logs/slow", Kind: api.RecordKindContainerLog}
	if err := db.BindStreamKind(slowRef); err != nil {
		b.Fatal(err)
	}
	healthyRefs := make([]api.StreamRef, healthyStreamCount)
	healthyResources := make([]api.Resource, healthyStreamCount)
	for i := range healthyStreamCount {
		healthyRefs[i] = api.StreamRef{ID: fmt.Sprintf("logs/healthy-%d", i), Kind: api.RecordKindContainerLog}
		healthyResources[i] = api.Resource{SandboxID: fmt.Sprintf("sb-healthy-%d", i)}
		if err := db.BindStreamKind(healthyRefs[i]); err != nil {
			b.Fatal(err)
		}
	}
	slowResource := api.Resource{SandboxID: "sb-slow"}
	payload := []byte("2026-12-05T14:00:00Z stdout F benchmark log line payload")

	emitTimes := make([]int64, b.N)
	latencies := make([]time.Duration, b.N)
	var remaining atomic.Int64
	remaining.Store(int64(b.N))
	var warmRemaining atomic.Int64
	warmRemaining.Store(healthyStreamCount)
	warmDone := make(chan struct{})
	allHealthyDone := make(chan struct{})

	source := &benchSource{
		onAck: func(results []api.AckResult) {
			for _, res := range results {
				if res.Token.StreamRef.ID == slowRef.ID {
					continue
				}
				if strings.HasPrefix(res.Token.ID, "warm-") {
					if warmRemaining.Add(-1) == 0 {
						close(warmDone)
					}
					continue
				}
				idx, parseErr := strconv.Atoi(res.Token.ID)
				if parseErr == nil && idx >= 0 && idx < len(emitTimes) {
					sentNano := atomic.LoadInt64(&emitTimes[idx])
					latencies[idx] = time.Duration(time.Now().UnixNano() - sentNano)
				}
				if remaining.Add(-1) == 0 {
					close(allHealthyDone)
				}
			}
		},
	}
	sink := &benchLatencySink{
		slowStreamID:   slowRef.ID,
		slowLatency:    50 * time.Millisecond,
		healthyLatency: 100 * time.Microsecond,
	}
	log, err := logger.New(logger.Config{Level: "error", OutputPaths: []string{"stdout"}})
	if err != nil {
		b.Fatal(err)
	}
	cfg := Config{
		BatchMaxItems:        4,
		FlushInterval:        time.Millisecond,
		SinkTimeout:          2 * time.Second,
		RetryMaxInterval:     time.Second,
		MemoryBudgetBytes:    64 << 20,
		PerSandboxQueueBytes: 16 << 20,
		DropPolicy:           "block",
	}
	p, err := New(cfg, source, sink, db, "target", log, nil)
	if err != nil {
		b.Fatal(err)
	}

	healthyEvents := make([]api.SourceEvent, b.N)
	for i := range b.N {
		sIdx := i % healthyStreamCount
		id := strconv.Itoa(i)
		ref := healthyRefs[sIdx]
		healthyEvents[i] = api.SourceEvent{
			Delivery: &api.Delivery{
				StreamRef: ref,
				AckToken:  api.AckToken{ID: id, Source: "logs", StreamRef: ref},
				RecordID:  id,
				Record: api.Record{
					Kind:     api.RecordKindContainerLog,
					Body:     payload,
					Resource: healthyResources[sIdx],
				},
			},
		}
	}
	slowCount := (b.N + healthyStreamCount - 1) / healthyStreamCount
	slowEvents := make([]api.SourceEvent, slowCount)
	for i := range slowCount {
		id := fmt.Sprintf("slow-%d", i)
		slowEvents[i] = api.SourceEvent{
			Delivery: &api.Delivery{
				StreamRef: slowRef,
				AckToken:  api.AckToken{ID: id, Source: "logs", StreamRef: slowRef},
				RecordID:  id,
				Record: api.Record{
					Kind:     api.RecordKindContainerLog,
					Body:     payload,
					Resource: slowResource,
				},
			},
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan api.SourceEvent, 32)
	runDone := make(chan error, 1)
	go func() { runDone <- p.Run(ctx, events) }()

	// Pre-warm active workers so bbolt stream-registration fsyncs are outside the timed loop.
	for i := range healthyStreamCount {
		id := fmt.Sprintf("warm-%d", i)
		ref := healthyRefs[i]
		events <- api.SourceEvent{
			Delivery: &api.Delivery{
				StreamRef: ref,
				AckToken:  api.AckToken{ID: id, Source: "logs", StreamRef: ref},
				RecordID:  id,
				Record:    api.Record{Kind: api.RecordKindContainerLog, Body: payload, Resource: healthyResources[i]},
			},
		}
	}
	<-warmDone
	if _, err := p.getWorker(slowRef, slowResource, nil); err != nil {
		b.Fatal(err)
	}
	p.activeSends.Done()

	b.ReportAllocs()
	b.ResetTimer()
	started := time.Now()

	go func() {
		slowIdx := 0
		for i := range b.N {
			if i%healthyStreamCount == 0 && slowIdx < len(slowEvents) {
				select {
				case events <- slowEvents[slowIdx]:
					slowIdx++
				case <-ctx.Done():
					return
				}
			}
			atomic.StoreInt64(&emitTimes[i], time.Now().UnixNano())
			select {
			case events <- healthyEvents[i]:
			case <-ctx.Done():
				return
			}
		}
	}()

	if b.N > 0 {
		<-allHealthyDone
	}
	elapsed := time.Since(started)
	b.StopTimer()

	if elapsed > 0 && b.N > 0 {
		b.ReportMetric(float64(b.N)/elapsed.Seconds(), "healthy_rec/s")
		b.ReportMetric(percentileMillis(latencies, 0.50), "healthy_p50_ms")
		b.ReportMetric(percentileMillis(latencies, 0.99), "healthy_p99_ms")
	}

	cancel()
	<-runDone
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer closeCancel()
	_ = p.Close(closeCtx)
}

func TestEventQueueShrinksPartiallyDrainedBurstWithoutLosingFIFO(t *testing.T) {
	q := newEventQueue()
	const burstItems = 4096

	makeEvent := func(seq int) admittedEvent {
		id := fmt.Sprintf("ev-%d", seq)
		return admittedEvent{
			event: api.SourceEvent{
				Delivery: &api.Delivery{
					RecordID: id,
					Record:   api.Record{Kind: api.RecordKindContainerLog, Body: []byte(id)},
				},
			},
			bytes:     64,
			sandboxID: "sb-shrink",
		}
	}

	nextPush := 0
	nextPop := 0
	for range burstItems {
		if !q.push(makeEvent(nextPush)) {
			t.Fatalf("push(%d) failed on open queue", nextPush)
		}
		nextPush++
	}
	if len(q.buf) < burstItems {
		t.Fatalf("peak len(q.buf)=%d, want >= %d", len(q.buf), burstItems)
	}

	// Drain down to 2 live items (never hitting q.size == 0).
	for q.size > 2 {
		got, ok, closed := q.pop()
		if !ok || closed {
			t.Fatalf("pop(%d): ok=%v closed=%v", nextPop, ok, closed)
		}
		wantID := fmt.Sprintf("ev-%d", nextPop)
		if got.event.Delivery == nil || got.event.Delivery.RecordID != wantID {
			t.Fatalf("pop(%d) got %+v, want RecordID %q", nextPop, got.event.Delivery, wantID)
		}
		nextPop++
	}
	if q.size != 2 {
		t.Fatalf("q.size=%d, want 2", q.size)
	}
	if len(q.buf) > 64 || cap(q.buf) > 64 {
		t.Fatalf("partially drained queue retained oversized buffer: len=%d cap=%d, want <= 64", len(q.buf), cap(q.buf))
	}

	// Maintain a steady trickle oscillating between 1 and 3 live items across multiple ring wraparounds.
	for step := range 256 {
		if step%2 == 0 {
			if !q.push(makeEvent(nextPush)) {
				t.Fatalf("trickle push(%d) failed", nextPush)
			}
			nextPush++
		} else {
			// Pop twice, push twice so size visits 3 -> 2 -> 1 -> 2 -> 3 without ever reaching 0.
			for range 2 {
				got, ok, closed := q.pop()
				if !ok || closed {
					t.Fatalf("trickle pop(%d): ok=%v closed=%v", nextPop, ok, closed)
				}
				wantID := fmt.Sprintf("ev-%d", nextPop)
				if got.event.Delivery == nil || got.event.Delivery.RecordID != wantID {
					t.Fatalf("trickle pop(%d) got %+v, want RecordID %q", nextPop, got.event.Delivery, wantID)
				}
				nextPop++
			}
			if q.size == 0 {
				t.Fatal("queue unexpectedly hit size 0 during trickle phase")
			}
			if !q.push(makeEvent(nextPush)) {
				t.Fatalf("trickle refill push(%d) failed", nextPush)
			}
			nextPush++
		}
		if q.size < 1 || q.size > 3 {
			t.Fatalf("step %d: q.size=%d, want in [1, 3]", step, q.size)
		}
		if len(q.buf) > 64 || cap(q.buf) > 64 {
			t.Fatalf("step %d: len(q.buf)=%d cap(q.buf)=%d, want <= 64", step, len(q.buf), cap(q.buf))
		}
	}

	// Drain remaining live items and verify exact FIFO completion.
	for q.size > 0 {
		got, ok, closed := q.pop()
		if !ok || closed {
			t.Fatalf("final pop(%d): ok=%v closed=%v", nextPop, ok, closed)
		}
		wantID := fmt.Sprintf("ev-%d", nextPop)
		if got.event.Delivery == nil || got.event.Delivery.RecordID != wantID {
			t.Fatalf("final pop(%d) got %+v, want RecordID %q", nextPop, got.event.Delivery, wantID)
		}
		nextPop++
	}
	if nextPop != nextPush {
		t.Fatalf("popped %d events, pushed %d", nextPop, nextPush)
	}
}
