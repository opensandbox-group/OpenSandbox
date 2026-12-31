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
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/stretchr/testify/require"
)

const credentialVaultDefaultTargetHost = "credential-vault-e2e.opensandbox.test"

var credentialVaultSecrets = map[string]string{
	"bearer-token":           "vault-bearer-token",
	"runtime-token":          "vault-runtime-token",
	"runtime-token-replaced": "vault-runtime-token-replaced",
}

// Thin Go SDK Credential Vault serialization and live header-injection smoke test.
// Full auth-type, placeholder-substitution, and streaming-body matrices run in tests/python.
func TestCredentialVaultSDKContract_CreateInjectAndPatch(t *testing.T) {
	targetIP := credentialVaultTargetIP(t)
	ctx, sb := createCredentialVaultSandbox(t, targetIP)

	state, err := sb.CreateCredentialVault(ctx, opensandbox.CredentialVaultCreateRequest{
		Credentials: credentialVaultCredentials("bearer-token"),
		Bindings: []opensandbox.CredentialBinding{
			credentialVaultBinding("bearer", "/bearer", opensandbox.CredentialAuth{
				Type:       opensandbox.CredentialAuthBearer,
				Credential: "bearer-token",
			}),
		},
	})
	require.NoError(t, err)
	require.Equal(t, 1, state.Revision)

	payload, err := json.Marshal(state)
	require.NoError(t, err)
	require.NotContains(t, string(payload), credentialVaultSecrets["bearer-token"])

	bearerResp := credentialVaultCurlJSON(t, ctx, sb, targetIP, "/bearer", true)
	require.Equal(t, true, bearerResp["ok"])
	require.Equal(t, "bearer", bearerResp["case"])

	patched, err := sb.PatchCredentialVault(ctx, opensandbox.CredentialVaultPatchRequest{
		ExpectedRevision: intPtr(state.Revision),
		Credentials: &opensandbox.CredentialMutationSet{
			Add: credentialVaultCredentials("runtime-token"),
		},
		Bindings: &opensandbox.CredentialBindingMutationSet{
			Add: []opensandbox.CredentialBinding{
				credentialVaultBinding("runtime-added", "/runtime-added", opensandbox.CredentialAuth{
					Type:       opensandbox.CredentialAuthAPIKey,
					Name:       "X-Runtime-Token",
					Credential: "runtime-token",
				}),
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 2, patched.Revision)

	addedResp := credentialVaultCurlJSON(t, ctx, sb, targetIP, "/runtime-added", true)
	require.Equal(t, true, addedResp["ok"])
}

func credentialVaultTargetHost() string {
	if host := os.Getenv("OPENSANDBOX_CREDENTIAL_VAULT_E2E_TARGET_HOST"); host != "" {
		return host
	}
	return credentialVaultDefaultTargetHost
}

func credentialVaultTargetIP(t *testing.T) string {
	t.Helper()
	targetIP := os.Getenv("OPENSANDBOX_CREDENTIAL_VAULT_E2E_TARGET_IP")
	if targetIP == "" {
		t.Skip("set OPENSANDBOX_CREDENTIAL_VAULT_E2E_TARGET_IP to run Credential Vault E2E")
	}
	return targetIP
}

func createCredentialVaultSandbox(t *testing.T, targetIP string) (context.Context, *opensandbox.Sandbox) {
	t.Helper()
	image := os.Getenv("OPENSANDBOX_CREDENTIAL_VAULT_E2E_SANDBOX_IMAGE")
	if image == "" {
		image = getSandboxImage()
	}

	config := connectionConfigForStreaming(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)

	sb, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
		Image:          image,
		ResourceLimits: getE2eSandboxResource(),
		ReadyTimeout:   90 * time.Second,
		NetworkPolicy: &opensandbox.NetworkPolicy{
			DefaultAction: "deny",
			Egress: []opensandbox.NetworkRule{
				{Action: "allow", Target: credentialVaultTargetHost()},
				{Action: "allow", Target: targetIP},
			},
		},
		CredentialProxy: &opensandbox.CredentialProxyConfig{Enabled: true},
		Metadata:        map[string]string{"opensandbox.e2e": "credential-vault"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sb.Kill(context.Background()); _ = sb.Close() })
	return ctx, sb
}

func credentialVaultCredentials(names ...string) []opensandbox.Credential {
	credentials := make([]opensandbox.Credential, 0, len(names))
	for _, name := range names {
		credentials = append(credentials, opensandbox.Credential{
			Name: name,
			Source: opensandbox.InlineCredentialSource{
				Type:  opensandbox.CredentialSourceInline,
				Value: credentialVaultSecrets[name],
			},
		})
	}
	return credentials
}

func credentialVaultBinding(name, path string, auth opensandbox.CredentialAuth) opensandbox.CredentialBinding {
	return opensandbox.CredentialBinding{
		Name: name,
		Match: opensandbox.CredentialMatch{
			Schemes: []opensandbox.CredentialScheme{opensandbox.CredentialSchemeHTTP},
			Hosts:   []string{credentialVaultTargetHost()},
			Methods: []string{"GET"},
			Paths:   []string{path},
		},
		Auth: auth,
	}
}

func credentialVaultCurlJSON(
	t *testing.T,
	ctx context.Context,
	sb *opensandbox.Sandbox,
	targetIP string,
	path string,
	failOnHTTPError bool,
) map[string]any {
	t.Helper()
	failFlag := ""
	if failOnHTTPError {
		failFlag = "--fail "
	}
	host := credentialVaultTargetHost()
	cmd := fmt.Sprintf(
		"curl %s--silent --show-error --connect-timeout 5 --max-time 20 --resolve %s:80:%s http://%s%s",
		failFlag, host, targetIP, host, path,
	)
	for _, secret := range credentialVaultSecrets {
		require.NotContains(t, cmd, secret)
	}
	execRes, err := sb.RunCommand(ctx, cmd, nil)
	require.NoError(t, err)
	require.Nil(t, execRes.Error)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(execRes.Text())), &decoded))
	return decoded
}

func intPtr(v int) *int {
	return &v
}
