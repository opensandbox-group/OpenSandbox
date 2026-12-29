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

package events

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestValidateWebhookURL(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantPort int
		wantErr  bool
	}{
		{name: "http default port", input: "http://example.com/hook", wantPort: 80},
		{name: "https default port", input: "https://example.com/hook", wantPort: 443},
		{name: "explicit port", input: "https://example.com:8443/hook", wantPort: 8443},
		{name: "ipv4 literal", input: "http://127.0.0.1:9090/events", wantPort: 9090},
		{name: "ipv6 literal", input: "http://[::1]:9090/events", wantPort: 9090},
		{name: "rejects crlf", input: "http://example.com/hook\r\nX-Injected: 1", wantErr: true},
		{name: "rejects ftp scheme", input: "ftp://example.com/hook", wantErr: true},
		{name: "rejects missing host", input: "http:///hook", wantErr: true},
		{name: "rejects userinfo", input: "https://user:pass@example.com/hook", wantErr: true},
		{name: "rejects fragment", input: "https://example.com/hook#frag", wantErr: true},
		{name: "rejects port zero", input: "http://example.com:0/hook", wantErr: true},
		{name: "rejects port overflow", input: "http://example.com:65536/hook", wantErr: true},
		{name: "rejects non-numeric port", input: "http://example.com:abc/hook", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, port, err := ValidateWebhookURL(tc.input)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, u)
			require.Equal(t, tc.wantPort, port)
		})
	}
}

func TestNewControlledWebhookSubscriberUsesCustomDialerAndRefusesRedirects(t *testing.T) {
	_, err := NewControlledWebhookSubscriber("http://user:pass@example.com/hook", nil)
	require.Error(t, err)

	var redirectedHits atomic.Int32
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectedHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectTarget.Close()

	var hookHits atomic.Int32
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hookHits.Add(1)
		w.Header().Set("Location", redirectTarget.URL)
		w.WriteHeader(http.StatusFound)
	}))
	defer hookSrv.Close()

	// Point HTTP_PROXY at an unreachable address to confirm the controlled transport bypasses env proxies.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	var dialed atomic.Int32
	sub, err := NewControlledWebhookSubscriber(hookSrv.URL+"/blocked", func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed.Add(1)
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, addr)
	})
	require.NoError(t, err)
	sub.maxRetries = 0
	sub.backoff = time.Millisecond

	sub.HandleBlocked(context.Background(), BlockedEvent{
		Hostname:  "denied.example.com.",
		Timestamp: time.Now(),
		SandboxID: "sb-1",
	})

	require.Equal(t, int32(1), dialed.Load())
	require.Equal(t, int32(1), hookHits.Load())
	require.Equal(t, int32(0), redirectedHits.Load(), "redirect must not be followed")
}

func TestWebhookSubscriberRetriesAndRespectsNonRetriableStatus(t *testing.T) {
	var attempts5xx atomic.Int32
	srv5xx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts5xx.Add(1) < 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv5xx.Close()

	sub := NewWebhookSubscriber(srv5xx.URL)
	require.NotNil(t, sub)
	sub.maxRetries = 2
	sub.backoff = time.Millisecond
	sub.HandleBlocked(context.Background(), BlockedEvent{Hostname: "retry.example.com.", Timestamp: time.Now()})
	require.Equal(t, int32(2), attempts5xx.Load())

	var attempts4xx atomic.Int32
	srv4xx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts4xx.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv4xx.Close()

	sub4xx := NewWebhookSubscriber(srv4xx.URL)
	sub4xx.maxRetries = 3
	sub4xx.backoff = time.Millisecond
	sub4xx.redactErrors = true
	sub4xx.HandleBlocked(context.Background(), BlockedEvent{Hostname: "bad.example.com.", Timestamp: time.Now()})
	require.Equal(t, int32(1), attempts4xx.Load(), "4xx responses must not be retried")
	require.Nil(t, NewWebhookSubscriber(""))
}

func TestBroadcasterShutdownDrainsAndRespectsTimeout(t *testing.T) {
	b := NewBroadcaster(context.Background(), BroadcasterConfig{QueueSize: 4})
	sub := &captureSubscriber{recv: make(chan BlockedEvent, 4)}
	b.AddSubscriber(sub)
	b.AddSubscriber(nil)

	b.Publish(BlockedEvent{Hostname: "one.example.com.", Timestamp: time.Now()})
	b.Publish(BlockedEvent{Hostname: "two.example.com.", Timestamp: time.Now()})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, b.Shutdown(ctx))
	require.Len(t, sub.recv, 2)

	// Calling Shutdown or Publish after sealing must be safe and a no-op.
	require.NoError(t, b.Shutdown(ctx))
	b.Publish(BlockedEvent{Hostname: "ignored.example.com.", Timestamp: time.Now()})
	b.AddSubscriber(sub)
	require.Len(t, sub.recv, 2)

	// Blocked subscriber causes Shutdown to return the context deadline error.
	b2 := NewBroadcaster(context.Background(), BroadcasterConfig{QueueSize: 1})
	slow := &blockingSubscriber{
		entered: make(chan struct{}, 1),
		block:   make(chan struct{}),
		recv:    make(chan BlockedEvent, 1),
	}
	b2.AddSubscriber(slow)
	b2.Publish(BlockedEvent{Hostname: "slow.example.com.", Timestamp: time.Now()})
	<-slow.entered

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer shortCancel()
	err := b2.Shutdown(shortCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	close(slow.block)
}
