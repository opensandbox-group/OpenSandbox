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

package trace

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"k8s.io/client-go/rest"
)

// ProbeOptions configures `opensandbox-bench trace probe`.
type ProbeOptions struct {
	SystemNamespace string
	ServerService   string
	IngressService  string
	TemplateID      string
	APIKey          string
	Full            bool
}

// ProbeOp records one traced lifecycle operation from `trace probe`.
type ProbeOp struct {
	Op        string  `json:"op"`
	Method    string  `json:"method"`
	Path      string  `json:"path"`
	Status    int     `json:"status"`
	ElapsedMS float64 `json:"elapsed_ms"`
	TraceID   string  `json:"trace_id"`
	Error     string  `json:"error,omitempty"`
}

// ProbeResult is the JSON document returned by `opensandbox-bench trace probe`.
type ProbeResult struct {
	TemplateID   string      `json:"template_id"`
	Passed       bool        `json:"passed"`
	Operations   []ProbeOp   `json:"operations"`
	TraceIDs     []string    `json:"trace_ids"`
	PulledTraces *PullResult `json:"pulled_traces,omitempty"`
	Error        string      `json:"error,omitempty"`
}

// ProbeRunner executes an E2E OpenSandbox lifecycle trace probe over Kubernetes Service Proxy.
type ProbeRunner struct {
	httpClient     *http.Client
	serverBaseURL  string
	ingressBaseURL string
	apiKey         string
}

// NewProxyProbeRunner creates a ProbeRunner targeting opensandbox-server and opensandbox-ingress-gateway
// through the Kubernetes API Server Service Proxy (no Runner Pod required).
func NewProxyProbeRunner(restCfg *rest.Config, opts ProbeOptions) (*ProbeRunner, error) {
	if restCfg == nil {
		return nil, fmt.Errorf("kubernetes rest config is required")
	}
	ns := strings.TrimSpace(opts.SystemNamespace)
	if ns == "" {
		ns = "opensandbox-system"
	}
	serverSvc := strings.TrimSpace(opts.ServerService)
	if serverSvc == "" {
		serverSvc = "opensandbox-server"
	}
	ingressSvc := strings.TrimSpace(opts.IngressService)
	if ingressSvc == "" {
		ingressSvc = "opensandbox-ingress-gateway"
	}
	httpClient, err := rest.HTTPClientFor(restCfg)
	if err != nil {
		return nil, fmt.Errorf("build kubernetes HTTP client for trace probe: %w", err)
	}
	host := strings.TrimRight(restCfg.Host, "/")
	return &ProbeRunner{
		httpClient:     httpClient,
		serverBaseURL:  fmt.Sprintf("%s/api/v1/namespaces/%s/services/http:%s:80/proxy", host, url.PathEscape(ns), url.PathEscape(serverSvc)),
		ingressBaseURL: fmt.Sprintf("%s/api/v1/namespaces/%s/services/http:%s:80/proxy", host, url.PathEscape(ns), url.PathEscape(ingressSvc)),
		apiKey:         strings.TrimSpace(opts.APIKey),
	}, nil
}

// Run exercises the critical imperative lifecycle paths with explicit W3C traceparent headers
// (while keeping status polling unsampled to validate conditional polling).
func (r *ProbeRunner) Run(ctx context.Context, opts ProbeOptions) (res *ProbeResult, runErr error) {
	res = &ProbeResult{
		Passed:     true,
		Operations: []ProbeOp{},
		TraceIDs:   []string{},
	}

	recordOp := func(op ProbeOp) {
		res.Operations = append(res.Operations, op)
		if op.TraceID != "" {
			res.TraceIDs = append(res.TraceIDs, op.TraceID)
		}
		if op.Error != "" || op.Status < 200 || op.Status >= 300 {
			res.Passed = false
			if res.Error == "" {
				if op.Error != "" {
					res.Error = fmt.Sprintf("%s failed: %s", op.Op, op.Error)
				} else {
					res.Error = fmt.Sprintf("%s returned HTTP %d", op.Op, op.Status)
				}
			}
		}
	}

	tplID := strings.TrimSpace(opts.TemplateID)
	if tplID == "" {
		var err error
		tplID, err = r.resolveSucceededTemplate(ctx)
		if err != nil {
			res.Passed = false
			res.Error = err.Error()
			return res, err
		}
	}
	res.TemplateID = tplID

	// 1. Create sandbox
	createBody := map[string]any{
		"templateId": tplID,
		"timeout":    600,
		"networkPolicy": map[string]any{
			"defaultAction": "allow",
			"egress": []map[string]any{
				{"action": "deny", "target": "trace-probe.example.invalid"},
			},
		},
	}
	op, payload := r.doTraced(ctx, "create_sandbox", r.serverBaseURL, http.MethodPost, "/v1/sandboxes", createBody, nil)
	recordOp(op)
	sbxID := stringField(payload, "id")
	if sbxID == "" {
		if res.Error == "" {
			res.Passed = false
			res.Error = "create_sandbox response missing id"
		}
		return res, fmt.Errorf("%s", res.Error)
	}

	var snapshotsToDelete []string
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, sid := range snapshotsToDelete {
			delOp, _ := r.doTraced(cleanCtx, "delete_snapshot", r.serverBaseURL, http.MethodDelete, "/v1/snapshots/"+url.PathEscape(sid), nil, nil)
			recordOp(delOp)
		}
		delOp, _ := r.doTraced(cleanCtx, "delete_sandbox", r.serverBaseURL, http.MethodDelete, "/v1/sandboxes/"+url.PathEscape(sbxID), nil, nil)
		recordOp(delOp)
		if !res.Passed && runErr == nil {
			runErr = fmt.Errorf("%s", res.Error)
		}
	}()

	if err := r.pollSandboxState(ctx, sbxID, "Running", 60*time.Second); err != nil {
		res.Passed = false
		res.Error = err.Error()
		return res, err
	}

	// 2. Explicit sampled GET /v1/sandboxes/{id}
	op, _ = r.doTraced(ctx, "get_sandbox_sampled", r.serverBaseURL, http.MethodGet, "/v1/sandboxes/"+url.PathEscape(sbxID), nil, nil)
	recordOp(op)

	// 3. Resolve endpoint & Ingress /ping
	op, epPayload := r.doTraced(ctx, "get_endpoint", r.serverBaseURL, http.MethodGet, "/v1/sandboxes/"+url.PathEscape(sbxID)+"/endpoints/44772", nil, nil)
	recordOp(op)
	epHeaders := stringMapField(epPayload, "headers")
	if len(epHeaders) > 0 {
		pingOp := r.waitIngressPing(ctx, "ingress_ping", epHeaders, 20*time.Second)
		recordOp(pingOp)
	}

	// 4. Egress policy update
	op, _ = r.doTraced(ctx, "egress_policy_put", r.serverBaseURL, http.MethodPut, "/v1/sandboxes/"+url.PathEscape(sbxID)+"/networkpolicy", map[string]any{
		"defaultAction": "allow",
		"egress": []map[string]any{
			{"action": "deny", "target": "trace-probe-upd.example.invalid"},
		},
	}, nil)
	recordOp(op)

	// 5. RootfsOnly snapshot
	op, snapPayload := r.doTraced(ctx, "snapshot_rootfs_only", r.serverBaseURL, http.MethodPost, "/v1/sandboxes/"+url.PathEscape(sbxID)+"/snapshots", map[string]any{
		"mode": "rootfsOnly",
	}, nil)
	recordOp(op)
	if sid := stringField(snapPayload, "id"); sid != "" {
		snapshotsToDelete = append(snapshotsToDelete, sid)
		if err := r.pollSnapshotReady(ctx, sid, 60*time.Second); err != nil {
			res.Passed = false
			res.Error = err.Error()
			return res, err
		}
	}

	if opts.Full {
		// 6. Full snapshot
		op, fullPayload := r.doTraced(ctx, "snapshot_full", r.serverBaseURL, http.MethodPost, "/v1/sandboxes/"+url.PathEscape(sbxID)+"/snapshots", map[string]any{
			"mode": "full",
		}, nil)
		recordOp(op)
		if sid := stringField(fullPayload, "id"); sid != "" {
			snapshotsToDelete = append(snapshotsToDelete, sid)
			if err := r.pollSnapshotReady(ctx, sid, 2*time.Minute); err != nil {
				res.Passed = false
				res.Error = err.Error()
				return res, err
			}
		}

		// 7. Pause -> Resume
		op, _ = r.doTraced(ctx, "pause", r.serverBaseURL, http.MethodPost, "/v1/sandboxes/"+url.PathEscape(sbxID)+"/pause", nil, nil)
		recordOp(op)
		if err := r.pollSandboxState(ctx, sbxID, "Paused", 2*time.Minute); err != nil {
			res.Passed = false
			res.Error = err.Error()
			return res, err
		}
		op, _ = r.doTraced(ctx, "resume", r.serverBaseURL, http.MethodPost, "/v1/sandboxes/"+url.PathEscape(sbxID)+"/resume", nil, nil)
		recordOp(op)
		if err := r.pollSandboxState(ctx, sbxID, "Running", 60*time.Second); err != nil {
			res.Passed = false
			res.Error = err.Error()
			return res, err
		}
		if len(epHeaders) > 0 {
			recordOp(r.waitIngressPing(ctx, "ingress_ping_post_resume", epHeaders, 20*time.Second))
		}

		// 8. Pause -> Ingress Wake-on-Access
		op, _ = r.doTraced(ctx, "pause_for_wake", r.serverBaseURL, http.MethodPost, "/v1/sandboxes/"+url.PathEscape(sbxID)+"/pause", nil, nil)
		recordOp(op)
		if err := r.pollSandboxState(ctx, sbxID, "Paused", 2*time.Minute); err != nil {
			res.Passed = false
			res.Error = err.Error()
			return res, err
		}
		if len(epHeaders) > 0 {
			wakeOp, _ := r.doTraced(ctx, "ingress_wake_on_access", r.ingressBaseURL, http.MethodGet, "/ping", nil, epHeaders)
			recordOp(wakeOp)
		}
	}

	if !res.Passed {
		return res, fmt.Errorf("%s", res.Error)
	}
	return res, nil
}

func (r *ProbeRunner) resolveSucceededTemplate(ctx context.Context) (string, error) {
	status, body, err := r.doRaw(ctx, r.serverBaseURL, http.MethodGet, "/v1/templates?pageSize=200", nil, nil)
	if err != nil {
		return "", fmt.Errorf("list templates: %w", err)
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("list templates returned HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	var list struct {
		Items []struct {
			TemplateID string `json:"templateId"`
			Format     string `json:"format"`
			Status     struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return "", fmt.Errorf("decode templates response: %w", err)
	}
	for _, item := range list.Items {
		if item.TemplateID != "" && strings.EqualFold(item.Status.Phase, "Succeeded") {
			return item.TemplateID, nil
		}
	}
	return "", fmt.Errorf("no Succeeded template found in opensandbox-server catalog; pass --template-id or run 'opensandbox-bench env up --only template'")
}

func (r *ProbeRunner) pollSandboxState(ctx context.Context, sandboxID, targetState string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		status, body, err := r.doRaw(ctx, r.serverBaseURL, http.MethodGet, "/v1/sandboxes/"+url.PathEscape(sandboxID), nil, nil)
		if err == nil && (status == http.StatusUnauthorized || status == http.StatusForbidden) {
			return fmt.Errorf("poll sandbox %s failed with HTTP %d: %s", sandboxID, status, strings.TrimSpace(string(body)))
		}
		if err == nil && status >= 200 && status < 300 {
			var doc struct {
				Status struct {
					State   string `json:"state"`
					Message string `json:"message"`
				} `json:"status"`
			}
			if json.Unmarshal(body, &doc) == nil {
				if doc.Status.State == targetState {
					return nil
				}
				if doc.Status.State == "Failed" {
					return fmt.Errorf("sandbox %s entered Failed state: %s", sandboxID, doc.Status.Message)
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return fmt.Errorf("timed out waiting for sandbox %s to reach %s", sandboxID, targetState)
}

func (r *ProbeRunner) pollSnapshotReady(ctx context.Context, snapshotID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		status, body, err := r.doRaw(ctx, r.serverBaseURL, http.MethodGet, "/v1/snapshots/"+url.PathEscape(snapshotID), nil, nil)
		if err == nil && (status == http.StatusUnauthorized || status == http.StatusForbidden) {
			return fmt.Errorf("poll snapshot %s failed with HTTP %d: %s", snapshotID, status, strings.TrimSpace(string(body)))
		}
		if err == nil && status >= 200 && status < 300 {
			var doc struct {
				Status struct {
					State   string `json:"state"`
					Message string `json:"message"`
				} `json:"status"`
			}
			if json.Unmarshal(body, &doc) == nil {
				if doc.Status.State == "Ready" {
					return nil
				}
				if doc.Status.State == "Failed" {
					return fmt.Errorf("snapshot %s entered Failed state: %s", snapshotID, doc.Status.Message)
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	return fmt.Errorf("timed out waiting for snapshot %s to reach Ready", snapshotID)
}

func (r *ProbeRunner) waitIngressPing(ctx context.Context, opName string, headers map[string]string, timeout time.Duration) ProbeOp {
	deadline := time.Now().Add(timeout)
	var last ProbeOp
	for time.Now().Before(deadline) {
		op, _ := r.doTraced(ctx, opName, r.ingressBaseURL, http.MethodGet, "/ping", nil, headers)
		last = op
		if op.Error == "" && op.Status >= 200 && op.Status < 300 {
			return op
		}
		select {
		case <-ctx.Done():
			last.Error = ctx.Err().Error()
			return last
		case <-time.After(100 * time.Millisecond):
		}
	}
	return last
}

func (r *ProbeRunner) doTraced(ctx context.Context, opName, baseURL, method, apiPath string, body any, extraHeaders map[string]string) (ProbeOp, map[string]any) {
	tid, tp := newW3CTraceparent()
	headers := make(map[string]string, len(extraHeaders)+3)
	for k, v := range extraHeaders {
		headers[k] = v
	}
	headers["traceparent"] = tp
	headers["tracestate"] = "opensandbox=bench-trace-probe"
	headers["X-Request-ID"] = fmt.Sprintf("bench-probe-%s-%s", strings.ReplaceAll(opName, "_", "-"), tid[:8])

	start := time.Now()
	status, raw, err := r.doRaw(ctx, baseURL, method, apiPath, body, headers)
	elapsedMS := float64(time.Since(start).Microseconds()) / 1000.0
	op := ProbeOp{
		Op:        opName,
		Method:    method,
		Path:      apiPath,
		Status:    status,
		ElapsedMS: elapsedMS,
		TraceID:   tid,
	}
	if err != nil {
		op.Error = err.Error()
		return op, nil
	}
	var parsed map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	if status < 200 || status >= 300 {
		op.Error = strings.TrimSpace(string(raw))
	}
	return op, parsed
}

func (r *ProbeRunner) doRaw(ctx context.Context, baseURL, method, apiPath string, body any, headers map[string]string) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+apiPath, reader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Always send the server API key on opensandbox-server requests (including unsampled
	// template lookup and status polling); unsampled calls simply omit traceparent.
	if r.apiKey != "" && baseURL == r.serverBaseURL {
		req.Header.Set("OPEN-SANDBOX-API-KEY", r.apiKey)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

func newW3CTraceparent() (string, string) {
	var tb [16]byte
	var sb [8]byte
	_, _ = rand.Read(tb[:])
	_, _ = rand.Read(sb[:])
	tid := hex.EncodeToString(tb[:])
	sid := hex.EncodeToString(sb[:])
	return tid, fmt.Sprintf("00-%s-%s-01", tid, sid)
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

func stringMapField(m map[string]any, key string) map[string]string {
	if m == nil {
		return nil
	}
	raw, ok := m[key].(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}
