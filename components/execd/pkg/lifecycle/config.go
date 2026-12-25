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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	toml "github.com/pelletier/go-toml/v2"
	"github.com/robfig/cron/v3"
)

const (
	ConfigEnv     = "OPENSANDBOX_LIFECYCLE"
	ConfigPathEnv = "EXECD_LIFECYCLE_CONFIG"

	defaultTimeout            = 60 * time.Second
	maxTimeoutDurationSeconds = math.MaxInt64 / int64(time.Second)
	configVersion             = 1
)

// Config is the creation-time sandbox lifecycle configuration consumed by
// bootstrap.sh and execd. JSON is used for environment transport while the
// persisted in-sandbox representation is TOML.
type Config struct {
	Version      int            `json:"version" toml:"version"`
	PreStart     *Hook          `json:"preStart,omitempty" toml:"preStart,omitempty"`
	PrePause     *Hook          `json:"prePause,omitempty" toml:"prePause,omitempty"`
	PostResume   *Hook          `json:"postResume,omitempty" toml:"postResume,omitempty"`
	PreTerminate *Hook          `json:"preTerminate,omitempty" toml:"preTerminate,omitempty"`
	Periodic     []PeriodicHook `json:"periodic,omitempty" toml:"periodic,omitempty"`

	// Replaced and ReplacedFor mark a config installed by POST /v1/lifecycle/config
	// and name the sandbox it was made for. They are persisted and never
	// transported: the transport cannot declare itself a replacement.
	Replaced    bool   `json:"-" toml:"replaced,omitempty"`
	ReplacedFor string `json:"-" toml:"replacedFor,omitempty"`
}

type Hook struct {
	Command        []string `json:"command" toml:"command"`
	TimeoutSeconds int      `json:"timeoutSeconds,omitempty" toml:"timeout_seconds,omitempty"`
}

type PeriodicHook struct {
	Name           string   `json:"name" toml:"name"`
	Schedule       string   `json:"schedule" toml:"schedule"`
	Command        []string `json:"command" toml:"command"`
	TimeoutSeconds int      `json:"timeoutSeconds,omitempty" toml:"timeout_seconds,omitempty"`
}

func (h Hook) timeout() time.Duration {
	if h.TimeoutSeconds == 0 {
		return defaultTimeout
	}
	return time.Duration(h.TimeoutSeconds) * time.Second
}

// PreStartTimeout returns the effective timeout for the configured preStart
// hook, or zero when no preStart hook is configured.
func (c *Config) PreStartTimeout() time.Duration {
	if c == nil || c.PreStart == nil {
		return 0
	}
	return c.PreStart.timeout()
}

func (h PeriodicHook) hook() Hook {
	return Hook{Command: h.Command, TimeoutSeconds: h.TimeoutSeconds}
}

// TransportConfig decodes the config the environment delivers, without
// persisting it. It is nil when there is none.
func TransportConfig() (*Config, error) {
	raw := strings.TrimSpace(os.Getenv(ConfigEnv))
	if raw == "" {
		return nil, nil //nolint:nilnil // no transport means no config
	}
	cfg, err := decodeConfig([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", ConfigEnv, err)
	}
	return cfg, nil
}

// LoadConfig returns the config execd starts from. The transport in the
// environment is materialized to the config path and wins over what the file
// holds, unless the file is a replacement: the transport is still set when a
// sandbox restarts, and it must not bring back the hooks that were replaced
// on the running sandbox. Without the transport the file is read.
func LoadConfig() (*Config, error) {
	transport, err := TransportConfig()
	if err != nil {
		return nil, err
	}
	if transport != nil {
		// A file that cannot be read is no replacement: the transport overwrites it.
		if saved, _ := readConfigReplacement(); saved != nil {
			return saved, nil
		}
		if err := writeConfig(transport); err != nil {
			return nil, err
		}
		return transport, nil
	}

	path, err := resolveConfigPath()
	if err != nil {
		return nil, nil //nolint:nilerr,nilnil // no transport and no home means hooks are optional
	}
	cfg, err := readConfig(path)
	if err != nil {
		return nil, err
	}
	return cfg, nil //nolint:nilnil // lifecycle hooks are optional
}

// readConfigReplacement returns the persisted config when it is a replacement
// that POST /v1/lifecycle/config installed.
func readConfigReplacement() (*Config, error) {
	path, err := resolveConfigPath()
	if err != nil {
		return nil, err
	}
	cfg, err := readConfig(path)
	if err != nil {
		return nil, err
	}
	if cfg == nil || !cfg.Replaced {
		return nil, nil //nolint:nilnil // an ordinary config is no replacement
	}
	return cfg, nil
}

// readConfig reads the config file. An absent file is no config, not an error.
func readConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err == nil {
		cfg, err := decodeConfig(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid persisted lifecycle config %s: %w", path, err)
		}
		return cfg, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read lifecycle config %s: %w", path, err)
	}
	return nil, nil //nolint:nilnil // an absent file means no config
}

func decodeConfig(raw []byte) (*Config, error) {
	var cfg Config
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty lifecycle config")
	}
	var err error
	if trimmed[0] == '{' {
		err = json.Unmarshal(trimmed, &cfg)
	} else {
		err = toml.Unmarshal(trimmed, &cfg)
	}
	if err != nil {
		return nil, err
	}
	if cfg.Version == 0 {
		cfg.Version = configVersion
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ValidateConfig validates a lifecycle config decoded outside the standard
// LoadConfig transport (e.g. the POST /internal/init request body). A zero version is
// defaulted to the current config version.
func ValidateConfig(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	if cfg.Version == 0 {
		cfg.Version = configVersion
	}
	return cfg.validate()
}

func (c *Config) validate() error {
	if c.Version != configVersion {
		return fmt.Errorf("unsupported lifecycle config version %d", c.Version)
	}
	if err := c.validateSingleHooks(); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(c.Periodic))
	for index := range c.Periodic {
		periodic := &c.Periodic[index]
		periodic.Name = strings.TrimSpace(periodic.Name)
		periodic.Schedule = strings.TrimSpace(periodic.Schedule)
		if periodic.Name == "" {
			return errors.New("periodic hook name must not be blank")
		}
		if _, ok := seen[periodic.Name]; ok {
			return fmt.Errorf("duplicate periodic hook name %q", periodic.Name)
		}
		seen[periodic.Name] = struct{}{}
		if periodic.Schedule == "" {
			return fmt.Errorf("periodic hook %q schedule must not be blank", periodic.Name)
		}
		schedule := periodic.Schedule
		descriptor := schedule
		if strings.HasPrefix(descriptor, "TZ=") || strings.HasPrefix(descriptor, "CRON_TZ=") {
			space := strings.IndexByte(descriptor, ' ')
			if space < 0 {
				return fmt.Errorf("periodic hook %q has invalid schedule", periodic.Name)
			}
			descriptor = strings.TrimSpace(descriptor[space+1:])
		}
		if _, err := cron.ParseStandard(schedule); err != nil {
			return fmt.Errorf("periodic hook %q has invalid schedule: %w", periodic.Name, err)
		}
		if strings.HasPrefix(descriptor, "@every ") {
			interval, err := time.ParseDuration(strings.TrimSpace(strings.TrimPrefix(descriptor, "@every ")))
			if err != nil || interval < time.Second || interval%time.Second != 0 {
				return fmt.Errorf("periodic hook %q @every interval must be a whole number of seconds", periodic.Name)
			}
		}
		if err := validateHook("periodic "+periodic.Name, periodic.hook()); err != nil {
			return err
		}
	}
	return nil
}

// validateSingleHooks checks the hooks a config holds at most one of.
func (c *Config) validateSingleHooks() error {
	for _, hook := range []struct {
		name string
		hook *Hook
	}{
		{"preStart", c.PreStart},
		{"prePause", c.PrePause},
		{"postResume", c.PostResume},
		{"preTerminate", c.PreTerminate},
	} {
		if hook.hook != nil {
			if err := validateHook(hook.name, *hook.hook); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateHook(name string, hook Hook) error {
	if len(hook.Command) == 0 || strings.TrimSpace(hook.Command[0]) == "" {
		return fmt.Errorf("%s command must not be empty", name)
	}
	if hook.TimeoutSeconds < 0 {
		return fmt.Errorf("%s timeoutSeconds must not be negative", name)
	}
	if int64(hook.TimeoutSeconds) > maxTimeoutDurationSeconds {
		return fmt.Errorf("%s timeoutSeconds must not exceed %d", name, maxTimeoutDurationSeconds)
	}
	return nil
}

// retainedConfigPath is the config path resolved before ClearConfigEnv
// removed the environment it was resolved from.
var retainedConfigPath string

// ClearConfigEnv removes the lifecycle transport and the config path from the
// process environment, where user processes could read them. The path stays
// resolved: a live config replacement still replaces the file the sandbox was
// started with.
func ClearConfigEnv() {
	retainedConfigPath, _ = resolveConfigPath()
	_ = os.Unsetenv(ConfigEnv)
	_ = os.Unsetenv(ConfigPathEnv)
}

func resolveConfigPath() (string, error) {
	if retainedConfigPath != "" {
		return retainedConfigPath, nil
	}
	if configuredPath := os.Getenv(ConfigPathEnv); configuredPath != "" {
		return configuredPath, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve lifecycle config home directory: %w", err)
	}
	return filepath.Join(home, ".execd", "lifecycle.toml"), nil
}

// PersistReplacement saves cfg as the config POST /v1/lifecycle/config
// installed, made for sandboxID. It is written atomically to the in-sandbox
// config path, creating its directory when needed.
func PersistReplacement(cfg *Config, sandboxID string) error {
	cfg.Replaced, cfg.ReplacedFor = true, sandboxID
	path, err := resolveConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create lifecycle config directory: %w", err)
	}
	return persistConfig(path, cfg)
}

func persistConfig(path string, cfg *Config) error {
	raw, err := toml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("encode lifecycle TOML: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".lifecycle-*.tmp")
	if err != nil {
		return fmt.Errorf("create lifecycle config temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod lifecycle config temp file: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("write lifecycle config temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync lifecycle config temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close lifecycle config temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace lifecycle config: %w", err)
	}
	if runtime.GOOS != "windows" {
		// The rename already made the fsynced contents live. Directory sync is
		// best-effort because some container filesystems reject it with EINVAL.
		if dir, err := os.Open(filepath.Dir(path)); err == nil {
			_ = dir.Sync()
			_ = dir.Close()
		}
	}
	return nil
}

// writeConfig writes cfg to the in-sandbox config path, creating its directory
// when needed.
func writeConfig(cfg *Config) error {
	path, err := resolveConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create lifecycle config directory: %w", err)
	}
	return persistConfig(path, cfg)
}
