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

// Package config holds the sandswap-adapter command-line surface.
package config

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

// Defaults mirror the Sandswap gateway/warden limits the adapter works around:
// a sync exec is clamped to 180 s and keeps 1 MiB of output per stream, and a
// background exec holds its VM for at most the gateway's background lease
// (1 hour by default).
const (
	DefaultListenAddr                = ":8080"
	DefaultAgentAPIURL               = "http://127.0.0.1:3000"
	DefaultSyncExecCapSeconds        = 180
	DefaultExecMarginSeconds         = 10
	DefaultPollInterval              = 500 * time.Millisecond
	DefaultLogBufferMiB              = 64
	DefaultRetentionHours            = 24
	DefaultRequestTimeout            = 210 * time.Second
	DefaultMaxBackgroundLeaseSeconds = 3600
	DefaultMaxUploadMiB              = 64
)

// Config is the resolved adapter configuration.
type Config struct {
	ListenAddr           string
	AgentAPIURL          string
	AgentAPIKey          string
	AuthKeyRingFile      string
	AllowUnauthenticated bool
	CACertFile           string
	SandboxRecordsDir    string
	SyncExecCapSeconds   int
	ExecMarginSeconds    int
	// MaxBackgroundLeaseSeconds is the gateway's background lease cap: a
	// background command without a timeout runs with it, and a timeout beyond
	// it is refused.
	MaxBackgroundLeaseSeconds int
	PollInterval              time.Duration
	LogBufferBytes            int64
	Retention                 time.Duration
	MaxUploadBytes            int64
	RequestTimeout            time.Duration
	LogLevel                  string
}

// Parse reads flags (after flag.CommandLine is wired by main) and validates them.
func Parse() (*Config, error) {
	cfg := &Config{}
	flag.StringVar(&cfg.ListenAddr, "listen-addr", DefaultListenAddr, "HTTP listen address for the execd-compatible API")
	flag.StringVar(&cfg.AgentAPIURL, "agent-api-url", DefaultAgentAPIURL, "Base URL of the Sandswap gateway agent API")
	flag.StringVar(&cfg.AgentAPIKey, "agent-api-key", "", "Sandswap agent API key (prefer --agent-api-key-file)")
	keyFile := flag.String("agent-api-key-file", "", "File holding the Sandswap agent API key")
	flag.StringVar(&cfg.AuthKeyRingFile, "auth-key-ring-file", "", "JSON key ring shared with the server (execd.auth_signing_key_file) used to verify X-EXECD-ACCESS-TOKEN")
	flag.BoolVar(&cfg.AllowUnauthenticated, "allow-unauthenticated", false, "Accept execd requests without a token (development only)")
	flag.StringVar(&cfg.CACertFile, "sandswap-ca-cert", "", "CA bundle verifying the Sandswap gateway TLS certificate")
	flag.StringVar(&cfg.SandboxRecordsDir, "sandbox-records-dir", "", "Directory of the server's sandswap sandbox records; supplies the sandbox env to every command")
	flag.IntVar(&cfg.SyncExecCapSeconds, "sync-exec-cap-seconds", DefaultSyncExecCapSeconds, "Sandswap sync-exec ceiling in seconds (the gateway -max-exec-timeout-sec); longer commands run as file-redirected background execs")
	flag.IntVar(&cfg.MaxBackgroundLeaseSeconds, "max-background-lease-seconds", DefaultMaxBackgroundLeaseSeconds, "Sandswap background lease cap in seconds (the gateway -max-background-lease-sec): a background command without a timeout runs with it, and longer timeouts are refused")
	flag.IntVar(&cfg.ExecMarginSeconds, "exec-margin-seconds", DefaultExecMarginSeconds, "Safety margin kept between a command timeout and the Sandswap limit that bounds it")
	pollMs := flag.Int("poll-interval-ms", int(DefaultPollInterval/time.Millisecond), "Poll interval for file-redirected background commands (long tasks by declaration): one check right after the start, then one every this many milliseconds")
	bufferMiB := flag.Int("log-buffer-mib", DefaultLogBufferMiB, "Output retained per command for status/log reads, in MiB")
	retentionHours := flag.Int("command-retention-hours", DefaultRetentionHours, "How long finished command records are kept")
	flag.DurationVar(&cfg.RequestTimeout, "request-timeout", DefaultRequestTimeout, "HTTP timeout for one Sandswap request")
	flag.StringVar(&cfg.LogLevel, "log-level", "info", "Log level (debug|info|warn|error)")
	flag.Parse()

	if strings.TrimSpace(cfg.ListenAddr) == "" {
		return nil, errors.New("--listen-addr must not be empty")
	}
	if strings.TrimSpace(cfg.AgentAPIURL) == "" {
		return nil, errors.New("--agent-api-url must not be empty")
	}
	cfg.AgentAPIURL = strings.TrimRight(cfg.AgentAPIURL, "/")
	if *keyFile != "" {
		if cfg.AgentAPIKey != "" {
			return nil, errors.New("set only one of --agent-api-key and --agent-api-key-file")
		}
		raw, err := os.ReadFile(*keyFile)
		if err != nil {
			return nil, fmt.Errorf("reading --agent-api-key-file: %w", err)
		}
		cfg.AgentAPIKey = strings.TrimSpace(string(raw))
	}
	if cfg.AgentAPIKey == "" {
		return nil, errors.New("a Sandswap agent API key is required (--agent-api-key or --agent-api-key-file)")
	}
	if cfg.AuthKeyRingFile == "" && !cfg.AllowUnauthenticated {
		return nil, errors.New("--auth-key-ring-file is required unless --allow-unauthenticated is set")
	}
	if cfg.SyncExecCapSeconds <= 0 || cfg.ExecMarginSeconds <= 0 {
		return nil, errors.New("--sync-exec-cap-seconds and --exec-margin-seconds must be positive")
	}
	if cfg.SyncExecCapSeconds <= cfg.ExecMarginSeconds {
		return nil, errors.New("--sync-exec-cap-seconds must exceed --exec-margin-seconds")
	}
	if *pollMs <= 0 {
		return nil, errors.New("--poll-interval-ms must be positive")
	}
	if cfg.MaxBackgroundLeaseSeconds <= 0 {
		return nil, errors.New("--max-background-lease-seconds must be positive")
	}
	cfg.PollInterval = time.Duration(*pollMs) * time.Millisecond
	if *bufferMiB <= 0 {
		return nil, errors.New("--log-buffer-mib must be positive")
	}
	cfg.LogBufferBytes = int64(*bufferMiB) << 20
	if *retentionHours <= 0 {
		return nil, errors.New("--command-retention-hours must be positive")
	}
	cfg.Retention = time.Duration(*retentionHours) * time.Hour
	cfg.MaxUploadBytes = DefaultMaxUploadMiB << 20
	if cfg.RequestTimeout <= 0 {
		return nil, errors.New("--request-timeout must be positive")
	}
	return cfg, nil
}
