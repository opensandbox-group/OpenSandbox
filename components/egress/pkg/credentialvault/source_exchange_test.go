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

package credentialvault

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExchangeSourceFactoryAcceptsSupportedEndpoints(t *testing.T) {
	for _, tc := range []struct{ endpoint, identity string }{
		{"unix:///run/spi/spi.sock", "unix:///run/spi/spi.sock"},
		{"unix:///run/spi/../spi/%73pi.sock", "unix:///run/spi/spi.sock"},
		{"https://header-resolver.internal", "credential-resolver@https://header-resolver.internal"},
		{"https://resolver.internal:8443", "credential-resolver@https://resolver.internal:8443"},
		{"https://resolver.internal/prefix", "credential-resolver@https://resolver.internal/prefix"},
		{"https://Resolver.Internal:0443/%70refix", "credential-resolver@https://resolver.internal/prefix"},
		{"https://resolver.internal/other", "credential-resolver@https://resolver.internal/other"},
		{"https://resolver.internal/", "credential-resolver@https://resolver.internal"},
		{"https://Resolver.INTERNAL:443", "credential-resolver@https://resolver.internal"},
		{"http://127.0.0.1:9000", "credential-resolver@http://127.0.0.1:9000"},
		{"http://localhost:8080/egress", "credential-resolver@http://localhost:8080/egress"},
		{"http://[::1]:9000", "credential-resolver@http://[::1]:9000"},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			source, err := NewSourceRegistry().Create(mustMarshal(map[string]string{"type": "exchange", "endpoint": tc.endpoint}))
			require.NoError(t, err)
			require.Equal(t, "exchange", source.Type())
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(tc.identity))), source.(*exchangeSource).resolverKey)
		})
	}
}

func TestExchangeSourceFactoryRejects(t *testing.T) {
	tests := []struct {
		name   string
		source string
	}{
		{"empty endpoint", `{"type":"exchange","endpoint":""}`},
		{"http scheme", `{"type":"exchange","endpoint":"http://resolver.internal"}`},
		{"bare host", `{"type":"exchange","endpoint":"resolver.internal:8443"}`},
		{"empty host", `{"type":"exchange","endpoint":"https://:443"}`},
		{"port out of range", `{"type":"exchange","endpoint":"https://resolver.internal:70000"}`},
		{"port zero", `{"type":"exchange","endpoint":"https://resolver.internal:0"}`},
		{"query string", `{"type":"exchange","endpoint":"https://resolver.internal/prefix?debug=1"}`},
		{"fragment", `{"type":"exchange","endpoint":"https://resolver.internal/prefix#section"}`},
		// The transport-side validator (parseResolverEndpoint) rejects a
		// trailing-slash prefix; admission must agree so the vault write
		// fails instead of every resolve turning into a 503.
		{"https trailing slash prefix", `{"type":"exchange","endpoint":"https://resolver.corp/api/"}`},
		{"https trailing slash only path", `{"type":"exchange","endpoint":"https://resolver.corp/api//"}`},
		{"unix relative path", `{"type":"exchange","endpoint":"unix://spi.sock"}`},
		{"unix empty path", `{"type":"exchange","endpoint":"unix:///"}`},
		{"unknown field", `{"type":"exchange","endpoint":"unix:///run/spi.sock","value":"secret"}`},
		{"missing endpoint", `{"type":"exchange"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewSourceRegistry().Create(json.RawMessage(tc.source))
			require.Error(t, err)
			require.Contains(t, err.Error(), "exchange credential")
		})
	}
}

func TestExchangeSourceResolveNeverTouchesTheNetwork(t *testing.T) {
	source, err := exchangeSourceFactory(mustMarshal(map[string]string{"type": "exchange", "endpoint": "unix:///run/spi/spi.sock"}))
	require.NoError(t, err)
	value, err := source.Resolve(context.Background())
	require.Error(t, err)
	require.Empty(t, value)
	require.Contains(t, err.Error(), "cannot be resolved inline")
}
