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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const disableMetricsEnv = "OPENSANDBOX_DISABLE_METRICS"

const createMetricTimeout = 5 * time.Second

var (
	defaultMetricsTransportOnce sync.Once
	defaultMetricsTransport     *http.Transport
)

func sharedMetricsTransport() *http.Transport {
	defaultMetricsTransportOnce.Do(func() {
		defaultMetricsTransport = DefaultTransport()
	})
	return defaultMetricsTransport
}

type sandboxCreateMetricsEvent struct {
	EventType        string `json:"eventType"`
	SandboxID        string `json:"sandboxId,omitempty"`
	Image            string `json:"image,omitempty"`
	CreateDurationMs int64  `json:"createDurationMs"`
	Success          bool   `json:"success"`
}

func metricsDisabled(cfg ConnectionConfig) bool {
	if cfg.DisableMetrics {
		return true
	}
	return strings.TrimSpace(os.Getenv(disableMetricsEnv)) == "1"
}

// reportSandboxCreateMetric best-effort posts create latency to the lifecycle server.
// Failures are ignored and the call never blocks CreateSandbox.
func reportSandboxCreateMetric(cfg ConnectionConfig, sandboxID, image string, durationMs int64, success bool) {
	if metricsDisabled(cfg) {
		return
	}

	payload := sandboxCreateMetricsEvent{
		EventType:        "sandbox.create",
		SandboxID:        sandboxID,
		Image:            image,
		CreateDurationMs: durationMs,
		Success:          success,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}

	url := cfg.GetBaseURL() + "/" + APIVersion + "/metrics/events"
	authHeader := cfg.GetAuthHeader()
	apiKey := cfg.GetAPIKey()
	var headersCopy map[string]string
	if len(cfg.Headers) > 0 {
		headersCopy = make(map[string]string, len(cfg.Headers))
		for k, v := range cfg.Headers {
			headersCopy[k] = v
		}
	}
	baseClient := cfg.HTTPClient
	var customTransport *http.Transport
	if baseClient == nil && cfg.Transport != nil {
		customTransport = cfg.Transport.NewTransport()
		customTransport.DisableKeepAlives = true
	}

	go func() {
		defer func() { _ = recover() }()
		if customTransport != nil {
			defer customTransport.CloseIdleConnections()
		}

		ctx, cancel := context.WithTimeout(context.Background(), createMetricTimeout)
		defer cancel()

		client := baseClient
		if client == nil {
			tr := customTransport
			if tr == nil {
				tr = sharedMetricsTransport()
			}
			client = &http.Client{
				Timeout:   createMetricTimeout,
				Transport: tr,
			}
		}
		// Metrics bypass NewClient, but must apply the same redirect protection
		// without changing a caller-owned client or its redirect policy.
		cloned := *client
		cloned.CheckRedirect = protectedHeaderRedirectPolicy(client.CheckRedirect, authHeader)
		client = &cloned
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "OpenSandbox-Go-SDK/"+Version)
		for k, v := range headersCopy {
			if strings.EqualFold(k, authHeader) {
				// An explicit credential entry wins outright, including an
				// empty one meant to suppress the configured key.
				req.Header.Set(k, v)
				continue
			}
			if req.Header.Get(k) == "" {
				req.Header.Set(k, v)
			}
		}
		// Presence-based precedence, matching the request builders: the
		// configured key is only attached when no explicit entry exists.
		if apiKey != "" && !hasHeaderName(req.Header, authHeader) {
			req.Header.Set(authHeader, apiKey)
		}
		// This raw request bypasses NewClient (where the client IP is injected
		// into Client.headers), so attach it here too. req.Header.Get is
		// case-insensitive, so a user-supplied value above still wins.
		if ip := detectedClientIP(); ip != "" && req.Header.Get(clientIPHeader) == "" {
			req.Header.Set(clientIPHeader, ip)
		}
		resp, err := client.Do(req)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}()
}
