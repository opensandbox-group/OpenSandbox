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

package opensandbox

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// observedWaitContext signals when the waiter starts selecting on cancellation.
// This keeps the live-cancellation regression independent of scheduler timing.
type observedWaitContext struct {
	context.Context
	observed chan struct{}
	once     sync.Once
}

func (c *observedWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.observed) })
	return c.Context.Done()
}

func TestPoolShutdownWaitHonorsContext(t *testing.T) {
	for _, operation := range []string{"start", "shutdown-stopped", "shutdown-draining"} {
		for _, mode := range []string{"cancel", "deadline", "live-cancel"} {
			name := operation + "/" + mode
			t.Run(name, func(t *testing.T) {
				pool := newTestPool(t, "http://unused.invalid", func(b *SandboxPoolBuilder) { b.MaxIdle(0) })
				pool.lifecycleState = PoolLifecycleStopped
				if operation == "shutdown-draining" {
					pool.lifecycleState = PoolLifecycleDraining
				}
				originalState := pool.lifecycleState
				done := make(chan struct{})
				pool.shutdownDone = done
				ctx, cancel := context.WithCancel(context.Background())
				want := error(context.Canceled)
				var observed chan struct{}
				if mode == "deadline" {
					cancel()
					ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
					want = context.DeadlineExceeded
				} else if mode == "cancel" {
					cancel()
				} else {
					observed = make(chan struct{})
					ctx = &observedWaitContext{Context: ctx, observed: observed}
				}
				defer cancel()
				result := make(chan error, 1)
				go func() {
					if operation == "start" {
						result <- pool.Start(ctx)
					} else {
						result <- pool.Shutdown(ctx, true)
					}
				}()
				// Always release the simulated primary shutdown and join the
				// waiter, including on the pre-fix failure path.
				returned := false
				defer func() {
					close(done)
					if !returned {
						<-result
					}
					_ = pool.Shutdown(context.Background(), false)
				}()
				if observed != nil {
					select {
					case <-observed:
						cancel()
					case <-time.After(time.Second):
						t.Fatal("waiter never observed its context")
					}
				}
				select {
				case err := <-result:
					returned = true
					if !errors.Is(err, want) {
						t.Fatalf("error = %v, want %v", err, want)
					}
				case <-time.After(time.Second):
					t.Fatal("waiter ignored its completed context")
				}
				pool.mu.Lock()
				unchanged := pool.lifecycleState == originalState && pool.shutdownDone == done
				pool.mu.Unlock()
				if !unchanged {
					t.Fatal("cancelled waiter changed primary shutdown state")
				}
				select {
				case <-done:
					t.Fatal("cancelled waiter closed primary shutdown signal")
				default:
				}
			})
		}
	}
}

func TestPoolShutdownWaitCompletesNormally(t *testing.T) {
	pool := newTestPool(t, "http://unused.invalid", func(b *SandboxPoolBuilder) { b.MaxIdle(0) })
	pool.lifecycleState = PoolLifecycleStopped
	pool.shutdownDone = make(chan struct{})
	close(pool.shutdownDone)
	if err := pool.Shutdown(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if err := pool.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := pool.Shutdown(context.Background(), false); err != nil {
		t.Fatal(err)
	}
}

type delayedDestroyStateStore struct {
	*InMemoryPoolStateStore
	calls atomic.Int32

	call2Entered chan struct{}
	call3Entered chan struct{}
	releaseCall3 chan struct{}
	releaseOnce  sync.Once
	once3        sync.Once
}

func (s *delayedDestroyStateStore) GetDestroyState(_ context.Context, _ string) (PoolDestroyState, error) {
	switch s.calls.Add(1) {
	case 1:
		return PoolDestroyStateActive, nil
	case 2:
		close(s.call2Entered)
		// Hold reconMu so the sibling reconcile goroutine wakes on the 1ms ticker
		// and queues behind reconMu before stopAfterNamespaceDestroyed runs.
		time.Sleep(50 * time.Millisecond)
		return PoolDestroyStateDestroyed, nil
	default:
		s.once3.Do(func() { close(s.call3Entered) })
		<-s.releaseCall3
		return PoolDestroyStateDestroyed, nil
	}
}

func (s *delayedDestroyStateStore) release() {
	s.releaseOnce.Do(func() { close(s.releaseCall3) })
}

func TestPoolStopAfterNamespaceDestroyedWaitsForWorkers(t *testing.T) {
	store := &delayedDestroyStateStore{
		InMemoryPoolStateStore: NewInMemoryPoolStateStore(),
		call2Entered:           make(chan struct{}),
		call3Entered:           make(chan struct{}),
		releaseCall3:           make(chan struct{}),
	}
	defer store.release()

	pool := newTestPool(t, "http://unused.invalid", func(b *SandboxPoolBuilder) {
		b.StateStore(store).MaxIdle(1).ReconcileInterval(time.Millisecond)
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() {
		store.release()
		_ = pool.Shutdown(context.Background(), false)
	})

	select {
	case <-store.call2Entered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first reconcile tick")
	}
	select {
	case <-store.call3Entered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for queued sibling reconcile goroutine")
	}

	shutdownResult := make(chan error, 1)
	go func() {
		shutdownResult <- pool.Shutdown(context.Background(), true)
	}()

	select {
	case err := <-shutdownResult:
		t.Fatalf("Shutdown returned before background reconcile worker exited (err=%v)", err)
	case <-time.After(50 * time.Millisecond):
	}

	store.release()

	select {
	case err := <-shutdownResult:
		if err != nil {
			t.Fatalf("Shutdown failed: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Shutdown did not complete after background worker exited")
	}
}
