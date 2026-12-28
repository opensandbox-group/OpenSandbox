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

package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestWriteIngressError(t *testing.T) {
	for _, status := range []int{
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			writer := httptest.NewRecorder()
			writeIngressError(writer, httptest.NewRequest(http.MethodGet, "/", nil), errors.New("route unavailable"), status)
			if writer.Code != status || writer.Body.String() != "OpenSandbox Ingress: route unavailable\n" {
				t.Fatalf("response = %d %q", writer.Code, writer.Body.String())
			}
			wantRetry := ""
			if status == http.StatusServiceUnavailable {
				wantRetry = "1"
			}
			if got := writer.Header().Get("Retry-After"); got != wantRetry {
				t.Fatalf("Retry-After = %q, want %q", got, wantRetry)
			}
		})
	}
}

func TestServeHTTPPanicRecoveryRedactsInternalDetailsAndSupportsGRPC(t *testing.T) {
	const secretPanic = "sensitive internal pointer 0xc000deadbeef"

	t.Run("plain HTTP gets generic 502 without panic text", func(t *testing.T) {
		p := NewProxy(stubNoSecureProvider{}, ModeHeader, nil, nil, nil)
		p.httpTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			panic(secretPanic)
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://sandbox-8080.example.com/", nil)
		p.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
		}
		if strings.Contains(rec.Body.String(), secretPanic) {
			t.Fatalf("response body leaked internal panic detail: %q", rec.Body.String())
		}
		if rec.Body.String() != "OpenSandbox Ingress: internal proxy error\n" {
			t.Fatalf("body = %q", rec.Body.String())
		}
	})

	t.Run("native gRPC gets trailers-only Unavailable without panic text", func(t *testing.T) {
		p := NewProxy(stubNoSecureProvider{}, ModeHeader, nil, nil, nil)
		p.grpcTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			panic(errors.New(secretPanic))
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "http://sandbox-8080.example.com/pkg.Svc/Call", io.NopCloser(strings.NewReader("")))
		req.ProtoMajor = 2
		req.Proto = "HTTP/2.0"
		req.Header.Set("Content-Type", "application/grpc")
		req = req.WithContext(context.Background())
		p.ServeHTTP(rec, req)

		msg, _ := url.PathUnescape(rec.Header().Get("Grpc-Message"))
		if rec.Code != http.StatusOK || rec.Header().Get("Grpc-Status") != "14" {
			t.Fatalf("gRPC panic response = HTTP %d Grpc-Status=%q", rec.Code, rec.Header().Get("Grpc-Status"))
		}
		if strings.Contains(msg, secretPanic) || msg != "OpenSandbox Ingress: internal proxy error" {
			t.Fatalf("Grpc-Message = %q", msg)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("trailers-only gRPC response wrote body %q", rec.Body.String())
		}
	})
}
