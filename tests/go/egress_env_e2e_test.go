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

package e2e

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/stretchr/testify/require"
)

func TestEgressEnv_ReservedVarReturns400(t *testing.T) {
	config := getConnectionConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client := opensandbox.NewLifecycleClient(config.GetProtocol()+"://"+config.GetDomain()+"/v1", config.GetAPIKey())

	_, err := client.CreateSandbox(ctx, opensandbox.CreateSandboxRequest{
		Image:      &opensandbox.ImageSpec{URI: getSandboxImage()},
		Entrypoint: []string{"tail", "-f", "/dev/null"},
		ResourceLimits: opensandbox.ResourceLimits{
			"cpu":    "500m",
			"memory": "256Mi",
		},
		Env: map[string]string{
			"OPENSANDBOX_EGRESS_RULES": "should-be-rejected",
		},
		NetworkPolicy: &opensandbox.NetworkPolicy{
			DefaultAction: "allow",
		},
	})
	require.Error(t, err)

	var apiErr *opensandbox.APIError
	require.True(t, errors.As(err, &apiErr), "expected APIError, got %T: %v", err, err)
	require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
}

func TestEgressEnv_SSLInsecureWithCredentialProxyReturns400(t *testing.T) {
	config := getConnectionConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client := opensandbox.NewLifecycleClient(config.GetProtocol()+"://"+config.GetDomain()+"/v1", config.GetAPIKey())

	_, err := client.CreateSandbox(ctx, opensandbox.CreateSandboxRequest{
		Image:      &opensandbox.ImageSpec{URI: getSandboxImage()},
		Entrypoint: []string{"tail", "-f", "/dev/null"},
		ResourceLimits: opensandbox.ResourceLimits{
			"cpu":    "500m",
			"memory": "256Mi",
		},
		Env: map[string]string{
			"OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE": "true",
		},
		NetworkPolicy: &opensandbox.NetworkPolicy{
			DefaultAction: "allow",
		},
		CredentialProxy: &opensandbox.CredentialProxyConfig{Enabled: true},
	})
	require.Error(t, err)

	var apiErr *opensandbox.APIError
	require.True(t, errors.As(err, &apiErr), "expected APIError, got %T: %v", err, err)
	require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
}
