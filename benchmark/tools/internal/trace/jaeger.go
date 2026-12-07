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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"k8s.io/client-go/rest"
)

const (
	DefaultOTelNamespace = "opensandbox-bench-obs"
	DefaultJaegerService = "opensandbox-bench-jaeger"
	DefaultJaegerPort    = 16686
)

// SearchOptions filters traces queried from Jaeger's HTTP query API.
type SearchOptions struct {
	Service   string
	Operation string
	Lookback  time.Duration
	Limit     int
}

// PullOptions controls `opensandbox-bench trace pull`.
type PullOptions struct {
	OutputDir   string
	Services    []string
	Operation   string
	TraceIDs    []string
	Lookback    time.Duration
	Limit       int
	WriteRaw    bool
	WaitTimeout time.Duration // optional: retry missing explicit TraceIDs until present or deadline
}

// PullResult summarizes traces fetched and persisted to disk.
type PullResult struct {
	Output          string   `json:"output"`
	Namespace       string   `json:"namespace"`
	JaegerService   string   `json:"jaeger_service"`
	ServicesQueried []string `json:"services_queried"`
	TracesPulled    int      `json:"traces_pulled"`
	TotalSpans      int      `json:"total_spans"`
	Files           []string `json:"files"`
	MissingTraceIDs []string `json:"missing_trace_ids,omitempty"`
	RawFile         string   `json:"raw_file,omitempty"`
}

// JaegerClient queries an in-cluster Jaeger v2 Query HTTP API via Kubernetes API Server Service Proxy.
type JaegerClient struct {
	httpClient *http.Client
	baseURL    string
	namespace  string
	service    string
}

var _ Backend = (*JaegerClient)(nil)

// NewJaegerProxyClient builds a JaegerClient routed through the Kubernetes API Server Service Proxy.
func NewJaegerProxyClient(restCfg *rest.Config, namespace, service string, port int) (*JaegerClient, error) {
	if restCfg == nil {
		return nil, fmt.Errorf("kubernetes rest config is required")
	}
	if strings.TrimSpace(namespace) == "" {
		namespace = DefaultOTelNamespace
	}
	if strings.TrimSpace(service) == "" {
		service = DefaultJaegerService
	}
	if port <= 0 {
		port = DefaultJaegerPort
	}
	httpClient, err := rest.HTTPClientFor(restCfg)
	if err != nil {
		return nil, fmt.Errorf("build kubernetes HTTP client for Jaeger proxy: %w", err)
	}
	baseURL := fmt.Sprintf(
		"%s/api/v1/namespaces/%s/services/http:%s:%d/proxy",
		strings.TrimRight(restCfg.Host, "/"),
		url.PathEscape(namespace),
		url.PathEscape(service),
		port,
	)
	return &JaegerClient{
		httpClient: httpClient,
		baseURL:    baseURL,
		namespace:  namespace,
		service:    service,
	}, nil
}

func (c *JaegerClient) Name() string { return "jaeger" }

func (c *JaegerClient) ListServices(ctx context.Context) ([]string, error) {
	body, err := c.get(ctx, "/api/services", nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("decode Jaeger /api/services: %w", err)
	}
	sort.Strings(resp.Data)
	return resp.Data, nil
}

func (c *JaegerClient) GetTrace(ctx context.Context, traceID string) (*Trace, error) {
	t, _, err := c.GetTraceWithRaw(ctx, traceID)
	return t, err
}

func (c *JaegerClient) GetTraceWithRaw(ctx context.Context, traceID string) (*Trace, json.RawMessage, error) {
	traceID = strings.TrimSpace(traceID)
	if traceID == "" {
		return nil, nil, fmt.Errorf("trace ID must not be empty")
	}
	body, err := c.get(ctx, "/api/traces/"+url.PathEscape(traceID), nil)
	if err != nil {
		return nil, nil, err
	}
	traces, raws, err := decodeJaegerTraces(body)
	if err != nil {
		return nil, nil, fmt.Errorf("decode Jaeger trace %q: %w", traceID, err)
	}
	if len(traces) == 0 {
		return nil, nil, fmt.Errorf("trace %q not found in Jaeger", traceID)
	}
	return traces[0], raws[0], nil
}

func (c *JaegerClient) SearchTraces(ctx context.Context, opts SearchOptions) ([]*Trace, []json.RawMessage, error) {
	q := url.Values{}
	if strings.TrimSpace(opts.Service) != "" {
		q.Set("service", strings.TrimSpace(opts.Service))
	}
	if strings.TrimSpace(opts.Operation) != "" {
		q.Set("operation", strings.TrimSpace(opts.Operation))
	}
	lookback := opts.Lookback
	if lookback <= 0 {
		lookback = time.Hour
	}
	now := time.Now()
	q.Set("start", strconv.FormatInt(now.Add(-lookback).UnixMicro(), 10))
	q.Set("end", strconv.FormatInt(now.UnixMicro(), 10))
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	q.Set("limit", strconv.Itoa(limit))

	body, err := c.get(ctx, "/api/traces", q)
	if err != nil {
		return nil, nil, err
	}
	return decodeJaegerTraces(body)
}

// PullTraces fetches traces matching opts and writes normalized JSON files to <OutputDir>/traces/.
func (c *JaegerClient) PullTraces(ctx context.Context, opts PullOptions) (*PullResult, error) {
	if strings.TrimSpace(opts.OutputDir) == "" {
		return nil, fmt.Errorf("output directory is required")
	}
	byID := make(map[string]*Trace)
	rawByID := make(map[string]json.RawMessage)
	var queriedServices []string

	var missing []string
	if len(opts.TraceIDs) > 0 {
		deadline := time.Now().Add(opts.WaitTimeout)
		var pending []string
		for _, id := range opts.TraceIDs {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				pending = append(pending, trimmed)
			}
		}
		for len(pending) > 0 {
			var stillMissing []string
			for _, id := range pending {
				t, raw, err := c.GetTraceWithRaw(ctx, id)
				if err != nil {
					if opts.WaitTimeout > 0 && strings.Contains(err.Error(), "HTTP 404") {
						stillMissing = append(stillMissing, id)
						continue
					}
					return nil, err
				}
				byID[t.TraceID] = t
				rawByID[t.TraceID] = raw
			}
			pending = stillMissing
			if len(pending) == 0 || time.Now().After(deadline) {
				missing = pending
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
			}
		}
	} else {
		services := opts.Services
		if len(services) == 0 {
			listed, err := c.ListServices(ctx)
			if err != nil {
				return nil, fmt.Errorf("list Jaeger services: %w", err)
			}
			services = listed
		}
		queriedServices = append(queriedServices, services...)
		for _, svc := range services {
			traces, raws, err := c.SearchTraces(ctx, SearchOptions{
				Service:   svc,
				Operation: opts.Operation,
				Lookback:  opts.Lookback,
				Limit:     opts.Limit,
			})
			if err != nil {
				return nil, fmt.Errorf("query Jaeger traces for service %q: %w", svc, err)
			}
			for i, t := range traces {
				if existing, ok := byID[t.TraceID]; !ok || len(t.Spans) > len(existing.Spans) {
					byID[t.TraceID] = t
					if i < len(raws) {
						rawByID[t.TraceID] = raws[i]
					}
				}
			}
		}
	}

	traces := make([]*Trace, 0, len(byID))
	for _, t := range byID {
		traces = append(traces, t)
	}
	sort.Slice(traces, func(i, j int) bool {
		di, dj := traces[i].TotalDurationUs(), traces[j].TotalDurationUs()
		if di == dj {
			return traces[i].TraceID < traces[j].TraceID
		}
		return di > dj
	})

	raws := make([]json.RawMessage, 0, len(traces))
	totalSpans := 0
	for _, t := range traces {
		totalSpans += len(t.Spans)
		if raw, ok := rawByID[t.TraceID]; ok {
			raws = append(raws, raw)
		}
	}

	files, rawPath, err := WriteBundleTraces(opts.OutputDir, traces, raws, opts.WriteRaw)
	if err != nil {
		return nil, err
	}
	if queriedServices == nil {
		queriedServices = []string{}
	}
	return &PullResult{
		Output:          opts.OutputDir,
		Namespace:       c.namespace,
		JaegerService:   c.service,
		ServicesQueried: queriedServices,
		TracesPulled:    len(traces),
		TotalSpans:      totalSpans,
		Files:           files,
		MissingTraceIDs: missing,
		RawFile:         rawPath,
	}, nil
}

// WriteBundleTraces persists normalized traces into <outputDir>/traces/<trace_id>.json
// so `opensandbox-bench trace <outputDir>` can inspect them offline.
func WriteBundleTraces(outputDir string, traces []*Trace, rawTraces []json.RawMessage, writeRaw bool) ([]string, string, error) {
	tracesDir := filepath.Join(outputDir, "traces")
	if err := os.MkdirAll(tracesDir, 0o755); err != nil {
		return nil, "", fmt.Errorf("create traces dir %q: %w", tracesDir, err)
	}
	files := make([]string, 0, len(traces))
	for _, t := range traces {
		path := filepath.Join(tracesDir, t.TraceID+".json")
		data, err := json.MarshalIndent(t, "", "  ")
		if err != nil {
			return nil, "", fmt.Errorf("encode trace %s: %w", t.TraceID, err)
		}
		if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
			return nil, "", fmt.Errorf("write trace %q: %w", path, err)
		}
		files = append(files, path)
	}
	var rawPath string
	if writeRaw {
		rawPath = filepath.Join(outputDir, "jaeger-raw.json")
		payload := struct {
			Data []json.RawMessage `json:"data"`
		}{Data: rawTraces}
		if payload.Data == nil {
			payload.Data = []json.RawMessage{}
		}
		data, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			return nil, "", fmt.Errorf("encode raw Jaeger payload: %w", err)
		}
		if err := os.WriteFile(rawPath, append(data, '\n'), 0o644); err != nil {
			return nil, "", fmt.Errorf("write raw Jaeger payload %q: %w", rawPath, err)
		}
	}
	return files, rawPath, nil
}

func (c *JaegerClient) get(ctx context.Context, apiPath string, query url.Values) ([]byte, error) {
	fullURL := c.baseURL + apiPath
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build Jaeger request %s: %w", apiPath, err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query Jaeger %s via Kubernetes Service Proxy: %w", apiPath, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read Jaeger response %s: %w", apiPath, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Jaeger %s returned HTTP %d: %s", apiPath, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

type jaegerTraceWire struct {
	TraceID   string                       `json:"traceID"`
	Spans     []jaegerSpanWire             `json:"spans"`
	Processes map[string]jaegerProcessWire `json:"processes"`
}

type jaegerSpanWire struct {
	TraceID       string             `json:"traceID"`
	SpanID        string             `json:"spanID"`
	OperationName string             `json:"operationName"`
	References    []jaegerRefWire    `json:"references"`
	StartTime     int64              `json:"startTime"`
	Duration      int64              `json:"duration"`
	Tags          []jaegerKeyValWire `json:"tags"`
	ProcessID     string             `json:"processID"`
}

type jaegerRefWire struct {
	RefType string `json:"refType"`
	TraceID string `json:"traceID"`
	SpanID  string `json:"spanID"`
}

type jaegerProcessWire struct {
	ServiceName string             `json:"serviceName"`
	Tags        []jaegerKeyValWire `json:"tags"`
}

type jaegerKeyValWire struct {
	Key   string `json:"key"`
	Type  string `json:"type"`
	Value any    `json:"value"`
}

func decodeJaegerTraces(body []byte) ([]*Trace, []json.RawMessage, error) {
	var env struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, nil, err
	}
	traces := make([]*Trace, 0, len(env.Data))
	raws := make([]json.RawMessage, 0, len(env.Data))
	for _, raw := range env.Data {
		var jt jaegerTraceWire
		if err := json.Unmarshal(raw, &jt); err != nil {
			return nil, nil, err
		}
		traces = append(traces, convertJaegerTrace(&jt))
		raws = append(raws, raw)
	}
	return traces, raws, nil
}

func convertJaegerTrace(jt *jaegerTraceWire) *Trace {
	t := &Trace{
		TraceID: jt.TraceID,
		Spans:   make([]Span, 0, len(jt.Spans)),
	}
	for _, js := range jt.Spans {
		svc := ""
		if proc, ok := jt.Processes[js.ProcessID]; ok {
			svc = proc.ServiceName
		}
		var parentID, linkedTraceID string
		for _, ref := range js.References {
			switch ref.RefType {
			case "CHILD_OF":
				if parentID == "" {
					parentID = ref.SpanID
				}
			case "FOLLOWS_FROM":
				if ref.TraceID != "" && ref.TraceID != jt.TraceID && linkedTraceID == "" {
					linkedTraceID = ref.TraceID
				}
			}
		}
		attrs := make(map[string]any, len(js.Tags))
		status := "ok"
		for _, tag := range js.Tags {
			attrs[tag.Key] = tag.Value
			if tag.Key == "error" {
				if b, ok := tag.Value.(bool); ok && b {
					status = "error"
				}
			}
			if tag.Key == "otel.status_code" {
				if s, ok := tag.Value.(string); ok && strings.EqualFold(s, "ERROR") {
					status = "error"
				}
			}
		}
		if len(attrs) == 0 {
			attrs = nil
		}
		t.Spans = append(t.Spans, Span{
			TraceID:       js.TraceID,
			SpanID:        js.SpanID,
			ParentSpanID:  parentID,
			ServiceName:   svc,
			Name:          js.OperationName,
			StartTimeUs:   js.StartTime,
			DurationUs:    js.Duration,
			Status:        status,
			Attributes:    attrs,
			LinkedTraceID: linkedTraceID,
		})
	}
	// Populate root operation name when identifiable.
	var earliest *Span
	for i := range t.Spans {
		s := &t.Spans[i]
		if s.ParentSpanID == "" && (earliest == nil || s.StartTimeUs < earliest.StartTimeUs) {
			earliest = s
		}
	}
	if earliest != nil {
		t.Operation = earliest.Name
	}
	return t
}
