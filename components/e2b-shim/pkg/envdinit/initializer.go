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

// Package envdinit performs the first-time initialization of envd in a newly
// allocated sandbox. Resuming a paused sandbox is a separate operation: it must
// keep the existing token instead of running first-time initialization again.
package envdinit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/e2b-shim/pkg/adapter"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/native"
)

const (
	// DefaultRequestTimeout limits each request when the client has no timeout.
	DefaultRequestTimeout = 15 * time.Second

	accessTokenHeader = "X-Access-Token" // #nosec G101 -- HTTP header name, not a credential
	versionHeader     = "X-Envd-Version"
	defaultsHeader    = "X-Envd-Defaults"
)

// Initializer sets the envd access token through the native route and verifies
// that envd enforces it. Construct one with New.
type Initializer struct{ client *http.Client }

var _ adapter.EnvdInitializer = (*Initializer)(nil)

// New copies client, or uses defaults when it is nil. Redirects and cookies are
// disabled because requests carry the access token. The default transport also
// ignores proxy environment variables; set Transport to use a proxy. A custom
// RoundTripper must not retry requests.
func New(client *http.Client) *Initializer {
	var c http.Client
	if client != nil {
		c = *client
	}
	if c.Timeout <= 0 {
		c.Timeout = DefaultRequestTimeout
	}
	c.Jar = nil
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if c.Transport == nil {
		c.Transport = &http.Transport{} // Unlike http.DefaultTransport, it has no proxy.
	}
	// Because /init is never resent, a stale pooled connection would fail the
	// whole create. Use a fresh connection for each request.
	if t, ok := c.Transport.(*http.Transport); ok {
		t = t.Clone()
		t.DisableKeepAlives = true
		c.Transport = t
	}
	return &Initializer{client: &c}
}

// Initialize sends one POST /init and checks the version and default user that
// envd reports. Without a default user, envd runs requests that name no user as
// root. It then requires GET /metrics to succeed with the token and to return
// 401 with a wrong token and without one, because envd accepts any request while
// its token is unset. Errors omit the endpoint, headers, token, environment and
// response content.
func (i *Initializer) Initialize(ctx context.Context, req adapter.EnvdInitRequest) (*adapter.EnvdInitResult, error) {
	if i == nil || i.client == nil {
		return nil, errors.New("envdinit: initializer must be constructed with New")
	}
	if req.Endpoint == nil || req.AccessToken == "" || req.ExpectedEnvdVersion == "" || req.DefaultUser == "" {
		return nil, errors.New("envdinit: endpoint, access token, expected version and default user are required")
	}
	base, err := url.Parse(req.Endpoint.URL)
	if err != nil {
		return nil, errors.New("envdinit: invalid endpoint URL")
	}
	payload, err := json.Marshal(struct {
		AccessToken string            `json:"accessToken"`
		DefaultUser string            `json:"defaultUser"`
		EnvVars     map[string]string `json:"envVars,omitempty"`
	}{req.AccessToken, req.DefaultUser, req.EnvVars})
	if err != nil {
		return nil, errors.New("envdinit: failed to encode the init request")
	}

	header, err := i.call(ctx, base, req.Endpoint, http.MethodPost, "/init", "", payload, http.StatusNoContent)
	if err != nil {
		return nil, err
	}
	version := header.Get(versionHeader)
	if version != req.ExpectedEnvdVersion {
		return nil, errors.New("envdinit: envd reported an unexpected version")
	}
	var defaults struct {
		User string `json:"user"`
	}
	if json.Unmarshal([]byte(header.Get(defaultsHeader)), &defaults) != nil || defaults.User != req.DefaultUser {
		return nil, errors.New("envdinit: envd did not apply the default user")
	}
	if _, err := i.call(ctx, base, req.Endpoint, http.MethodGet, "/metrics", req.AccessToken, nil, http.StatusOK); err != nil {
		return nil, fmt.Errorf("%w with the access token", err)
	}
	if _, err := i.call(ctx, base, req.Endpoint, http.MethodGet, "/metrics", wrongToken(req.AccessToken), nil, http.StatusUnauthorized); err != nil {
		return nil, fmt.Errorf("%w with a wrong access token", err)
	}
	if _, err := i.call(ctx, base, req.Endpoint, http.MethodGet, "/metrics", "", nil, http.StatusUnauthorized); err != nil {
		return nil, fmt.Errorf("%w without the access token", err)
	}
	return &adapter.EnvdInitResult{EnvdVersion: version}, nil
}

// wrongToken returns a token that differs from token but has the same length and
// uses only hex digits, like a derived token. A peer that checks only the format
// therefore accepts it and fails the probe.
func wrongToken(token string) string {
	wrong := strings.Repeat("0", len(token))
	if wrong == token {
		wrong = strings.Repeat("1", len(token))
	}
	return wrong
}

// call sends one request and returns the response header if the status is want.
func (i *Initializer) call(ctx context.Context, base *url.URL, ep *native.Endpoint, method, path, token string, payload []byte, want int) (http.Header, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	r, err := http.NewRequestWithContext(ctx, method, base.JoinPath(path).String(), body)
	if err != nil {
		return nil, fmt.Errorf("envdinit: %s %s: invalid request", method, path)
	}
	r.GetBody = nil // Without it, net/http cannot resend the body.
	for k, v := range ep.Headers {
		r.Header.Set(k, v)
	}
	// Route headers must not decide whether a request is authenticated to envd.
	r.Header.Del(accessTokenHeader)
	if token != "" {
		r.Header.Set(accessTokenHeader, token)
	}
	if payload != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	resp, err := i.client.Do(r)
	if err != nil {
		// The *url.Error from net/http contains the endpoint URL.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("envdinit: %s %s: %w", method, path, ctxErr)
		}
		return nil, fmt.Errorf("envdinit: %s %s: request failed", method, path)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != want {
		return nil, fmt.Errorf("envdinit: %s %s returned %d", method, path, resp.StatusCode)
	}
	return resp.Header, nil
}
