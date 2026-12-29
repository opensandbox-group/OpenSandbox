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

package checkpointagent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Deadlines below are deadlock guards. Ordering is controlled by channels,
// rather than assumptions about disk throughput or scheduler latency.
func TestWarmChecksOverlapWithTwoReaders(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := make(chan int, 3)
	release := []chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
	checks := make([]func(context.Context) error, 3)
	for i := range checks {
		checks[i] = func(ctx context.Context) error {
			started <- i
			select {
			case <-release[i]:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	done := make(chan error, 1)
	go func() { done <- runWarmPublicationChecks(ctx, checks...) }()
	defer func() { cancel(); <-done }()
	first := make([]int, 0, 2)
	for len(first) < 2 {
		select {
		case id := <-started:
			first = append(first, id)
		case <-ctx.Done():
			t.Fatal("independent publication checks did not overlap")
		}
	}
	require.ElementsMatch(t, []int{0, 1}, first, "resolver and archive must take the first two slots")
	select {
	case id := <-started:
		t.Fatalf("third reader %d exceeded the concurrency limit", id)
	default:
	}
	close(release[1])
	select {
	case id := <-started:
		require.Equal(t, 2, id, "OCI should use the slot released by archive")
	case <-ctx.Done():
		t.Fatal("queued OCI did not start while resolver was still running")
	}
	close(release[0])
	close(release[2])
	// Keep the result available for the deferred join as well.
	select {
	case err := <-done:
		done <- err
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("publication checks did not finish")
	}
	require.NoError(t, ctx.Err(), "successful child checks must leave the parent usable")
}

func TestWarmChecksCancelAndJoinOnError(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	sentinel := errors.New("archive digest mismatch")
	var queued atomic.Bool
	go func() {
		done <- runWarmPublicationChecks(parent,
			func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				close(canceled)
				<-release
				return ctx.Err()
			},
			func(ctx context.Context) error { <-started; return sentinel },
			func(ctx context.Context) error { queued.Store(true); return nil })
	}()
	defer func() {
		cancel()
		close(release)
		select {
		case err := <-done:
			require.ErrorIs(t, err, sentinel, "preserve the failure that canceled the other reader")
			require.False(t, queued.Load(), "queued work ran during cancellation or join")
		case <-time.After(5 * time.Second):
			t.Error("publication checks did not join after releasing the canceled reader")
		}
	}()
	select {
	case <-canceled:
	case <-parent.Done():
		t.Fatal("failed publication check did not cancel its sibling")
	}
	require.NoError(t, parent.Err(), "sibling cancellation must come from the failed check")
	select {
	case err := <-done:
		done <- err
		t.Fatal("returned before canceled reader exited")
	default:
	}
	require.False(t, queued.Load(), "queued work must not read after cancellation")
}

func TestWarmChecksParentCancellationAndPreCanceled(t *testing.T) {
	for _, preCanceled := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "pre-canceled"}[preCanceled], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if preCanceled {
				cancel()
			}
			started := make(chan struct{}, 2)
			var calls atomic.Int32
			check := func(ctx context.Context) error {
				calls.Add(1)
				started <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}
			done := make(chan error, 1)
			go func() { done <- runWarmPublicationChecks(ctx, check, check, check) }()
			if !preCanceled {
				for range 2 {
					select {
					case <-started:
					case <-time.After(5 * time.Second):
						cancel()
						<-done
						t.Fatal("both readers did not start")
					}
				}
				cancel()
			}
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(5 * time.Second):
				t.Fatal("canceled checks did not exit")
			}
			if preCanceled {
				require.Zero(t, calls.Load())
			} else {
				require.EqualValues(t, 2, calls.Load())
			}
		})
	}
}
