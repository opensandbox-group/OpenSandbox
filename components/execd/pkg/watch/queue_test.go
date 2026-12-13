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
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// drain returns the events next returns until the queue is empty, without
// their times.
func drain(t *testing.T, q *queue) []Event {
	t.Helper()
	var events []Event
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		e, err := q.next(ctx)
		cancel()
		if err != nil {
			return events
		}
		e.Time = time.Time{}
		events = append(events, e)
	}
}

func TestQueueFoldsRepeatedWrites(t *testing.T) {
	q := newQueue(8)
	q.push(Event{Op: OpCreate, Path: "/a"})
	q.push(Event{Op: OpWrite, Path: "/a"})
	q.push(Event{Op: OpWrite, Path: "/a"})
	q.push(Event{Op: OpWrite, Path: "/b"})
	q.push(Event{Op: OpWrite, Path: "/a"})

	require.Equal(t, []Event{
		{Op: OpCreate, Path: "/a"},
		{Op: OpWrite, Path: "/a"},
		{Op: OpWrite, Path: "/b"},
		{Op: OpWrite, Path: "/a"},
	}, drain(t, q))
}

func TestQueueReleasesDrainedEvents(t *testing.T) {
	q := newQueue(8)
	q.push(Event{Op: OpCreate, Path: "/a"})
	q.push(Event{Op: OpCreate, Path: "/b"})
	require.Len(t, drain(t, q), 2)
	require.Nil(t, q.events)
}

func TestQueueReportsOverflowInPlaceOfDroppedEvents(t *testing.T) {
	q := newQueue(3)
	q.push(Event{Op: OpCreate, Path: "/a"})
	q.push(Event{Op: OpCreate, Path: "/b"})
	q.push(Event{Op: OpCreate, Path: "/c"})
	q.push(Event{Op: OpCreate, Path: "/dropped"})
	require.Equal(t, "/a", nextPath(t, q))
	require.Equal(t, "/b", nextPath(t, q))

	// With room again, the overflow is queued ahead of anything newer.
	q.push(Event{Op: OpCreate, Path: "/d"})
	require.Equal(t, []Event{
		{Op: OpCreate, Path: "/c"},
		{Op: OpOverflow},
		{Op: OpCreate, Path: "/d"},
	}, drain(t, q))
}

func TestQueueReportsOverflowOnceDrained(t *testing.T) {
	q := newQueue(1)
	q.push(Event{Op: OpCreate, Path: "/a"})
	q.push(Event{Op: OpCreate, Path: "/dropped"})

	require.Equal(t, []Event{{Op: OpCreate, Path: "/a"}, {Op: OpOverflow}}, drain(t, q))
}

func TestQueueReportsOneOverflowForRepeatedLosses(t *testing.T) {
	q := newQueue(4)
	q.push(Event{Op: OpCreate, Path: "/a"})
	q.markLost()
	q.markLost()
	q.push(Event{Op: OpCreate, Path: "/b"})

	require.Equal(t, []Event{
		{Op: OpCreate, Path: "/a"},
		{Op: OpOverflow},
		{Op: OpCreate, Path: "/b"},
	}, drain(t, q))
}

func TestQueueEndDeliversFinalEventPastTheLimit(t *testing.T) {
	q := newQueue(1)
	q.push(Event{Op: OpCreate, Path: "/a"})
	q.push(Event{Op: OpCreate, Path: "/dropped"})
	q.end(&Event{Op: OpRemove, Path: "/"}, io.EOF)
	q.push(Event{Op: OpCreate, Path: "/after-end"})

	require.Equal(t, []Event{
		{Op: OpCreate, Path: "/a"},
		{Op: OpOverflow},
		{Op: OpRemove, Path: "/"},
	}, drain(t, q))
	_, err := q.next(context.Background())
	require.ErrorIs(t, err, io.EOF)
}

func TestQueueEndReportsOneOverflowForAdjacentLosses(t *testing.T) {
	q := newQueue(2)
	q.push(Event{Op: OpCreate, Path: "/a"})
	q.markLost()
	q.push(Event{Op: OpCreate, Path: "/dropped"})
	q.end(&Event{Op: OpRemove, Path: "/"}, io.EOF)

	require.Equal(t, []Event{
		{Op: OpCreate, Path: "/a"},
		{Op: OpOverflow},
		{Op: OpRemove, Path: "/"},
	}, drain(t, q))
}

func TestQueueNextWaitsForEvents(t *testing.T) {
	q := newQueue(1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		q.push(Event{Op: OpCreate, Path: "/a"})
	}()
	require.Equal(t, "/a", nextPath(t, q))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := q.next(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func nextPath(t *testing.T, q *queue) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	e, err := q.next(ctx)
	require.NoError(t, err)
	return e.Path
}

func TestBudget(t *testing.T) {
	b := NewBudget(3)
	require.True(t, b.Reserve(2))
	require.False(t, b.Reserve(2))
	require.True(t, b.Reserve(1))
	b.Release(2)
	require.True(t, b.Reserve(2))
}
