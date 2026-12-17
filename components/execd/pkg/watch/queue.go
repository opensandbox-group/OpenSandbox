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

package watch

import (
	"context"
	"sync"
	"time"
)

// queue holds events between the goroutine that reads them and Next. It is
// bounded: when full, events are dropped and one OpOverflow takes their place
// once there is room again.
type queue struct {
	mu     sync.Mutex
	events []Event
	limit  int
	// lost is set when events were dropped and OpOverflow is not queued yet.
	lost   bool
	ended  bool
	endErr error
	// ready is signalled whenever something is added for next to return.
	ready chan struct{}
}

func newQueue(limit int) *queue {
	return &queue{limit: limit, ready: make(chan struct{}, 1)}
}

// push queues e. A write is folded into the newest queued event when that is
// a write to the same path, so a tight write loop takes one slot.
func (q *queue) push(e Event) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ended || !q.queueOverflowLocked() {
		return
	}
	if e.Op == OpWrite && len(q.events) > 0 {
		if newest := q.events[len(q.events)-1]; newest.Op == OpWrite && newest.Path == e.Path {
			return
		}
	}
	if len(q.events) >= q.limit {
		q.lost = true
		return
	}
	q.events = append(q.events, e)
	q.signal()
}

// markLost reports that events were lost before reaching the queue.
func (q *queue) markLost() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ended {
		return
	}
	q.lost = true
	q.queueOverflowLocked()
	q.signal()
}

// end queues last, if any, and then ends the stream with err. Neither last nor
// a loss before it is dropped, even when the queue is full.
func (q *queue) end(last *Event, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ended {
		return
	}
	if !q.queueOverflowLocked() {
		q.events = append(q.events, overflowEvent())
		q.lost = false
	}
	if last != nil {
		q.events = append(q.events, *last)
	}
	q.ended = true
	q.endErr = err
	q.signal()
}

func (q *queue) next(ctx context.Context) (Event, error) {
	for {
		q.mu.Lock()
		switch {
		case len(q.events) > 0:
			e := q.events[0]
			// Cleared, so its paths are not kept by the array behind events.
			q.events[0] = Event{}
			q.events = q.events[1:]
			if len(q.events) == 0 {
				q.events = nil
			}
			q.mu.Unlock()
			return e, nil
		case q.lost:
			q.lost = false
			q.mu.Unlock()
			return overflowEvent(), nil
		case q.ended:
			q.mu.Unlock()
			return Event{}, q.endErr
		}
		q.mu.Unlock()

		select {
		case <-ctx.Done():
			return Event{}, ctx.Err()
		case <-q.ready:
		}
	}
}

// queueOverflowLocked queues the OpOverflow owed for lost events, and reports
// whether nothing is owed anymore.
func (q *queue) queueOverflowLocked() bool {
	if !q.lost {
		return true
	}
	if n := len(q.events); n > 0 && q.events[n-1].Op == OpOverflow {
		// Nothing was queued since the last loss, so one OpOverflow covers both.
		q.lost = false
		return true
	}
	if len(q.events) >= q.limit {
		return false
	}
	q.events = append(q.events, overflowEvent())
	q.lost = false
	return true
}

func (q *queue) signal() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func overflowEvent() Event {
	return Event{Op: OpOverflow, Time: time.Now()}
}
