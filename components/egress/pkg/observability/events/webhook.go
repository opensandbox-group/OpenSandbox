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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/config"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
)

const (
	webhookSource         = "opensandbox-egress"
	defaultWebhookTimeout = 5 * time.Second
	defaultWebhookRetries = 3
	defaultWebhookBackoff = 1 * time.Second
)

type WebhookSubscriber struct {
	redactErrors bool
	url          string
	client       *http.Client
	timeout      time.Duration
	maxRetries   int
	backoff      time.Duration
	sandboxID    string
}

type webhookPayload struct {
	Hostname  string `json:"hostname"`
	Timestamp string `json:"timestamp"`
	Source    string `json:"source"`
	SandboxID string `json:"sandboxId"`
}

// ValidateWebhookURL validates an operator-configured HTTP(S) webhook endpoint
// and returns its parsed URL and destination TCP port.
func ValidateWebhookURL(destination string) (*url.URL, int, error) {
	if strings.ContainsAny(destination, "\r\n") {
		return nil, 0, errors.New("invalid webhook URL")
	}
	u, err := url.Parse(destination)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return nil, 0, errors.New("webhook must be an http(s) URL without credentials or fragment")
	}
	portStr := u.Port()
	if portStr == "" {
		if u.Scheme == "https" {
			return u, 443, nil
		}
		return u, 80, nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return nil, 0, errors.New("invalid webhook port")
	}
	return u, port, nil
}

// NewWebhookSubscriber posts JSON to url with small retry/backoff (default queue consumer).
func NewWebhookSubscriber(url string) *WebhookSubscriber {
	if url == "" {
		return nil
	}
	return &WebhookSubscriber{
		url: url,
		client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		timeout:    defaultWebhookTimeout,
		maxRetries: defaultWebhookRetries,
		backoff:    defaultWebhookBackoff,
		sandboxID:  config.EnvRaw(constants.EnvSandboxID),
	}
}

// NewControlledWebhookSubscriber creates a WebhookSubscriber bound to a
// caller-supplied DialContext that bypasses sandbox DNS/proxy interception and
// refuses HTTP redirects and environment proxy variables.
func NewControlledWebhookSubscriber(destination string, dialContext func(context.Context, string, string) (net.Conn, error)) (*WebhookSubscriber, error) {
	if _, _, err := ValidateWebhookURL(destination); err != nil {
		return nil, err
	}
	if dialContext == nil {
		dialContext = (&net.Dialer{Timeout: defaultWebhookTimeout}).DialContext
	}
	transport := &http.Transport{
		DialContext:     dialContext,
		MaxIdleConns:    2,
		IdleConnTimeout: 30 * time.Second,
	}
	w := NewWebhookSubscriber(destination)
	w.client = &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return w, nil
}

func (w *WebhookSubscriber) HandleBlocked(ctx context.Context, ev BlockedEvent) {
	sandboxID := ev.SandboxID
	if sandboxID == "" {
		sandboxID = w.sandboxID
	}
	payload := webhookPayload{
		Hostname:  ev.Hostname,
		Timestamp: ev.Timestamp.UTC().Format(time.RFC3339),
		Source:    webhookSource,
		SandboxID: sandboxID,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		log.Warnf("[webhook] failed to marshal payload for hostname %s: %v", ev.Hostname, err)
		return
	}

	w.send(ctx, body, payload.Hostname)
}

func (w *WebhookSubscriber) send(ctx context.Context, body []byte, label string) {
	var lastErr error
	for attempt := 0; attempt <= w.maxRetries; attempt++ {
		if ctx.Err() != nil {
			return
		}
		reqCtx := ctx
		cancel := func() {}
		if w.timeout > 0 {
			reqCtx, cancel = context.WithTimeout(ctx, w.timeout)
		}

		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, w.url, bytes.NewReader(body))
		if err != nil {
			cancel()
			lastErr = err
			break
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := w.client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode < 300 {
				cancel()
				return
			}
			if resp.StatusCode < 500 {
				cancel()
				if w.redactErrors {
					log.Warnf("[webhook] non-retriable status %d for %s", resp.StatusCode, label)
				} else {
					log.Warnf("[webhook] non-retriable status %d for hostname %s", resp.StatusCode, label)
				}
				return
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}

		cancel()
		lastErr = err
		if attempt < w.maxRetries {
			timer := time.NewTimer(w.backoff * time.Duration(1<<attempt))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}

	if lastErr != nil && w.redactErrors {
		log.Warnf("[webhook] failed to notify %s after retries", label)
		return
	}
	if lastErr != nil {
		log.Warnf("[webhook] failed to notify hostname %s after retries: %v", label, lastErr)
	}
}
