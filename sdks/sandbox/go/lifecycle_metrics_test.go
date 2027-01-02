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
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReportSandboxCreateMetricPostsEvent(t *testing.T) {
	var got atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/metrics/events" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method %s", r.Method)
		}
		body, _ := io.ReadAll(r.Body)
		var event sandboxCreateMetricsEvent
		if err := json.Unmarshal(body, &event); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if event.EventType != "sandbox.create" || !event.Success {
			t.Fatalf("unexpected event: %+v", event)
		}
		if gotUA := r.Header.Get("User-Agent"); !strings.HasPrefix(gotUA, "OpenSandbox-Go-SDK/") {
			t.Fatalf("unexpected User-Agent: %q", gotUA)
		}
		got.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	cfg := ConnectionConfig{Domain: server.URL, Protocol: "http", APIKey: "k"}
	// Domain already has scheme via server.URL
	cfg.Domain = server.URL
	reportSandboxCreateMetric(cfg, "sbx", "python:3.12", 42, true)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got.Load() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("metrics POST was not received")
}

func TestReportSandboxCreateMetricCarriesClientIPHeader(t *testing.T) {
	withStubbedClientIP(t, "10.9.8.7")

	var gotIP atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIP.Store(r.Header.Get(clientIPHeader))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	cfg := ConnectionConfig{Domain: server.URL, Protocol: "http", APIKey: "k"}
	reportSandboxCreateMetric(cfg, "sbx", "python:3.12", 42, true)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if v, ok := gotIP.Load().(string); ok {
			require.Equal(t, "10.9.8.7", v)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("metrics POST was not received")
}

func TestReportSandboxCreateMetricIgnoresFailure(t *testing.T) {
	cfg := ConnectionConfig{Domain: "http://127.0.0.1:1", Protocol: "http"}
	// Should not panic or block.
	reportSandboxCreateMetric(cfg, "", "img", 1, false)
	time.Sleep(50 * time.Millisecond)
}

func TestReportSandboxCreateMetricDisabledByConfig(t *testing.T) {
	var got atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	cfg := ConnectionConfig{Domain: server.URL, DisableMetrics: true}
	reportSandboxCreateMetric(cfg, "sbx", "img", 1, true)
	time.Sleep(100 * time.Millisecond)
	if got.Load() {
		t.Fatal("expected metrics POST to be skipped when DisableMetrics is set")
	}
}

func TestReportSandboxCreateMetricDisabledByEnv(t *testing.T) {
	t.Setenv("OPENSANDBOX_DISABLE_METRICS", "1")

	var got atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	cfg := ConnectionConfig{Domain: server.URL}
	reportSandboxCreateMetric(cfg, "sbx", "img", 1, true)
	time.Sleep(100 * time.Millisecond)
	if got.Load() {
		t.Fatal("expected metrics POST to be skipped when OPENSANDBOX_DISABLE_METRICS=1")
	}
}

func TestReportSandboxCreateMetricRedirectProtection(t *testing.T) {
	t.Setenv(disableMetricsEnv, "0")
	for _, authHeader := range []string{"", "X-API-Key", "X-Custom-Auth"} {
		for _, customClient := range []bool{false, true} {
			for _, sameOrigin := range []bool{false, true} {
				t.Run(fmt.Sprintf("auth=%s/custom=%t/same=%t", authHeader, customClient, sameOrigin), func(t *testing.T) {
					observed := make(chan http.Header, 2)
					handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						observed <- r.Header.Clone()
						if r.URL.Path == "/hop" {
							http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
							return
						}
						w.WriteHeader(http.StatusNoContent)
					})
					target := httptest.NewServer(handler)
					defer target.Close()
					destination := target.URL + "/hop"
					source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/hop" || r.URL.Path == "/final" {
							handler.ServeHTTP(w, r)
							return
						}
						_, _ = io.Copy(io.Discard, r.Body)
						http.Redirect(w, r, destination, http.StatusTemporaryRedirect)
					}))
					defer source.Close()
					if sameOrigin {
						destination = source.URL + "/hop"
					}
					cfg := ConnectionConfig{Domain: source.URL, APIKey: "tenant", AuthHeader: authHeader,
						Headers: map[string]string{"OpenSandbox-Secure-Access": "endpoint", "X-Custom": "keep"}}
					if customClient {
						cfg.HTTPClient = &http.Client{Timeout: time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
							req.Header.Set(cfg.GetAuthHeader(), "tenant")
							req.Header.Set("OpenSandbox-Secure-Access", "endpoint")
							return nil
						}}
					}
					reportSandboxCreateMetric(cfg, "sbx", "image", 42, true)
					for i := 0; i < 2; i++ {
						select {
						case headers := <-observed:
							require.Equal(t, "keep", headers.Get("X-Custom"))
							for _, name := range []string{cfg.GetAuthHeader(), "OpenSandbox-Secure-Access"} {
								if sameOrigin {
									require.NotEmpty(t, headers.Get(name))
								} else {
									require.Equal(t, "", headers.Get(name))
								}
							}
						case <-time.After(3 * time.Second):
							t.Fatal("redirected metric was not received")
						}
					}
				})
			}
		}
	}
}

func TestCreateSandbox_MetricIncludesPostCreateLatencyAndIsRaceFreeOnHeaders(t *testing.T) {
	t.Setenv(disableMetricsEnv, "0")
	metricEvents := make(chan sandboxCreateMetricsEvent, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes":
			time.Sleep(80 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"sbx-dur","status":{"state":"Running"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sbx-dur":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"sbx-dur","status":{"state":"Running"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sbx-dur/endpoints/44772":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"endpoint":"127.0.0.1:44772"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/metrics/events":
			body, _ := io.ReadAll(r.Body)
			var evt sandboxCreateMetricsEvent
			if err := json.Unmarshal(body, &evt); err == nil {
				metricEvents <- evt
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	headers := map[string]string{"X-Trace": "init"}
	cfg := ConnectionConfig{
		Domain:   server.URL,
		Protocol: "http",
		APIKey:   "test-key",
		Headers:  headers,
	}

	sb, err := CreateSandbox(rCtx(), cfg, SandboxCreateOptions{
		Image:           "ubuntu:22.04",
		SkipHealthCheck: true,
	})
	require.NoError(t, err)
	require.Equal(t, "sbx-dur", sb.ID())

	// Mutate caller map immediately after CreateSandbox returns to verify no race with async metric goroutine.
	for i := 0; i < 50; i++ {
		headers[fmt.Sprintf("X-Mut-%d", i)] = "val"
	}

	select {
	case evt := <-metricEvents:
		if evt.CreateDurationMs < 70 {
			t.Fatalf("expected createDurationMs >= 70ms (including POST /sandboxes latency), got %dms", evt.CreateDurationMs)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("did not receive sandbox.create metric event")
	}
}

func TestReportSandboxCreateMetricCustomTransportClosesConnections(t *testing.T) {
	t.Setenv(disableMetricsEnv, "0")

	var received atomic.Int64
	var opened atomic.Int64
	var openConns atomic.Int64

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/metrics/events" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		received.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			opened.Add(1)
			openConns.Add(1)
		case http.StateClosed, http.StateHijacked:
			openConns.Add(-1)
		}
	}
	server.Start()
	defer server.Close()

	trCfg := DefaultTransportConfig()
	trCfg.IdleConnTimeout = 0
	cfg := ConnectionConfig{
		Domain:    server.URL,
		Protocol:  "http",
		APIKey:    "k",
		Transport: &trCfg,
	}

	const requests = 5
	for i := 0; i < requests; i++ {
		reportSandboxCreateMetric(cfg, fmt.Sprintf("sbx-%d", i), "python:3.12", 10, true)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if received.Load() == requests && opened.Load() >= requests && openConns.Load() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf(
		"expected all %d custom-transport metric connections to close (received=%d, opened=%d, open=%d)",
		requests, received.Load(), opened.Load(), openConns.Load(),
	)
}

func rCtx() context.Context { return context.Background() }
