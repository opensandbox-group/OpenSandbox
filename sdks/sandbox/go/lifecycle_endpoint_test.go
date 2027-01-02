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
	"net/http"
	"sync/atomic"
	"testing"
)

func TestLifecycleEndpointRejectsEmptyResponse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "no content", status: http.StatusNoContent},
		{name: "empty body", status: http.StatusOK},
		{name: "missing endpoint", status: http.StatusOK, body: `{}`},
		{name: "null response", status: http.StatusOK, body: `null`},
		{name: "null endpoint", status: http.StatusOK, body: `{"endpoint":null}`},
		{name: "empty endpoint", status: http.StatusOK, body: `{"endpoint":""}`},
		{name: "blank endpoint", status: http.StatusOK, body: `{"endpoint":" \t\n"}`},
	} {
		for _, mode := range []string{"cached", "uncached", "signed"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				var calls atomic.Int32
				_, client := newLifecycleServer(t, func(w http.ResponseWriter, r *http.Request) {
					if calls.Add(1) == 1 {
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(tc.body))
						return
					}
					jsonResponse(w, http.StatusOK, Endpoint{Endpoint: "localhost:8080"})
				})
				if mode == "uncached" {
					client.cache = nil
				}
				lookup := func() (*Endpoint, error) {
					if mode == "signed" {
						return client.GetSignedEndpoint(context.Background(), "sandbox", 8080, 12345)
					}
					return client.GetEndpoint(context.Background(), "sandbox", 8080, nil)
				}

				if endpoint, err := lookup(); err == nil || endpoint != nil {
					t.Errorf("invalid response returned endpoint=%+v, error=%v; want nil endpoint and an error", endpoint, err)
				}
				for i := 0; i < 2; i++ {
					endpoint, err := lookup()
					if err != nil {
						t.Fatalf("healthy lookup %d: %v", i+1, err)
					}
					if endpoint == nil || endpoint.Endpoint != "localhost:8080" {
						t.Errorf("healthy lookup %d returned %+v", i+1, endpoint)
					}
				}
				wantCalls := int32(3)
				if mode == "cached" {
					wantCalls = 2
				}
				if got := calls.Load(); got != wantCalls {
					t.Errorf("upstream requests = %d, want %d", got, wantCalls)
				}
			})
		}
	}
}
