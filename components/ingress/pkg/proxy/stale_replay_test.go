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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alibaba/opensandbox/ingress/pkg/routescope"
	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
	"github.com/stretchr/testify/require"
)

// Stale-route replay without wake-on-access (the default): after a resume the
// route generation advances and a replica's cached route is refused by Fastlet
// Proxy before the request reaches the sandbox (#4495).

func newStaleTestProxy(provider sandbox.Provider) *Proxy {
	return NewProxy(provider, ModeHeader, nil, nil,
		&routescope.Verifier{Keys: map[string][]byte{"k": []byte("shared-secret")}})
}

func cachedFsbInfo(backendURL string) *sandbox.EndpointInfo {
	info := fsbInfo(backendURL)
	info.FromCache = true
	return info
}

// refusingBackend answers the first `refusals` requests with a Fastlet Proxy
// refusal and the rest with 200 "recovered"; every body must equal want.
func refusingBackend(t *testing.T, hits *hitCounter, refusals int, status int, code, want string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, want, string(body))
		if hits.add(1) <= refusals {
			w.Header().Set(sandbox.FastSandboxProxyError, code)
			w.WriteHeader(status)
			return
		}
		_, _ = w.Write([]byte("recovered"))
	}))
}

func serveStale(p *Proxy, method, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://ingress/command", strings.NewReader(body))
	request.Header.Set(SandboxIngress, fsbScopeVector)
	response := httptest.NewRecorder()
	p.ServeHTTP(response, request)
	return response
}

func TestProxyReplaysPreForwardRefusalWithoutWaker(t *testing.T) {
	for _, tc := range []struct {
		code   string
		status int
	}{
		{"credential_rejected", http.StatusForbidden},
		{"route_unavailable", http.StatusNotFound},
		{"stale_route", http.StatusConflict},
	} {
		t.Run(tc.code, func(t *testing.T) {
			var hits hitCounter
			backend := refusingBackend(t, &hits, 1, tc.status, tc.code, "hello")
			defer backend.Close()
			provider := &scriptedWakeProvider{responses: []resolveAttempt{{info: cachedFsbInfo(backend.URL)}}}

			response := serveStale(newStaleTestProxy(provider), http.MethodPut, "hello")

			require.Equal(t, http.StatusOK, response.Code)
			require.Equal(t, "recovered", response.Body.String())
			require.Equal(t, 2, hits.load())
			require.Equal(t, 2, provider.calls) // resolved again for the replay
			require.Positive(t, provider.invalids)
		})
	}
}

func TestProxyReplaysStaleRouteOnlyOnce(t *testing.T) {
	var hits hitCounter
	backend := refusingBackend(t, &hits, 2, http.StatusForbidden, "credential_rejected", "hello")
	defer backend.Close()
	provider := &scriptedWakeProvider{responses: []resolveAttempt{{info: cachedFsbInfo(backend.URL)}}}

	response := serveStale(newStaleTestProxy(provider), http.MethodPut, "hello")

	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.Equal(t, "1", response.Header().Get("Retry-After"))
	require.Equal(t, 2, hits.load())
}

func TestProxyFreshRouteRefusalIsNotReplayedWithoutWaker(t *testing.T) {
	var hits hitCounter
	backend := refusingBackend(t, &hits, 1, http.StatusForbidden, "credential_rejected", "hello")
	defer backend.Close()
	provider := &scriptedWakeProvider{responses: []resolveAttempt{{info: fsbInfo(backend.URL)}}}

	response := serveStale(newStaleTestProxy(provider), http.MethodPut, "hello")

	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.Equal(t, 1, hits.load())
}

func TestProxyUpstreamUnavailableIsNotReplayed(t *testing.T) {
	for _, method := range []string{http.MethodPut, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			var hits hitCounter
			backend := refusingBackend(t, &hits, 1, http.StatusBadGateway, "upstream_unavailable", "hello")
			defer backend.Close()
			provider := &scriptedWakeProvider{responses: []resolveAttempt{{info: cachedFsbInfo(backend.URL)}}}

			response := serveStale(newStaleTestProxy(provider), method, "hello")

			require.Equal(t, http.StatusServiceUnavailable, response.Code)
			require.Equal(t, 1, hits.load()) // may have reached the sandbox: never replayed
		})
	}
}

func TestProxyReplaysRefusedPostWithoutWaker(t *testing.T) {
	// The common case after a resume: POST /command through a replica that
	// still holds the pre-pause route.
	for _, method := range []string{http.MethodPost, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			var hits hitCounter
			backend := refusingBackend(t, &hits, 1, http.StatusForbidden, "credential_rejected", `{"command":"echo ok"}`)
			defer backend.Close()
			provider := &scriptedWakeProvider{responses: []resolveAttempt{{info: cachedFsbInfo(backend.URL)}}}

			response := serveStale(newStaleTestProxy(provider), method, `{"command":"echo ok"}`)

			require.Equal(t, http.StatusOK, response.Code)
			require.Equal(t, "recovered", response.Body.String())
			require.Equal(t, 2, hits.load())
		})
	}
}

func TestProxyMarksUnreplayedStaleRouteRefusal(t *testing.T) {
	var hits hitCounter
	backend := refusingBackend(t, &hits, 2, http.StatusForbidden, "credential_rejected", "hello")
	defer backend.Close()
	provider := &scriptedWakeProvider{responses: []resolveAttempt{{info: cachedFsbInfo(backend.URL)}}}

	response := serveStale(newStaleTestProxy(provider), http.MethodPost, "hello")

	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.Equal(t, RouteRefusedPreForward, response.Header().Get(RouteRefusedHeader))
	require.Empty(t, response.Header().Get(sandbox.FastSandboxProxyError))
}

func TestProxyDoesNotMarkUpstreamUnavailable(t *testing.T) {
	var hits hitCounter
	backend := refusingBackend(t, &hits, 1, http.StatusBadGateway, "upstream_unavailable", "hello")
	defer backend.Close()
	provider := &scriptedWakeProvider{responses: []resolveAttempt{{info: cachedFsbInfo(backend.URL)}}}

	response := serveStale(newStaleTestProxy(provider), http.MethodPost, "hello")

	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.Empty(t, response.Header().Get(RouteRefusedHeader))
}

func TestProxyStripsRouteRefusedMarkerFromUpstream(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(RouteRefusedHeader, RouteRefusedPreForward)
		w.Header().Set("Trailer", RouteRefusedHeader)
		_, _ = w.Write([]byte("app"))
		w.Header().Set(RouteRefusedHeader, RouteRefusedPreForward)
	}))
	defer backend.Close()
	provider := &scriptedWakeProvider{responses: []resolveAttempt{{info: cachedFsbInfo(backend.URL)}}}

	response := serveStale(newStaleTestProxy(provider), http.MethodGet, "")

	require.Equal(t, http.StatusOK, response.Code)
	require.Empty(t, response.Header().Get(RouteRefusedHeader))
	require.Empty(t, response.Result().Trailer.Get(RouteRefusedHeader))
}

func TestProxyDoesNotReplayToDifferentSandboxAuthorization(t *testing.T) {
	// The request was authorized against the cached route; a refreshed route
	// for a recreated sandbox or changed secure access must not receive it.
	for _, tc := range []struct {
		name   string
		change func(*sandbox.EndpointInfo)
	}{
		{"recreated sandbox", func(i *sandbox.EndpointInfo) { i.SandboxUID = "uid-new" }},
		{"rotated access token", func(i *sandbox.EndpointInfo) { i.SecureAccessToken = "token-new" }},
		{"access now required", func(i *sandbox.EndpointInfo) { i.SecureAccessRequired = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var oldHits hitCounter
			oldBackend := refusingBackend(t, &oldHits, 1, http.StatusForbidden, "credential_rejected", "hello")
			defer oldBackend.Close()
			var newHits hitCounter
			newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				newHits.add(1)
			}))
			defer newBackend.Close()

			cached := cachedFsbInfo(oldBackend.URL)
			cached.SandboxUID = "uid-old"
			refreshed := fsbInfo(newBackend.URL)
			refreshed.SandboxUID = "uid-old"
			tc.change(refreshed)
			provider := &scriptedWakeProvider{responses: []resolveAttempt{{info: cached}, {info: refreshed}}}

			response := serveStale(newStaleTestProxy(provider), http.MethodPost, "hello")

			require.Equal(t, http.StatusServiceUnavailable, response.Code)
			require.Equal(t, "1", response.Header().Get("Retry-After"))
			require.Equal(t, 1, oldHits.load())
			require.Zero(t, newHits.load())
		})
	}
}

func TestPreConnectDialRetryDoesNotForwardToRecreatedSandbox(t *testing.T) {
	var newHits hitCounter
	newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		newHits.add(1)
	}))
	defer newBackend.Close()

	cached := cachedFsbInfo(closedTCPURL(t))
	cached.SandboxUID = "uid-old"
	refreshed := fsbInfo(newBackend.URL)
	refreshed.SandboxUID = "uid-new"
	provider := &scriptedWakeProvider{responses: []resolveAttempt{{info: cached}, {info: refreshed}}}

	response := serveStale(newStaleTestProxy(provider), http.MethodGet, "")

	require.Equal(t, http.StatusBadGateway, response.Code)
	require.Zero(t, newHits.load())
}
