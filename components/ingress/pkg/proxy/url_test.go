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
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
)

func TestResolveRealHostJoinsEndpointAndPort(t *testing.T) {
	tests := []struct {
		endpoint string
		want     string
	}{
		{endpoint: "10.0.0.5", want: "10.0.0.5:8080"},
		{endpoint: "sandbox.svc.cluster.local", want: "sandbox.svc.cluster.local:8080"},
		// Pod IPs in IPv6 and dual-stack clusters must be bracketed.
		{endpoint: "fd00::5", want: "[fd00::5]:8080"},
	}
	for _, tt := range tests {
		t.Run(tt.endpoint, func(t *testing.T) {
			host := &sandboxHost{
				endpoint:   tt.endpoint,
				port:       8080,
				info:       &sandbox.EndpointInfo{Endpoint: tt.endpoint},
				requestURI: "/x",
			}

			target, _, err := (&Proxy{}).resolveRealHost(host, &url.URL{Path: "/x"})
			require.NoError(t, err)
			assert.Equal(t, tt.want, target.Host)

			// The WebSocket path re-parses the target as a URL string.
			reparsed, err := url.Parse("ws://" + target.Host + "/x")
			require.NoError(t, err)
			assert.Equal(t, tt.endpoint, reparsed.Hostname())
		})
	}
}
