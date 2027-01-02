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

package realenvd_test

import (
	"crypto/sha256"
	"crypto/tls"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/e2b-shim/internal/fakenative"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/adapter"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/config"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/envdinit"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/native"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/router"
)

var realEnvd = flag.Bool("real-envd", false, "run inside the isolated real-envd test container")

const envdURL = "http://127.0.0.1:49983"

//go:embed envd.sha256
var envdChecksum string

func TestSDKLoop(t *testing.T) {
	if !*realEnvd {
		t.Skip("use tests/real-envd/run.sh")
	}
	startEnvd(t)
	backend := fakenative.New(fakenative.Config{
		APIKey: "test-native-key", BasePath: "/v1",
		DefaultTemplates: []fakenative.TemplateSpec{{ID: "native-base", Ready: true, InitialState: native.StateRunning}},
		// Only the first allocation may reach this one-shot daemon.
		DefaultEndpointBase: "http://127.0.0.1:1",
	})
	backend.SetEndpoint("sbx-1", adapter.EnvdPort, native.Endpoint{URL: envdURL})
	nativeServer := httptest.NewServer(backend.Handler())
	defer nativeServer.Close()

	env := map[string]string{
		"E2B_SHIM_NATIVE_API_URL": nativeServer.URL + "/v1", "E2B_SHIM_ADAPTER_ID": "sdk-loop",
		"E2B_SHIM_HMAC_KEY_VERSION": "v1", "E2B_SHIM_TIMEOUT_MAX_SECONDS": "3600",
		"E2B_SHIM_ADAPTER_API_KEY": "test-adapter-key", "E2B_SHIM_NATIVE_API_KEY": "test-native-key", "E2B_SHIM_HMAC_KEY": "test-hmac-key",
		"E2B_SHIM_TEMPLATES": `[{"template_id":"base","native_template_id":"native-base","revision":"base.rev-1","expected_envd_version":"0.8.0","default_user":"user"}]`,
	}
	cfg, err := config.Load(config.Source{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }})
	if err != nil {
		t.Fatal(err)
	}
	client, err := native.NewClient(native.ClientConfig{BaseURL: cfg.NativeAPIURL, APIKey: cfg.NativeAPIKey})
	if err != nil {
		t.Fatal(err)
	}
	routes, err := router.New(router.Options{Config: cfg, Native: client})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := adapter.New(adapter.Options{
		Config: cfg, Native: client, Initializer: envdinit.New(nil), Admission: routes,
	})
	if err != nil {
		t.Fatal(err)
	}
	control := httptest.NewServer(handler)
	defer control.Close()
	data := httptest.NewServer(routes)
	defer data.Close()

	busyURL, failedTLSURL := retryProbes(t, cfg.CompatPrefix)
	sdk := exec.CommandContext(t.Context(), "python", "-I", "-u", "/fixture/check.py",
		control.URL+cfg.CompatPrefix, data.URL, busyURL, failedTLSURL)
	sdk.Stdout, sdk.Stderr = os.Stdout, os.Stderr
	if err := sdk.Run(); err != nil {
		t.Fatal("SDK loop:", err)
	}
	stats := backend.Stats()
	if stats.Create != 1 || stats.TotalCreated != 1 || stats.Delete != 1 || stats.ActiveSandboxes != 0 {
		t.Fatalf("unexpected native lifecycle: %+v", stats)
	}
	// A dead daemon could otherwise look like successful route revocation.
	if !responds("/metrics", http.StatusUnauthorized) {
		t.Fatal("expected the initialized envd to remain alive after simulated deletion")
	}
}

// Isolate SDK retries from the adapter's Should-Retry: false responses. Neither
// failure may allocate a sandbox or reuse the daemon from the successful create.
func retryProbes(t *testing.T, prefix string) (string, string) {
	var posts, handshakes atomic.Int32
	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != prefix+"/v2/sandboxes" {
			t.Errorf("unexpected retry probe: %s %s", r.Method, r.URL.Path)
		}
		posts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Should-Retry", "true")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code":503,"message":"busy"}`))
	}))
	failedTLS := httptest.NewUnstartedServer(nil)
	failedTLS.Config.ErrorLog = log.New(io.Discard, "", 0) // Expected TLS handshake errors.
	failedTLS.TLS = &tls.Config{
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			handshakes.Add(1)
			return nil, errors.New("simulated connection failure before HTTP")
		},
	}
	failedTLS.StartTLS()
	t.Cleanup(func() {
		busy.Close()
		failedTLS.Close()
		t.Logf("retry probes: create POSTs=%d, TLS handshakes=%d", posts.Load(), handshakes.Load())
		if posts.Load() != 1 || handshakes.Load() != 1 {
			t.Error("expected exactly one attempt per retry probe")
		}
	})
	return busy.URL + prefix, failedTLS.URL + prefix
}

func responds(path string, status int) bool {
	client := http.Client{Timeout: time.Second}
	resp, err := client.Get(envdURL + path)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == status
}

func startEnvd(t *testing.T) {
	t.Helper()
	// envd binds all interfaces and accepts unauthenticated requests until /init.
	if _, err := os.Stat("/.dockerenv"); err != nil {
		t.Fatal("requires a disposable Docker container")
	}
	ifaces, err := net.Interfaces()
	if err != nil || len(ifaces) != 1 || ifaces[0].Flags&net.FlagLoopback == 0 {
		t.Fatal("requires loopback-only networking")
	}
	const binary = "/fixture/envd"
	content, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%x  envd", sha256.Sum256(content)) != strings.TrimSpace(envdChecksum) {
		t.Fatal("unexpected envd digest")
	}
	t.Logf("verified %s", strings.TrimSpace(envdChecksum))
	cmd := exec.Command(binary, "-isnotfc", "-no-cgroups")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		select {
		case err := <-done:
			t.Errorf("envd exited during test: %v", err)
		default:
			_ = cmd.Process.Kill()
			<-done
		}
	})
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		if responds("/health", http.StatusNoContent) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("envd did not become healthy")
}
