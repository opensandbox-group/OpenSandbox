// Copyright 2025 The OpenSandbox Authors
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

package proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockProvider struct {
	endpoints   map[string]string // sandboxName -> IP
	notReady    map[string]bool   // sandboxName -> notReady flag
	accessToken map[string]string // sandboxName -> opensandbox.io/secure-access-token value (non-empty => verification required)
}

func (m *mockProvider) sandboxExists(sandboxId string) bool {
	if m.notReady != nil && m.notReady[sandboxId] {
		return true
	}
	_, ok := m.endpoints[sandboxId]
	return ok
}

func (m *mockProvider) GetEndpoint(sandboxId string) (*sandbox.EndpointInfo, error) {
	if m.notReady != nil && m.notReady[sandboxId] {
		return nil, fmt.Errorf("%w: %s", sandbox.ErrSandboxNotReady, sandboxId)
	}
	if !m.sandboxExists(sandboxId) {
		return nil, fmt.Errorf("%w: %s", sandbox.ErrSandboxNotFound, sandboxId)
	}
	ip := m.endpoints[sandboxId]
	token := ""
	if m.accessToken != nil {
		token = strings.TrimSpace(m.accessToken[sandboxId])
	}
	if ip == "" {
		return nil, fmt.Errorf("%w: %s", sandbox.ErrSandboxNotFound, sandboxId)
	}
	return &sandbox.EndpointInfo{
		Endpoint:          ip,
		SecureAccessToken: token,
	}, nil
}

func (m *mockProvider) ResolveEndpoint(_ context.Context, target sandbox.EndpointTarget) (*sandbox.EndpointInfo, error) {
	return m.GetEndpoint(target.SandboxID)
}

func (m *mockProvider) Start(_ context.Context) error {
	return nil
}

func Test_HTTPProxy(t *testing.T) {
	t.Run("with header mode", func(t *testing.T) {
		httpProxyWithHeaderMode(t)
	})

	t.Run("with uri mode", func(t *testing.T) {
		httpProxyWithURIMode(t)
	})
}

func httpProxyWithHeaderMode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(realBackendHTTPHandler))
	defer server.Close()
	serverPort := server.URL[len("http://127.0.0.1:"):]

	provider := &mockProvider{
		endpoints: map[string]string{
			"test-sandbox": "127.0.0.1",
		},
	}

	ctx := context.Background()
	proxy := NewProxy(provider, ModeHeader, nil, nil, nil)
	proxyServer := httptest.NewServer(proxy)
	defer proxyServer.Close()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, proxyServer.URL+"/hello", nil)
	assert.Nil(t, err)
	response, err := proxyServer.Client().Do(request)
	assert.Nil(t, err)
	assert.Equal(t, http.StatusBadRequest, response.StatusCode)
	bytes, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	t.Log(string(bytes))

	request, err = http.NewRequestWithContext(ctx, http.MethodGet, proxyServer.URL+"/hello", nil)
	assert.Nil(t, err)
	request.Header.Set(SandboxIngress, "non-existent-"+serverPort)
	response, err = proxyServer.Client().Do(request)
	assert.Nil(t, err)
	assert.Equal(t, http.StatusNotFound, response.StatusCode) // ErrSandboxNotFound -> 404
	bytes, _ = io.ReadAll(response.Body)
	_ = response.Body.Close()
	t.Log(string(bytes))

	request, err = http.NewRequestWithContext(ctx, http.MethodGet, proxyServer.URL+"/hello?a=1&b=2", nil)
	assert.Nil(t, err)

	request.Header.Set(SandboxIngress, fmt.Sprintf("test-sandbox-%v", serverPort))
	response, err = proxyServer.Client().Do(request)
	assert.Nil(t, err)
	if response.StatusCode != http.StatusOK {
		bytes, err := io.ReadAll(response.Body)
		assert.Nil(t, err)
		t.Log(string(bytes))
	}
	_ = response.Body.Close()
	assert.Equal(t, http.StatusOK, response.StatusCode)

	// Compatible Host parsing for reverse proxy mode
	request, err = http.NewRequestWithContext(ctx, http.MethodGet, proxyServer.URL+"/hello?a=1&b=2", nil)
	assert.Nil(t, err)

	request.Host = fmt.Sprintf("test-sandbox-%v.sandbox.example.com", serverPort)
	response, err = proxyServer.Client().Do(request)
	assert.Nil(t, err)
	if response.StatusCode != http.StatusOK {
		bytes, err := io.ReadAll(response.Body)
		assert.Nil(t, err)
		t.Log(string(bytes))
	}
	_ = response.Body.Close()
	assert.Equal(t, http.StatusOK, response.StatusCode)
}

func httpProxyWithURIMode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(realBackendHTTPHandler))
	defer server.Close()
	serverPort := server.URL[len("http://127.0.0.1:"):]

	provider := &mockProvider{
		endpoints: map[string]string{
			"test-sandbox": "127.0.0.1",
		},
	}

	ctx := context.Background()
	proxy := NewProxy(provider, ModeURI, nil, nil, nil)
	proxyServer := httptest.NewServer(proxy)
	defer proxyServer.Close()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, proxyServer.URL, nil)
	assert.Nil(t, err)
	response, err := proxyServer.Client().Do(request)
	assert.Nil(t, err)
	assert.Equal(t, http.StatusBadRequest, response.StatusCode)
	bytes, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	t.Log(string(bytes))

	request, err = http.NewRequestWithContext(ctx, http.MethodGet, proxyServer.URL+"/non-existent-xxx/80/hello", nil)
	assert.Nil(t, err)
	response, err = proxyServer.Client().Do(request)
	assert.Nil(t, err)
	assert.Equal(t, http.StatusNotFound, response.StatusCode) // ErrSandboxNotFound -> 404
	bytes, _ = io.ReadAll(response.Body)
	_ = response.Body.Close()
	t.Log(string(bytes))

	request, err = http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/test-sandbox/%v/hello?a=1&b=2", proxyServer.URL, serverPort), nil)
	assert.Nil(t, err)
	response, err = proxyServer.Client().Do(request)
	assert.Nil(t, err)
	if response.StatusCode != http.StatusOK {
		bytes, err := io.ReadAll(response.Body)
		assert.Nil(t, err)
		t.Log(string(bytes))
	}
	_ = response.Body.Close()
	assert.Equal(t, http.StatusOK, response.StatusCode)
}

func realBackendHTTPHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}

	if r.URL.Path != "/hello" {
		http.Error(w, fmt.Sprintf("path is not /hello, but %s", r.URL.Path), http.StatusBadRequest)
	}
	if r.URL.RawQuery != "a=1&b=2" {
		http.Error(w, fmt.Sprintf("query is not a=1&b=2, but %s", r.URL.RawQuery), http.StatusBadRequest)
	}

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("hello world"))
}

func TestHTTPProxyPreservesWildcardHost(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+r.Host+r.URL.Path+"/", http.StatusTemporaryRedirect)
	}))
	defer backend.Close()

	upstream := backend.Listener.Addr().String()
	_, port, err := net.SplitHostPort(upstream)
	require.NoError(t, err)
	route := "demo-" + port
	publicHost := route + ".sandbox.example.com:8080"
	for _, tc := range []struct {
		name     string
		mode     Mode
		header   string
		path     string
		wantHost string
	}{
		{"wildcard", ModeHeader, "", "/reports", publicHost},
		{"explicit header", ModeHeader, SandboxIngress, "/reports", upstream},
		{"deprecated header", ModeHeader, DeprecatedSandboxIngress, "/reports", upstream},
		{"URI", ModeURI, "", "/demo/" + port + "/reports", upstream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewProxy(stubNoSecureProvider{}, tc.mode, nil, nil, nil)
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Host = publicHost
			if tc.header != "" {
				req.Header.Set(tc.header, route)
			}
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
			assert.Equal(t, "http://"+tc.wantHost+"/reports/", rec.Header().Get("Location"))
		})
	}
}

func TestWildcardHostRewriteExceptions(t *testing.T) {
	p := NewProxy(stubNoSecureProvider{}, ModeHeader, nil, nil, nil, WithFastSandboxNamespace("default"))
	const target = "http://demo-8000.example.com/"
	ws := httptest.NewRequest(http.MethodGet, target, nil)
	ws.Header.Set("Connection", "Upgrade")
	ws.Header.Set("Upgrade", "websocket")
	grpc := httptest.NewRequest(http.MethodPost, target, nil)
	grpc.ProtoMajor = 2
	grpc.Header.Set("Content-Type", "application/grpc")

	for name, req := range map[string]*http.Request{
		"Fast Sandbox": httptest.NewRequest(http.MethodGet, "http://fsb-demo-8000.example.com/", nil),
		"single label": httptest.NewRequest(http.MethodGet, "http://demo-8000/", nil),
		"WebSocket":    ws,
		"gRPC":         grpc,
	} {
		t.Run(name, func(t *testing.T) {
			host, _, err := p.getSandboxHostDefinition(req)
			require.NoError(t, err)
			assert.False(t, host.preserveHost)
		})
	}
}

func TestWildcardHostThroughHTTPProxy(t *testing.T) {
	// Echo the absolute request target received by a forward proxy.
	forward := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.RequestURI)
	}))
	defer forward.Close()
	proxyURL, err := url.Parse(forward.URL)
	require.NoError(t, err)
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer transport.CloseIdleConnections()

	provider := &mockProvider{endpoints: map[string]string{"demo": "192.0.2.71"}}
	p := NewProxy(provider, ModeHeader, nil, nil, nil)
	p.httpTransport = transport
	req := httptest.NewRequest(http.MethodGet, "/reports/?page=2", nil)
	req.Host = "demo-8000.sandbox.example.com"
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "http://192.0.2.71:8000/reports/?page=2", rec.Body.String())
}
