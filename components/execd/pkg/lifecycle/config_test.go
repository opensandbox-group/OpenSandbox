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

package lifecycle

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadConfigMaterializesEnvironmentConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "lifecycle.toml")
	t.Setenv(ConfigPathEnv, path)
	t.Setenv(ConfigEnv, `{
  "version": 1,
  "preStart": {"command": ["sh", "-c", "echo ready"], "timeoutSeconds": 5},
  "periodic": [{"name": "sync", "schedule": "@every 5m", "command": ["sync"]}]
}`)

	cfg, err := LoadConfig()
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, []string{"sh", "-c", "echo ready"}, cfg.PreStart.Command)
	require.FileExists(t, path)

	t.Setenv(ConfigEnv, "")
	reloaded, err := LoadConfig()
	require.NoError(t, err)
	require.NotNil(t, reloaded)
	assert.Equal(t, "sync", reloaded.Periodic[0].Name)
}

func TestLoadConfigMaterializesEnvironmentConfigUnderHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(ConfigPathEnv, "")
	t.Setenv(ConfigEnv, `{"preStart":{"command":["true"]}}`)

	cfg, err := LoadConfig()

	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.FileExists(t, filepath.Join(home, ".execd", "lifecycle.toml"))
}

func TestLoadConfigRejectsUnwritableDefaultPath(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, ".execd"), []byte("not a directory"), 0o600))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(ConfigPathEnv, "")
	t.Setenv(ConfigEnv, `{"preStart":{"command":["true"]}}`)

	cfg, err := LoadConfig()

	assert.Nil(t, cfg)
	require.ErrorContains(t, err, "create lifecycle config directory")
}

func TestLoadConfigRejectsUnwritableExplicitPath(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(parent, []byte("file"), 0o600))
	t.Setenv(ConfigPathEnv, filepath.Join(parent, "lifecycle.toml"))
	t.Setenv(ConfigEnv, `{"preStart":{"command":["true"]}}`)

	cfg, err := LoadConfig()

	assert.Nil(t, cfg)
	require.ErrorContains(t, err, "create lifecycle config directory")
}

// The transport is still set when a sandbox restarts. A replacement made on
// the running sandbox outranks it, or the hooks that were replaced would come
// back on every restart.
func TestLoadConfigKeepsAReplacementOverTheTransport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifecycle.toml")
	t.Setenv(ConfigPathEnv, path)
	t.Setenv(ConfigEnv, `{"preStart":{"command":["sh","-c","echo original"]}}`)
	startup, err := LoadConfig()
	require.NoError(t, err)
	require.NotNil(t, startup)
	assert.Equal(t, []string{"sh", "-c", "echo original"}, startup.PreStart.Command)

	replacement := &Config{PreStart: &Hook{Command: []string{"sh", "-c", "echo replaced"}}}
	require.NoError(t, PersistReplacement(replacement, "sandbox-a"))

	reloaded, err := LoadConfig()
	require.NoError(t, err)
	require.NotNil(t, reloaded)
	assert.Equal(t, []string{"sh", "-c", "echo replaced"}, reloaded.PreStart.Command)
	assert.Equal(t, "sandbox-a", reloaded.ReplacedFor)
}

func TestTransportConfigIsDecodedWithoutBeingPersisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifecycle.toml")
	t.Setenv(ConfigPathEnv, path)
	t.Setenv(ConfigEnv, `{"preStart":{"command":["true"]}}`)

	cfg, err := TransportConfig()

	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, []string{"true"}, cfg.PreStart.Command)
	_, err = os.Stat(path)
	require.True(t, os.IsNotExist(err), "reading the transport must not write the file")
}

func TestTransportConfigIsNilWithoutTheTransport(t *testing.T) {
	t.Setenv(ConfigEnv, "")

	cfg, err := TransportConfig()

	require.NoError(t, err)
	assert.Nil(t, cfg)
}

func TestLoadConfigEnvironmentOverridesPersistedConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifecycle.toml")
	require.NoError(t, os.WriteFile(path, []byte(`version = 1
[preStart]
command = ["old"]
`), 0o600))
	t.Setenv(ConfigPathEnv, path)
	t.Setenv(ConfigEnv, `{"preStart":{"command":["new"]}}`)

	cfg, err := LoadConfig()
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, []string{"new"}, cfg.PreStart.Command)

	t.Setenv(ConfigEnv, "")
	reloaded, err := LoadConfig()
	require.NoError(t, err)
	require.NotNil(t, reloaded)
	assert.Equal(t, []string{"new"}, reloaded.PreStart.Command)
}

// execd clears its configuration from the environment once the startup config
// is loaded; a live replacement must still reach the configured file.
func TestClearConfigEnvKeepsTheConfiguredPathForLaterWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "lifecycle.toml")
	t.Setenv(ConfigPathEnv, path)
	t.Setenv(ConfigEnv, `{"preStart":{"command":["true"]}}`)
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() { retainedConfigPath = "" })
	cfg, err := LoadConfig()
	require.NoError(t, err)
	require.NotNil(t, cfg)

	ClearConfigEnv()

	assert.Empty(t, os.Getenv(ConfigEnv))
	assert.Empty(t, os.Getenv(ConfigPathEnv))
	replacement := transitionConfig()
	require.NoError(t, PersistReplacement(replacement, "sandbox-a"))

	// Read the configured file itself: LoadConfig resolves the path the same
	// way the write did.
	persisted, err := decodeConfig(mustReadFile(t, path))
	require.NoError(t, err)
	assert.Equal(t, replacement, persisted)
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return raw
}

func TestDecodeConfigRejectsDuplicatePeriodicNames(t *testing.T) {
	_, err := decodeConfig([]byte(`{
  "periodic": [
    {"name": "sync", "schedule": "@hourly", "command": ["true"]},
    {"name": "sync", "schedule": "@daily", "command": ["true"]}
  ]
}`))

	require.ErrorContains(t, err, `duplicate periodic hook name "sync"`)
}

func TestDecodeConfigRejectsInvalidPeriodicSchedule(t *testing.T) {
	_, err := decodeConfig([]byte(`{
  "periodic": [{"name": "sync", "schedule": "61 * * * *", "command": ["true"]}]
}`))

	require.ErrorContains(t, err, `periodic hook "sync" has invalid schedule`)
}

func TestDecodeConfigNormalizesPeriodicIdentityAndSchedule(t *testing.T) {
	cfg, err := decodeConfig([]byte(`{
  "periodic": [{"name": " sync ", "schedule": " @every 1m ", "command": ["true"]}]
}`))

	require.NoError(t, err)
	assert.Equal(t, "sync", cfg.Periodic[0].Name)
	assert.Equal(t, "@every 1m", cfg.Periodic[0].Schedule)
}

func TestDecodeConfigRejectsNonWholeSecondEveryInterval(t *testing.T) {
	for _, schedule := range []string{
		"@every 500ms",
		"TZ=UTC @every 500ms",
		"CRON_TZ=UTC @every 1500ms",
	} {
		t.Run(schedule, func(t *testing.T) {
			_, err := decodeConfig([]byte(`{
  "periodic": [{"name": "sync", "schedule": "` + schedule + `", "command": ["true"]}]
}`))

			require.ErrorContains(t, err, `periodic hook "sync" @every interval must be a whole number of seconds`)
		})
	}
}

func TestDecodeConfigRejectsTimezoneWithoutSchedule(t *testing.T) {
	_, err := decodeConfig([]byte(`{
  "periodic": [{"name": "sync", "schedule": "TZ=UTC", "command": ["true"]}]
}`))

	require.ErrorContains(t, err, `periodic hook "sync" has invalid schedule`)
}

func TestDecodeConfigAcceptsTimeoutsAboveServerLimits(t *testing.T) {
	_, err := decodeConfig([]byte(`{
  "preStart": {"command": ["true"], "timeoutSeconds": 10801},
  "periodic": [{"name": "sync", "schedule": "@hourly", "command": ["true"], "timeoutSeconds": 301}]
}`))
	require.NoError(t, err)
}

func TestDecodeConfigRejectsTimeoutDurationOverflow(t *testing.T) {
	_, err := decodeConfig([]byte(`{"preStart":{"command":["true"],"timeoutSeconds":9223372037}}`))
	require.ErrorContains(t, err, "timeoutSeconds must not exceed 9223372036")
}

func TestLoadConfigRejectsInvalidPersistedConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifecycle.toml")
	require.NoError(t, os.WriteFile(path, []byte("not valid TOML ="), 0o600))
	t.Setenv(ConfigPathEnv, path)
	t.Setenv(ConfigEnv, "")

	cfg, err := LoadConfig()
	require.ErrorContains(t, err, "invalid persisted lifecycle config")
	assert.Nil(t, cfg)
}

func TestLoadConfigReturnsNilWhenNotConfigured(t *testing.T) {
	t.Setenv(ConfigPathEnv, filepath.Join(t.TempDir(), "lifecycle.toml"))
	t.Setenv(ConfigEnv, "")

	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Nil(t, cfg)
	_, statErr := os.Stat(os.Getenv(ConfigPathEnv))
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestLoadConfigWithoutHome(t *testing.T) {
	t.Setenv(ConfigPathEnv, "")
	t.Setenv(ConfigEnv, "")
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("HOMEDRIVE", "")
	t.Setenv("HOMEPATH", "")

	cfg, err := LoadConfig()

	require.NoError(t, err)
	assert.Nil(t, cfg)

	t.Setenv(ConfigEnv, `{"preStart":{"command":["true"]}}`)
	cfg, err = LoadConfig()

	assert.Nil(t, cfg)
	require.ErrorContains(t, err, "resolve lifecycle config home directory")
}
