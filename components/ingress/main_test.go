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
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
)

func TestFastSandboxStartupAfterTelemetryFailure(t *testing.T) {
	if os.Getenv("OPENSANDBOX_TEST_MAIN") == "1" {
		os.Args = append([]string{os.Args[0]}, os.Args[3:]...)
		main()
		return
	}

	fastPathListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fastPathServer := grpc.NewServer()
	go func() { _ = fastPathServer.Serve(fastPathListener) }()
	t.Cleanup(fastPathServer.Stop)

	// An occupied HTTP port stops main only after provider initialization succeeds.
	httpListener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = httpListener.Close() })
	_, port, err := net.SplitHostPort(httpListener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(certServer.Close)
	certificate := filepath.Join(t.TempDir(), "otlp-ca.pem")
	if err := os.WriteFile(certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certServer.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENSANDBOX_TEST_MAIN", "1")
	t.Setenv("OTEL_SDK_DISABLED", "false")
	t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "http://127.0.0.1:4318")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE", certificate)

	for _, test := range []struct {
		name, accessMode, wantError string
	}{
		{name: "valid provider", accessMode: "direct-fastlet-proxy", wantError: "Error starting http server:"},
		{name: "invalid provider", accessMode: "invalid", wantError: "Failed to create sandbox provider: unsupported FastPath access mode"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, executable, "-test.run=^TestFastSandboxStartupAfterTelemetryFailure$", "--",
				"--provider-type=fast-sandbox", "--fastpath-endpoint="+fastPathListener.Addr().String(),
				"--fast-sandbox-namespace=test", "--mode=header", "--wake-enabled=false", "--fastpath-auth-enabled=false",
				"--fastpath-access-mode="+test.accessMode, "--port="+port)
			output, err := command.CombinedOutput()
			if ctx.Err() != nil || err == nil {
				t.Fatalf("startup did not reach its expected error: %v\n%s", err, output)
			}
			if !strings.Contains(string(output), "OpenTelemetry metrics disabled (continuing without OTLP): insecure HTTP endpoint cannot use TLS client configuration") {
				t.Fatalf("telemetry initialization did not fail as expected:\n%s", output)
			}
			if !strings.Contains(string(output), test.wantError) {
				t.Fatalf("startup did not reach %q:\n%s", test.wantError, output)
			}
		})
	}
}

func TestNewRedisClient(t *testing.T) {
	for _, test := range []struct {
		name, dsn, address string
		db                 int
		invalid            bool
	}{
		{name: "redis", dsn: "redis://localhost:6379/2", address: "localhost:6379", db: 2},
		{name: "TLS", dsn: "rediss://localhost:6380/0", address: "localhost:6380"},
		{name: "invalid scheme", dsn: "http://localhost:6379", invalid: true},
		{name: "invalid database", dsn: "redis://localhost:6379/not-a-db", invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := newRedisClient(test.dsn)
			if test.invalid {
				if err == nil || client != nil {
					t.Fatalf("newRedisClient() = %v, %v; want nil client and error", client, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			if opts := client.Options(); opts.Addr != test.address || opts.DB != test.db {
				t.Fatalf("Redis options = %+v, want address %s and database %d", opts, test.address, test.db)
			}
		})
	}
}

func TestValidateHTTPConnectionPool(t *testing.T) {
	for _, test := range []struct {
		name            string
		maxIdleConns    int
		maxIdlePerHost  int
		idleTimeout     time.Duration
		wantInvalidFlag string
	}{
		{name: "defaults", maxIdleConns: 1024, maxIdlePerHost: 128, idleTimeout: 90 * time.Second},
		{name: "custom", maxIdleConns: 1000, maxIdlePerHost: 8, idleTimeout: 2 * time.Minute},
		{name: "zero"},
		{name: "negative total", maxIdleConns: -1, wantInvalidFlag: "--http-max-idle-conns"},
		{name: "negative per host", maxIdlePerHost: -1, wantInvalidFlag: "--http-max-idle-conns-per-host"},
		{name: "negative timeout", idleTimeout: -time.Nanosecond, wantInvalidFlag: "--http-idle-conn-timeout"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateHTTPConnectionPool(test.maxIdleConns, test.maxIdlePerHost, test.idleTimeout)
			if test.wantInvalidFlag == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantInvalidFlag) {
				t.Fatalf("validateHTTPConnectionPool() = %v, want error naming %s", err, test.wantInvalidFlag)
			}
		})
	}
}

func TestValidateShutdownTimeout(t *testing.T) {
	for _, test := range []struct {
		name    string
		timeout time.Duration
		valid   bool
	}{
		{name: "default", timeout: 45 * time.Second, valid: true},
		{name: "short positive", timeout: time.Millisecond, valid: true},
		{name: "zero", timeout: 0},
		{name: "negative", timeout: -time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateShutdownTimeout(test.timeout)
			if (err == nil) != test.valid {
				t.Fatalf("validateShutdownTimeout(%v) = %v, valid = %v", test.timeout, err, test.valid)
			}
			if !test.valid && !strings.Contains(err.Error(), "--shutdown-timeout") {
				t.Fatalf("validateShutdownTimeout(%v) = %v, want error naming --shutdown-timeout", test.timeout, err)
			}
		})
	}
}

func TestValidateFastPathRouting(t *testing.T) {
	for _, test := range []struct {
		name, endpoint, namespace, mode, keys string
		valid                                 bool
	}{
		{name: "legacy", mode: "header", valid: true},
		{name: "wildcard without keys", endpoint: "fastpath:9090", namespace: "tenant-a", mode: "header", valid: true},
		{name: "signed header", endpoint: "fastpath:9090", mode: "header", keys: "k=c2VjcmV0", valid: true},
		{name: "signed URI restricted namespace", endpoint: "fastpath:9090", namespace: "tenant-a", mode: "uri", keys: "k=c2VjcmV0", valid: true},
		{name: "missing FastPath", namespace: "tenant-a", mode: "header"},
		{name: "missing credentials and namespace", endpoint: "fastpath:9090", mode: "header"},
		{name: "unsigned URI", endpoint: "fastpath:9090", namespace: "tenant-a", mode: "uri"},
		{name: "blank keys", endpoint: "fastpath:9090", mode: "header", keys: " "},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateFastPathRouting(test.endpoint, test.namespace, test.mode, test.keys)
			if (err == nil) != test.valid {
				t.Fatalf("validateFastPathRouting() = %v, valid = %v", err, test.valid)
			}
		})
	}
}

func pathRecorder(name string, got *string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*got = name + " " + r.Method + " " + r.URL.Path
		w.WriteHeader(http.StatusTeapot)
	})
}

func TestIngressHandlerSendsUncleanPathsToTheProxy(t *testing.T) {
	var got string
	handler := newIngressHandler(pathRecorder("proxy", &got), pathRecorder("readiness", &got))

	for _, target := range []string{
		"/api//v1/items",
		"/sbx/8080/proxy/http://example.com/x",
		"/sbx/8080/a/../b",
		"/sbx/8080/./c",
	} {
		got = ""
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, target, nil))
		if rec.Code != http.StatusTeapot || got != "proxy POST "+target {
			t.Errorf("POST %s: status %d, handled as %q; want it proxied unchanged", target, rec.Code, got)
		}
	}
}

func TestIngressHandlerServesStatusPaths(t *testing.T) {
	var got string
	handler := newIngressHandler(pathRecorder("proxy", &got), pathRecorder("readiness", &got))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status.ok/network-readiness", nil))
	if got != "readiness GET /status.ok/network-readiness" {
		t.Errorf("network readiness handled as %q", got)
	}

	got = ""
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status.ok", nil))
	if rec.Code != http.StatusOK || got != "" {
		t.Errorf("/status.ok: status %d, handled as %q; want the health check", rec.Code, got)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status.ok/other", nil))
	if got != "proxy GET /status.ok/other" {
		t.Errorf("/status.ok/other handled as %q; want it proxied", got)
	}

	// An encoded slash is part of a sandbox path, not a status endpoint.
	got = ""
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status.ok%2Fnetwork-readiness", nil))
	if got != "proxy GET /status.ok/network-readiness" {
		t.Errorf("/status.ok%%2Fnetwork-readiness handled as %q; want it proxied", got)
	}
}

func TestIngressServerServesHTTP1AndH2C(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := newIngressServer("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto+" upgrade="+r.Header.Get("Upgrade"))
	}), true)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	url := "http://" + listener.Addr().String() + "/"

	h2c := &http.Transport{Protocols: new(http.Protocols)}
	h2c.Protocols.SetUnencryptedHTTP2(true)

	upgrade, _ := http.NewRequest(http.MethodGet, url, nil)
	upgrade.Header.Set("Connection", "Upgrade")
	upgrade.Header.Set("Upgrade", "websocket")

	for _, test := range []struct {
		name   string
		client *http.Client
		req    *http.Request
		want   string
	}{
		{name: "http1", client: http.DefaultClient, want: "HTTP/1.1 upgrade="},
		{name: "h2c prior knowledge", client: &http.Client{Transport: h2c}, want: "HTTP/2.0 upgrade="},
		{name: "websocket upgrade stays http1", client: http.DefaultClient, req: upgrade, want: "HTTP/1.1 upgrade=websocket"},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := test.req
			if req == nil {
				req, _ = http.NewRequest(http.MethodGet, url, nil)
			}
			resp, err := test.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if string(body) != test.want {
				t.Fatalf("body = %q, want %q", body, test.want)
			}
		})
	}
}

func TestIngressServerRejectsH2CWhenDisabled(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := newIngressServer("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), false)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	url := "http://" + listener.Addr().String() + "/"

	h2c := &http.Transport{Protocols: new(http.Protocols)}
	h2c.Protocols.SetUnencryptedHTTP2(true)
	if resp, err := (&http.Client{Transport: h2c}).Get(url); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("h2c request got %s; want it rejected while h2c is disabled", resp.Proto)
	}
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("HTTP/1.1 request: %v", err)
	}
	_ = resp.Body.Close()
}

func TestRunIngressServerGracefulShutdownAndHeaderTimeout(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()

	requestEntered := make(chan struct{})
	allowFinish := make(chan struct{})
	server := newIngressServer(addr, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(requestEntered)
		<-allowFinish
		w.WriteHeader(http.StatusNoContent)
	}), false)
	if server.ReadHeaderTimeout <= 0 {
		t.Fatalf("ReadHeaderTimeout = %v, want positive timeout", server.ReadHeaderTimeout)
	}

	sigCtx, stop := context.WithCancel(context.Background())
	defer stop()
	runErr := make(chan error, 1)
	go func() {
		runErr <- runIngressServer(sigCtx, server, 5*time.Second, nil)
	}()

	var resp *http.Response
	reqDone := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for {
			var doErr error
			resp, doErr = http.Get("http://" + addr + "/status.ok")
			if doErr == nil || time.Now().After(deadline) {
				reqDone <- doErr
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	select {
	case <-requestEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight request")
	}

	stop()
	select {
	case err := <-runErr:
		close(allowFinish)
		t.Fatalf("runIngressServer() returned (%v) before in-flight handler finished draining", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(allowFinish)

	if err := <-reqDone; err != nil {
		t.Fatalf("in-flight request failed during graceful shutdown: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusNoContent)
	}
	if err := <-runErr; err != nil {
		t.Fatalf("runIngressServer() = %v, want nil on graceful shutdown", err)
	}
}

func TestRunIngressServerReturnsShutdownDeadlineExceeded(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()

	requestEntered := make(chan struct{})
	releaseHandler := make(chan struct{})
	defer close(releaseHandler)
	server := newIngressServer(addr, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(requestEntered)
		<-releaseHandler
		w.WriteHeader(http.StatusNoContent)
	}), false)

	sigCtx, stop := context.WithCancel(context.Background())
	defer stop()
	runErr := make(chan error, 1)
	go func() {
		runErr <- runIngressServer(sigCtx, server, 30*time.Millisecond, nil)
	}()

	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for {
			resp, doErr := http.Get("http://" + addr + "/slow")
			if doErr == nil {
				_ = resp.Body.Close()
				return
			}
			if time.Now().After(deadline) {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	select {
	case <-requestEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow request")
	}

	stop()
	if err := <-runErr; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("runIngressServer() = %v, want context.DeadlineExceeded", err)
	}
	_ = server.Close()
}

func TestRunIngressServerRunsShutdownHookConcurrentlyWithHTTPDrain(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()

	requestEntered := make(chan struct{})
	allowHTTPFinish := make(chan struct{})
	hookEntered := make(chan struct{})
	allowHookFinish := make(chan struct{})

	server := newIngressServer(addr, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(requestEntered)
		<-allowHTTPFinish
		w.WriteHeader(http.StatusNoContent)
	}), false)

	sigCtx, stop := context.WithCancel(context.Background())
	defer stop()
	runErr := make(chan error, 1)
	go func() {
		runErr <- runIngressServer(sigCtx, server, 5*time.Second, func(ctx context.Context) error {
			close(hookEntered)
			select {
			case <-allowHookFinish:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()

	reqDone := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for {
			resp, doErr := http.Get("http://" + addr + "/slow")
			if doErr == nil {
				_ = resp.Body.Close()
				reqDone <- nil
				return
			}
			if time.Now().After(deadline) {
				reqDone <- doErr
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	select {
	case <-requestEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight HTTP request")
	}

	stop()

	// The shutdown hook must start while the HTTP request is still draining.
	select {
	case <-hookEntered:
	case <-time.After(2 * time.Second):
		close(allowHTTPFinish)
		close(allowHookFinish)
		t.Fatal("shutdown hook did not start concurrently with HTTP drain")
	}

	close(allowHTTPFinish)
	if err := <-reqDone; err != nil {
		close(allowHookFinish)
		t.Fatalf("in-flight HTTP request failed: %v", err)
	}

	// runIngressServer must wait until the shutdown hook also finishes.
	select {
	case err := <-runErr:
		close(allowHookFinish)
		t.Fatalf("runIngressServer() returned (%v) before shutdown hook finished", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(allowHookFinish)
	if err := <-runErr; err != nil {
		t.Fatalf("runIngressServer() = %v, want nil", err)
	}
}

func TestBridgeSignalDuringStartup(t *testing.T) {
	t.Run("cancels background ctx when signal fires during startup", func(t *testing.T) {
		sigCtx, stopSignal := context.WithCancel(context.Background())
		bgCtx, cancelBg := context.WithCancel(context.Background())
		defer cancelBg()

		disarm := bridgeSignalDuringStartup(sigCtx, cancelBg)
		defer disarm()

		stopSignal()
		select {
		case <-bgCtx.Done():
		case <-time.After(time.Second):
			t.Fatal("background ctx was not canceled on startup signal")
		}
	})

	t.Run("preserves background ctx for drain when signal fires after disarm", func(t *testing.T) {
		sigCtx, stopSignal := context.WithCancel(context.Background())
		defer stopSignal()
		bgCtx, cancelBg := context.WithCancel(context.Background())
		defer cancelBg()

		disarm := bridgeSignalDuringStartup(sigCtx, cancelBg)
		disarm()

		stopSignal()
		if bgCtx.Err() != nil {
			t.Fatalf("background ctx canceled after disarm: %v", bgCtx.Err())
		}
	})
}
