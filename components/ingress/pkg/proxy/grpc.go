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
	"mime"
	"net/http"
	"strings"
)

// isGRPCRequest reports whether r is native gRPC: HTTP/2 with an
// application/grpc or application/grpc+<codec> content type.
func isGRPCRequest(r *http.Request) bool {
	if r.ProtoMajor != 2 {
		return false
	}
	raw := r.Header.Get("Content-Type")
	if raw == "" {
		return false
	}
	if raw == "application/grpc" || raw == "application/grpc+proto" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return false
	}
	return mediaType == "application/grpc" || strings.HasPrefix(mediaType, "application/grpc+")
}

// closeRequestWithResponse makes closing the response body close the client's
// request body first. A gRPC server can end a stream while the client may still
// send. Closing the response then waits for the transport to stop reading the
// request, and ReverseProxy in Go 1.26 keeps the transport from closing it
// (golang/go#78973), so the stream would stay open until the client ends it.
// Go 1.27 no longer does that; remove this when the ingress is built with it.
func closeRequestWithResponse(r *http.Request, response *http.Response) {
	upstream := response.Body
	response.Body = bodyWithClose{Reader: upstream, closeFn: func() error {
		_ = r.Body.Close()
		return upstream.Close()
	}}
}
