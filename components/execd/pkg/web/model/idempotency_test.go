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

package model

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func decodeRunCommandRequest(t *testing.T, body string) RunCommandRequest {
	t.Helper()
	var request RunCommandRequest
	require.NoError(t, json.Unmarshal([]byte(body), &request))
	return request
}

func TestIdempotencyFingerprintIgnoresEncodingDifferences(t *testing.T) {
	base := decodeRunCommandRequest(t, `{"command":"echo hi","background":true,"envs":{"A":"1","B":"2"}}`)
	for name, body := range map[string]string{
		"field order": `{"envs":{"A":"1","B":"2"},"background":true,"command":"echo hi"}`,
		"env order":   `{"command":"echo hi","background":true,"envs":{"B":"2","A":"1"}}`,
	} {
		require.Equal(t, base.IdempotencyFingerprint(), decodeRunCommandRequest(t, body).IdempotencyFingerprint(), name)
	}

	noEnvs := decodeRunCommandRequest(t, `{"command":"echo hi","background":true}`)
	emptyEnvs := decodeRunCommandRequest(t, `{"command":"echo hi","background":true,"envs":{}}`)
	require.Equal(t, noEnvs.IdempotencyFingerprint(), emptyEnvs.IdempotencyFingerprint())
}

func TestIdempotencyFingerprintDistinguishesRequests(t *testing.T) {
	bodies := []string{
		`{"command":"echo hi","background":true}`,
		`{"command":"echo bye","background":true}`,
		`{"argv":["echo","hi"],"background":true}`,
		`{"command":"echo hi","background":true,"cwd":"/tmp"}`,
		`{"command":"echo hi","background":true,"timeout":1000}`,
		`{"command":"echo hi","background":true,"uid":0}`,
		`{"command":"echo hi","background":true,"uid":0,"gid":0}`,
		`{"command":"echo hi","background":true,"envs":{"A":"1"}}`,
		`{"command":"echo hi","background":true,"envs":{"A":"2"}}`,
	}
	seen := make(map[string]string, len(bodies))
	for _, body := range bodies {
		fingerprint := decodeRunCommandRequest(t, body).IdempotencyFingerprint()
		previous, ok := seen[fingerprint]
		require.False(t, ok, "%s and %s have the same fingerprint", previous, body)
		seen[fingerprint] = body
	}
}

func TestIdempotencyKeyFromHeader(t *testing.T) {
	for _, tc := range []struct {
		name    string
		values  []string
		want    string
		wantErr bool
	}{
		{name: "absent"},
		{name: "valid", values: []string{"8e0f6c9a-retry"}, want: "8e0f6c9a-retry"},
		{name: "space allowed", values: []string{"job 42"}, want: "job 42"},
		{name: "maximum length", values: []string{strings.Repeat("k", MaxIdempotencyKeyLength)}, want: strings.Repeat("k", MaxIdempotencyKeyLength)},
		{name: "empty", values: []string{""}, wantErr: true},
		{name: "too long", values: []string{strings.Repeat("k", MaxIdempotencyKeyLength+1)}, wantErr: true},
		{name: "control character", values: []string{"a\tb"}, wantErr: true},
		{name: "non-ASCII", values: []string{"clé"}, wantErr: true},
		{name: "repeated", values: []string{"a", "b"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{}
			for _, value := range tc.values {
				header.Add(IdempotencyKeyHeader, value)
			}
			got, err := IdempotencyKeyFromHeader(header)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
