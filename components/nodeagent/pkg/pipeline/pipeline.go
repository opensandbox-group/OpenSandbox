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

// Package pipeline merges one Source's event stream into per-stream workers,
// batches records, and drives Sink writes, acknowledgements, and finalization
// to a durable commit point in the state DB.
package pipeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/internal/safego"
	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/identity"
	"github.com/alibaba/opensandbox/nodeagent/pkg/internal/recordcost"
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/time/rate"
)

// finalizeStore is the Pipeline's view of the durable state DB. It is
// satisfied by *state.DB.
type finalizeStore interface {
	BindStreamKind(api.StreamRef) error
	GetFinalizeIntent(streamRef string, revision uint64) (state.FinalizeIntent, bool, error)
	PutFinalizeIntent(state.FinalizeIntent) error
	ListFinalizeIntents() ([]state.FinalizeIntent, error)
	GetSourceStream(streamRef string) (state.SourceStream, bool, error)
}

// Config bounds batching, retry, and memory behavior. DropPolicy is "block"
// (apply backpressure to the Source) or "drop" (acknowledge records as
// intentional drops).
type Config struct {
	BatchMaxItems        int
	FlushInterval        time.Duration
	SinkTimeout          time.Duration
	RetryMaxInterval     time.Duration
	OnRetryStateChange   func(bool)
	MemoryBudgetBytes    int64
	PerSandboxQueueBytes int64
	PerSandboxRateLimit  float64
	DropPolicy           string
}

// perStreamQueueSize keeps worker input channels effectively unbuffered so
// the global admission budget in admit is the single backpressure point.
const perStreamQueueSize = 1

// Pipeline connects one Source to one Sink. Run consumes events until an
// unrecoverable error or ctx cancellation; Close drains and releases workers.
type Pipeline struct {
	cfg      Config
	source   api.Source
	sink     api.Sink
	state    finalizeStore
	targetID string
	log      logger.Logger
	onError  func(error)

	mu             sync.Mutex
	workers        map[string]*worker
	handoffs       map[string]<-chan struct{}
	wg             sync.WaitGroup
	activeSends    sync.WaitGroup
	closed         bool
	workerCtx      context.Context
	cancelWorkers  context.CancelFunc
	workerErrors   chan error
	retryMu        sync.Mutex
	activeRetries  int
	retryNotified  bool
	retryNotifying bool

	budgetMu      sync.Mutex
	globalBytes   int64
	sandboxBytes  map[string]int64
	budgetWorkers map[*worker]struct{}
	budgetChanged chan struct{}
	limiters      map[string]*rate.Limiter
	limiterUsers  map[string]int
	metrics       pipelineMetrics
}

type pipelineMetrics struct {
	records         metric.Int64Counter
	delivered       metric.Int64Counter
	drops           metric.Int64Counter
	operationErrors metric.Int64Counter
	queueBytes      metric.Int64UpDownCounter
	consumeMillis   metric.Float64Histogram
}

type worker struct {
	streamRef      api.StreamRef
	resource       api.Resource
	metadata       api.StreamMetadata
	input          chan admittedEvent
	flushSignal    chan struct{}
	done           chan struct{}
	predecessor    <-chan struct{}
	outcomeMu      sync.Mutex
	dropOutcome    api.SourceOutcome
	budgetSandbox  string
	queuedBytes    int64
	flushingBytes  int64
	flushRequested atomic.Bool
}

type admittedEvent struct {
	event     api.SourceEvent
	bytes     int64
	sandboxID string
}

type pending struct {
	item      api.BatchItem
	token     api.AckToken
	bytes     int64
	sandboxID string
}

// retryOperation describes one retryable Pipeline step. timeout of zero means
// the step inherits the caller's deadline. scope, when set, shares one retry
// notification across a consume+acknowledge pair.
type retryOperation struct {
	name             string
	call             func(context.Context) error
	timeout          time.Duration
	nonRetryableText string
	retryText        string
	scope            *retryScope
}

// retryScope reports "a retry is active" to OnRetryStateChange exactly once
// for the lifetime of the scope, no matter how many individual retries occur.
type retryScope struct {
	end func()
}

func (s *retryScope) activate(p *Pipeline) {
	if s.end == nil {
		s.end = p.beginRetry()
	}
}

func (s *retryScope) close() {
	if s.end != nil {
		s.end()
		s.end = nil
	}
}

// New validates cfg, checks Source/Sink compatibility, and returns a stopped
// Pipeline.
func New(cfg Config, source api.Source, sink api.Sink, store finalizeStore, targetID string, log logger.Logger, onError func(error)) (*Pipeline, error) {
	if cfg.BatchMaxItems <= 0 || cfg.FlushInterval <= 0 || cfg.SinkTimeout <= 0 || cfg.RetryMaxInterval <= 0 || cfg.MemoryBudgetBytes <= 0 || cfg.PerSandboxQueueBytes <= 0 {
		return nil, errors.New("pipeline limits and durations must be positive")
	}
	if cfg.PerSandboxQueueBytes > cfg.MemoryBudgetBytes {
		return nil, errors.New("per-sandbox queue budget exceeds global memory budget")
	}
	if cfg.DropPolicy != "block" && cfg.DropPolicy != "drop" {
		return nil, errors.New("pipeline drop policy must be block or drop")
	}
	if !compatible(source.Capabilities(), sink.Capabilities()) {
		return nil, errors.New("source and sink record kinds are incompatible")
	}
	workerCtx, cancelWorkers := context.WithCancel(context.Background())
	metrics, err := newPipelineMetrics()
	if err != nil {
		cancelWorkers()
		return nil, err
	}
	return &Pipeline{cfg: cfg, source: source, sink: sink, state: store, targetID: targetID, log: log.Named("pipeline"), onError: onError, workers: make(map[string]*worker), handoffs: make(map[string]<-chan struct{}), workerCtx: workerCtx, cancelWorkers: cancelWorkers, workerErrors: make(chan error, 1), sandboxBytes: make(map[string]int64), budgetWorkers: make(map[*worker]struct{}), budgetChanged: make(chan struct{}, 1), limiters: make(map[string]*rate.Limiter), limiterUsers: make(map[string]int), metrics: metrics}, nil
}

// Run first replays interrupted finalizations from the state DB, then routes
// each event to its stream worker until ctx is canceled, the channel closes,
// or a worker fails. It returns the first unrecoverable error.
func (p *Pipeline) Run(ctx context.Context, events <-chan api.SourceEvent) error {
	if err := p.reconcileFinalizeIntents(ctx); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.workerCtx.Done():
			select {
			case err := <-p.workerErrors:
				return err
			default:
				return p.workerCtx.Err()
			}
		case err := <-p.workerErrors:
			return err
		case event, ok := <-events:
			if !ok {
				if err := ctx.Err(); err != nil {
					return err
				}
				return errors.New("source event channel closed unexpectedly")
			}
			event = cloneSourceEventMetadata(event)
			if err := validateSourceEvent(event); err != nil {
				return err
			}
			streamRef := eventStream(event)
			worker, err := p.getWorker(streamRef, eventResource(event), eventMetadata(event))
			if err != nil {
				return err
			}
			err = p.sendEvent(ctx, worker, event)
			p.activeSends.Done()
			if err != nil {
				return err
			}
			if event.End != nil {
				p.retireWorker(worker)
			}
		}
	}
}

func (p *Pipeline) sendEvent(ctx context.Context, worker *worker, event api.SourceEvent) error {
	sendCtx, cancel := context.WithCancel(ctx)
	stopCancel := context.AfterFunc(p.workerCtx, cancel)
	defer func() {
		stopCancel()
		cancel()
	}()
	admitted, err := p.admit(sendCtx, worker, event)
	if err != nil {
		return err
	}
	if admitted == nil {
		return nil
	}
	select {
	case worker.input <- *admitted:
	case <-worker.done:
		p.releaseQueued(worker, admitted.bytes, admitted.sandboxID)
		return fmt.Errorf("stream worker %s stopped", worker.streamRef.ID)
	case <-sendCtx.Done():
		p.releaseQueued(worker, admitted.bytes, admitted.sandboxID)
		return sendCtx.Err()
	}
	return nil
}

func (p *Pipeline) reconcileFinalizeIntents(ctx context.Context) error {
	intents, err := p.state.ListFinalizeIntents()
	if err != nil {
		return err
	}
	for _, intent := range intents {
		if intent.TargetID != p.targetID || intent.FinalizeID != identity.FinalizeID(intent.StreamRef, intent.Revision, p.targetID) {
			return fmt.Errorf("finalize intent identity mismatch for stream %s revision %d", intent.StreamRef, intent.Revision)
		}
	}
	for _, intent := range intents {
		if intent.SourceDone && !intent.SinkDone {
			return fmt.Errorf("finalize intent for stream %s revision %d completed Source before Sink", intent.StreamRef, intent.Revision)
		}
		if intent.SourceDone {
			continue
		}
		if intent.StreamKind == "" {
			stream, found, err := p.state.GetSourceStream(intent.StreamRef)
			if err != nil {
				return err
			}
			if !found || stream.AcknowledgedRevision < intent.Revision {
				continue
			}
			if !intent.SinkDone {
				return fmt.Errorf("source revision %d is acknowledged without a durable Sink completion", intent.Revision)
			}
			intent.SourceDone = true
			if err := p.state.PutFinalizeIntent(intent); err != nil {
				return err
			}
			continue
		}

		if _, err := p.completeFinalize(ctx, intent); err != nil {
			return err
		}
	}
	return nil
}

// completeFinalize drives one finalize intent to its terminal state: it
// finalizes the Sink, then acknowledges the Source end, persisting each
// transition so a crash between steps resumes at the next step instead of
// repeating completed work.
func (p *Pipeline) completeFinalize(ctx context.Context, intent state.FinalizeIntent) (state.FinalizeIntent, error) {
	if !intent.SinkDone {
		if err := p.finalizeSinkWithRetry(ctx, finalizeRequest(intent)); err != nil {
			return intent, err
		}
		intent.SinkDone = true
		if err := p.state.PutFinalizeIntent(intent); err != nil {
			return intent, err
		}
	}
	if !intent.SourceDone {
		if err := p.acknowledgeEndWithRetry(ctx, intent.EndToken.Clone()); err != nil {
			return intent, err
		}
		intent.SourceDone = true
		if err := p.state.PutFinalizeIntent(intent); err != nil {
			return intent, err
		}
	}
	return intent, nil
}

func (p *Pipeline) getWorker(streamRef api.StreamRef, resource api.Resource, metadata api.StreamMetadata) (*worker, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errors.New("pipeline is closing")
	}
	p.activeSends.Add(1)
	if existing := p.workers[streamRef.ID]; existing != nil {
		if existing.streamRef != streamRef {
			p.activeSends.Done()
			return nil, errors.New("stream kind changed for an active stream")
		}
		if existing.resource != resource || !existing.metadata.Equal(metadata) {
			p.activeSends.Done()
			return nil, errors.New("stream identity or metadata changed")
		}
		return existing, nil
	}
	if err := p.state.BindStreamKind(streamRef); err != nil {
		p.activeSends.Done()
		return nil, err
	}
	predecessor := p.handoffs[streamRef.ID]
	delete(p.handoffs, streamRef.ID)
	w := &worker{streamRef: streamRef, resource: resource, metadata: metadata.Clone(), input: make(chan admittedEvent, perStreamQueueSize), flushSignal: make(chan struct{}, 1), done: make(chan struct{}), predecessor: predecessor}
	p.workers[streamRef.ID] = w
	p.retainLimiter(resource.SandboxID)
	p.wg.Add(1)
	safego.Go(func() {
		defer p.wg.Done()
		defer p.releaseLimiter(resource.SandboxID)
		defer func() {
			close(w.done)
			p.clearHandoff(w)
		}()
		if err := p.runWorker(p.workerCtx, w); err != nil && !errors.Is(err, context.Canceled) {
			p.fail(err)
			select {
			case p.workerErrors <- err:
			default:
			}
		}
	})
	return w, nil
}

// runWorker consumes one stream's admitted events in order. It flushes on
// the flush timer, on a full batch, when the batch fills the per-sandbox
// queue budget for another record of the same size, when admission requests an
// early flush, and on channel close; a stream End event flushes the residue and
// finalizes the revision before the worker exits.
func (p *Pipeline) runWorker(ctx context.Context, worker *worker) error {
	var items []pending
	var batchBytes int64
	defer func() {
		for i := range items {
			bytes, sandboxID := items[i].bytes, items[i].sandboxID
			items[i].item = api.BatchItem{}
			items[i].token = api.AckToken{}
			items[i] = pending{}
			p.releaseQueued(worker, bytes, sandboxID)
		}
		for {
			select {
			case admitted, ok := <-worker.input:
				if !ok {
					return
				}
				p.releaseQueued(worker, admitted.bytes, admitted.sandboxID)
			default:
				return
			}
		}
	}()
	if worker.predecessor != nil {
		select {
		case <-worker.predecessor:
		case <-ctx.Done():
			return ctx.Err()
		}
		// Notify any admission that skipped this worker while its predecessor
		// was still finalizing so it can request an immediate flush now.
		select {
		case p.budgetChanged <- struct{}{}:
		default:
		}
	}
	timer := time.NewTimer(p.cfg.FlushInterval)
	defer timer.Stop()
	resetTimer := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(p.cfg.FlushInterval)
	}
	flush := func() error {
		if len(items) == 0 {
			p.clearEmptyFlushRequest(worker)
			return nil
		}
		flushing := batchBytes
		p.beginFlush(worker, flushing)
		err := p.consumeWithRetry(ctx, worker.streamRef, worker.metadata, items)
		for i := range items {
			items[i].item = api.BatchItem{}
			items[i].token = api.AckToken{}
		}
		p.finishFlush(worker, items, flushing)
		clear(items)
		items = items[:0]
		batchBytes = 0
		return err
	}
	appendDelivery := func(admitted admittedEvent) {
		event := admitted.event
		items = append(items, pending{item: api.BatchItem{Record: event.Delivery.Record, RecordID: event.Delivery.RecordID}, token: event.Delivery.AckToken, bytes: admitted.bytes, sandboxID: admitted.sandboxID})
		batchBytes += admitted.bytes
	}
	shouldFlushAfterAppend := func(lastBytes int64) bool {
		return len(items) >= p.cfg.BatchMaxItems ||
			batchBytes > p.cfg.PerSandboxQueueBytes-lastBytes ||
			worker.flushRequested.Load()
	}
	drainAndFlush := func() (bool, error) {
		inputClosed := false
		var endEvent *api.StreamEnd
	drainInput:
		for len(items) < p.cfg.BatchMaxItems {
			select {
			case admitted, ok := <-worker.input:
				if !ok {
					inputClosed = true
					break drainInput
				}
				if admitted.event.Delivery != nil {
					appendDelivery(admitted)
					continue
				}
				endEvent = admitted.event.End
				break drainInput
			default:
				break drainInput
			}
		}
		if err := flush(); err != nil {
			return true, err
		}
		if inputClosed {
			return true, nil
		}
		if endEvent != nil {
			return true, p.finalize(ctx, worker, endEvent)
		}
		resetTimer()
		return false, nil
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			if err := flush(); err != nil {
				return err
			}
			timer.Reset(p.cfg.FlushInterval)
		case <-worker.flushSignal:
			if !worker.flushRequested.Load() {
				continue
			}
			if done, err := drainAndFlush(); done {
				return err
			}
		case admitted, ok := <-worker.input:
			if !ok {
				return flush()
			}
			event := admitted.event
			if event.Delivery != nil {
				appendDelivery(admitted)
				if shouldFlushAfterAppend(admitted.bytes) {
					if done, err := drainAndFlush(); done {
						return err
					}
				}
				continue
			}
			if err := flush(); err != nil {
				return err
			}
			return p.finalize(ctx, worker, event.End)
		}
	}
}

func (p *Pipeline) consumeWithRetry(ctx context.Context, streamRef api.StreamRef, metadata api.StreamMetadata, pendingItems []pending) error {
	scope := &retryScope{}
	defer scope.close()
	batch := api.Batch{StreamRef: streamRef, Items: make([]api.BatchItem, len(pendingItems))}
	for i := range pendingItems {
		batch.Items[i] = pendingItems[i].item
	}
	err := p.retry(ctx, retryOperation{
		name: "sink.consume",
		call: func(callCtx context.Context) error {
			started := time.Now()
			batch.Metadata = metadata.Clone()
			err := p.sink.Consume(callCtx, batch)
			p.metrics.consumeMillis.Record(context.Background(), float64(time.Since(started).Microseconds())/1000)
			return err
		},
		timeout:          p.cfg.SinkTimeout,
		nonRetryableText: "non-retryable sink consume failure",
		retryText:        "sink consume failed; retrying",
		scope:            scope,
	})
	if err != nil {
		return err
	}
	results := make([]api.AckResult, len(pendingItems))
	for i := range pendingItems {
		results[i] = api.AckResult{Token: pendingItems[i].token, Disposition: api.AckDelivered, Guarantee: p.sink.Guarantee()}
	}
	if err := p.acknowledgeWithRetry(ctx, results, scope); err != nil {
		return err
	}
	p.metrics.delivered.Add(context.Background(), int64(len(pendingItems)))
	return nil
}

func (p *Pipeline) acknowledgeWithRetry(ctx context.Context, results []api.AckResult, scope *retryScope) error {
	return p.retry(ctx, retryOperation{
		name:             "source.acknowledge",
		call:             func(callCtx context.Context) error { return p.source.Acknowledge(callCtx, results) },
		nonRetryableText: "non-retryable source acknowledge failure",
		retryText:        "source acknowledge failed; retrying without re-consuming",
		scope:            scope,
	})
}

func (p *Pipeline) finalize(ctx context.Context, worker *worker, end *api.StreamEnd) error {
	if end.CoverageStartedAt.IsZero() || end.CoverageStartedAt.Location() != time.UTC || end.CoverageStartedAt.Nanosecond() != 0 {
		return errors.New("stream end has an invalid coverage boundary")
	}
	finalizeID := identity.FinalizeID(end.StreamRef.ID, end.Revision, p.targetID)
	outcome := worker.mergeDropOutcome(end.Outcome)
	intent, found, err := p.state.GetFinalizeIntent(end.StreamRef.ID, end.Revision)
	if err != nil {
		return err
	}
	if !found {
		finalizedAt := time.Now().UTC().Truncate(time.Second)
		if finalizedAt.Before(end.CoverageStartedAt) {
			finalizedAt = end.CoverageStartedAt
		}
		intent = newFinalizeIntent(finalizeID, p.targetID, finalizedAt, end, outcome)
		if err := p.state.PutFinalizeIntent(intent); err != nil {
			return err
		}
	} else {
		if intent.FinalizeID != finalizeID || intent.TargetID != p.targetID || !intent.CoverageStartedAt.Equal(end.CoverageStartedAt) {
			return errors.New("finalize intent identity mismatch")
		}
		if intent.StreamKind == "" {
			intent = enrichLegacyFinalizeIntent(intent, end, outcome)
			if err := p.state.PutFinalizeIntent(intent); err != nil {
				return err
			}
		} else if !finalizeIntentMatchesEvent(intent, end, outcome) {
			return errors.New("stream end does not match persisted finalize intent")
		}
	}
	if _, err := p.completeFinalize(ctx, intent); err != nil {
		return err
	}
	return nil
}

func newFinalizeIntent(finalizeID, targetID string, finalizedAt time.Time, end *api.StreamEnd, outcome api.SourceOutcome) state.FinalizeIntent {
	resource := end.Resource
	frozenOutcome := outcome.Clone()
	endToken := end.EndToken.Clone()
	return state.FinalizeIntent{
		FinalizeID:        finalizeID,
		TargetID:          targetID,
		StreamRef:         end.StreamRef.ID,
		StreamKind:        end.StreamRef.Kind,
		Revision:          end.Revision,
		CoverageStartedAt: end.CoverageStartedAt,
		FinalizedAt:       finalizedAt,
		Resource:          &resource,
		Metadata:          end.Metadata.Clone(),
		Outcome:           &frozenOutcome,
		EndToken:          &endToken,
	}
}

func enrichLegacyFinalizeIntent(intent state.FinalizeIntent, end *api.StreamEnd, outcome api.SourceOutcome) state.FinalizeIntent {
	replay := newFinalizeIntent(intent.FinalizeID, intent.TargetID, intent.FinalizedAt, end, outcome)
	intent.StreamKind = replay.StreamKind
	intent.Resource = replay.Resource
	intent.Metadata = replay.Metadata
	intent.Outcome = replay.Outcome
	intent.EndToken = replay.EndToken
	return intent
}

func finalizeIntentMatchesEvent(intent state.FinalizeIntent, end *api.StreamEnd, outcome api.SourceOutcome) bool {
	return intent.StreamRef == end.StreamRef.ID &&
		intent.StreamKind == end.StreamRef.Kind &&
		intent.Revision == end.Revision &&
		intent.Resource != nil && *intent.Resource == end.Resource &&
		intent.Metadata.Equal(end.Metadata) &&
		intent.Outcome != nil && intent.Outcome.Equal(outcome) &&
		intent.EndToken != nil && intent.EndToken.Equal(end.EndToken)
}

func finalizeRequest(intent state.FinalizeIntent) api.FinalizeRequest {
	return api.FinalizeRequest{
		FinalizeID:        intent.FinalizeID,
		TargetID:          intent.TargetID,
		StreamRef:         api.StreamRef{ID: intent.StreamRef, Kind: intent.StreamKind},
		Revision:          intent.Revision,
		CoverageStartedAt: intent.CoverageStartedAt,
		Resource:          *intent.Resource,
		Metadata:          intent.Metadata.Clone(),
		Outcome:           intent.Outcome.Clone(),
		FinalizedAt:       intent.FinalizedAt,
	}
}

func (p *Pipeline) acknowledgeEndWithRetry(ctx context.Context, token api.EndToken) error {
	return p.retry(ctx, retryOperation{
		name:             "source.acknowledge_end",
		call:             func(callCtx context.Context) error { return p.source.AcknowledgeEnd(callCtx, token) },
		nonRetryableText: "non-retryable source end acknowledgement failure",
		retryText:        "source end acknowledgement failed; retrying",
	})
}

func (p *Pipeline) finalizeSinkWithRetry(ctx context.Context, request api.FinalizeRequest) error {
	return p.retry(ctx, retryOperation{
		name:             "sink.finalize",
		call:             func(callCtx context.Context) error { return p.sink.Finalize(callCtx, request) },
		nonRetryableText: "non-retryable sink finalize failure",
		retryText:        "sink finalize failed; retrying",
	})
}

func (p *Pipeline) retry(ctx context.Context, operation retryOperation) error {
	scope := operation.scope
	if scope == nil {
		scope = &retryScope{}
		defer scope.close()
	}
	delay := 100 * time.Millisecond
	for {
		callCtx := ctx
		cancel := func() {}
		if operation.timeout > 0 {
			callCtx, cancel = context.WithTimeout(ctx, operation.timeout)
		}
		err := operation.call(callCtx)
		cancel()
		if err == nil {
			return nil
		}
		retryable := api.IsRetryableError(err)
		if ctx.Err() == nil || !errors.Is(err, ctx.Err()) {
			errorType := "retryable"
			if !retryable {
				errorType = "non_retryable"
			}
			p.metrics.operationErrors.Add(context.Background(), 1, metric.WithAttributes(
				attribute.String("operation", operation.name),
				attribute.String("error_type", errorType),
			))
		}
		if !retryable {
			return fmt.Errorf("%s: %w", operation.nonRetryableText, err)
		}
		scope.activate(p)
		p.log.Warnf("%s: %v", operation.retryText, err)
		jitter := time.Duration(rand.Int64N(max(int64(delay/4), 1)))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay + jitter):
		}
		delay *= 2
		if delay > p.cfg.RetryMaxInterval {
			delay = p.cfg.RetryMaxInterval
		}
	}
}

func (p *Pipeline) beginRetry() func() {
	p.changeRetryCount(1)
	return func() { p.changeRetryCount(-1) }
}

// changeRetryCount moves the active-retry counter and forwards the transition
// to OnRetryStateChange. retryNotifying serializes the callback outside the
// lock so concurrent scope changes coalesce into one callback per transition
// (drainRetryStateChanges re-reads state under the lock until it is stable).
func (p *Pipeline) changeRetryCount(delta int) {
	p.retryMu.Lock()
	p.activeRetries += delta
	if p.activeRetries < 0 {
		p.retryMu.Unlock()
		panic("pipeline retry state underflow")
	}
	shouldNotify := !p.retryNotifying && (p.activeRetries > 0) != p.retryNotified
	if shouldNotify {
		p.retryNotifying = true
	}
	p.retryMu.Unlock()
	if shouldNotify {
		p.drainRetryStateChanges()
	}
}

func (p *Pipeline) drainRetryStateChanges() {
	for {
		p.retryMu.Lock()
		active := p.activeRetries > 0
		if active == p.retryNotified {
			p.retryNotifying = false
			p.retryMu.Unlock()
			return
		}
		p.retryNotified = active
		callback := p.cfg.OnRetryStateChange
		p.retryMu.Unlock()
		if callback != nil {
			callback(active)
		}
	}
}

// retireWorker drops the End-carrying worker from the active map and records
// a handoff so the next revision of the same stream ID waits for this worker
// to finish flushing before its own records are consumed.
func (p *Pipeline) retireWorker(worker *worker) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.workers[worker.streamRef.ID] == worker {
		delete(p.workers, worker.streamRef.ID)
		select {
		case <-worker.done:
		default:
			p.handoffs[worker.streamRef.ID] = worker.done
		}
	}
}

func (p *Pipeline) clearHandoff(worker *worker) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.handoffs[worker.streamRef.ID] == worker.done {
		delete(p.handoffs, worker.streamRef.ID)
	}
}

// Close marks the Pipeline closed, waits for in-flight admissions, closes
// worker inputs, drains buffered events, and closes the Sink. If ctx expires
// first, workers are canceled and their queued events are released; the
// returned error joins the deadline and Sink close errors.
func (p *Pipeline) Close(ctx context.Context) error {
	p.mu.Lock()
	shouldClose := false
	if !p.closed {
		p.closed = true
		shouldClose = true
	}
	p.mu.Unlock()
	var closeErr error
	if shouldClose {
		sendsDone := make(chan struct{})
		go func() {
			p.activeSends.Wait()
			close(sendsDone)
		}()
		select {
		case <-sendsDone:
		case <-ctx.Done():
			closeErr = ctx.Err()
			p.cancelWorkers()
			<-sendsDone
		}
		drainCanceledWorkers := p.workerCtx.Err() != nil
		p.mu.Lock()
		for _, worker := range p.workers {
			close(worker.input)
			if drainCanceledWorkers {
				for admitted := range worker.input {
					p.releaseQueued(worker, admitted.bytes, admitted.sandboxID)
				}
			}
		}
		p.mu.Unlock()
	}
	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	if closeErr != nil {
		<-done
		return errors.Join(closeErr, p.sink.Close(ctx))
	}
	select {
	case <-done:
		p.cancelWorkers()
		return p.sink.Close(ctx)
	case <-ctx.Done():
		p.cancelWorkers()
		<-done
		return errors.Join(ctx.Err(), p.sink.Close(ctx))
	}
}

func (p *Pipeline) fail(err error) {
	p.log.Errorf("%v", err)
	if p.onError != nil {
		p.onError(err)
	}
}

// admit charges the event against the global and per-sandbox byte budgets
// and applies the per-sandbox rate limit. Under the "drop" policy, rejected
// events are acknowledged as intentional drops; under "block", admission
// waits for budget release.
func (p *Pipeline) admit(ctx context.Context, worker *worker, event api.SourceEvent) (*admittedEvent, error) {
	if event.End != nil {
		return &admittedEvent{event: event}, nil
	}
	delivery := event.Delivery
	bytes := eventBytes(delivery)
	sandboxID := delivery.Record.Resource.SandboxID
	if bytes > p.cfg.MemoryBudgetBytes || bytes > p.cfg.PerSandboxQueueBytes {
		if p.cfg.DropPolicy == "drop" {
			return nil, p.drop(ctx, worker, delivery, "pipeline-record-too-large")
		}
		return nil, fmt.Errorf("record requires %d bytes and cannot fit configured queue budgets", bytes)
	}
	if p.cfg.PerSandboxRateLimit > 0 {
		limiter := p.limiter(sandboxID)
		if p.cfg.DropPolicy == "drop" {
			if !limiter.Allow() {
				return nil, p.drop(ctx, worker, delivery, "pipeline-rate-limit")
			}
		} else if err := limiter.Wait(ctx); err != nil {
			return nil, err
		}
	}
	for {
		p.budgetMu.Lock()
		sandboxOver := p.sandboxBytes[sandboxID]+bytes > p.cfg.PerSandboxQueueBytes
		globalOver := p.globalBytes+bytes > p.cfg.MemoryBudgetBytes
		if !sandboxOver && !globalOver {
			p.globalBytes += bytes
			p.sandboxBytes[sandboxID] += bytes
			if worker != nil {
				p.recordQueuedWorkerLocked(worker, sandboxID, bytes)
			}
			p.budgetMu.Unlock()
			p.metrics.records.Add(context.Background(), 1)
			p.metrics.queueBytes.Add(context.Background(), bytes)
			return &admittedEvent{event: event, bytes: bytes, sandboxID: sandboxID}, nil
		}
		p.requestFlushLocked(worker, sandboxID, bytes, sandboxOver, globalOver)
		p.budgetMu.Unlock()
		if p.cfg.DropPolicy == "drop" {
			return nil, p.drop(ctx, worker, delivery, "pipeline-queue-limit")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.budgetChanged:
		}
	}
}

func (p *Pipeline) drop(ctx context.Context, worker *worker, delivery *api.Delivery, reason string) error {
	result := api.AckResult{Token: delivery.AckToken, Disposition: api.AckIntentionalDrop, Reason: reason, Guarantee: p.sink.Guarantee()}
	if err := p.acknowledgeWithRetry(ctx, []api.AckResult{result}, nil); err != nil {
		return err
	}
	worker.outcomeMu.Lock()
	worker.dropOutcome.HadDrops = true
	worker.dropOutcome.LossReasons = api.AddLossReason(worker.dropOutcome.LossReasons, reason)
	worker.outcomeMu.Unlock()
	p.metrics.drops.Add(context.Background(), 1, metric.WithAttributes(attribute.String("reason", reason)))
	return nil
}

func (p *Pipeline) limiter(sandboxID string) *rate.Limiter {
	p.budgetMu.Lock()
	defer p.budgetMu.Unlock()
	limiter := p.limiters[sandboxID]
	if limiter == nil {
		burst := max(1, int(p.cfg.PerSandboxRateLimit))
		limiter = rate.NewLimiter(rate.Limit(p.cfg.PerSandboxRateLimit), burst)
		p.limiters[sandboxID] = limiter
	}
	return limiter
}

func (p *Pipeline) retainLimiter(sandboxID string) {
	if p.cfg.PerSandboxRateLimit <= 0 {
		return
	}
	p.budgetMu.Lock()
	p.limiterUsers[sandboxID]++
	p.budgetMu.Unlock()
}

func (p *Pipeline) releaseLimiter(sandboxID string) {
	if p.cfg.PerSandboxRateLimit <= 0 {
		return
	}
	p.budgetMu.Lock()
	if p.limiterUsers[sandboxID] <= 1 {
		delete(p.limiterUsers, sandboxID)
		delete(p.limiters, sandboxID)
	} else {
		p.limiterUsers[sandboxID]--
	}
	p.budgetMu.Unlock()
}

func (p *Pipeline) recordQueuedWorkerLocked(w *worker, sandboxID string, bytes int64) {
	if p.budgetWorkers == nil {
		p.budgetWorkers = make(map[*worker]struct{})
	}
	w.budgetSandbox = sandboxID
	w.queuedBytes += bytes
	p.budgetWorkers[w] = struct{}{}
}

func (p *Pipeline) requestFlushLocked(current *worker, sandboxID string, neededBytes int64, sandboxOver, globalOver bool) {
	if sandboxOver {
		p.wakeWorkersForDeficitLocked(current, true, sandboxID, p.sandboxBytes[sandboxID]+neededBytes-p.cfg.PerSandboxQueueBytes)
	}
	if globalOver {
		p.wakeWorkersForDeficitLocked(current, false, "", p.globalBytes+neededBytes-p.cfg.MemoryBudgetBytes)
	}
}

func (w *worker) waitingOnPredecessor() bool {
	if w.predecessor == nil {
		return false
	}
	select {
	case <-w.predecessor:
		return false
	default:
		return true
	}
}

func (p *Pipeline) wakeWorkersForDeficitLocked(current *worker, matchSandbox bool, sandboxID string, deficit int64) {
	if deficit <= 0 {
		return
	}
	var reclaiming int64
	var candidates []*worker
	for w := range p.budgetWorkers {
		if matchSandbox && w.budgetSandbox != sandboxID {
			continue
		}
		if w.waitingOnPredecessor() {
			continue
		}
		if w.flushingBytes > 0 {
			reclaiming += w.flushingBytes
			continue
		}
		if w.flushRequested.Load() {
			reclaiming += w.queuedBytes
			continue
		}
		if w.queuedBytes > 0 && w.flushSignal != nil {
			candidates = append(candidates, w)
		}
	}
	if reclaiming >= deficit || len(candidates) == 0 {
		return
	}
	slices.SortFunc(candidates, func(a, b *worker) int {
		if c := cmp.Compare(b.queuedBytes, a.queuedBytes); c != 0 {
			return c
		}
		if a == current && b != current {
			return -1
		}
		if b == current && a != current {
			return 1
		}
		return cmp.Compare(a.streamRef.ID, b.streamRef.ID)
	})
	for _, w := range candidates {
		w.flushRequested.Store(true)
		select {
		case w.flushSignal <- struct{}{}:
		default:
		}
		reclaiming += w.queuedBytes
		if reclaiming >= deficit {
			break
		}
	}
}

func (p *Pipeline) beginFlush(w *worker, bytes int64) {
	if bytes == 0 {
		return
	}
	p.budgetMu.Lock()
	if w != nil {
		w.flushRequested.Store(false)
		w.queuedBytes -= bytes
		w.flushingBytes += bytes
		if w.flushSignal != nil {
			select {
			case <-w.flushSignal:
			default:
			}
		}
	}
	p.budgetMu.Unlock()
}

func (p *Pipeline) finishFlush(w *worker, items []pending, totalBytes int64) {
	if totalBytes == 0 {
		return
	}
	p.budgetMu.Lock()
	p.globalBytes -= totalBytes
	for i := range items {
		if items[i].bytes == 0 {
			continue
		}
		p.sandboxBytes[items[i].sandboxID] -= items[i].bytes
		if p.sandboxBytes[items[i].sandboxID] == 0 {
			delete(p.sandboxBytes, items[i].sandboxID)
		}
	}
	if w != nil {
		w.flushingBytes -= totalBytes
		if w.queuedBytes == 0 && w.flushingBytes == 0 {
			delete(p.budgetWorkers, w)
			w.flushRequested.Store(false)
		}
	}
	p.budgetMu.Unlock()
	p.metrics.queueBytes.Add(context.Background(), -totalBytes)
	select {
	case p.budgetChanged <- struct{}{}:
	default:
	}
}

func (p *Pipeline) clearEmptyFlushRequest(w *worker) {
	if w == nil {
		return
	}
	p.budgetMu.Lock()
	if w.queuedBytes == 0 {
		w.flushRequested.Store(false)
	}
	p.budgetMu.Unlock()
}

func (p *Pipeline) releaseQueued(w *worker, bytes int64, sandboxID string) {
	if bytes == 0 {
		return
	}
	p.budgetMu.Lock()
	p.globalBytes -= bytes
	p.sandboxBytes[sandboxID] -= bytes
	if p.sandboxBytes[sandboxID] == 0 {
		delete(p.sandboxBytes, sandboxID)
	}
	if w != nil {
		w.queuedBytes -= bytes
		if w.queuedBytes == 0 && w.flushingBytes == 0 {
			delete(p.budgetWorkers, w)
			w.flushRequested.Store(false)
		}
	}
	p.budgetMu.Unlock()
	p.metrics.queueBytes.Add(context.Background(), -bytes)
	select {
	case p.budgetChanged <- struct{}{}:
	default:
	}
}

// release returns admitted bytes to the budgets and wakes a blocked
// admission.
func (p *Pipeline) release(bytes int64, sandboxID string) {
	p.releaseQueued(nil, bytes, sandboxID)
}

func (w *worker) mergeDropOutcome(outcome api.SourceOutcome) api.SourceOutcome {
	w.outcomeMu.Lock()
	drops := w.dropOutcome
	w.outcomeMu.Unlock()
	if drops.HadDrops {
		outcome.HadDrops = true
		for _, reason := range drops.LossReasons {
			outcome.LossReasons = api.AddLossReason(outcome.LossReasons, reason)
		}
	}
	return outcome
}

func eventBytes(delivery *api.Delivery) int64 {
	return recordcost.Delivery(delivery)
}

func newPipelineMetrics() (pipelineMetrics, error) {
	meter := otel.Meter("github.com/alibaba/opensandbox/nodeagent/pipeline")
	records, err1 := meter.Int64Counter("opensandbox.nodeagent.records", metric.WithDescription("Records admitted after reserving queue budget."))
	delivered, err2 := meter.Int64Counter("opensandbox.nodeagent.delivered.records", metric.WithDescription("Records with successful sink consumption and source acknowledgement, excluding drops."))
	drops, err3 := meter.Int64Counter("opensandbox.nodeagent.drops", metric.WithDescription("Intentional pipeline admission drops acknowledged by the source."))
	operationErrors, err4 := meter.Int64Counter("opensandbox.nodeagent.operation.errors", metric.WithDescription("Failed sink consume/finalize and source record/end acknowledgement attempts, excluding parent-context cancellation or expiry."))
	queueBytes, err5 := meter.Int64UpDownCounter("opensandbox.nodeagent.queue.bytes", metric.WithUnit("By"), metric.WithDescription("Estimated outstanding queue-budget bytes, including in-flight delivery and acknowledgement."))
	consumeMillis, err6 := meter.Float64Histogram("opensandbox.nodeagent.sink.consume.duration", metric.WithUnit("ms"), metric.WithDescription("Duration of each sink consume attempt, including failures, excluding backoff and source acknowledgement."))
	if err := errors.Join(err1, err2, err3, err4, err5, err6); err != nil {
		return pipelineMetrics{}, err
	}
	return pipelineMetrics{records: records, delivered: delivered, drops: drops, operationErrors: operationErrors, queueBytes: queueBytes, consumeMillis: consumeMillis}, nil
}

func eventStream(event api.SourceEvent) api.StreamRef {
	if event.Delivery != nil {
		return event.Delivery.StreamRef
	}
	return event.End.StreamRef
}

func eventResource(event api.SourceEvent) api.Resource {
	if event.Delivery != nil {
		return event.Delivery.Record.Resource
	}
	return event.End.Resource
}

func eventMetadata(event api.SourceEvent) api.StreamMetadata {
	if event.Delivery != nil {
		return event.Delivery.Metadata
	}
	return event.End.Metadata
}

func cloneSourceEventMetadata(event api.SourceEvent) api.SourceEvent {
	if event.Delivery != nil {
		delivery := *event.Delivery
		delivery.Metadata = delivery.Metadata.Clone()
		event.Delivery = &delivery
	}
	if event.End != nil {
		end := *event.End
		end.Metadata = end.Metadata.Clone()
		event.End = &end
	}
	return event
}

func compatible(source, sink api.Capabilities) bool {
	if len(source.RecordKinds) == 0 || len(sink.RecordKinds) == 0 {
		return false
	}
	accepted := make(map[api.RecordKind]struct{}, len(sink.RecordKinds))
	for _, kind := range sink.RecordKinds {
		if kind != "" {
			accepted[kind] = struct{}{}
		}
	}
	for _, sourceKind := range source.RecordKinds {
		if sourceKind == "" {
			return false
		}
		if _, ok := accepted[sourceKind]; !ok {
			return false
		}
	}
	return true
}

func validateSourceEvent(event api.SourceEvent) error {
	if !event.Valid() {
		return errors.New("invalid source event")
	}
	if event.Delivery != nil {
		delivery := event.Delivery
		if delivery.StreamRef.ID == "" || delivery.StreamRef.Kind == "" {
			return errors.New("delivery has an invalid stream reference")
		}
		if delivery.Record.Kind != delivery.StreamRef.Kind {
			return fmt.Errorf("record kind %q does not match stream kind %q", delivery.Record.Kind, delivery.StreamRef.Kind)
		}
		if delivery.AckToken.StreamRef != delivery.StreamRef {
			return errors.New("ack token stream reference does not match delivery")
		}
		if err := delivery.Metadata.Validate(); err != nil {
			return fmt.Errorf("delivery has invalid stream metadata: %w", err)
		}
		return nil
	}
	end := event.End
	if end.StreamRef.ID == "" || end.StreamRef.Kind == "" {
		return errors.New("stream end has an invalid stream reference")
	}
	if end.EndToken.StreamRef != end.StreamRef {
		return errors.New("end token stream reference does not match stream end")
	}
	if err := end.Metadata.Validate(); err != nil {
		return fmt.Errorf("stream end has invalid metadata: %w", err)
	}
	return nil
}
