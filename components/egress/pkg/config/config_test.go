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

package config

import (
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/stretchr/testify/require"
)

func TestAllEnvSpecsUniqueAndComplete(t *testing.T) {
	specs := AllEnvSpecs()
	require.NotEmpty(t, specs)
	seen := make(map[string]struct{}, len(specs))
	for _, s := range specs {
		require.NotEmpty(t, s.Key)
		require.NotEmpty(t, s.Category)
		require.NotEmpty(t, s.Type)
		require.NotEmpty(t, s.Description)
		_, dup := seen[s.Key]
		require.False(t, dup, "duplicate env spec key %q", s.Key)
		seen[s.Key] = struct{}{}
	}
}

func TestLoadAndDefaults(t *testing.T) {
	env := map[string]string{
		constants.EnvEgressProfile:          constants.ProfileFastSandbox,
		constants.EnvEgressMode:             constants.PolicyDnsNft,
		constants.EnvEgressLogLevel:         "debug",
		constants.EnvMitmproxyTransparent:   "true",
		constants.EnvMitmproxyPort:          "19000",
		constants.EnvMitmproxyScript:        "/a.py, /b.py",
		constants.EnvMaxEgressRules:         "512",
		constants.EnvRevisionTLSCapacity:    "2048",
		constants.EnvFSBInterceptionMode:    "all",
		constants.EnvScanConfig:             `{"mode":"quarantine"}`,
		constants.EnvUpstreamProxy:          "http://127.0.0.1:8888",
		constants.EnvUpstreamProxyAuth:      "Basic secret",
		constants.EnvCredentialProxySocket:  "/tmp/custom.sock",
		constants.EnvEgressVaultKeyringFile: "/etc/opensandbox/vault-keyring/keyring.json",
	}
	lookup := func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}

	cfg := Load(lookup)
	require.Equal(t, constants.ProfileFastSandbox, cfg.Profile)
	require.Equal(t, constants.PolicyDnsNft, cfg.RawMode)
	require.Equal(t, "debug", cfg.LogLevel)
	require.Equal(t, constants.DefaultEgressServerAddr, cfg.HTTPAddr)
	require.Equal(t, constants.DefaultFastSandboxServerAddr, cfg.FastSandboxAddr)
	require.True(t, cfg.MITM.Transparent)
	require.True(t, cfg.MITM.TransparentSet)
	require.Equal(t, 19000, cfg.MITM.Port)
	require.Equal(t, []string{"/a.py", "/b.py"}, cfg.MITM.ScriptPaths)
	require.Equal(t, 512, cfg.Policy.MaxRules)
	require.Equal(t, 2048, cfg.Revision.TLSCapacity)
	require.Equal(t, constants.DefaultRevisionRequestCapacity, cfg.Revision.RequestCapacity)
	require.Equal(t, "all", cfg.FastSandbox.InterceptionMode)
	require.True(t, cfg.FastSandbox.InterceptionModeSet)
	require.Equal(t, "/tmp/custom.sock", cfg.Vault.ProxySocket)
	require.Equal(t, "/etc/opensandbox/vault-keyring/keyring.json", cfg.FastSandbox.VaultKeyringFile)
	require.Equal(t, "Basic secret", cfg.UpstreamProxy.Auth)
	require.Equal(t, []string{constants.TelemetryMarkHex, constants.ContainmentMarkHex}, ScanControlMarks(lookup))
}

func TestMarksAreDisjointBits(t *testing.T) {
	marks := []uint32{
		constants.MarkValue,
		constants.FastSandboxAllowMarkValue,
		constants.ForwarderMarkValue,
		constants.TelemetryMarkValue,
		constants.ContainmentMarkValue,
		constants.BlockedWebhookMarkValue,
	}
	var combined uint32
	for _, m := range marks {
		require.NotZero(t, m)
		require.Zero(t, combined&m, "mark 0x%x overlaps existing mask 0x%x", m, combined)
		combined |= m
	}
}
