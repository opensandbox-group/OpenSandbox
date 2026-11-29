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

package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadRestConfig_RespectsContextOverride(t *testing.T) {
	kcPath := filepath.Join(t.TempDir(), "kubeconfig")
	kubeconfigYAML := `apiVersion: v1
kind: Config
current-context: ctx-a
clusters:
- name: cluster-a
  cluster:
    server: https://cluster-a.example.com:6443
- name: cluster-b
  cluster:
    server: https://cluster-b.example.com:6443
users:
- name: user-a
  user:
    token: token-a
- name: user-b
  user:
    token: token-b
contexts:
- name: ctx-a
  context:
    cluster: cluster-a
    user: user-a
- name: ctx-b
  context:
    cluster: cluster-b
    user: user-b
`
	require.NoError(t, os.WriteFile(kcPath, []byte(kubeconfigYAML), 0o600))

	cfgDefault, err := LoadRestConfig(kcPath, "")
	require.NoError(t, err)
	require.Equal(t, "https://cluster-a.example.com:6443", cfgDefault.Host)

	cfgOverride, err := LoadRestConfig(kcPath, "ctx-b")
	require.NoError(t, err)
	require.Equal(t, "https://cluster-b.example.com:6443", cfgOverride.Host)

	kcOverride, err := LoadKubeClientsWithContext(kcPath, "ctx-b")
	require.NoError(t, err)
	require.Equal(t, "https://cluster-b.example.com:6443", kcOverride.RestConfig.Host)
	require.NotNil(t, kcOverride.Clientset)

	_, err = LoadRestConfig(kcPath, "does-not-exist")
	require.Error(t, err)
	require.Contains(t, err.Error(), "does-not-exist")
}

func TestCrossCompileArgsStripsDebugSymbols(t *testing.T) {
	args := crossCompileArgs("/tmp/opensandbox-bench-linux-amd64")
	require.Contains(t, args, "-trimpath")
	require.Contains(t, args, "-ldflags")
	require.Contains(t, args, "-s -w")
	require.Equal(t, []string{
		"build", "-trimpath", "-ldflags", "-s -w", "-o", "/tmp/opensandbox-bench-linux-amd64", "./cmd/opensandbox-bench",
	}, args)
}
