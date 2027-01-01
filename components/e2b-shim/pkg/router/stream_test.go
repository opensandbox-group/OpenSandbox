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
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/e2b-shim/internal/fakeenvd"
	"github.com/alibaba/opensandbox/e2b-shim/internal/fakenative"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/adapter"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/envdinit"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/native"
)

const waitLimit = 5 * time.Second

func await(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(waitLimit):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// waitStalled waits until a peer that never reads has blocked the writer.
func waitStalled(t *testing.T, written *atomic.Int64) {
	t.Helper()
	for deadline, last := time.Now().Add(waitLimit), int64(-1); ; {
		time.Sleep(100 * time.Millisecond)
		now := written.Load()
		if now > 0 && now == last {
			return
		}
		if last = now; time.Now().After(deadline) {
			t.Fatal("writer never blocked")
		}
	}
}

// TestCloseInterruptsConnections uses real connections, because a canceled
// request context alone does not unblock reads from or writes to a client.
func TestCloseInterruptsConnections(t *testing.T) {
	for _, h2c := range []bool{false, true} {
		for _, kind := range []string{"download", "client does not read", "upload"} {
			t.Run(map[bool]string{false: "HTTP1 ", true: "h2c "}[h2c]+kind, func(t *testing.T) {
				started, ended := make(chan struct{}), make(chan struct{})
				var written atomic.Int64
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(ended)
					if r.ProtoMajor != 1 {
						t.Errorf("upstream protocol = %s", r.Proto)
					}
					switch kind {
					case "download":
						_, _ = io.WriteString(w, "ready")
						_ = http.NewResponseController(w).Flush()
						close(started)
						<-r.Context().Done()
					case "client does not read":
						close(started)
						for chunk := make([]byte, 64<<10); ; {
							n, err := w.Write(chunk)
							if err != nil {
								return
							}
							written.Add(int64(n))
						}
					case "upload":
						_, _ = io.ReadFull(r.Body, make([]byte, len("ready")))
						close(started)
						_, _ = io.Copy(io.Discard, r.Body)
					}
				}))
				defer upstream.Close()
				h, _ := newFixture(t, upstream.URL)
				front := httptest.NewUnstartedServer(h)
				front.Config.Protocols = new(http.Protocols)
				front.Config.Protocols.SetHTTP1(!h2c)
				front.Config.Protocols.SetUnencryptedHTTP2(h2c)
				front.Start()
				defer front.Close()

				proceed := make(chan struct{})
				var body io.Reader
				if kind == "upload" {
					reader, writer := io.Pipe()
					go func() {
						_, _ = io.WriteString(writer, "ready")
						<-proceed // net/http waits for the body before it reports a lost connection.
						_ = writer.Close()
					}()
					body = reader
				}
				r := newRequest(t, h, http.MethodPost, front.URL+"/stream", sandboxID, body)
				r.RequestURI = ""
				client := &http.Client{Transport: &http.Transport{Protocols: front.Config.Protocols}}
				result := make(chan error, 1)
				go func() {
					resp, err := client.Do(r)
					if err == nil {
						defer func() { _ = resp.Body.Close() }()
						if kind == "client does not read" {
							<-proceed
						}
						_, err = io.Copy(io.Discard, resp.Body)
					}
					result <- err
				}()
				await(t, "stream start", started)
				if kind == "client does not read" {
					waitStalled(t, &written)
				}

				if err := h.Close(t.Context(), sandboxID); err != nil {
					t.Fatal(err)
				}
				await(t, "upstream to end", ended)
				close(proceed)
				select {
				case err := <-result:
					if err == nil {
						t.Fatal("interrupted stream looked complete to the client")
					}
				case <-time.After(waitLimit):
					t.Fatal("client was not interrupted")
				}
			})
		}
	}
}

// deleteGuard fails a native deletion that is sent while requests are active.
type deleteGuard struct {
	native.Lifecycle
	router *Handler
}

func (g *deleteGuard) DeleteSandbox(ctx context.Context, id string) error {
	g.router.mu.Lock()
	a := g.router.admissions[id]
	active := a == nil || a.denied == nil || a.active != 0
	g.router.mu.Unlock()
	if active {
		return errors.New("native deletion before access was revoked")
	}
	return g.Lifecycle.DeleteSandbox(ctx, id)
}

// TestLifecycleWithAdapter runs the merged adapter, native client and envd
// initializer with the router against local servers.
func TestLifecycleWithAdapter(t *testing.T) {
	backend := fakenative.New(fakenative.Config{
		APIKey: "test-native-key", BasePath: "/v1",
		DefaultTemplates: []fakenative.TemplateSpec{{ID: "native-base", Ready: true, InitialState: native.StateRunning}},
	})
	nativeServer := httptest.NewServer(backend.Handler())
	defer nativeServer.Close()
	streaming := make(chan struct{})
	envd := http.NewServeMux()
	envd.Handle("/", fakeenvd.New(fakeenvd.Config{}))
	envd.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).Flush()
		close(streaming)
		<-r.Context().Done()
	})
	envdServer := httptest.NewServer(envd)
	defer envdServer.Close()
	backend.SetEndpoint(sandboxID, adapter.EnvdPort, native.Endpoint{URL: strings.TrimPrefix(envdServer.URL, "http://")})

	cfg := testConfig(t, map[string]string{"E2B_SHIM_NATIVE_API_URL": nativeServer.URL + "/v1"})
	client, err := native.NewClient(native.ClientConfig{BaseURL: cfg.NativeAPIURL, APIKey: cfg.NativeAPIKey})
	if err != nil {
		t.Fatal(err)
	}
	h, err := New(Options{Config: cfg, Native: client})
	if err != nil {
		t.Fatal(err)
	}
	control, err := adapter.New(adapter.Options{
		Config: cfg, Native: &deleteGuard{client, h}, Initializer: envdinit.New(nil), Admission: h,
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, cfg.CompatPrefix+path, strings.NewReader(body))
		r.Header.Set("X-API-KEY", "test-adapter-key")
		w := httptest.NewRecorder()
		control.ServeHTTP(w, r)
		return w
	}
	data := func(target string) *http.Request {
		return newRequest(t, h, http.MethodGet, target, sandboxID, nil)
	}

	requireStatus(t, serve(h, data("/metrics")), 502) // Not created yet.
	w := call(http.MethodPost, "/v2/sandboxes", `{"templateID":"base"}`)
	requireStatus(t, w, 201)
	var created struct{ SandboxID, EnvdAccessToken string }
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.SandboxID != sandboxID || created.EnvdAccessToken != data("/").Header.Get("X-Access-Token") {
		t.Fatalf("created = %+v", created)
	}
	requireStatus(t, serve(h, data("/metrics")), 200)

	done := make(chan struct{})
	r := data("/stream")
	go func() {
		defer close(done)
		serve(h, r)
	}()
	await(t, "stream start", streaming)
	requireStatus(t, call(http.MethodDelete, "/sandboxes/"+sandboxID, ""), 204)
	await(t, "stream end", done)
	requireStatus(t, serve(h, data("/metrics")), 502)
	if stats := backend.Stats(); stats.Create != 1 || stats.Delete != 1 || stats.ActiveSandboxes != 0 {
		t.Fatalf("native = %+v", stats)
	}
}
