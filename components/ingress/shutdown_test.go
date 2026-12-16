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

package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

type serveResult struct {
	err error
	at  time.Time
}

func startServeUntilDone(t *testing.T, handler http.Handler, drainTimeout time.Duration) (string, context.CancelFunc, <-chan serveResult) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan serveResult, 1)
	server := &http.Server{Handler: handler}
	go func() {
		err := serveUntilDone(ctx, server, listener, drainTimeout)
		done <- serveResult{err: err, at: time.Now()}
	}()
	t.Cleanup(cancel)
	return "http://" + listener.Addr().String(), cancel, done
}

func TestServeUntilDoneDrainsInFlightRequestsBeforeReturning(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	url, cancel, done := startServeUntilDone(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "drained")
	}), 5*time.Second)

	type clientResult struct {
		status int
		body   string
		err    error
	}
	got := make(chan clientResult, 1)
	go func() {
		resp, err := http.Get(url)
		if err != nil {
			got <- clientResult{err: err}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		got <- clientResult{status: resp.StatusCode, body: string(body)}
	}()
	<-started

	cancel()
	waitUntilListenerClosed(t, url)
	select {
	case r := <-done:
		t.Fatalf("serveUntilDone returned %v while a request was still in flight", r.err)
	default:
	}

	releasedAt := time.Now()
	close(release)
	r := <-got
	if r.err != nil || r.status != http.StatusOK || r.body != "drained" {
		t.Fatalf("in-flight request = %d %q, err %v; want 200 \"drained\"", r.status, r.body, r.err)
	}
	result := <-done
	if result.err != nil {
		t.Fatalf("serveUntilDone() error = %v, want nil", result.err)
	}
	if result.at.Before(releasedAt) {
		t.Fatal("serveUntilDone returned before the in-flight request finished")
	}
}

// waitUntilListenerClosed polls until a new connection is refused, which
// happens as soon as Shutdown starts.
func waitUntilListenerClosed(t *testing.T, url string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", url[len("http://"):], 200*time.Millisecond)
		if err != nil {
			return
		}
		_ = conn.Close()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("new connections are still accepted after the shutdown signal")
}

func TestServeUntilDoneWaitsForHijackedConnections(t *testing.T) {
	hijacked := make(chan net.Conn, 1)
	release := make(chan struct{})
	url, cancel, done := startServeUntilDone(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		hijacked <- conn
		<-release // a relay such as a WebSocket session runs here
		_ = conn.Close()
	}), 5*time.Second)

	client, err := net.Dial("tcp", url[len("http://"):])
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	if _, err := io.WriteString(client, "GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	<-hijacked

	cancel()
	waitUntilListenerClosed(t, url)
	select {
	case r := <-done:
		t.Fatalf("serveUntilDone returned %v while a hijacked handler was still running", r.err)
	case <-time.After(100 * time.Millisecond):
	}

	releasedAt := time.Now()
	close(release)
	result := <-done
	if result.err != nil {
		t.Fatalf("serveUntilDone() error = %v, want nil", result.err)
	}
	if result.at.Before(releasedAt) {
		t.Fatal("serveUntilDone returned before the hijacked handler finished")
	}
}

func TestServeUntilDoneClosesRequestsThatOutliveTheDrainTimeout(t *testing.T) {
	started := make(chan struct{})
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	url, cancel, done := startServeUntilDone(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-stuck:
		case <-r.Context().Done():
		}
	}), 100*time.Millisecond)

	clientErr := make(chan error, 1)
	go func() {
		resp, err := http.Get(url)
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		clientErr <- err
	}()
	<-started

	cancel()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("serveUntilDone() error = %v, want nil", r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveUntilDone did not return after the drain timeout")
	}
	select {
	case err := <-clientErr:
		if err == nil {
			t.Fatal("request that outlived the drain timeout completed normally; want its connection closed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request that outlived the drain timeout was not closed")
	}
}

func TestServeUntilDoneReturnsServeErrors(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	_ = listener.Close()
	err = serveUntilDone(context.Background(), &http.Server{}, listener, time.Second)
	if err == nil {
		t.Fatal("serveUntilDone() error = nil for a closed listener")
	}
}
