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

package envdinit

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/e2b-shim/internal/fakeenvd"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/adapter"
	"github.com/alibaba/opensandbox/e2b-shim/pkg/native"
)

const (
	initCall  = "POST /init"
	probeCall = "GET /metrics"
)

var (
	allCalls = []string{initCall, probeCall, probeCall, probeCall}
	// Derived tokens are 64 lowercase hex characters.
	testToken = strings.Repeat("ab", 32)
)

func initRequest(target string) adapter.EnvdInitRequest {
	return adapter.EnvdInitRequest{
		SandboxID: "sbx-1", AccessToken: testToken, ExpectedEnvdVersion: fakeenvd.DefaultVersion, DefaultUser: "user",
		Endpoint: &native.Endpoint{URL: target, Headers: map[string]string{"OpenSandbox-Ingress-To": "test-route"}},
		EnvVars:  map[string]string{"NAME": "test-value"},
	}
}

func TestInitialize(t *testing.T) {
	for _, tt := range []struct {
		name     string
		cfg      fakeenvd.Config
		oldToken string
		wantErr  string
		requests []string
	}{
		{"success", fakeenvd.Config{}, "", "", allCalls},
		{"same token already set", fakeenvd.Config{}, testToken, "", allCalls},
		{"another token already set", fakeenvd.Config{}, "old-token", "POST /init returned 401", []string{initCall}},
		{"wrong version", fakeenvd.Config{Version: "0.7.9"}, "", "unexpected version", []string{initCall}},
		{"default user ignored", fakeenvd.Config{IgnoreDefaultUser: true}, "", "did not apply the default user", []string{initCall}},
		{"lost reply is not resent", fakeenvd.Config{DropInitResponse: true}, "", "POST /init: request failed", []string{initCall}},
		{"restart drops the token", fakeenvd.Config{RestartAfterInit: true}, "", "returned 200 with a wrong access token", []string{initCall, probeCall, probeCall}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			envd := fakeenvd.New(tt.cfg)
			skip := 0
			if tt.oldToken != "" {
				envd.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/init", strings.NewReader(`{"accessToken":"`+tt.oldToken+`"}`)))
				skip = 1
			}
			srv := httptest.NewServer(envd)
			defer srv.Close()
			res, err := New(nil).Initialize(context.Background(), initRequest(srv.URL))
			if got := envd.Requests()[skip:]; !slices.Equal(got, tt.requests) {
				t.Errorf("requests = %v, want %v", got, tt.requests)
			}
			if tt.wantErr != "" {
				if err == nil || res != nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("result = %v, error = %v, want error containing %q", res, err, tt.wantErr)
				}
				return
			}
			if err != nil || res == nil || res.EnvdVersion != fakeenvd.DefaultVersion {
				t.Fatalf("result = %v, error = %v", res, err)
			}
			if envd.EnvVars()["NAME"] != "test-value" {
				t.Error("environment not applied")
			}
		})
	}
}

func TestRequestsUseTheNativeRoute(t *testing.T) {
	type seen struct{ method, uri, route, token, contentType, body string }
	var got []seen
	envd := fakeenvd.New(fakeenvd.Config{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, seen{r.Method, r.RequestURI, r.Header.Get("OpenSandbox-Ingress-To"), r.Header.Get("X-Access-Token"), r.Header.Get("Content-Type"), string(body)})
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/a/b")
		envd.ServeHTTP(w, r)
	}))
	defer srv.Close()

	req := initRequest(srv.URL + "/a%2Fb/?sig=x%2By")
	// A token supplied with the route must not reach envd.
	req.Endpoint.Headers["x-access-token"] = "route-token"
	if _, err := New(nil).Initialize(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	want := []seen{
		{"POST", "/a%2Fb/init?sig=x%2By", "test-route", "", "application/json", `{"accessToken":"` + testToken + `","defaultUser":"user","envVars":{"NAME":"test-value"}}`},
		{"GET", "/a%2Fb/metrics?sig=x%2By", "test-route", testToken, "", ""},
		{"GET", "/a%2Fb/metrics?sig=x%2By", "test-route", strings.Repeat("0", 64), "", ""},
		{"GET", "/a%2Fb/metrics?sig=x%2By", "test-route", "", "", ""},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("requests:\n got %+v\nwant %+v", got, want)
	}
}

func TestUnconfirmedDefaultUserStopsInitialization(t *testing.T) {
	for _, defaults := range []string{"", "{", `{}`, `{"user":"User"}`, `{"user":"root","fallback":true}`} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("X-Envd-Version", fakeenvd.DefaultVersion)
			w.Header().Set("X-Envd-Defaults", defaults)
			w.WriteHeader(http.StatusNoContent)
		}))
		_, err := New(nil).Initialize(context.Background(), initRequest(srv.URL))
		srv.Close()
		if err == nil || err.Error() != "envdinit: envd did not apply the default user" || calls.Load() != 1 {
			t.Errorf("defaults %q: error = %v, calls = %d", defaults, err, calls.Load())
		}
	}
}

func TestUnexpectedStatusStopsInitialization(t *testing.T) {
	for _, tt := range []struct {
		name         string
		step, status int
	}{
		{"init 200", 1, 200}, {"init redirect", 1, 307}, {"init 503", 1, 503},
		{"token rejected", 2, 401}, {"token redirect", 2, 302}, {"token 502", 2, 502},
		{"wrong token 200", 3, 200}, {"wrong token redirect", 3, 302}, {"wrong token 403", 3, 403},
		{"no token 200", 4, 200}, {"no token redirect", 4, 302}, {"no token 403", 4, 403}, {"no token 503", 4, 503},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls, redirected atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
			defer target.Close()
			envd := fakeenvd.New(fakeenvd.Config{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if int(calls.Add(1)) == tt.step {
					w.Header().Set("Location", target.URL)
					w.Header().Set("X-Envd-Version", fakeenvd.DefaultVersion)
					w.WriteHeader(tt.status)
					return
				}
				envd.ServeHTTP(w, r)
			}))
			defer srv.Close()
			res, err := New(nil).Initialize(context.Background(), initRequest(srv.URL))
			if err == nil || res != nil || int(calls.Load()) != tt.step || redirected.Load() != 0 {
				t.Fatalf("result = %v, error = %v, calls = %d, redirected = %d", res, err, calls.Load(), redirected.Load())
			}
		})
	}
}

// A peer that checks only the token's format does not enforce it.
func TestFormatCheckIsNotEnforcement(t *testing.T) {
	format := regexp.MustCompile("^[0-9a-f]{64}$")
	for _, token := range []string{testToken, strings.Repeat("0", 64)} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Envd-Version", fakeenvd.DefaultVersion)
			w.Header().Set("X-Envd-Defaults", `{"user":"user"}`)
			switch {
			case r.URL.Path == "/init":
				w.WriteHeader(http.StatusNoContent)
			case !format.MatchString(r.Header.Get("X-Access-Token")):
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		req := initRequest(srv.URL)
		req.AccessToken = token
		_, err := New(nil).Initialize(context.Background(), req)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "returned 200 with a wrong access token") {
			t.Errorf("token %.4s...: error = %v", token, err)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNewIsolatesTheClient(t *testing.T) {
	var conns atomic.Int32
	envd := fakeenvd.New(fakeenvd.Config{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			t.Error("cookie sent to envd")
		}
		w.Header().Set("Set-Cookie", "a=b")
		envd.ServeHTTP(w, r)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{}
	client := &http.Client{Transport: transport, Jar: jar}
	if _, err := New(client).Initialize(context.Background(), initRequest(srv.URL)); err != nil {
		t.Fatal(err)
	}
	if conns.Load() != int32(len(allCalls)) {
		t.Errorf("connections = %d, want one per request", conns.Load())
	}
	if transport.DisableKeepAlives || client.Jar == nil || client.CheckRedirect != nil || client.Timeout != 0 {
		t.Error("New changed the caller's client")
	}
}

func TestProxyIsOptIn(t *testing.T) {
	if New(nil).client.Transport.(*http.Transport).Proxy != nil || New(&http.Client{}).client.Transport.(*http.Transport).Proxy != nil {
		t.Error("default transport uses the environment proxy")
	}
	explicit := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: "proxy.invalid"})}
	if New(&http.Client{Transport: explicit}).client.Transport.(*http.Transport).Proxy == nil {
		t.Error("explicit proxy ignored")
	}
}

func TestInvalidRequestsSendNothing(t *testing.T) {
	var calls atomic.Int32
	i := New(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected request")
	})})
	for name, change := range map[string]func(*adapter.EnvdInitRequest){
		"no endpoint":    func(r *adapter.EnvdInitRequest) { r.Endpoint = nil },
		"no token":       func(r *adapter.EnvdInitRequest) { r.AccessToken = "" },
		"no version":     func(r *adapter.EnvdInitRequest) { r.ExpectedEnvdVersion = "" },
		"no user":        func(r *adapter.EnvdInitRequest) { r.DefaultUser = "" },
		"unparsable URL": func(r *adapter.EnvdInitRequest) { r.Endpoint.URL = "http://private.invalid/%zz" },
	} {
		t.Run(name, func(t *testing.T) {
			req := initRequest("http://private.invalid")
			change(&req)
			if _, err := i.Initialize(context.Background(), req); err == nil || strings.Contains(err.Error(), "private") {
				t.Fatalf("error = %v", err)
			}
		})
	}
	for _, zero := range []*Initializer{nil, {}} {
		if _, err := zero.Initialize(context.Background(), initRequest("http://private.invalid")); err == nil {
			t.Fatal("zero value accepted")
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("requests sent = %d", calls.Load())
	}
}

func TestTransportErrorsAreRedactedAndNotRetried(t *testing.T) {
	var calls int
	i := New(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.GetBody != nil {
			t.Error("init body can be resent")
		}
		body, _ := io.ReadAll(r.Body)
		return nil, errors.New(r.URL.String() + r.Header.Get("OpenSandbox-Ingress-To") + string(body))
	})})
	_, err := i.Initialize(context.Background(), initRequest("http://private.invalid/?sig=secret"))
	if err == nil || err.Error() != "envdinit: POST /init: request failed" || calls != 1 {
		t.Fatalf("error = %v, calls = %d", err, calls)
	}
}

func TestTimeouts(t *testing.T) {
	var calls atomic.Int32
	hang := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	if got := New(nil).client.Timeout; got != DefaultRequestTimeout {
		t.Errorf("default timeout = %v", got)
	}
	if _, err := New(&http.Client{Transport: hang, Timeout: 10 * time.Millisecond}).Initialize(context.Background(), initRequest("http://private.invalid")); err == nil {
		t.Error("client timeout ignored")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := New(&http.Client{Transport: hang}).Initialize(ctx, initRequest("http://private.invalid")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want the context deadline", err)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d, want one per attempt", calls.Load())
	}
}
