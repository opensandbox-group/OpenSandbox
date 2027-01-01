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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func receivePoolDestroyContext(t *testing.T, events <-chan PooledSandboxDestroyContext) PooledSandboxDestroyContext {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(3 * time.Second):
		t.Fatal("destroyer was not called")
		return PooledSandboxDestroyContext{}
	}
}

func TestPoolDestroyerDiscardReasons(t *testing.T) {
	for _, reason := range []PooledSandboxDestroyReason{
		DestroyReasonReconcileExpired, DestroyReasonReconcileExcess,
		DestroyReasonAcquireStale, DestroyReasonAcquireUnhealthy,
		DestroyReasonAcquireRollback, DestroyReasonWarmupRollback,
		DestroyReasonReleaseAllIdle, DestroyReasonPoolDestroy,
	} {
		t.Run(string(reason), func(t *testing.T) {
			ctx := context.Background()
			events := make(chan PooledSandboxDestroyContext, 2)
			execd := newMockExecdServer(t)
			var kills atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodDelete:
					kills.Add(1)
					w.WriteHeader(http.StatusNoContent)
				case strings.Contains(r.URL.Path, "/endpoints/"):
					if reason == DestroyReasonAcquireUnhealthy {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					jsonResponse(w, http.StatusOK, Endpoint{Endpoint: execd.URL})
				case strings.HasSuffix(r.URL.Path, "/renew-expiration"):
					w.WriteHeader(http.StatusBadRequest)
				default:
					jsonResponse(w, http.StatusOK, SandboxInfo{ID: "discarded", Status: SandboxStatus{State: StateRunning}})
				}
			}))
			t.Cleanup(server.Close)
			store := NewInMemoryPoolStateStore()
			callback := func(_ context.Context, event PooledSandboxDestroyContext) error {
				if kills.Load() == 0 {
					t.Error("destroyer ran before remote kill")
				}
				events <- event
				return nil
			}
			pool := newTestPool(t, server.URL, func(b *SandboxPoolBuilder) {
				b.MaxIdle(0).OwnerID("destroy-owner").StateStore(store).SandboxDestroyer(callback)
			})
			pool.lifecycleState = PoolLifecycleRunning
			pool.reconciler = newReconcileState(3)
			if err := store.SetMaxIdle(ctx, "test-pool", 0); err != nil {
				t.Fatal(err)
			}
			if reason == DestroyReasonAcquireStale || reason == DestroyReasonReconcileExpired {
				if err := store.SetIdleEntryTTL(ctx, "test-pool", time.Second); err != nil {
					t.Fatal(err)
				}
			}
			local := &Sandbox{id: "discarded", lifecycle: NewLifecycleClient(server.URL, "")}
			if reason != DestroyReasonWarmupRollback {
				if err := store.PutIdle(ctx, "test-pool", "discarded"); err != nil {
					t.Fatal(err)
				}
			}
			switch reason {
			case DestroyReasonWarmupRollback:
				failure := errors.New("prepare failed")
				pool.config.WarmupSandboxPreparer = func(context.Context, *Sandbox) error { return failure }
				if _, err := pool.finalizeWarmup(ctx, local); !errors.Is(err, failure) {
					t.Fatalf("finalizeWarmup error = %v, want original prepare error", err)
				}
			case DestroyReasonReconcileExpired, DestroyReasonReconcileExcess:
				pool.runReconcileTick(ctx)
			case DestroyReasonAcquireStale, DestroyReasonAcquireUnhealthy, DestroyReasonAcquireRollback:
				policy := AcquirePolicyFailFast
				options := AcquireOptions{Policy: &policy, SkipHealthCheck: true}
				if reason == DestroyReasonAcquireRollback {
					options.SandboxTimeout = time.Hour
				}
				if _, err := pool.Acquire(ctx, options); err == nil {
					t.Fatal("Acquire unexpectedly succeeded")
				}
			case DestroyReasonReleaseAllIdle:
				if count, err := pool.ReleaseAllIdle(ctx); err != nil || count != 1 {
					t.Fatalf("ReleaseAllIdle = %d, %v", count, err)
				}
			case DestroyReasonPoolDestroy:
				manager, err := NewSandboxPoolManagerBuilder().StateStore(store).
					ConnectionConfig(pool.config.ConnectionConfig).OwnerID("destroy-owner").SandboxDestroyer(callback).Build()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := manager.Destroy(ctx, "test-pool", PoolDestroyOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			event := receivePoolDestroyContext(t, events)
			if event.PoolName != "test-pool" || event.OwnerID != "destroy-owner" || event.SandboxID != "discarded" || event.Reason != reason || event.KillOutcome != KillOutcomeKilled {
				t.Fatalf("unexpected destroy context: %+v", event)
			}
			wantLocal := reason == DestroyReasonAcquireRollback || reason == DestroyReasonWarmupRollback
			if (event.Sandbox != nil) != wantLocal {
				t.Errorf("local sandbox = %v, want present=%v", event.Sandbox, wantLocal)
			}
			if reason == DestroyReasonWarmupRollback && event.Sandbox != local {
				t.Error("warmup rollback did not preserve the local handle")
			}
			if kills.Load() != 1 {
				t.Errorf("kill count = %d, want 1", kills.Load())
			}
			select {
			case extra := <-events:
				t.Fatalf("duplicate destroy callback: %+v", extra)
			default:
			}
		})
	}
}

func TestPoolDestroyerCallerAbortDuringIdleConnect(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			server := newMockLifecycleServer(t, newMockExecdServer(t).URL)
			events := make(chan PooledSandboxDestroyContext, 1)
			store := NewInMemoryPoolStateStore()
			seedIdle(t, store, "test-pool", 1)
			ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			defer cancel()
			pool := newTestPool(t, server.URL, func(b *SandboxPoolBuilder) {
				b.StateStore(store).AcquireHealthCheck(func(ctx context.Context, _ *Sandbox) error {
					if want == context.Canceled {
						cancel()
					}
					<-ctx.Done()
					return ctx.Err()
				}).SandboxDestroyer(func(_ context.Context, event PooledSandboxDestroyContext) error {
					events <- event
					return nil
				})
			})
			pool.lifecycleState = PoolLifecycleRunning
			_, err := pool.Acquire(ctx, AcquireOptions{})
			if !errors.Is(err, want) {
				t.Fatalf("Acquire error = %v, want %v", err, want)
			}
			event := receivePoolDestroyContext(t, events)
			if event.Reason != DestroyReasonAcquireRollback || event.KillOutcome != KillOutcomeKilled || event.SandboxID != "sbx-idle-0" {
				t.Fatalf("unexpected discard after caller abort: %+v", event)
			}
		})
	}
}

func TestPoolDestroyerLostLeadershipAfterWarmup(t *testing.T) {
	ctx := context.Background()
	server := newMockLifecycleServer(t, newMockExecdServer(t).URL)
	renewals := 0
	store := &mockLockStore{
		InMemoryPoolStateStore: NewInMemoryPoolStateStore(),
		renewLockFn: func(context.Context, string, string, time.Duration) (bool, error) {
			renewals++
			return renewals == 1, nil // Allow creation, then lose the lock before PutIdle.
		},
	}
	if err := store.SetMaxIdle(ctx, "test-pool", 1); err != nil {
		t.Fatal(err)
	}
	events := make(chan PooledSandboxDestroyContext, 1)
	pool := newTestPool(t, server.URL, func(b *SandboxPoolBuilder) {
		b.StateStore(store).WarmupSkipHealthCheck(true).SandboxDestroyer(func(_ context.Context, event PooledSandboxDestroyContext) error {
			events <- event
			return nil
		})
	})
	pool.reconciler = newReconcileState(3)
	pool.runReconcileTick(ctx)
	event := receivePoolDestroyContext(t, events)
	if event.Reason != DestroyReasonWarmupRollback || event.SandboxID == "" || event.Sandbox != nil || event.KillOutcome != KillOutcomeKilled {
		t.Fatalf("unexpected rollback after leadership loss: %+v", event)
	}
}

func TestPoolDestroyerCreateRollback(t *testing.T) {
	for _, reason := range []PooledSandboxDestroyReason{DestroyReasonWarmupRollback, DestroyReasonAcquireRollback} {
		t.Run(string(reason), func(t *testing.T) {
			var deletes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPost:
					jsonResponse(w, http.StatusCreated, SandboxInfo{ID: "starting"})
				case http.MethodGet:
					jsonResponse(w, http.StatusOK, SandboxInfo{ID: "starting", Status: SandboxStatus{State: StateFailed}})
				case http.MethodDelete:
					deletes.Add(1)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			events := make(chan PooledSandboxDestroyContext, 1)
			pool := newTestPool(t, server.URL, func(b *SandboxPoolBuilder) {
				b.ConnectionConfig(ConnectionConfig{Domain: server.URL, Protocol: "http", DisableMetrics: true}).
					SandboxDestroyer(func(_ context.Context, event PooledSandboxDestroyContext) error {
						events <- event
						return nil
					})
			})
			var err error
			if reason == DestroyReasonWarmupRollback {
				_, err = pool.createOneSandbox(context.Background(), CreateReasonWarmup)
			} else {
				_, err = pool.directCreate(context.Background(), AcquireOptions{}, AcquirePolicyDirectCreate)
			}
			if err == nil || !strings.Contains(err.Error(), "entered terminal state") {
				t.Fatalf("expected original creation failure, got %v", err)
			}
			event := receivePoolDestroyContext(t, events)
			if event.Reason != reason || event.KillOutcome != KillOutcomeNotFound ||
				event.SandboxID != "starting" || event.Sandbox == nil || event.Sandbox.ID() != event.SandboxID {
				t.Fatalf("unexpected create rollback: %+v", event)
			}
			if deletes.Load() != 1 {
				t.Fatalf("got %d deletes, want one from creation", deletes.Load())
			}
		})
	}
}

func TestPoolDestroyerKillOutcomes(t *testing.T) {
	for _, path := range []string{"pool", "manager"} {
		for _, test := range []struct {
			status int
			want   PooledSandboxKillOutcome
		}{
			{http.StatusNoContent, KillOutcomeKilled},
			{http.StatusNotFound, KillOutcomeNotFound},
			{http.StatusBadRequest, KillOutcomeFailed},
		} {
			t.Run(path+"/"+string(test.want), func(t *testing.T) {
				events := make(chan PooledSandboxDestroyContext, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(test.status) }))
				t.Cleanup(server.Close)
				store := NewInMemoryPoolStateStore()
				seedIdle(t, store, "test-pool", 1)
				callback := func(_ context.Context, event PooledSandboxDestroyContext) error { events <- event; return nil }
				if path == "manager" {
					manager, err := NewSandboxPoolManagerBuilder().StateStore(store).
						ConnectionConfig(ConnectionConfig{Domain: server.URL, Protocol: "http"}).SandboxDestroyer(callback).Build()
					if err != nil {
						t.Fatal(err)
					}
					if _, err := manager.Destroy(context.Background(), "test-pool", PoolDestroyOptions{}); err != nil {
						t.Fatal(err)
					}
				} else {
					pool := newTestPool(t, server.URL, func(b *SandboxPoolBuilder) { b.StateStore(store).SandboxDestroyer(callback) })
					if _, err := pool.ReleaseAllIdleParallel(context.Background(), 1); err != nil {
						t.Fatal(err)
					}
				}
				if event := receivePoolDestroyContext(t, events); event.KillOutcome != test.want {
					t.Errorf("kill outcome = %s, want %s", event.KillOutcome, test.want)
				}
			})
		}
	}
}

func TestPoolDestroyerDoesNotRunOnSuccessfulAcquire(t *testing.T) {
	execd := newMockExecdServer(t)
	server := newMockLifecycleServer(t, execd.URL)
	var calls atomic.Int32
	pool := newTestPool(t, server.URL, func(b *SandboxPoolBuilder) {
		b.MaxIdle(0).ReconcileInterval(time.Hour).SandboxDestroyer(func(context.Context, PooledSandboxDestroyContext) error { calls.Add(1); return nil })
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Shutdown(context.Background(), false) }()
	if err := pool.config.StateStore.PutIdle(context.Background(), "test-pool", "claimed"); err != nil {
		t.Fatal(err)
	}
	for _, policy := range []AcquirePolicy{AcquirePolicyFailFast, AcquirePolicyDirectCreate} {
		sandbox, err := pool.Acquire(context.Background(), AcquireOptions{Policy: &policy, SkipHealthCheck: true})
		if err != nil {
			t.Fatal(err)
		}
		_ = sandbox.Close()
	}
	if calls.Load() != 0 {
		t.Fatalf("destroyer called %d times for acquired sandboxes", calls.Load())
	}
}

func TestPoolDestroyerDoesNotBlockDrain(t *testing.T) {
	for _, path := range []string{"pool", "manager"} {
		t.Run(path, func(t *testing.T) {
			killStarted := make(chan struct{})
			allowKill := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(killStarted)
				<-allowKill
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(server.Close)
			callbackStarted := make(chan struct{})
			allowCallback := make(chan struct{})
			callbackDone := make(chan struct{})
			defer func() {
				close(allowCallback)
				select {
				case <-callbackDone:
				case <-time.After(3 * time.Second):
					t.Error("callback did not exit after release")
				}
			}()
			callback := func(context.Context, PooledSandboxDestroyContext) error {
				close(callbackStarted)
				<-allowCallback
				close(callbackDone)
				return nil
			}
			store := NewInMemoryPoolStateStore()
			seedIdle(t, store, "test-pool", 1)
			config := ConnectionConfig{Domain: server.URL, Protocol: "http"}
			finished := make(chan error, 1)
			if path == "manager" {
				manager, err := NewSandboxPoolManagerBuilder().StateStore(store).ConnectionConfig(config).SandboxDestroyer(callback).Build()
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					_, err := manager.Destroy(context.Background(), "test-pool", PoolDestroyOptions{DrainTimeout: durationPtr(time.Second)})
					finished <- err
				}()
			} else {
				pool := newTestPool(t, server.URL, func(b *SandboxPoolBuilder) { b.StateStore(store).SandboxDestroyer(callback) })
				go func() {
					_, err := pool.ReleaseAllIdleParallel(context.Background(), 1)
					finished <- err
				}()
			}
			select {
			case <-killStarted:
			case <-time.After(3 * time.Second):
				close(allowKill)
				t.Fatal("kill did not start")
			}
			select {
			case <-callbackStarted:
				t.Error("destroyer ran before kill completed")
			default:
			}
			close(allowKill)
			select {
			case err := <-finished:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("blocked destroyer stalled drain")
			}
			select {
			case <-callbackStarted:
			case <-time.After(3 * time.Second):
				t.Fatal("destroyer did not start")
			}
		})
	}
}

type destroyerWarningLogger struct {
	noopPoolLogger
	warnings chan string
}

func (l destroyerWarningLogger) Warn(message string, _ ...interface{}) {
	l.warnings <- message
}

func TestPoolDestroyerContainsCallbackFailures(t *testing.T) {
	for _, panicCallback := range []bool{false, true} {
		name := "error"
		if panicCallback {
			name = "panic"
		}
		t.Run(name, func(t *testing.T) {
			server := newKillRecorder(t)
			store := NewInMemoryPoolStateStore()
			seedIdle(t, store, "test-pool", 1)
			logger := destroyerWarningLogger{warnings: make(chan string, 4)}
			pool := newTestPool(t, server.srv.URL, func(b *SandboxPoolBuilder) {
				b.StateStore(store).PoolLogger(logger).SandboxDestroyer(func(context.Context, PooledSandboxDestroyContext) error {
					if panicCallback {
						panic("cleanup panicked")
					}
					return errors.New("cleanup failed")
				})
			})
			if count, err := pool.ReleaseAllIdleParallel(context.Background(), 1); err != nil || count != 1 {
				t.Fatalf("ReleaseAllIdleParallel = %d, %v", count, err)
			}
			select {
			case <-logger.warnings:
			case <-time.After(3 * time.Second):
				t.Fatal("callback failure was not logged")
			}
			if count, err := pool.ReleaseAllIdleParallel(context.Background(), 1); err != nil || count != 0 {
				t.Fatalf("second ReleaseAllIdleParallel = %d, %v", count, err)
			}
		})
	}
}
