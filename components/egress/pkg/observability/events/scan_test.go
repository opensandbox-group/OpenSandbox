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
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestScanWebhookContractAndRedirect(t *testing.T) {
	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetCalls.Add(1) }))
	defer target.Close()
	var payload ScanEvent
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	send, err := NewScanWebhook(origin.URL, nil)
	require.NoError(t, err)
	send(context.Background(), ScanEvent{Event: "egress.scan_detected", Source: "ignored", SandboxID: "s-1", Profile: "sidecar", Trigger: "canary_cidr", Evidence: []string{"[fd00::1]:22"}, Timestamp: time.Unix(1, 0).UTC()})
	require.EqualValues(t, 0, targetCalls.Load())
	require.Equal(t, "opensandbox-egress", payload.Source)
	require.Equal(t, "egress.scan_detected", payload.Event)
	require.Equal(t, []string{"[fd00::1]:22"}, payload.Evidence)
}

func TestScanWebhookValidationAndCancellation(t *testing.T) {
	for _, u := range []string{"", "file:///tmp/x", "https://u:p@host/", "https://host/#fragment"} {
		_, err := NewScanWebhook(u, nil)
		require.Error(t, err)
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer srv.Close()
	send, err := NewScanWebhook(srv.URL, nil)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	send(ctx, ScanEvent{})
	require.Zero(t, calls.Load())
}
