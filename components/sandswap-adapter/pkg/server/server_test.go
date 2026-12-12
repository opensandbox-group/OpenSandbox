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

package server_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/auth"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/commandlog"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/config"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/sandswap"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/server"
)

const sandboxID = "ssw-sandfs-8e4f2a91"

// fakeGateway emulates the slice of the Sandswap agent API the adapter uses:
// sync/background execute, exec status/kill and the file API over an
// in-memory tree whose keys are "<sandfs>|<path>".
type fakeGateway struct {
	mu       sync.Mutex
	files    map[string][]byte
	dirs     map[string]bool
	statuses map[string]string
	seq      int
	// lastSyncTimeout is the timeout (seconds) of the last sync execute.
	lastSyncTimeout int
	// lastLease is the lease_duration (seconds) of the last background start.
	lastLease int
	// failExec makes /agent/execute answer a non-retryable 503.
	failExec bool
	// listTextFallback makes list_dir answer the {"ok":true,"entries":"<text>"} shape.
	listTextFallback bool
	// backgroundDelay is how long a background exec takes before its rc lands.
	backgroundDelay time.Duration
	// backgroundHang never writes rc (lease/timeout scenarios).
	backgroundHang bool
}

func newFakeGateway() *fakeGateway {
	return &fakeGateway{files: map[string][]byte{}, dirs: map[string]bool{"sandfs-8e4f2a91|": true}, statuses: map[string]string{}}
}

func (f *fakeGateway) key(sandfsID, rel string) string {
	return sandfsID + "|" + strings.Trim(rel, "/")
}

func (f *fakeGateway) shouldFailExec() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failExec
}

func (f *fakeGateway) handler(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Sandswap-Api-Key") != "test-key" {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	sandfsID, _ := body["sandfs_id"].(string)
	if f.shouldFailExec() && r.URL.Path == "/agent/execute" {
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"error":"node temporarily unreachable","error_code":"NODE_UNAVAILABLE","retryable":false,"retry_after_ms":500}`))
		return
	}
	switch r.URL.Path {
	case "/agent/execute":
		code, _ := body["code"].(string)
		if bg, _ := body["background"].(bool); bg {
			f.mu.Lock()
			f.seq++
			if v, ok := body["lease_duration"].(float64); ok {
				f.lastLease = int(v)
			}
			execID := fmt.Sprintf("bg-%d", f.seq)
			f.statuses[execID] = "running"
			f.mu.Unlock()
			dir := between(code, "D='", "'")
			go func() {
				if !f.backgroundHang {
					time.Sleep(f.backgroundDelay)
					f.mu.Lock()
					f.dirs[f.key(sandfsID, dir)] = true
					f.files[f.key(sandfsID, dir+"/stdout")] = []byte("bg-out\n")
					f.files[f.key(sandfsID, dir+"/stderr")] = []byte("bg-err\n")
					f.files[f.key(sandfsID, dir+"/rc")] = []byte("0")
					f.statuses[execID] = "done"
					f.mu.Unlock()
				}
			}()
			_, _ = w.Write([]byte(`{"exec_id":"` + execID + `","status":"running"}`))
			return
		}
		if v, ok := body["timeout"].(float64); ok {
			f.lastSyncTimeout = int(v)
		}
		switch {
		case strings.Contains(code, "EXIT3"):
			_, _ = w.Write([]byte(`{"stdout":"","stderr":"","exit_code":3,"status":"done"}`))
		case strings.Contains(code, "CHMOD"):
			_, _ = w.Write([]byte(`{"stdout":"","stderr":"","exit_code":0,"status":"done"}`))
		default:
			// Sandswap's own three-layer breakdown, as observed on a real gateway.
			if strings.Contains(code, "WARM") {
				w.Header().Set("X-Sandbox-Lease", "hit")
			}
			_, _ = w.Write([]byte(`{"stdout":"sync-out\n","stderr":"sync-err\n","exit_code":0,"status":"done",` +
				`"exec_duration_ns":11707920,"sandlot_duration_ns":12525511,"gateway_duration_ns":13153023}`))
		}
	case "/agent/exec/status", "/agent/exec/kill":
		execID, _ := body["exec_id"].(string)
		f.mu.Lock()
		defer f.mu.Unlock()
		status := f.statuses[execID]
		if status == "" {
			status = "not_found"
		}
		if r.URL.Path == "/agent/exec/kill" && status == "running" {
			status = "killed"
			f.statuses[execID] = "killed"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": status})
	case "/agent/file":
		f.file(w, sandfsID, body)
	default:
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}
}

func (f *fakeGateway) file(w http.ResponseWriter, sandfsID string, body map[string]any) {
	action, _ := body["action"].(string)
	rel, _ := body["path"].(string)
	key := f.key(sandfsID, rel)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch action {
	case "read":
		data, ok := f.files[key]
		if !ok {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"file_read: open ` + rel + `"}`))
			return
		}
		// Like Sandswap: the offset is a seek, so a read at or past EOF is empty.
		offset := 0
		if v, ok := body["offset"].(float64); ok && v > 0 {
			offset = int(v)
		}
		if offset >= len(data) {
			data = nil
		} else if v, ok := body["length"].(float64); ok && v > 0 && offset+int(v) < len(data) {
			data = data[offset : offset+int(v)]
		} else {
			data = data[offset:]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": string(data), "is_text": true, "size": len(data)})
	case "write":
		raw, _ := base64.StdEncoding.DecodeString(body["data_base64"].(string))
		if append_, _ := body["append"].(bool); append_ {
			f.files[key] = append(f.files[key], raw...)
		} else {
			f.files[key] = raw
		}
		// Writing a file materializes its parent directories, like a real fs.
		for dir := filepath.Dir(strings.Trim(rel, "/")); dir != "." && dir != "/"; dir = filepath.Dir(dir) {
			f.dirs[f.key(sandfsID, dir)] = true
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	case "stat":
		data, ok := f.files[key]
		kind, mode := "file", 0o100644
		if !ok {
			if !f.dirs[key] {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"file_stat: stat ` + rel + `: No such file or directory (os error 2)"}`))
				return
			}
			kind, mode = "dir", 0o40755
		}
		// The warden's entry object with the timing added as siblings, like
		// the real gateway does.
		_, _ = w.Write([]byte(`{"name":"` + filepath.Base(rel) + `","path":"` + rel + `","file_type":"` + kind +
			`","size":` + fmt.Sprint(len(data)) + `,"mode":` + fmt.Sprint(mode) + `,"modified_time":"2026-11-28T08:16:22Z",` +
			`"exec_duration_ns":300000,"sandlot_duration_ns":400000,"gateway_duration_ns":500000}`))
	case "list_dir":
		// Immediate children: a file, or a directory synthesized from deeper file paths.
		entries := []map[string]any{}
		prefix := strings.Trim(rel, "./")
		if prefix != "" {
			prefix += "/"
		}
		seen := map[string]bool{}
		for k, data := range f.files {
			rest := strings.TrimPrefix(k, sandfsID+"|")
			if !strings.HasPrefix(rest, prefix) {
				continue
			}
			child := strings.TrimPrefix(rest, prefix)
			name, _, deeper := strings.Cut(child, "/")
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			kind, mode, size := "file", 0o100644, len(data)
			if deeper {
				kind, mode, size = "dir", 0o40755, 4096
			}
			entries = append(entries, map[string]any{"name": name, "path": prefix + name,
				"file_type": kind, "size": size, "mode": mode, "modified_time": "2026-11-28T08:16:22Z"})
		}
		for k := range f.dirs {
			rest := strings.TrimPrefix(k, sandfsID+"|")
			if !strings.HasPrefix(rest, prefix) || rest == prefix {
				continue
			}
			child := strings.TrimPrefix(rest, prefix)
			name, _, deeper := strings.Cut(child, "/")
			if name == "" || deeper || seen[name] {
				continue
			}
			seen[name] = true
			entries = append(entries, map[string]any{"name": name, "path": prefix + name,
				"file_type": "dir", "size": 4096, "mode": 0o40755, "modified_time": "2026-11-28T08:16:22Z"})
		}
		if f.listTextFallback { // f.file already holds f.mu
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "entries": "listing unavailable: backend error"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": entries, "exec_duration_ns": 300000,
			"sandlot_duration_ns": 400000, "gateway_duration_ns": 500000})
	case "mkdir":
		f.dirs[key] = true
		_, _ = w.Write([]byte(`{"ok":true}`))
	case "remove":
		if _, ok := f.files[key]; !ok {
			if !f.dirs[key] {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"file_remove: path does not exist: ` + rel + `"}`))
				return
			}
			delete(f.dirs, key)
		}
		delete(f.files, key)
		if recursive, _ := body["recursive"].(bool); recursive {
			for k := range f.files {
				if strings.HasPrefix(k, key+"/") {
					delete(f.files, k)
				}
			}
			for k := range f.dirs {
				if strings.HasPrefix(k, key+"/") {
					delete(f.dirs, k)
				}
			}
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	case "rename":
		dst := f.key(sandfsID, body["new_path"].(string))
		data, ok := f.files[key]
		if !ok {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"file_rename: no such file"}`))
			return
		}
		delete(f.files, key)
		f.files[dst] = data
		_, _ = w.Write([]byte(`{"ok":true}`))
	default:
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":"unknown action"}`))
	}
}

func between(s, start, end string) string {
	i := strings.Index(s, start)
	if i < 0 {
		return ""
	}
	rest := s[i+len(start):]
	j := strings.Index(rest, end)
	if j < 0 {
		return ""
	}
	return rest[:j]
}

type harness struct {
	gateway *fakeGateway
	base    string
	token   string
}

func newHarness(t *testing.T, configure func(*config.Config)) *harness {
	t.Helper()
	gateway := newFakeGateway()
	backend := httptest.NewServer(http.HandlerFunc(gateway.handler))
	t.Cleanup(backend.Close)

	client, err := sandswap.New(backend.URL, "test-key", "", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	master := []byte("unit-test-master-key-unit-test-master!")
	ring := filepath.Join(t.TempDir(), "keys.json")
	_ = os.WriteFile(ring, []byte(fmt.Sprintf(`{"active":"k1","keys":{"k1":"%s"}}`,
		base64.StdEncoding.EncodeToString(master))), 0o600)
	verifier, err := auth.NewVerifier(ring)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		ListenAddr: "127.0.0.1:0", AgentAPIURL: backend.URL, SyncExecCapSeconds: 180, ExecMarginSeconds: 10,
		MaxBackgroundLeaseSeconds: 3600,
		PollInterval:              20 * time.Millisecond, LogBufferBytes: 1 << 20, MaxUploadBytes: 64 << 20, Retention: time.Hour,
	}
	if configure != nil {
		configure(cfg)
	}
	front := httptest.NewServer(server.New(&server.Options{Config: cfg, Client: client, Verifier: verifier,
		Store: commandlog.NewStore(cfg.LogBufferBytes), Log: logger.MustNew(logger.Config{Level: "error"})}).Handler())
	t.Cleanup(front.Close)

	mac := hmac.New(sha256.New, master)
	mac.Write([]byte(sandboxID))
	return &harness{gateway: gateway, base: front.URL + "/sandboxes/" + sandboxID,
		token: base64.RawURLEncoding.EncodeToString(mac.Sum(nil))}
}

func (h *harness) do(t *testing.T, method, path, body string, headers map[string]string) (int, string, http.Header) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, h.base+path, reader)
	req.Header.Set("X-EXECD-ACCESS-TOKEN", h.token)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw), resp.Header
}

// events parses the adapter's SSE frames into (type, json) pairs.
func events(stream string) []map[string]any {
	var out []map[string]any
	for _, frame := range strings.Split(stream, "\n\n") {
		frame = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(frame), "data:"))
		if frame == "" {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(frame), &ev) == nil {
			out = append(out, ev)
		}
	}
	return out
}

func types(evs []map[string]any) []string {
	var out []string
	for _, ev := range evs {
		if ev["type"] == "ping" {
			continue
		}
		out = append(out, ev["type"].(string))
	}
	return out
}

func TestHealthProbesAndTokenEnforcement(t *testing.T) {
	h := newHarness(t, nil)
	if code, body, _ := h.do(t, "GET", "/ready", "", nil); code != 200 || !strings.Contains(body, `"initialized":true`) {
		t.Fatalf("ready: %d %s", code, body)
	}
	if code, _, _ := h.do(t, "POST", "/command", `{"command":"true"}`, map[string]string{"X-EXECD-ACCESS-TOKEN": "wrong"}); code != 401 {
		t.Fatalf("a wrong token must be rejected, got %d", code)
	}
	if code, body, _ := h.do(t, "GET", "/files/info?path=/workspace/x", "", map[string]string{"X-EXECD-ACCESS-TOKEN": ""}); code != 401 || !strings.Contains(body, "UNAUTHORIZED") {
		t.Fatalf("a missing token must be rejected, got %d %s", code, body)
	}
	resp, err := http.Get(h.base + "/ping")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("ping: %v %v", err, resp)
	}
	resp.Body.Close()
	// The policy port answers 501 even without a token: SDK create flows hit it.
	if code, _, _ := h.do(t, "GET", "/policy", "", map[string]string{"X-EXECD-ACCESS-TOKEN": ""}); code != 501 {
		t.Fatalf("policy: %d", code)
	}
}

func TestSyncCommandStreamsOutputAndTerminalEvent(t *testing.T) {
	h := newHarness(t, nil)
	code, stream, _ := h.do(t, "POST", "/command", `{"command":"echo hi","envs":{"A":"1"},"cwd":"/workspace","timeout":10000}`, nil)
	if code != 200 {
		t.Fatalf("code %d: %s", code, stream)
	}
	evs := events(stream)
	if got := types(evs); strings.Join(got, ",") != "init,stdout,stderr,execution_complete" {
		t.Fatalf("events: %v\n%s", got, stream)
	}
	if evs[1]["text"] != "sync-out\n" || evs[2]["text"] != "sync-err\n" || evs[3]["exit_code"] != float64(0) {
		t.Fatalf("payloads: %v", evs)
	}
	cmdID := evs[0]["text"].(string)
	_, statusBody, _ := h.do(t, "GET", "/command/status/"+cmdID, "", nil)
	var st map[string]any
	_ = json.Unmarshal([]byte(statusBody), &st)
	if st["running"] != false || st["exit_code"] != float64(0) {
		t.Fatalf("status: %s", statusBody)
	}
	_, logs, headers := h.do(t, "GET", "/command/"+cmdID+"/logs", "", nil)
	if logs != "sync-out\nsync-err\n" || headers.Get("EXECD-COMMANDS-TAIL-CURSOR") != fmt.Sprint(len(logs)) {
		t.Fatalf("logs %q cursor %q", logs, headers.Get("EXECD-COMMANDS-TAIL-CURSOR"))
	}
}

// The SDK's default run() carries no timeout; that must stay on the fast sync
// path (bounded by Sandswap's ceiling) instead of paying a polling round trip.
func TestUntimedForegroundCommandUsesSyncPath(t *testing.T) {
	h := newHarness(t, nil)
	_, stream, _ := h.do(t, "POST", "/command", `{"command":"echo hi"}`, nil)
	cmdID := events(stream)[0]["text"].(string)
	_, _, headers := h.do(t, "GET", "/command/status/"+cmdID, "", nil)
	if timing := headers.Get("X-Sandswap-Timing"); !strings.Contains(timing, "strategy=sync") {
		t.Fatalf("untimed foreground must be sync, got %s", timing)
	}
	h.gateway.mu.Lock()
	lastTimeout := h.gateway.lastSyncTimeout
	h.gateway.mu.Unlock()
	if lastTimeout != 180 { // the configured sync ceiling, not Sandswap's 30 s default
		t.Fatalf("untimed sync exec must request the ceiling, got %d s", lastTimeout)
	}
	_, stream, _ = h.do(t, "POST", "/command", `{"command":"echo bg","background":true}`, nil)
	cmdID = events(stream)[0]["text"].(string)
	_, _, headers = h.do(t, "GET", "/command/status/"+cmdID, "", nil)
	if timing := headers.Get("X-Sandswap-Timing"); !strings.Contains(timing, "strategy=redirect") {
		t.Fatalf("background must be redirect, got %s", timing)
	}
}

// The background lease cap follows the gateway's configuration: a command
// without a timeout runs with it, a longer timeout is refused.
func TestConfiguredLeaseCapIsEnforced(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.MaxBackgroundLeaseSeconds = 5 })
	_, stream, _ := h.do(t, "POST", "/command", `{"command":"echo hi","background":true}`, nil)
	events(stream)
	h.gateway.mu.Lock()
	lease := h.gateway.lastLease
	h.gateway.mu.Unlock()
	if lease != 5 {
		t.Fatalf("an untimed background command must run with the configured cap, got %d s", lease)
	}
	code, body, _ := h.do(t, "POST", "/command", `{"command":"sleep 1","background":true,"timeout":10000}`, nil)
	if code != http.StatusBadRequest || !strings.Contains(body, "lease cap") {
		t.Fatalf("a timeout beyond the configured cap must be refused, got %d %s", code, body)
	}
}

// Sandswap already reports where a command's time went; the adapter must
// surface that breakdown instead of leaving operators to guess.
func TestTimingBreakdownIsExposed(t *testing.T) {
	h := newHarness(t, nil)
	_, stream, _ := h.do(t, "POST", "/command", `{"command":"echo WARM","timeout":10000}`, nil)
	cmdID := events(stream)[0]["text"].(string)
	_, _, headers := h.do(t, "GET", "/command/status/"+cmdID, "", nil)
	timing := headers.Get("X-Sandswap-Timing")
	for _, want := range []string{"strategy=sync", "lease=hit", "exec_ms=11.7", "sandlot_ms=12.5", "gateway_ms=13.2", "adapter_ms=", "total_ms="} {
		if !strings.Contains(timing, want) {
			t.Errorf("timing header misses %q: %s", want, timing)
		}
	}
	_, _, headers = h.do(t, "GET", "/command/"+cmdID+"/logs", "", nil)
	if headers.Get("X-Sandswap-Timing") == "" {
		t.Error("log reads must carry the timing header too")
	}
	_, stream, _ = h.do(t, "POST", "/command", `{"command":"echo COLD","timeout":10000}`, nil)
	cmdID = events(stream)[0]["text"].(string)
	_, _, headers = h.do(t, "GET", "/command/status/"+cmdID, "", nil)
	if timing := headers.Get("X-Sandswap-Timing"); !strings.Contains(timing, "lease=miss") {
		t.Errorf("a cold mount must read lease=miss: %s", timing)
	}
}

func TestSyncCommandNonZeroExitIsAnErrorEvent(t *testing.T) {
	h := newHarness(t, nil)
	_, stream, _ := h.do(t, "POST", "/command", `{"command":"EXIT3","timeout":10000}`, nil)
	evs := events(stream)
	if got := types(evs); strings.Join(got, ",") != "init,error" {
		t.Fatalf("events: %v", got)
	}
	errObj := evs[1]["error"].(map[string]any)
	if errObj["ename"] != "CommandExecError" || errObj["exit_code"] != float64(3) {
		t.Fatalf("error: %v", errObj)
	}
}

func TestBackgroundCommandLifecycle(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.SyncExecCapSeconds = 1 })
	h.gateway.backgroundDelay = 150 * time.Millisecond
	code, stream, _ := h.do(t, "POST", "/command", `{"command":"echo bg","background":true,"timeout":30000}`, nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	evs := events(stream)
	if got := types(evs); strings.Join(got, ",") != "init,execution_complete" {
		t.Fatalf("background start must ack with init+complete, got %v", got)
	}
	if _, has := evs[1]["exit_code"]; has {
		t.Fatal("the startup ack must not carry an exit code")
	}
	cmdID := evs[0]["text"].(string)
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, status, _ := h.do(t, "GET", "/command/status/"+cmdID, "", nil)
		if strings.Contains(status, `"running":false`) || time.Now().After(deadline) {
			if !strings.Contains(status, `"exit_code":0`) {
				t.Fatalf("status: %s", status)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, logs, _ := h.do(t, "GET", "/command/"+cmdID+"/logs", "", nil)
	if logs != "bg-out\nbg-err\n" {
		t.Fatalf("logs: %q", logs)
	}
	// The parked output is removed once collected.
	h.gateway.mu.Lock()
	left := 0
	for k := range h.gateway.files {
		if strings.Contains(k, ".opensandbox-data") {
			left++
		}
	}
	h.gateway.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d parked files left behind", left)
	}
}

func TestFileRedirectedForegroundTimeout(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.SyncExecCapSeconds = 1 })
	h.gateway.backgroundHang = true
	start := time.Now()
	_, stream, _ := h.do(t, "POST", "/command", `{"command":"sleep 100","timeout":1200}`, nil)
	if time.Since(start) > 4*time.Second {
		t.Fatal("timeout must be enforced promptly")
	}
	evs := events(stream)
	errObj := evs[len(evs)-1]["error"].(map[string]any)
	if evs[len(evs)-1]["type"] != "error" || errObj["ename"] != "CommandTimeout" {
		t.Fatalf("events: %v", evs)
	}
}

func TestInterruptMarksCommandAndKillsExec(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.SyncExecCapSeconds = 1 })
	h.gateway.backgroundHang = true
	_, stream, _ := h.do(t, "POST", "/command", `{"command":"sleep 100","background":true,"timeout":60000}`, nil)
	cmdID := events(stream)[0]["text"].(string)
	time.Sleep(60 * time.Millisecond)
	if code, _, _ := h.do(t, "DELETE", "/command?id="+cmdID, "", nil); code != 200 {
		t.Fatalf("interrupt: %d", code)
	}
	_, status, _ := h.do(t, "GET", "/command/status/"+cmdID, "", nil)
	if !strings.Contains(status, `"running":false`) || !strings.Contains(status, "command interrupted") {
		t.Fatalf("status: %s", status)
	}
	h.gateway.mu.Lock()
	killed := false
	for _, st := range h.gateway.statuses {
		killed = killed || st == "killed"
	}
	h.gateway.mu.Unlock()
	if !killed {
		t.Fatal("the Sandswap exec must be killed on interrupt")
	}
	if code, _, _ := h.do(t, "DELETE", "/command?id=cmd-unknown", "", nil); code != 404 {
		t.Fatalf("unknown command: %d", code)
	}
}

func TestFilesRoundTrip(t *testing.T) {
	h := newHarness(t, nil)
	if code, body, _ := h.do(t, "POST", "/files/upload", multipart("metadata", `{"path":"/workspace/dir/blob.bin","mode":644}`, "file", []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}), map[string]string{"Content-Type": "multipart/form-data; boundary=b"}); code != 200 {
		t.Fatalf("upload: %d %s", code, body)
	}
	if code, body, headers := h.do(t, "GET", "/files/download?path=/workspace/dir/blob.bin", "", nil); code != 200 || !bytes.Equal([]byte(body), []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}) || headers.Get("Content-Length") != "10" {
		t.Fatalf("download: %d %q %v", code, body, headers)
	}
	if code, body, headers := h.do(t, "GET", "/files/download?path=/workspace/dir/blob.bin", "", map[string]string{"Range": "bytes=2-4"}); code != 206 || body != "\x02\x03\x04" || headers.Get("Content-Range") != "bytes 2-4/10" {
		t.Fatalf("range: %d %q %v", code, body, headers)
	}
	if code, body, _ := h.do(t, "GET", "/files/info?path=/workspace/dir/blob.bin", "", nil); code != 200 || !strings.Contains(body, `"mode":644`) || !strings.Contains(body, `"type":"file"`) {
		t.Fatalf("info: %d %s", code, body)
	}
	if code, body, _ := h.do(t, "GET", "/directories/list?path=/workspace&depth=1", "", nil); code != 200 || !strings.Contains(body, `"/workspace/dir"`) {
		t.Fatalf("list: %d %s", code, body)
	}
	if code, _, _ := h.do(t, "POST", "/files/mv", `[{"src":"/workspace/dir/blob.bin","dest":"/workspace/dir/moved.bin"}]`, nil); code != 200 {
		t.Fatal("mv failed")
	}
	if code, body, _ := h.do(t, "GET", "/files/info?path=/workspace/dir/moved.bin", "", nil); code != 200 {
		t.Fatalf("moved file missing: %s", body)
	}
	if code, _, _ := h.do(t, "POST", "/files/permissions", `{"/workspace/dir/moved.bin":{"mode":600}}`, nil); code != 200 {
		t.Fatal("chmod failed")
	}
	if code, body, _ := h.do(t, "POST", "/files/permissions", `{"/workspace/dir/moved.bin":{"owner":"alice","mode":600}}`, nil); code != 501 {
		t.Fatalf("owner change must be 501: %d %s", code, body)
	}
	if code, body, _ := h.do(t, "GET", "/files/info?path=/etc/passwd", "", nil); code != 400 {
		t.Fatalf("outside workspace must be 400: %d %s", code, body)
	}
	if code, body, _ := h.do(t, "GET", "/files/info?path=/workspace/missing", "", nil); code != 404 || !strings.Contains(body, "FILE_NOT_FOUND") {
		t.Fatalf("missing file: %d %s", code, body)
	}
	if code, _, _ := h.do(t, "DELETE", "/directories?path=/workspace/dir", "", nil); code != 200 {
		t.Fatal("rmdir failed")
	}
	if code, _, _ := h.do(t, "GET", "/files/info?path=/workspace/dir/moved.bin", "", nil); code != 404 {
		t.Fatal("directory removal must remove its files")
	}
}

func multipart(name1, value1, name2 string, content []byte) string {
	var buf bytes.Buffer
	buf.WriteString("--b\r\nContent-Disposition: form-data; name=\"metadata\"; filename=\"metadata\"\r\nContent-Type: application/json\r\n\r\n" + value1 + "\r\n")
	buf.WriteString("--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"blob.bin\"\r\nContent-Type: application/octet-stream\r\n\r\n")
	buf.Write(content)
	buf.WriteString("\r\n--b--\r\n")
	return buf.String()
}

// Sandswap reports timing on file ops too; the adapter forwards it as a header.
func TestFileOpsCarryTimingHeader(t *testing.T) {
	h := newHarness(t, nil)
	h.do(t, "POST", "/files/upload", multipart("metadata", `{"path":"/workspace/t.txt","mode":644}`, "file", []byte("x")), map[string]string{"Content-Type": "multipart/form-data; boundary=b"})
	_, _, headers := h.do(t, "GET", "/files/info?path=/workspace/t.txt", "", nil)
	timing := headers.Get("X-Sandswap-Timing")
	for _, want := range []string{"op=stat", "exec_ms=0.3", "sandlot_ms=0.4", "gateway_ms=0.5", "adapter_ms="} {
		if !strings.Contains(timing, want) {
			t.Errorf("timing header misses %q: %s", want, timing)
		}
	}
	_, _, headers = h.do(t, "GET", "/directories/list?path=/workspace&depth=1", "", nil)
	if timing := headers.Get("X-Sandswap-Timing"); !strings.Contains(timing, "op=list_dir") {
		t.Errorf("list_dir timing: %s", timing)
	}
}

// A gateway failure on the sync path must be reported as that failure. The
// pinger is cancelled before the error is classified, which used to make
// every sync-path error read as "interrupted".
func TestSyncGatewayErrorIsNotReportedAsInterrupt(t *testing.T) {
	h := newHarness(t, nil)
	h.gateway.mu.Lock()
	h.gateway.failExec = true
	h.gateway.mu.Unlock()
	_, stream, _ := h.do(t, "POST", "/command", `{"command":"echo hi","timeout":10000}`, nil)
	evs := events(stream)
	last := evs[len(evs)-1]
	errObj, _ := last["error"].(map[string]any)
	if last["type"] != "error" || errObj["ename"] != "SERVICE_UNAVAILABLE" || !strings.Contains(errObj["evalue"].(string), "NODE_UNAVAILABLE") {
		t.Fatalf("events: %v", evs)
	}
	if strings.Contains(errObj["evalue"].(string), "interrupted") {
		t.Fatal("a gateway error must not be reported as an interrupt")
	}
}

// Sandswap returns listing/stat payloads it could not serialize as text
// wrapped in {"ok":true}; the adapter must surface that, not an empty list.
func TestListDirTextFallbackIsAnError(t *testing.T) {
	h := newHarness(t, nil)
	h.gateway.mu.Lock()
	h.gateway.listTextFallback = true
	h.gateway.mu.Unlock()
	code, body, _ := h.do(t, "GET", "/directories/list?path=/workspace&depth=1", "", nil)
	if code != http.StatusInternalServerError || !strings.Contains(body, "listing unavailable") {
		t.Fatalf("got %d %s", code, body)
	}
}

func TestUnsupportedRoutesAnswer501(t *testing.T) {
	h := newHarness(t, nil)
	for _, path := range []string{"/session", "/metrics", "/code/context", "/v1/isolated/capabilities", "/proxy/8080/x", "/files/search?path=/workspace"} {
		method := "GET"
		if path == "/session" || path == "/code/context" {
			method = "POST"
		}
		if code, body, _ := h.do(t, method, path, "{}", nil); code != 501 || !strings.Contains(body, "NOT_SUPPORTED") {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
}

func TestRequestValidation(t *testing.T) {
	h := newHarness(t, nil)
	for _, body := range []string{`{}`, `{"command":"x","argv":["y"]}`, `{"argv":[]}`, `{"command":"x","gid":1}`} {
		if code, _, _ := h.do(t, "POST", "/command", body, nil); code != 400 && code != 501 {
			t.Errorf("%s: %d", body, code)
		}
	}
	if code, _, _ := h.do(t, "POST", "/command", `{"command":"x","uid":1000}`, nil); code != 501 {
		t.Errorf("non-root uid must be 501, got %d", code)
	}
	_, stream, _ := h.do(t, "POST", "/command", `{"command":"true","timeout":10000}`, nil)
	cmdID := events(stream)[0]["text"].(string)
	if code, body, _ := h.do(t, "GET", "/command/"+cmdID+"/logs?cursor=-1", "", nil); code != 400 || !strings.Contains(body, "cursor") {
		t.Errorf("negative cursor: %d %s", code, body)
	}
}

func TestMalformedSandboxIDIsRejectedBeforeRouting(t *testing.T) {
	h := newHarness(t, nil)
	resp, err := http.Get(strings.Replace(h.base, sandboxID, "ssw-sandfs-..%2Fx", 1) + "/ready")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("got %d", resp.StatusCode)
	}
}
