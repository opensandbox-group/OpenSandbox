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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Regression for https://github.com/opensandbox-group/OpenSandbox/issues/4428:
// an incomplete endpoint response (204, empty object, null, or an empty or
// whitespace-only address) must surface as an error and must not enter the
// endpoint cache, otherwise the empty endpoint shadows the recovered upstream
// for the whole TTL.
func TestGetEndpointIncompleteResponseNotCached(t *testing.T) {
	incomplete := []struct {
		name   string
		status int
		body   string
	}{
		{"no content", http.StatusNoContent, ""},
		{"empty object", http.StatusOK, `{}`},
		{"null", http.StatusOK, `null`},
		{"empty address", http.StatusOK, `{"endpoint":""}`},
		{"whitespace address", http.StatusOK, `{"endpoint":"   "}`},
	}
	for _, tt := range incomplete {
		for _, cached := range []bool{true, false} {
			name := fmt.Sprintf("%s/cached=%v", tt.name, cached)
			t.Run(name, func(t *testing.T) {
				var calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !strings.Contains(r.URL.Path, "/endpoints/") {
						t.Errorf("unexpected path %s", r.URL.Path)
						return
					}
					if calls.Add(1) == 1 {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(tt.status)
						fmt.Fprint(w, tt.body)
						return
					}
					jsonResponse(w, http.StatusOK, Endpoint{Endpoint: "ready.test:8080"})
				}))
				defer server.Close()

				var client *LifecycleClient
				if cached {
					client = NewLifecycleClientWithCache(server.URL, "", NewEndpointCache(8, 0))
				} else {
					client = NewLifecycleClientWithCache(server.URL, "", nil)
				}
				ctx := context.Background()

				if _, err := client.GetEndpoint(ctx, "sandbox", 8080, nil); err == nil {
					t.Fatal("expected error for incomplete endpoint response, got nil")
				}
				got, err := client.GetEndpoint(ctx, "sandbox", 8080, nil)
				if err != nil {
					t.Fatalf("second GetEndpoint: %v", err)
				}
				if got.Endpoint != "ready.test:8080" {
					t.Fatalf("endpoint = %q, want recovered address", got.Endpoint)
				}
				if n := calls.Load(); n != 2 {
					t.Fatalf("server received %d endpoint requests, want 2 (incomplete response must not be cached)", n)
				}
			})
		}
	}
}
