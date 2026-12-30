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

package router

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alibaba/opensandbox/e2b-shim/pkg/adapter"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/native"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/rules"
)

// streamTransport answers GET /stream with a body that stays open until its
// request is canceled, plus linger. Other requests get 204.
type streamTransport struct{ linger time.Duration }

func (s streamTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody, Request: r}
	if r.URL.Path == "/stream" {
		resp.StatusCode, resp.Body = http.StatusOK, &streamBody{ctx: r.Context(), linger: s.linger}
	}
	return resp, nil
}

type streamBody struct {
	ctx    context.Context
	linger time.Duration
}

func (b *streamBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	time.Sleep(b.linger)
	return 0, b.ctx.Err()
}
func (b *streamBody) Close() error { return nil }

// startStream returns a channel that receives how long the stream stayed open.
func startStream(t *testing.T, h *Handler, id string) <-chan time.Duration {
	t.Helper()
	r, started, done := newRequest(t, h, http.MethodGet, "/stream", id, nil), time.Now(), make(chan time.Duration, 1)
	go func() {
		serve(h, r)
		done <- time.Since(started)
	}()
	synctest.Wait()
	return done
}

func requireOpen(t *testing.T, stream <-chan time.Duration) {
	t.Helper()
	synctest.Wait()
	select {
	case d := <-stream:
		t.Fatalf("stream ended after %v", d)
	default:
	}
}

func status(t *testing.T, h *Handler, id string) int {
	t.Helper()
	return serve(h, newRequest(t, h, http.MethodGet, "/files", id, nil)).Code
}

func bubble(t *testing.T, run func(t *testing.T, h *Handler, b *fakeBackend)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		h, b := newFixture(t, "http://envd.test")
		h.transport = streamTransport{}
		run(t, h, b)
		time.Sleep(staleness) // Idle watches must end, or synctest reports a deadlock.
	})
}

func hasAdmission(h *Handler, id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.admissions[id] != nil
}

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *logBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func TestActiveStreamFollowsNativeState(t *testing.T) {
	update := func(change func(*native.Sandbox)) func(*fakeBackend) {
		return func(b *fakeBackend) {
			sbx := b.sandboxes[sandboxID]
			change(&sbx)
			b.sandboxes[sandboxID] = sbx
		}
	}
	state := func(s native.State) func(*fakeBackend) {
		return update(func(sbx *native.Sandbox) { sbx.Status.State = s })
	}
	for _, tt := range []struct {
		name   string
		change func(*fakeBackend)
		want   time.Duration // Zero means that the stream continues.
		status int           // Of a later request.
		reason *denial
	}{
		{"deleted", func(b *fakeBackend) { delete(b.sandboxes, sandboxID) }, staleness / 2, 502, errNotFound},
		{"terminated", state(native.StateTerminated), staleness / 2, 502, errNotFound},
		{"stopping after expiration", update(func(s *native.Sandbox) {
			s.Status.State = native.StateStopping
			s.ExpiresAt = new(time.Now().Add(-time.Second))
		}), staleness / 2, 502, errNotFound},
		{"paused", state(native.StatePaused), staleness / 2, 503, errNotReady},
		{"route changed", func(b *fakeBackend) { b.endpoints[sandboxID] = native.Endpoint{URL: "http://moved.test"} }, staleness / 2, 204, errRouteChanged},
		{"route header changed", func(b *fakeBackend) { b.endpoints[sandboxID].Headers["OpenSandbox-Ingress-To"] = "moved" }, staleness / 2, 204, errRouteChanged},
		{"revision changed", update(func(s *native.Sandbox) {
			s.Metadata = maps.Clone(s.Metadata)
			s.Metadata[rules.MetaKeyRevision] = "other.rev-1"
		}), staleness / 2, 204, errRouteChanged},
		{"replaced", update(func(s *native.Sandbox) { s.CreatedAt = s.CreatedAt.Add(time.Second) }), staleness / 2, 204, errRouteChanged},
		{"backend failure", func(b *fakeBackend) { b.err = errors.New("unavailable") }, staleness, 503, errUnavailable},
		{"backend hangs", func(b *fakeBackend) { b.hook = func(ctx context.Context, _ string) { <-ctx.Done() } }, staleness, 503, errUnavailable},
		{"short backend failure", func(b *fakeBackend) {
			b.err = errors.New("unavailable")
			time.AfterFunc(staleness/2+time.Millisecond, func() { b.set(func(b *fakeBackend) { b.err = nil }) })
		}, 0, 204, nil},
		{"expiration moved before the next read", update(func(s *native.Sandbox) { s.ExpiresAt = new(time.Now().Add(staleness / 4)) }), staleness / 2, 502, errNotFound},
		{"expired", update(func(s *native.Sandbox) { s.ExpiresAt = new(time.Now().Add(5 * staleness / 4)) }), 5 * staleness / 4, 502, errNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
				var logs logBuffer
				h.logger = slog.New(slog.NewTextHandler(&logs, nil))
				stream := startStream(t, h, sandboxID)
				b.set(tt.change)
				time.Sleep(10 * staleness)
				synctest.Wait()
				if tt.want == 0 {
					requireOpen(t, stream)
				} else if got := <-stream; got != tt.want {
					t.Errorf("stream ended after %v, want %v", got, tt.want)
				}
				if tt.reason != nil && !strings.Contains(logs.String(), tt.reason.message) || tt.reason == nil && logs.Len() != 0 {
					t.Errorf("logs = %s", logs.String())
				}
				if got := status(t, h, sandboxID); got != tt.status {
					t.Errorf("new request = %d, want %d", got, tt.status)
				}
				if err := h.Close(t.Context(), sandboxID); err != nil {
					t.Error(err)
				}
			})
		})
	}
}

func TestSlowReadAndNearExpiration(t *testing.T) {
	for _, tt := range []struct {
		name  string
		open  bool          // Admit through Open instead of the first request.
		read  time.Duration // Duration of the first native read.
		left  time.Duration // Remaining sandbox lifetime. Zero keeps the default.
		fails bool          // Later reads fail.
		want  time.Duration // End of the stream after the first read started. Zero means that it continues.
	}{
		{"request, slow read", false, staleness/2 + 100*time.Millisecond, 0, false, 0},
		{"request, very slow read", false, staleness - time.Millisecond, 0, false, 0},
		{"request, slow read, then failures", false, 3 * staleness / 4, 0, true, staleness},
		{"request, near expiration", false, 0, staleness / 8, false, staleness / 8},
		{"open, slow read", true, 3 * staleness / 4, 0, false, 0},
		{"open, then failures", true, 3 * staleness / 8, 0, true, staleness},
		{"open, near expiration", true, 0, staleness / 8, false, staleness / 8},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
				var first sync.Once
				started := time.Now()
				b.set(func(b *fakeBackend) {
					if sbx := b.sandboxes[sandboxID]; tt.left > 0 {
						sbx.ExpiresAt = new(started.Add(tt.left))
						b.sandboxes[sandboxID] = sbx
					}
					b.hook = func(context.Context, string) {
						first.Do(func() {
							time.Sleep(tt.read)
							if tt.fails {
								b.set(func(b *fakeBackend) { b.err = errors.New("unavailable") })
							}
						})
					}
				})
				if tt.open {
					if err := h.Open(t.Context(), record(sandboxID)); err != nil {
						t.Fatal(err)
					}
				}
				offset := time.Since(started)
				stream := startStream(t, h, sandboxID)
				time.Sleep(10 * staleness)
				if tt.want == 0 {
					requireOpen(t, stream)
				} else if got := offset + <-stream; got != tt.want {
					t.Errorf("stream ended after %v, want %v", got, tt.want)
				}
				if err := h.Close(t.Context(), sandboxID); err != nil {
					t.Error(err)
				}
			})
		})
	}
}

// The last read before access ends must still have time to succeed, and the
// router must not flood the native API while it waits for that.
func TestRereadsUntilAccessEnds(t *testing.T) {
	expireIn := func(b *fakeBackend, d time.Duration) {
		sbx := b.sandboxes[sandboxID]
		sbx.ExpiresAt = new(time.Now().Add(d))
		b.sandboxes[sandboxID] = sbx
	}
	const left = staleness / 8
	for _, tt := range []struct {
		name   string
		left   time.Duration // Remaining sandbox lifetime. Zero keeps the default.
		fails  bool          // Reads after the first one fail.
		after  time.Duration // When change happens.
		change func(*fakeBackend)
		want   time.Duration // Zero means that the stream continues.
		reads  int           // Native reads until the stream ends.
	}{
		{"recovery after a retry", 0, true, 3*staleness/4 + time.Millisecond, func(b *fakeBackend) { b.err = nil }, 0, 0},
		{"late recovery", 0, true, staleness - 50*time.Millisecond, func(b *fakeBackend) { b.err = nil }, 0, 0},
		{"no recovery", 0, true, 0, nil, staleness, 7},
		{"renewed", left, false, left / 4, func(b *fakeBackend) { expireIn(b, time.Hour) }, 0, 0},
		{"renewed late", left, false, left - 50*time.Millisecond, func(b *fakeBackend) { expireIn(b, time.Hour) }, 0, 0},
		{"not renewed", left, false, 0, nil, left, 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
				if tt.left > 0 {
					b.set(func(b *fakeBackend) { expireIn(b, tt.left) })
				}
				stream := startStream(t, h, sandboxID)
				if tt.fails {
					b.set(func(b *fakeBackend) { b.err = errors.New("unavailable") })
				}
				if tt.change != nil {
					time.AfterFunc(tt.after, func() { b.set(tt.change) })
				}
				time.Sleep(10 * staleness)
				if tt.want == 0 {
					requireOpen(t, stream)
				} else if got := <-stream; got != tt.want || b.readCount() != tt.reads {
					t.Errorf("stream ended after %v and %d reads, want %v and %d", got, b.readCount(), tt.want, tt.reads)
				}
				if err := h.Close(t.Context(), sandboxID); err != nil {
					t.Error(err)
				}
			})
		})
	}
}

func TestSandboxExpiresDuringRead(t *testing.T) {
	bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
		b.set(func(b *fakeBackend) {
			for id, sbx := range b.sandboxes {
				sbx.ExpiresAt = new(time.Now().Add(staleness / 4))
				b.sandboxes[id] = sbx
			}
			b.hook = func(context.Context, string) { time.Sleep(staleness / 2) }
		})
		requested := make(chan int, 1)
		go func() { requested <- status(t, h, "sbx-2") }()
		if err := h.Open(t.Context(), record(sandboxID)); err == nil {
			t.Error("Open succeeded after the sandbox expired")
		}
		if got := <-requested; got != 502 {
			t.Errorf("status = %d", got)
		}
	})
}

func TestOneWatchServesAllRequestsAndStopsWhenIdle(t *testing.T) {
	bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
		release := make(chan struct{})
		b.hook = func(context.Context, string) { <-release }
		var streams []<-chan time.Duration
		for range 5 {
			streams = append(streams, startStream(t, h, sandboxID))
		}
		if n := b.readCount(); n != 1 {
			t.Fatalf("first requests caused %d native reads", n)
		}
		close(release)
		time.Sleep(10*staleness + time.Millisecond)
		if n := b.readCount(); n != 21 {
			t.Fatalf("5 streams caused %d native reads in %v", n, 10*staleness)
		}
		if err := h.Close(t.Context(), sandboxID); err != nil {
			t.Fatal(err)
		}
		for _, stream := range streams {
			<-stream
		}

		b.set(func(b *fakeBackend) { b.reads = 0 })
		if got := status(t, h, "sbx-2"); got != 204 {
			t.Fatalf("status = %d", got)
		}
		time.Sleep(10 * staleness)
		if n := b.readCount(); n != 1 || hasAdmission(h, "sbx-2") {
			t.Fatalf("idle sandbox caused %d native reads", n)
		}
	})
}

func TestCloseDeniesAccessUntilOpen(t *testing.T) {
	bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
		if h.retention != time.Hour {
			t.Fatalf("retention = %v, want timeout_max_seconds", h.retention)
		}
		h.retention = 10 * staleness
		// No Open: the sandbox was admitted by an earlier process.
		if got := status(t, h, sandboxID); got != 204 {
			t.Fatalf("status before Close = %d", got)
		}
		stream := startStream(t, h, sandboxID)
		other := startStream(t, h, "sbx-2")
		if err := h.Open(t.Context(), record(sandboxID)); err == nil {
			t.Fatal("Open succeeded with an active request")
		}
		requireOpen(t, stream)
		for range 2 {
			if err := h.Close(t.Context(), sandboxID); err != nil {
				t.Fatal(err)
			}
		}
		if got := <-stream; got != 0 {
			t.Errorf("stream ended after %v", got)
		}
		requireOpen(t, other)

		// The native sandbox still runs, for example because its deletion failed.
		time.Sleep(h.retention - time.Second)
		if got := status(t, h, sandboxID); got != 502 {
			t.Fatalf("status after Close = %d", got)
		}
		if err := h.Open(t.Context(), record(sandboxID)); err != nil {
			t.Fatal(err)
		}
		if got := status(t, h, sandboxID); got != 204 {
			t.Fatalf("status after Open = %d", got)
		}
		if err := h.Close(t.Context(), "sbx-2"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(h.retention + time.Second)
		// Native still reports sbx-2 running, so its Close denial must stay.
		if hasAdmission(h, sandboxID) || !hasAdmission(h, "sbx-2") {
			t.Fatal("reopened idle admission was kept or closed live admission was dropped")
		}
		if got := status(t, h, "sbx-2"); got != 502 {
			t.Fatalf("status after retention while running = %d", got)
		}
		b.set(func(b *fakeBackend) { delete(b.sandboxes, "sbx-2") })
		time.Sleep(h.retention + time.Second)
		if hasAdmission(h, "sbx-2") {
			t.Fatal("confirmed deleted admission was kept")
		}
	})
}

func TestCloseWaitsForActiveRequests(t *testing.T) {
	bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
		// The native pause ends the admission after 1 s and the request after 8 s.
		h.transport = streamTransport{linger: 7 * time.Second}
		stream, started := startStream(t, h, sandboxID), time.Now()
		b.set(func(b *fakeBackend) {
			sbx := b.sandboxes[sandboxID]
			sbx.Status.State = native.StatePaused
			b.sandboxes[sandboxID] = sbx
		})
		time.Sleep(staleness)
		if got := status(t, h, sandboxID); got != 503 {
			t.Fatalf("status after pause = %d", got)
		}
		if err := h.Close(t.Context(), sandboxID); !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != staleness+closeTimeout {
			t.Fatalf("Close = %v after %v", err, time.Since(started))
		}
		if got := status(t, h, sandboxID); got != 502 {
			t.Fatalf("status after Close = %d", got)
		}
		if err := h.Open(t.Context(), record(sandboxID)); err == nil {
			t.Fatal("Open succeeded before the request ended")
		}
		if err := h.Close(t.Context(), sandboxID); err != nil || time.Since(started) != 8*time.Second {
			t.Fatalf("second Close = %v after %v", err, time.Since(started))
		}
		<-stream
	})
}

func TestOpenRequiresAMatchingInitializedSandbox(t *testing.T) {
	for name, change := range map[string]func(*adapter.AdmissionRecord){
		"not initialized":  func(r *adapter.AdmissionRecord) { r.Initialized = false },
		"no sandbox":       func(r *adapter.AdmissionRecord) { r.SandboxID = "" },
		"unknown revision": func(r *adapter.AdmissionRecord) { r.TemplateRevision = "base.rev-2" },
		"wrong version":    func(r *adapter.AdmissionRecord) { r.EnvdVersion = "0.7.9" },
		"other revision":   func(r *adapter.AdmissionRecord) { r.TemplateRevision = "other.rev-1" },
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *Handler, _ *fakeBackend) {
				rec := record(sandboxID)
				change(&rec)
				if err := h.Open(t.Context(), rec); err == nil {
					t.Fatal("Open succeeded")
				}
			})
		})
	}
}

// holdReads delays the native replies for sandboxID until the returned channels
// are closed, in order.
func holdReads(t *testing.T, b *fakeBackend, n int) []chan struct{} {
	gates := make([]chan struct{}, n)
	for i := range gates {
		gates[i] = make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-gates[i]:
			default:
				close(gates[i])
			}
		})
	}
	next := 0
	b.set(func(b *fakeBackend) {
		b.hook = func(_ context.Context, id string) {
			b.mu.Lock()
			i := next
			if id == sandboxID {
				next++
			}
			b.mu.Unlock()
			if id == sandboxID && i < n {
				<-gates[i]
			}
		}
	})
	return gates
}

// A change to one sandbox must not cancel a native read for another. See #3661.
func TestOtherSandboxDoesNotInterruptPendingRead(t *testing.T) {
	others := map[string]func(t *testing.T, h *Handler, b *fakeBackend){
		"open": func(t *testing.T, h *Handler, _ *fakeBackend) {
			if err := h.Open(t.Context(), record("sbx-2")); err != nil {
				t.Error(err)
			}
		},
		"close": func(t *testing.T, h *Handler, _ *fakeBackend) {
			if err := h.Close(t.Context(), "sbx-2"); err != nil {
				t.Error(err)
			}
		},
		"native deletion": func(t *testing.T, h *Handler, b *fakeBackend) {
			b.set(func(b *fakeBackend) { delete(b.sandboxes, "sbx-2") })
			if got := status(t, h, "sbx-2"); got != 502 {
				t.Errorf("status = %d", got)
			}
		},
	}
	pending := map[string]func(t *testing.T, h *Handler) bool{
		"open":    func(t *testing.T, h *Handler) bool { return h.Open(t.Context(), record(sandboxID)) == nil },
		"request": func(t *testing.T, h *Handler) bool { return status(t, h, sandboxID) == 204 },
	}
	for otherName, other := range others {
		for name, run := range pending {
			t.Run(otherName+" during "+name, func(t *testing.T) {
				bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
					gate := holdReads(t, b, 1)[0]
					result := make(chan bool, 1)
					go func() { result <- run(t, h) }()
					synctest.Wait()
					other(t, h, b)
					close(gate)
					if !<-result {
						t.Fatal("pending read was interrupted")
					}
				})
			})
		}
	}
}

func TestOutdatedReadCannotRestoreAccess(t *testing.T) {
	for _, closed := range []bool{true, false} {
		t.Run(map[bool]string{true: "close and reopen", false: "newer open"}[closed], func(t *testing.T) {
			bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
				gates := holdReads(t, b, 2)
				open := func() <-chan error {
					done := make(chan error, 1)
					go func() { done <- h.Open(t.Context(), record(sandboxID)) }()
					synctest.Wait()
					return done
				}
				older := open()
				if closed {
					if err := h.Close(t.Context(), sandboxID); err != nil {
						t.Fatal(err)
					}
				}
				newer := open()
				close(gates[0])
				if err := <-older; err == nil {
					t.Error("superseded Open succeeded")
				}
				if got := status(t, h, sandboxID); got != 503 {
					t.Errorf("status during newer Open = %d", got)
				}
				close(gates[1])
				if err := <-newer; err != nil {
					t.Fatal(err)
				}
				if got := status(t, h, sandboxID); got != 204 {
					t.Errorf("status after newer Open = %d", got)
				}
			})
		})
	}
}

func TestPendingOperationsStop(t *testing.T) {
	bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
		gates := holdReads(t, b, 3)
		opened, requested := make(chan error, 1), make(chan int, 1)
		go func() { opened <- h.Open(t.Context(), record(sandboxID)) }()
		synctest.Wait()
		if err := h.Close(t.Context(), sandboxID); err != nil {
			t.Fatal(err)
		}
		close(gates[0])
		if err := <-opened; err == nil || status(t, h, sandboxID) != 502 {
			t.Fatalf("Open after Close = %v", err)
		}

		// A request that waits for a native read ends when access is closed.
		h, b = newFixture(t, "http://envd.test")
		h.transport = streamTransport{}
		gates = holdReads(t, b, 2)
		go func() { requested <- status(t, h, sandboxID) }()
		synctest.Wait()
		if err := h.Close(t.Context(), sandboxID); err != nil {
			t.Fatal(err)
		}
		if got := <-requested; got != 502 {
			t.Fatalf("status = %d", got)
		}
		close(gates[0])
		time.Sleep(staleness)
		if n := b.readCount(); n != 1 {
			t.Fatalf("%d native reads after access was closed", n-1)
		}

		// A client that leaves does not hold the sandbox open.
		h, b = newFixture(t, "http://envd.test")
		gates = holdReads(t, b, 1)
		ctx, cancel := context.WithCancel(t.Context())
		r := newRequest(t, h, http.MethodGet, "/files", sandboxID, nil).WithContext(ctx)
		go func() { requested <- serve(h, r).Code }()
		synctest.Wait()
		cancel()
		if got := <-requested; got != 503 {
			t.Fatalf("status = %d", got)
		}
		close(gates[0])
		time.Sleep(staleness)
		if hasAdmission(h, sandboxID) {
			t.Fatal("abandoned request kept the admission")
		}
	})
}

func TestCloseDenialSurvivesDeleteRetryAndRenewal(t *testing.T) {
	bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
		h.retention = 30 * staleness // 60 s create limit.
		b.set(func(b *fakeBackend) {
			sbx := b.sandboxes[sandboxID]
			// Native renewal can extend the lifetime past timeout_max_seconds.
			sbx.ExpiresAt = new(time.Now().Add(3 * h.retention))
			b.sandboxes[sandboxID] = sbx
		})
		if got := status(t, h, sandboxID); got != 204 {
			t.Fatalf("initial status = %d", got)
		}

		// First Close succeeds, then the native DELETE fails so the sandbox stays live.
		if err := h.Close(t.Context(), sandboxID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(h.retention - 500*time.Millisecond) // 59.5 s.
		// Retry Close right before the first confirmation timer fires, with a 1.1 s
		// native DELETE finishing at 60.6 s.
		if err := h.Close(t.Context(), sandboxID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(680 * time.Millisecond) // 60.18 s: crosses the 60 s timer while still Running.
		if got := status(t, h, sandboxID); got != 502 {
			t.Fatalf("status during delete retry = %d, want 502", got)
		}

		// Transitional Stopping, Failed, ownership loss, and backend errors must
		// also keep the denial so post-Close probes continue to receive 502 rather
		// than 204 or 503.
		for _, step := range []func(*fakeBackend){
			func(b *fakeBackend) {
				sbx := b.sandboxes[sandboxID]
				sbx.Status.State = native.StateStopping
				b.sandboxes[sandboxID] = sbx
			},
			func(b *fakeBackend) {
				sbx := b.sandboxes[sandboxID]
				sbx.Status.State = native.StateFailed
				b.sandboxes[sandboxID] = sbx
			},
			func(b *fakeBackend) {
				sbx := b.sandboxes[sandboxID]
				sbx.Status.State = native.StateRunning
				sbx.Metadata = nil
				b.sandboxes[sandboxID] = sbx
			},
			func(b *fakeBackend) { b.err = errors.New("backend unavailable") },
		} {
			b.set(step)
			time.Sleep(h.retention)
			if !hasAdmission(h, sandboxID) || status(t, h, sandboxID) != 502 {
				t.Fatal("non-terminal or failed confirmation dropped the Close denial")
			}
		}

		b.set(func(b *fakeBackend) {
			b.err = nil
			sbx := b.sandboxes[sandboxID]
			sbx.Status.State = native.StateTerminated
			b.sandboxes[sandboxID] = sbx
		})
		time.Sleep(h.retention + time.Second)
		if hasAdmission(h, sandboxID) {
			t.Fatal("confirmed terminated admission was kept")
		}
		if got := status(t, h, sandboxID); got != 502 {
			t.Fatalf("status after tombstone reclamation = %d, want 502", got)
		}
	})
}

func TestCloseConfirmationWaitsForDrain(t *testing.T) {
	bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
		h.retention = staleness // 2 s, shorter than the 7 s lingering stream.
		h.transport = streamTransport{linger: 7 * time.Second}
		stream := startStream(t, h, sandboxID)
		b.set(func(b *fakeBackend) { delete(b.sandboxes, sandboxID) })

		// Close times out at 5 s while the stream is still draining until 7 s.
		if err := h.Close(t.Context(), sandboxID); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first Close = %v, want DeadlineExceeded", err)
		}
		if !hasAdmission(h, sandboxID) {
			t.Fatal("admission was dropped while an active stream was still draining")
		}
		if err := h.Open(t.Context(), record(sandboxID)); err == nil {
			t.Fatal("Open succeeded while an active stream was still draining")
		}
		<-stream // Drains at 7 s, arming the 2 s confirmation timer.
		if !hasAdmission(h, sandboxID) {
			t.Fatal("admission was dropped before post-drain confirmation")
		}
		time.Sleep(h.retention + time.Millisecond)
		if hasAdmission(h, sandboxID) {
			t.Fatal("confirmed deleted admission was kept after drain")
		}
	})
}

func TestEarlierExpirationCapsLookupAdmissionAndRetries(t *testing.T) {
	t.Run("stalled endpoint lookup", func(t *testing.T) {
		bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
			started := time.Now()
			stream := startStream(t, h, sandboxID)
			b.set(func(b *fakeBackend) {
				sbx := b.sandboxes[sandboxID]
				sbx.ExpiresAt = new(started.Add(5 * staleness / 8)) // 1.25 s.
				b.sandboxes[sandboxID] = sbx
				b.hook = func(ctx context.Context, _ string) { <-ctx.Done() }
			})
			time.Sleep(3*staleness/4 + 50*time.Millisecond) // 1.55 s.
			if got := status(t, h, sandboxID); got != 502 {
				t.Fatalf("GET at 1.55s = %d, want 502", got)
			}
			if got := <-stream; got != 5*staleness/8 {
				t.Fatalf("stream ended after %v, want %v", got, 5*staleness/8)
			}
		})
	})

	t.Run("failed endpoint lookup then failed refreshes", func(t *testing.T) {
		bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
			var logs logBuffer
			h.logger = slog.New(slog.NewTextHandler(&logs, nil))
			started := time.Now()
			stream := startStream(t, h, sandboxID)
			b.set(func(b *fakeBackend) {
				sbx := b.sandboxes[sandboxID]
				sbx.ExpiresAt = new(started.Add(5 * staleness / 8)) // 1.25 s.
				b.sandboxes[sandboxID] = sbx
				b.endpointErr = errors.New("endpoint unavailable")
			})
			// Subsequent GetSandbox retries also fail across the 1.25 s deadline;
			// the shortened deadline from the 1 s read must still govern revocation.
			time.AfterFunc(staleness/2+20*time.Millisecond, func() {
				b.set(func(b *fakeBackend) { b.err = errors.New("control plane unavailable") })
			})
			time.AfterFunc(3*staleness/4, func() {
				b.set(func(b *fakeBackend) { b.err = nil })
			})
			time.Sleep(3*staleness/4 + 50*time.Millisecond) // 1.55 s: endpointErr still set.
			if got := status(t, h, sandboxID); got != 502 {
				t.Fatalf("GET at 1.55s = %d, want 502", got)
			}
			if got := <-stream; got != 5*staleness/8 {
				t.Fatalf("stream ended after %v, want %v", got, 5*staleness/8)
			}
			synctest.Wait()
			if !strings.Contains(logs.String(), errNotFound.message) {
				t.Fatalf("logs = %s, want %q", logs.String(), errNotFound.message)
			}
		})
	})

	t.Run("already expired before endpoint lookup", func(t *testing.T) {
		bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
			started := time.Now()
			stream := startStream(t, h, sandboxID)
			before := b.endpointReadCount()
			b.set(func(b *fakeBackend) {
				sbx := b.sandboxes[sandboxID]
				sbx.ExpiresAt = new(started.Add(staleness/2 - time.Millisecond))
				b.sandboxes[sandboxID] = sbx
				b.hook = func(ctx context.Context, _ string) { <-ctx.Done() }
			})
			time.Sleep(staleness)
			if got := <-stream; got != staleness/2 {
				t.Fatalf("stream ended after %v, want %v", got, staleness/2)
			}
			if got := b.endpointReadCount() - before; got != 0 {
				t.Fatalf("endpoint reads after expiry = %d, want 0", got)
			}
		})
	})

	t.Run("uncooperative endpoint lookup delays neither denial nor revocation", func(t *testing.T) {
		bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
			started := time.Now()
			stream := startStream(t, h, sandboxID)
			b.set(func(b *fakeBackend) {
				sbx := b.sandboxes[sandboxID]
				sbx.ExpiresAt = new(started.Add(5 * staleness / 8)) // 1.25 s.
				b.sandboxes[sandboxID] = sbx
				// Simulate a backend transport that takes until 2.6 s to unwind.
				b.hook = func(context.Context, string) { time.Sleep(4 * staleness / 5) }
			})
			time.Sleep(3*staleness/4 + 50*time.Millisecond) // 1.55 s: lookup still in flight.
			if got := status(t, h, sandboxID); got != 502 {
				t.Fatalf("GET at 1.55s while lookup in flight = %d, want 502", got)
			}
			if got := <-stream; got != 5*staleness/8 {
				t.Fatalf("stream ended after %v, want %v", got, 5*staleness/8)
			}
			time.Sleep(staleness) // Let the lookup return.
		})
	})

	t.Run("late successful lookup cannot extend an expired observation", func(t *testing.T) {
		// The reread starts at staleness/2. A lookup that takes as long again
		// returns exactly at expiry, in either order with the timer, so repeat it.
		for i := range 40 {
			lookup := staleness / 2
			if i == 0 {
				lookup = 2 * staleness
			}
			bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
				b.set(func(b *fakeBackend) { b.lateSuccess = true })
				stream := startStream(t, h, sandboxID)
				b.set(func(b *fakeBackend) {
					b.hook = func(context.Context, string) { time.Sleep(lookup) }
				})
				time.Sleep(staleness)
				synctest.Wait()
				select {
				case got := <-stream:
					if got != staleness {
						t.Errorf("stream ended after %v, want %v", got, staleness)
					}
				default:
					t.Error("stream outlived the expired observation")
					_ = h.Close(t.Context(), sandboxID)
					<-stream
				}
				time.Sleep(2 * staleness) // Let the lookup return.
			})
		}
	})
}

// confirmBackend delays reads of every sandbox except sandboxID and records how
// many reads run at once.
type confirmBackend struct {
	*fakeBackend
	delay time.Duration

	mu                   sync.Mutex
	calls, running, peak int
}

func (b *confirmBackend) GetSandbox(ctx context.Context, id string) (*native.Sandbox, error) {
	b.mu.Lock()
	b.calls++
	b.running++
	b.peak = max(b.peak, b.running)
	b.mu.Unlock()
	if id != sandboxID {
		select {
		case <-ctx.Done():
		case <-time.After(b.delay):
		}
	}
	b.mu.Lock()
	b.running--
	b.mu.Unlock()
	return b.fakeBackend.GetSandbox(ctx, id)
}

func (b *confirmBackend) stats() (calls, peak int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls, b.peak
}

func TestCloseConfirmationsAreBounded(t *testing.T) {
	bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
		const closed = 10 * maxCloseConfirms
		slow := &confirmBackend{fakeBackend: b, delay: time.Second}
		h.native, h.retention = slow, 30*staleness
		// The last sandbox is still live and is reopened while its confirmation is queued.
		for i := range closed {
			if err := h.Close(t.Context(), fmt.Sprintf("gone-%d", i)); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Millisecond)
		if err := h.Close(t.Context(), sandboxID); err != nil {
			t.Fatal(err)
		}

		time.Sleep(h.retention + 500*time.Millisecond) // The first batch is in flight.
		if calls, peak := slow.stats(); calls != maxCloseConfirms || peak != maxCloseConfirms {
			t.Fatalf("calls = %d, peak = %d, want %d for both", calls, peak, maxCloseConfirms)
		}
		// Queued records keep denying access without a native read.
		if got := status(t, h, fmt.Sprintf("gone-%d", closed-1)); got != 502 {
			t.Fatalf("status while queued = %d, want 502", got)
		}
		if err := h.Open(t.Context(), record(sandboxID)); err != nil {
			t.Fatal(err)
		}
		if got := status(t, h, sandboxID); got != 204 {
			t.Fatalf("status after reopening = %d, want 204", got)
		}

		time.Sleep(closed / maxCloseConfirms * time.Second)
		for i := range closed {
			if hasAdmission(h, fmt.Sprintf("gone-%d", i)) {
				t.Fatalf("confirmed deleted admission %d was kept", i)
			}
		}
		// The reopened sandbox was read only by Open, not by its queued confirmation.
		if calls, peak := slow.stats(); calls != closed+1 || peak > maxCloseConfirms+1 {
			t.Fatalf("calls = %d, peak = %d, want %d and at most %d", calls, peak, closed+1, maxCloseConfirms+1)
		}
		if len(h.confirms) != 0 {
			t.Fatalf("confirmation slots in use = %d, want 0", len(h.confirms))
		}
	})
}

type blockingLogHandler struct {
	slog.Handler
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (h *blockingLogHandler) Handle(ctx context.Context, r slog.Record) error {
	h.once.Do(func() { close(h.entered) })
	<-h.release
	return h.Handler.Handle(ctx, r)
}

func TestRevocationDoesNotWaitForLogger(t *testing.T) {
	bubble(t, func(t *testing.T, h *Handler, b *fakeBackend) {
		var logs logBuffer
		entered, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()

		h.logger = slog.New(&blockingLogHandler{
			Handler: slog.NewTextHandler(&logs, nil),
			entered: entered,
			release: release,
		})
		streamA := startStream(t, h, sandboxID)
		streamB := startStream(t, h, "sbx-2")
		defer func() {
			_ = h.Close(t.Context(), "sbx-2")
			<-streamB
		}()
		b.set(func(b *fakeBackend) { delete(b.sandboxes, sandboxID) })

		time.Sleep(staleness / 2)
		<-entered       // watch observed deletion and entered the blocked logger.
		synctest.Wait() // Let streamA observe context cancellation without advancing time.

		select {
		case got := <-streamA:
			if got != staleness/2 {
				t.Fatalf("stream A ended after %v, want %v", got, staleness/2)
			}
		default:
			t.Fatal("stream A remained open while logger was blocked")
		}

		// Close on unrelated sbx-2 with a 200 ms deadline must not block on h.mu.
		closeDone := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			closeDone <- h.Close(ctx, "sbx-2")
		}()
		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close(sbx-2) = %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Close(sbx-2) was blocked by slow logger on sbx-1")
		}
		if got := status(t, h, "sbx-2"); got != 502 {
			t.Fatalf("status(sbx-2) = %d, want 502", got)
		}

		time.Sleep(6 * time.Second)
		unblock()
		synctest.Wait()
		if out := logs.String(); !strings.Contains(out, "sandbox_id=sbx-1") ||
			!strings.Contains(out, errNotFound.message) || !strings.Contains(out, "active_requests=1") {
			t.Fatalf("logs = %s", out)
		}
	})
}
