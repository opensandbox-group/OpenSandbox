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
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"

	slogger "github.com/alibaba/opensandbox/internal/logger"
	"go.opentelemetry.io/otel/propagation"

	"github.com/alibaba/opensandbox/ingress/pkg/signature"
)

type httpProxy struct {
	responseObservers  []func(*http.Response)
	errorObserver      func(error)
	transport          http.RoundTripper
	interceptDialRetry func(*http.Request, error) bool
}

func (hp *httpProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	targetURL := *r.URL

	proxy := hp.newReverseProxy(&targetURL)

	proxy.ServeHTTP(w, r)
}

// An HTTP forward proxy uses the absolute request target, which net/http
// builds from Request.Host. CONNECT and SOCKS tunnels dial URL.Host directly.
func (hp *httpProxy) usesForwardProxy(req *http.Request) bool {
	if req.URL.Scheme != httpScheme {
		return false
	}
	transport := hp.transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	tr, ok := transport.(*http.Transport)
	if !ok || tr.Proxy == nil {
		return false
	}
	proxyURL, err := tr.Proxy(req)
	return err == nil && proxyURL != nil && proxyURL.Scheme != "socks5" && proxyURL.Scheme != "socks5h"
}

func (hp *httpProxy) newReverseProxy(targetURL *url.URL) *httputil.ReverseProxy {
	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			rewriteRequestURL(req, targetURL)
			if req.Host != targetURL.Host && hp.usesForwardProxy(req) {
				req.Host = targetURL.Host
			}
			req.Header.Del(SandboxIngress)
			req.Header.Del(DeprecatedSandboxIngress)
			req.Header.Del(AccessRenew)
			req.Header.Del(SkipActivity)
			req.Header.Del(signature.OpenSandboxSecureAccessCanonical)
			ingressTracePropagator.Inject(req.Context(), propagation.HeaderCarrier(req.Header))
		},
	}
	if hp.transport != nil {
		proxy.Transport = hp.transport
	}
	proxy.ModifyResponse = func(response *http.Response) error {
		for _, observe := range hp.responseObservers {
			if observe != nil {
				observe(response)
			}
		}
		response.Header.Add(reverseProxyServerPowerBy, "OpenSandbox-ingress")
		return nil
	}
	// Avoid writing an error body into an already-streaming response.
	proxy.ErrorHandler = func(rw http.ResponseWriter, req *http.Request, err error) {
		if req.Context().Err() == nil && hp.interceptDialRetry != nil && hp.interceptDialRetry(req, err) {
			return
		}
		Logger.With(
			slogger.Field{Key: "error", Value: fmt.Sprintf("%v", err)},
			slogger.Field{Key: "uri", Value: req.RequestURI},
			slogger.Field{Key: "method", Value: req.Method},
		).Errorf("ingress: reverse proxy upstream error")
		if req.Context().Err() == nil && hp.errorObserver != nil {
			if config := fastPathDialConfigFromContext(req.Context()); config == nil || !config.alreadyNotified() {
				hp.errorObserver(err)
			}
		}

		// Attempt to set 502; this is a no-op if headers are already sent.
		if isGRPCRequest(req) {
			writeGRPCTrailersOnly(rw, http.StatusBadGateway, "OpenSandbox Ingress: upstream unavailable")
			return
		}
		rw.WriteHeader(http.StatusBadGateway)
	}
	return proxy
}
