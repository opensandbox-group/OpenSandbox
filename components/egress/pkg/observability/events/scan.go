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
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ScanEvent has an independent contract from DNS denied-hostname notifications.
type ScanEvent struct {
	Event     string    `json:"event"`
	Source    string    `json:"source"`
	SandboxID string    `json:"sandboxId"`
	SubjectID string    `json:"subjectId,omitempty"`
	Profile   string    `json:"profile"`
	Trigger   string    `json:"trigger"`
	Evidence  []string  `json:"evidence"`
	Timestamp time.Time `json:"timestamp"`
}

// NewScanWebhook uses a caller-owned dialer for trusted destination resolution.
// Redirects and environment proxies cannot change the administrator's destination.
func NewScanWebhook(destination string, dialContext func(context.Context, string, string) (net.Conn, error)) (func(context.Context, ScanEvent), error) {
	u, err := url.Parse(destination)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return nil, errors.New("scan webhook must be an http(s) URL without credentials or fragment")
	}
	if strings.ContainsAny(destination, "\r\n") {
		return nil, errors.New("invalid scan webhook")
	}
	if dialContext == nil {
		dialContext = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	}
	transport := &http.Transport{DialContext: dialContext, MaxIdleConns: 1, IdleConnTimeout: 30 * time.Second}
	w := NewWebhookSubscriber(destination)
	w.redactErrors = true
	w.client = &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, ev ScanEvent) {
		ev.Source = webhookSource
		body, err := json.Marshal(ev)
		if err == nil {
			w.send(ctx, body, ev.Event)
		}
		transport.CloseIdleConnections()
	}, nil
}
