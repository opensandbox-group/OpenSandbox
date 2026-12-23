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

package sidecar

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const testIP = "10.244.1.10"

type policyPortNFTRunner struct {
	mu      sync.Mutex
	scripts []string
}

func (r *policyPortNFTRunner) run(_ context.Context, script string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scripts = append(r.scripts, script)
	return nil, nil
}

func (r *policyPortNFTRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.scripts)
}

func (r *policyPortNFTRunner) last(t *testing.T) string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.scripts)
	return r.scripts[len(r.scripts)-1]
}

type fakeResolverServer struct {
	listener net.Listener
	server   *httptest.Server
	requests chan resolveServerRequest
	release  <-chan struct{}
}

type resolveServerRequest struct {
	Subject    string
	Credential string
	Binding    string
	Authority  string
	Path       string
}

func startFakeResolverServer(t *testing.T, delay time.Duration) *fakeResolverServer {
	t.Helper()
	return startFakeResolverServerWithWait(t, func(context.Context, string) { time.Sleep(delay) })
}

func startFakeResolverServerWithWait(t *testing.T, wait func(context.Context, string)) *fakeResolverServer {
	t.Helper()
	dir, err := os.MkdirTemp("", "osbr-resolver-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	listener, err := net.Listen("unix", dir+"/resolver.sock")
	require.NoError(t, err)
	fake := &fakeResolverServer{listener: listener, requests: make(chan resolveServerRequest, 64)}
	mux := http.NewServeMux()
	mux.HandleFunc("/resolve", func(w http.ResponseWriter, r *http.Request) {
		var document struct {
			Subject     string `json:"subject"`
			Credential  string `json:"credential"`
			Binding     string `json:"binding"`
			Destination struct {
				Scheme    string `json:"scheme"`
				Authority string `json:"authority"`
				SNI       string `json:"sni"`
			} `json:"destination"`
			Request struct {
				Method string `json:"method"`
				Host   string `json:"host"`
				Path   string `json:"path"`
			} `json:"request"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&document))
		fake.requests <- resolveServerRequest{
			Subject:    document.Subject,
			Credential: document.Credential,
			Binding:    document.Binding,
			Authority:  document.Destination.Authority,
			Path:       document.Request.Path,
		}
		if fake.release != nil {
			<-fake.release
		} else {
			wait(r.Context(), document.Subject)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(fmt.Sprintf(
			`{"headers":{"x-test-subject":%q,"authorization":"Bearer test-%s"},"redactions":{"authorization":["Bearer test-%s"]}}`,
			document.Subject, document.Credential, document.Credential)))
	})
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: mux}}
	server.Start()
	t.Cleanup(server.Close)
	fake.server = server
	return fake
}

func (f *fakeResolverServer) endpoint() string {
	return "unix://" + f.listener.Addr().String()
}

func exchangeVaultBody(endpoint string) string {
	return `{"credentials":[{"name":"spi-signer","source":{"type":"exchange","endpoint":"` + endpoint + `"}}],` +
		`"bindings":[{"name":"api","match":{"hosts":["api.example.com"],"methods":["GET"],"paths":["/v1/*"]},` +
		`"auth":{"credential":"spi-signer"}}]}`
}

func exchangeResolveRequest(ip string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/credential-vault/_resolve?clientIp="+ip, strings.NewReader(
		`{"binding":"api","sni":"api.example.com",`+
			`"request":{"scheme":"https","host":"api.example.com","port":443,"method":"GET","path":"/v1/foo"}}`))
	req.Header.Set("Content-Type", "application/json")
	return req
}
