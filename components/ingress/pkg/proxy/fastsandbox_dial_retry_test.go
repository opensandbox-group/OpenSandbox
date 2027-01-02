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

package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/ingress/pkg/connectivity"
	fastpathv2 "github.com/alibaba/opensandbox/ingress/pkg/fastpath/v2"
	"github.com/alibaba/opensandbox/ingress/pkg/routescope"
	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
	"github.com/alibaba/opensandbox/ingress/pkg/wake"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

type switchingFastPathResolver struct {
	mu       sync.Mutex
	endpoint string
	cred     string
	err      error
	calls    atomic.Int32
	onCall   func()
}

func (r *switchingFastPathResolver) setRoute(endpoint, cred string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.endpoint = endpoint
	r.cred = cred
	r.err = nil
}

func (r *switchingFastPathResolver) setErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

func (r *switchingFastPathResolver) ResolveEndpoint(_ context.Context, _ *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
	r.calls.Add(1)
	r.mu.Lock()
	onCall := r.onCall
	r.mu.Unlock()
	if onCall != nil {
		onCall()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return nil, r.err
	}
	return &fastpathv2.ResolveEndpointResponse{
		ProxyEndpoint:        r.endpoint,
		RequiredHeaders:      map[string]string{sandbox.FastSandboxCredential: r.cred},
		ExpiresAtUnixSeconds: time.Now().Add(time.Minute).Unix(),
	}, nil
}

func closedTCPURL(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	return "http://" + addr
}

func newTestFSBProxy(provider sandbox.Provider, opts ...Option) *Proxy {
	return NewProxy(
		provider,
		ModeHeader,
		nil,
		nil,
		&routescope.Verifier{Keys: map[string][]byte{"k": []byte("shared-secret")}},
		opts...,
	)
}

func warmFastSandboxCache(t *testing.T, provider *sandbox.FastSandboxProvider) {
	t.Helper()
	target := sandbox.EndpointTarget{
		RouteKind: sandbox.RouteKindFastSandbox,
		Namespace: "tenant-a",
		SandboxID: "sandbox-123",
		Port:      sandbox.ExecdPort,
	}
	info, err := provider.ResolveEndpoint(context.Background(), target)
	require.NoError(t, err)
	require.False(t, info.FromCache)
}

func TestFastSandboxPreConnectDialRetryPostWithBody(t *testing.T) {
	deadURL := closedTCPURL(t)
	var hits atomic.Int32
	newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/v1/sandboxes/sandbox-123/ports/44772/command", r.URL.Path)
		require.Equal(t, "cred-new", r.Header.Get(sandbox.FastSandboxCredential))
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, `{"command":"echo ok"}`, string(body))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer newBackend.Close()

	resolver := &switchingFastPathResolver{}
	resolver.setRoute(deadURL+"/v1/sandboxes/sandbox-123/ports/44772", "cred-old")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	warmFastSandboxCache(t, provider)

	// Sandbox migrated to new Fastlet while this replica still holds deadURL in cache.
	resolver.setRoute(newBackend.URL+"/v1/sandboxes/sandbox-123/ports/44772", "cred-new")

	p := newTestFSBProxy(provider)
	req := httptest.NewRequest(http.MethodPost, "http://ingress/command", strings.NewReader(`{"command":"echo ok"}`))
	req.Header.Set(SandboxIngress, fsbScopeVector)
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "ok", rec.Body.String())
	require.Equal(t, int32(1), hits.Load())
	require.Equal(t, int32(2), resolver.calls.Load())
}

func TestFastSandboxPreConnectDialRetryStreamingLargeBody(t *testing.T) {
	deadURL := closedTCPURL(t)
	payload := bytes.Repeat([]byte("a"), 2<<20) // 2 MiB (> wakeReplayBodyMax)
	var hits atomic.Int32
	newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, len(payload), len(body))
		require.True(t, bytes.Equal(payload, body))
		w.WriteHeader(http.StatusOK)
	}))
	defer newBackend.Close()

	resolver := &switchingFastPathResolver{}
	resolver.setRoute(deadURL, "cred-old")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	warmFastSandboxCache(t, provider)
	resolver.setRoute(newBackend.URL, "cred-new")

	ingress := httptest.NewServer(newTestFSBProxy(provider))
	defer ingress.Close()

	// io.NopCloser hides Len() so net/http sends a chunked request (ContentLength == -1).
	req, err := http.NewRequest(http.MethodPost, ingress.URL+"/upload", io.NopCloser(bytes.NewReader(payload)))
	require.NoError(t, err)
	req.Header.Set(SandboxIngress, fsbScopeVector)

	resp, err := ingress.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, int32(1), hits.Load())
}

func TestFastSandboxPreConnectDialRetryDoesNotReplayPostAfterConnect(t *testing.T) {
	var oldHits atomic.Int32
	oldBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oldHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer oldBackend.Close()

	var newHits atomic.Int32
	newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		newHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer newBackend.Close()

	resolver := &switchingFastPathResolver{}
	resolver.setRoute(oldBackend.URL, "cred-old")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	warmFastSandboxCache(t, provider)
	resolver.setRoute(newBackend.URL, "cred-new")

	p := newTestFSBProxy(provider)
	req := httptest.NewRequest(http.MethodPost, "http://ingress/command", strings.NewReader("mutate"))
	req.Header.Set(SandboxIngress, fsbScopeVector)
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Equal(t, int32(1), oldHits.Load())
	require.Equal(t, int32(0), newHits.Load())
}

// A stale-route refusal is answered before the sandbox sees the request, so a
// buffered POST is replayed once on the re-resolved route.
func TestFastSandboxReplaysKnownLengthPostOnStaleRouteResponse(t *testing.T) {
	var oldHits atomic.Int32
	oldBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		oldHits.Add(1)
		w.Header().Set(sandbox.FastSandboxProxyError, "stale_route")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer oldBackend.Close()

	var newHits atomic.Int32
	newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		newHits.Add(1)
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, "mutate", string(body))
		require.Equal(t, "cred-new", r.Header.Get(sandbox.FastSandboxCredential))
		w.WriteHeader(http.StatusOK)
	}))
	defer newBackend.Close()

	resolver := &switchingFastPathResolver{}
	resolver.setRoute(oldBackend.URL, "cred-old")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	warmFastSandboxCache(t, provider)
	resolver.setRoute(newBackend.URL, "cred-new")

	p := newTestFSBProxy(provider)
	req := httptest.NewRequest(http.MethodPost, "http://ingress/command", strings.NewReader("mutate"))
	req.Header.Set(SandboxIngress, fsbScopeVector)
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, int32(1), oldHits.Load())
	require.Equal(t, int32(1), newHits.Load())
}

func TestFastSandboxPreConnectDialRetrySurfacesNotFoundOnReResolve(t *testing.T) {
	deadURL := closedTCPURL(t)
	resolver := &switchingFastPathResolver{}
	resolver.setRoute(deadURL, "cred-old")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	warmFastSandboxCache(t, provider)
	resolver.setErr(status.Error(codes.NotFound, "sandbox deleted"))

	p := newTestFSBProxy(provider)
	req := httptest.NewRequest(http.MethodPost, "http://ingress/command", strings.NewReader("payload"))
	req.Header.Set(SandboxIngress, fsbScopeVector)
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Equal(t, int32(2), resolver.calls.Load())
}

func TestFastSandboxPreConnectDialRetryWebSocketSameAuthorityReturns503WithoutLoop(t *testing.T) {
	deadURL := closedTCPURL(t)
	var dialAttempts atomic.Int32

	resolver := &switchingFastPathResolver{}
	resolver.setRoute(deadURL, "cred-v1")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	warmFastSandboxCache(t, provider)
	resolver.setRoute(deadURL, "cred-v2")

	ingress := httptest.NewServer(newTestFSBProxy(provider, WithConnectObserver(connectivity.ObserverFunc(func(connectivity.Observation) {
		dialAttempts.Add(1)
	}))))
	defer ingress.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(ingress.URL, "http") + "/ws"
	_, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{SandboxIngress: []string{fsbScopeVector}},
	})
	require.Error(t, err)
	require.NotNil(t, resp)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, int32(1), dialAttempts.Load())
	require.Equal(t, int32(2), resolver.calls.Load())
}

func TestFastSandboxPreConnectDialRetryDoesNotLoopOnSameAuthorityWithFreshCredential(t *testing.T) {
	deadURL := closedTCPURL(t)
	var dialAttempts atomic.Int32

	resolver := &switchingFastPathResolver{}
	resolver.setRoute(deadURL, "cred-v1")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	warmFastSandboxCache(t, provider)

	// Re-resolve returns the same dead host with a freshly minted credential.
	resolver.setRoute(deadURL, "cred-v2")

	p := newTestFSBProxy(provider, WithConnectObserver(connectivity.ObserverFunc(func(connectivity.Observation) {
		dialAttempts.Add(1)
	})))
	req := httptest.NewRequest(http.MethodPost, "http://ingress/command", strings.NewReader("payload"))
	req.Header.Set(SandboxIngress, fsbScopeVector)
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Equal(t, int32(1), dialAttempts.Load(), "must not redial the same unreachable authority")
	require.Equal(t, int32(2), resolver.calls.Load())

	// The freshly re-cached dead authority must be evicted so the next caller
	// does not inherit the stale dead route.
	nextInfo, err := provider.ResolveEndpoint(context.Background(), sandbox.EndpointTarget{
		RouteKind: sandbox.RouteKindFastSandbox,
		Namespace: "tenant-a",
		SandboxID: "sandbox-123",
		Port:      sandbox.ExecdPort,
	})
	require.NoError(t, err)
	require.False(t, nextInfo.FromCache)
	require.Equal(t, int32(3), resolver.calls.Load())
}

func TestFastSandboxPreConnectDialRetrySkipsUncachedRoute(t *testing.T) {
	deadURL := closedTCPURL(t)
	var newHits atomic.Int32
	newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		newHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer newBackend.Close()

	resolver := &switchingFastPathResolver{}
	resolver.setRoute(deadURL, "cred-old")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)

	// Do not warm cache; first resolve is fresh (FromCache == false).
	p := newTestFSBProxy(provider)
	req := httptest.NewRequest(http.MethodPost, "http://ingress/command", strings.NewReader("payload"))
	req.Header.Set(SandboxIngress, fsbScopeVector)
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Equal(t, int32(1), resolver.calls.Load())
	require.Equal(t, int32(0), newHits.Load())
}

func TestFastSandboxPreConnectDialRetryWebSocket(t *testing.T) {
	deadURL := closedTCPURL(t)
	newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "cred-new", r.Header.Get(sandbox.FastSandboxCredential))
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		msgType, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		_ = conn.Write(r.Context(), msgType, data)
	}))
	defer newBackend.Close()

	resolver := &switchingFastPathResolver{}
	resolver.setRoute(deadURL, "cred-old")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	warmFastSandboxCache(t, provider)
	resolver.setRoute(newBackend.URL, "cred-new")

	ingress := httptest.NewServer(newTestFSBProxy(provider))
	defer ingress.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(ingress.URL, "http") + "/ws"
	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{SandboxIngress: []string{fsbScopeVector}},
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	defer func() { _ = conn.CloseNow() }()

	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte("ping-after-migration")))
	msgType, got, err := conn.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, websocket.MessageText, msgType)
	require.Equal(t, "ping-after-migration", string(got))
	require.Equal(t, int32(2), resolver.calls.Load())
}

func TestFastSandboxPreConnectDialRetryGRPC(t *testing.T) {
	deadURL := closedTCPURL(t)
	backend := startGRPCBackend(t)

	resolver := &switchingFastPathResolver{}
	resolver.setRoute(deadURL, "cred-old")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	warmFastSandboxCache(t, provider)
	resolver.setRoute("http://127.0.0.1:"+backend.port, "cred-new")

	server := httptest.NewUnstartedServer(newTestFSBProxy(provider))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetHTTP1(true)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()

	client := dialIngress(t, strings.TrimPrefix(server.URL, "http://"))
	resp, err := client.Check(routedContext(t, fsbScopeVector), &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	require.Equal(t, healthpb.HealthCheckResponse_SERVING, resp.GetStatus())
	require.Equal(t, []string{"cred-new"}, backend.lastMetadata().Get(strings.ToLower(sandbox.FastSandboxCredential)))
	require.Equal(t, int32(2), resolver.calls.Load())
}

func TestFastSandboxPreConnectDialRetryConcurrentRequestsCoalesce(t *testing.T) {
	deadURL := closedTCPURL(t)
	var hits atomic.Int32
	newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer newBackend.Close()

	resolver := &switchingFastPathResolver{}
	resolver.setRoute(deadURL, "cred-old")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	warmFastSandboxCache(t, provider)
	resolver.setRoute(newBackend.URL, "cred-new")

	p := newTestFSBProxy(provider)
	const workers = 4
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(id int) {
			defer wg.Done()
			payload := fmt.Sprintf("worker-%d", id)
			req := httptest.NewRequest(http.MethodPost, "http://ingress/command", strings.NewReader(payload))
			req.Header.Set(SandboxIngress, fsbScopeVector)
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, payload, rec.Body.String())
		}(i)
	}
	wg.Wait()

	require.Equal(t, int32(workers), hits.Load())
	// At most 1 warm-up + 1-2 resolves if workers staggered; never unbounded thrashing.
	require.LessOrEqual(t, resolver.calls.Load(), int32(3))
}

func TestFastSandboxPreConnectDialRetryWithWaker(t *testing.T) {
	t.Run("idempotent PUT buffered by wakeReplay still retries on dial failure", func(t *testing.T) {
		deadURL := closedTCPURL(t)
		newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, "put-payload", string(body))
			w.WriteHeader(http.StatusOK)
		}))
		defer newBackend.Close()

		resolver := &switchingFastPathResolver{}
		resolver.setRoute(deadURL, "cred-old")
		provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
		warmFastSandboxCache(t, provider)
		resolver.setRoute(newBackend.URL, "cred-new")

		p := newWakeTestProxy(
			t,
			provider,
			&fakeLifecycle{probes: []sandbox.SandboxProbe{{Phase: sandbox.SandboxPhaseReady}}},
			&recordingActivity{},
			wake.Config{ParkBudget: time.Second, ParkMax: 4, RetryInterval: time.Millisecond},
		)

		req := httptest.NewRequest(http.MethodPut, "http://ingress/files/test", strings.NewReader("put-payload"))
		req.Header.Set(SandboxIngress, fsbScopeVector)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("paused sandbox on deleted fastlet wakes and forwards POST once", func(t *testing.T) {
		deadURL := closedTCPURL(t)
		var hits atomic.Int32
		newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, "post-after-wake", string(body))
			w.WriteHeader(http.StatusOK)
		}))
		defer newBackend.Close()

		resolver := &switchingFastPathResolver{}
		resolver.setRoute(deadURL, "cred-old")
		provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
		warmFastSandboxCache(t, provider)

		// Old fastlet is deleted and sandbox is paused until resumed.
		resolver.setErr(status.Error(codes.Unavailable, "assignment is not ready"))

		lifecycle := &fakeLifecycle{
			probes: []sandbox.SandboxProbe{
				{Phase: sandbox.SandboxPhaseWakeable},
				{Phase: sandbox.SandboxPhaseReady},
			},
		}
		var resumeCalls atomic.Int32
		p := newWakeTestProxy(
			t,
			provider,
			&callbackLifecycle{
				fakeLifecycle: lifecycle,
				onResume: func() {
					resumeCalls.Add(1)
					resolver.setRoute(newBackend.URL, "cred-resumed")
				},
			},
			&recordingActivity{},
			wake.Config{ParkBudget: 2 * time.Second, ParkMax: 4, RetryInterval: time.Millisecond},
		)
		req := httptest.NewRequest(http.MethodPost, "http://ingress/command", strings.NewReader("post-after-wake"))
		req.Header.Set(SandboxIngress, fsbScopeVector)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, int32(1), resumeCalls.Load())
		require.Equal(t, int32(1), hits.Load())
	})

	t.Run("paused sandbox wake timeout after pre-connect dial error emits wake timeout marker", func(t *testing.T) {
		deadURL := closedTCPURL(t)
		resolver := &switchingFastPathResolver{}
		resolver.setRoute(deadURL, "cred-old")
		provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
		warmFastSandboxCache(t, provider)
		resolver.setErr(status.Error(codes.Unavailable, "assignment is not ready"))

		lifecycle := &fakeLifecycle{
			probes: []sandbox.SandboxProbe{{Phase: sandbox.SandboxPhaseWakeable}},
		}
		p := newWakeTestProxy(
			t,
			provider,
			lifecycle,
			&recordingActivity{},
			wake.Config{ParkBudget: 20 * time.Millisecond, ParkMax: 4, RetryInterval: 5 * time.Millisecond},
		)
		req := httptest.NewRequest(http.MethodPost, "http://ingress/command", strings.NewReader("post-timeout"))
		req.Header.Set(SandboxIngress, fsbScopeVector)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.Equal(t, "1", rec.Header().Get("Retry-After"))
		require.Equal(t, WakeMarkerExpired, rec.Header().Get(WakeMarkerHeader))
		require.Contains(t, rec.Body.String(), WakeTimeoutCode)
		require.Contains(t, rec.Body.String(), "sandbox-123")
	})
}

func TestFastSandboxPreConnectDialRetryModeURI(t *testing.T) {
	deadURL := closedTCPURL(t)
	var hits atomic.Int32
	newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/v1/sandboxes/sandbox-123/ports/44772/command", r.URL.Path)
		require.Equal(t, "cred-new", r.Header.Get(sandbox.FastSandboxCredential))
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, `{"command":"uri-ok"}`, string(body))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("uri-ok"))
	}))
	defer newBackend.Close()

	resolver := &switchingFastPathResolver{}
	resolver.setRoute(deadURL+"/v1/sandboxes/sandbox-123/ports/44772", "cred-old")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	warmFastSandboxCache(t, provider)
	resolver.setRoute(newBackend.URL+"/v1/sandboxes/sandbox-123/ports/44772", "cred-new")

	p := NewProxy(
		provider,
		ModeURI,
		nil,
		nil,
		&routescope.Verifier{Keys: map[string][]byte{"k": []byte("shared-secret")}},
	)
	req := httptest.NewRequest(http.MethodPost, "http://ingress/"+fsbScopeVector+"/command", strings.NewReader(`{"command":"uri-ok"}`))
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "uri-ok", rec.Body.String())
	require.Equal(t, int32(1), hits.Load())
	require.Equal(t, int32(2), resolver.calls.Load())
}

// Reproduces the http.Transport race where a bodyless POST triggers a
// speculative dial that fails while acquiring an idle pooled connection
// returned by another request, and the backend then drops that reused
// connection after executing the POST.
func TestFastSandboxPreConnectDialRetryDoesNotReplayBodylessPostAfterPooledConnAndSpeculativeDialError(t *testing.T) {
	holdEntered := make(chan struct{})
	releaseHold := make(chan struct{})
	dial2Started := make(chan struct{})
	releaseDial2 := make(chan struct{})
	dial2Failed := make(chan struct{})

	var oldPostHits atomic.Int32
	oldBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hold" {
			close(holdEntered)
			<-releaseHold
			w.WriteHeader(http.StatusOK)
			return
		}
		oldPostHits.Add(1)
		// Wait until the speculative dial has failed and recorded dialErr on
		// this request's fastPathDialConfig before dropping the reused conn.
		<-dial2Failed
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer oldBackend.Close()

	var newHits atomic.Int32
	newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		newHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer newBackend.Close()

	resolver := &switchingFastPathResolver{}
	resolver.setRoute(oldBackend.URL, "cred-old")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	warmFastSandboxCache(t, provider)

	var dialCount atomic.Int32
	baseDialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 4,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if dialCount.Add(1) == 2 {
				close(dial2Started)
				<-releaseDial2
				return nil, syscall.ECONNREFUSED
			}
			return baseDialer.DialContext(ctx, network, address)
		},
	}
	enableFastPathDialTimeout(transport)
	// Wrap the enabled dialer to signal right after wrapFastPathDialContext has
	// recorded dialErr on fastPathDialConfig.
	wrappedDial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := wrappedDial(ctx, network, address)
		if errors.Is(err, syscall.ECONNREFUSED) {
			close(dial2Failed)
		}
		return conn, err
	}

	p := newTestFSBProxy(provider)
	p.httpTransport = transport

	// 1) Start GET /hold so conn #1 is established and currently busy.
	holdDone := make(chan struct{})
	go func() {
		defer close(holdDone)
		req := httptest.NewRequest(http.MethodGet, "http://ingress/hold", nil)
		req.Header.Set(SandboxIngress, fsbScopeVector)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
	}()
	<-holdEntered

	// Point resolver at newBackend so any erroneous retry would hit newBackend.
	resolver.setRoute(newBackend.URL, "cred-new")

	// 2) Start bodyless POST /mutate: hits stale cached oldBackend, sees no
	//    idle conn yet, and kicks off speculative dial #2.
	postRec := httptest.NewRecorder()
	postDone := make(chan struct{})
	go func() {
		defer close(postDone)
		req := httptest.NewRequest(http.MethodPost, "http://ingress/mutate", http.NoBody)
		req.Header.Set(SandboxIngress, fsbScopeVector)
		p.ServeHTTP(postRec, req)
	}()
	<-dial2Started

	// 3) Finish GET /hold so conn #1 returns to the idle pool and is handed to
	//    POST /mutate, then fail speculative dial #2.
	close(releaseHold)
	<-holdDone
	close(releaseDial2)
	<-postDone

	require.Equal(t, http.StatusBadGateway, postRec.Code)
	require.Equal(t, int32(1), oldPostHits.Load())
	require.Equal(t, int32(0), newHits.Load(), "must not replay bodyless POST that already reached backend on a pooled conn")
}

type closeGuardedBody struct {
	reader *strings.Reader
	closed atomic.Bool
}

func (b *closeGuardedBody) Read(p []byte) (int, error) {
	if b.closed.Load() {
		return 0, http.ErrBodyReadAfterClose
	}
	return b.reader.Read(p)
}

func (b *closeGuardedBody) Close() error {
	b.closed.Store(true)
	return nil
}

func TestFastSandboxPreConnectDialRetryPreservesBodyAcrossClose(t *testing.T) {
	underlying := &closeGuardedBody{reader: strings.NewReader("must-stay-open")}
	tracker := &bodyReadTracker{ReadCloser: underlying}
	require.NoError(t, tracker.Close())
	require.False(t, underlying.closed.Load(), "bodyReadTracker.Close must not close the underlying request body")

	deadURL := closedTCPURL(t)
	var hits atomic.Int32
	newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, "must-stay-open", string(body))
		w.WriteHeader(http.StatusOK)
	}))
	defer newBackend.Close()

	resolver := &switchingFastPathResolver{}
	resolver.setRoute(deadURL, "cred-old")
	provider := sandbox.NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	warmFastSandboxCache(t, provider)
	resolver.setRoute(newBackend.URL, "cred-new")

	p := newTestFSBProxy(provider)
	req := httptest.NewRequest(http.MethodPost, "http://ingress/command", underlying)
	req.ContentLength = int64(len("must-stay-open"))
	req.Header.Set(SandboxIngress, fsbScopeVector)
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, int32(1), hits.Load())
}

type callbackLifecycle struct {
	*fakeLifecycle
	onResume func()
}

func (c *callbackLifecycle) ResumeSandbox(ctx context.Context, target sandbox.EndpointTarget, reason, requestID string) (sandbox.ResumeOutcome, error) {
	outcome, err := c.fakeLifecycle.ResumeSandbox(ctx, target, reason, requestID)
	if err != nil {
		return outcome, err
	}
	if c.onResume != nil {
		c.onResume()
	}
	return outcome, nil
}
