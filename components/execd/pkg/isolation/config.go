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

package isolation

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	toml "github.com/pelletier/go-toml/v2"
)

// Config holds all isolation-related settings, loaded from a TOML file.
// Missing fields fall back to DefaultConfig values.
type Config struct {
	UpperRoot       string   `toml:"upper_root"`
	UpperMaxBytes   int64    `toml:"upper_max_bytes"`
	DiffMaxBytes    int64    `toml:"diff_max_bytes"`
	AllowedWritable []string `toml:"allowed_writable"`

	// Seccomp overrides the built-in syscall denylist. When nil (i.e. the
	// [seccomp] section is absent), the built-in denylist is used. When
	// present, Deny completely replaces the built-in list — no merging.
	// With [hardening] enabled, the same list becomes the workload's seccomp
	// floor (the launcher's exec syscall, execve, is reserved and rejected).
	Seccomp *SeccompOverride `toml:"seccomp"`

	// Hardening enables the pre-exec privilege floor (OSEP-0018 §4): every
	// user-code process is launched through the native launcher with reduced
	// capabilities, no_new_privs, and the seccomp floor. Defaults to off.
	Hardening *HardeningConfig `toml:"hardening"`

	QoS QoSConfig `toml:"qos"`

	// Landlock adds filesystem confinement (OSEP-0018 §5) on top of the
	// hardening floor. Defaults to off.
	Landlock *LandlockConfig `toml:"landlock"`

	// Ebpf enables exec/connect/privilege observation (OSEP-0018 §5),
	// written as JSONL to a rotating audit file. Requires the execd-ebpf
	// build variant. Defaults to off.
	Ebpf *EbpfConfig `toml:"ebpf"`
}

// execdConfigEnvBlacklist enumerates execd's own configuration env vars.
// They are always stripped so execd's credentials never leak into the
// workload; the hardening launcher unsets the same set before execve.
var execdConfigEnvBlacklist = []string{
	"EXECD_ACCESS_TOKEN",
	"JUPYTER_HOST",
	"JUPYTER_TOKEN",
	"EXECD_ISOLATION_CONFIG",
	"EXECD_ENVS",
	"OPENSANDBOX_LIFECYCLE",
	"EXECD_LIFECYCLE_CONFIG",
	"EXECD_RUNTIME_INIT",
	"EXECD_INIT_AUTH",
}

// ExecdConfigEnvBlacklist returns a copy of the execd config env names.
func ExecdConfigEnvBlacklist() []string {
	return append([]string(nil), execdConfigEnvBlacklist...)
}

// SeccompOverride specifies a custom syscall denylist that replaces the
// built-in default when present.
type SeccompOverride struct {
	Deny []string `toml:"deny"`
}

// HardeningConfig controls the pre-exec hardening floor.
type HardeningConfig struct {
	// Enabled turns the floor on: init + cap-drop + no_new_privs + seccomp
	// for every user-code launch, via the opensandbox-launcher helper.
	Enabled bool `toml:"enabled"`
	// KeepCapabilities lists capabilities the workload retains (raised in
	// the ambient set). Default: drop all.
	KeepCapabilities []string `toml:"keep_capabilities"`
}

// QoSConfig controls opt-in process priorities independently of hardening; high applies only to the managed ENTRYPOINT.
type QoSConfig struct {
	Enabled     bool            `toml:"enabled"`
	Entrypoint  string          `toml:"entrypoint"`
	Nice        int             `toml:"nice"`
	Scheduler   string          `toml:"scheduler"`
	OOMScoreAdj int             `toml:"oom_score_adj"`
	Cgroup      CgroupQoSConfig `toml:"cgroup"`
}

// CgroupQoSConfig controls opt-in cgroup v2 group isolation (OSEP-0031 Phase 2).
type CgroupQoSConfig struct {
	Enabled               bool  `toml:"enabled"`
	AutoMount             bool  `toml:"auto_mount"`
	WorkloadCPUMaxPercent int   `toml:"workload_cpu_max_percent"`
	MemoryReserveBytes    int64 `toml:"memory_reserve_bytes"`
	WorkloadPIDsMax       int64 `toml:"workload_pids_max"`
}

func (q QoSConfig) Validate() error {
	if q.Entrypoint != "standard" && q.Entrypoint != "high" {
		return fmt.Errorf("qos: entrypoint must be standard or high, got %q", q.Entrypoint)
	}
	if q.Scheduler != "other" && q.Scheduler != "idle" {
		return fmt.Errorf("qos: scheduler must be other or idle, got %q", q.Scheduler)
	}
	if q.Nice < 1 || q.Nice > 19 {
		return fmt.Errorf("qos: nice must be in 1..19, got %d", q.Nice)
	}
	if q.OOMScoreAdj < 0 || q.OOMScoreAdj > 1000 {
		return fmt.Errorf("qos: oom_score_adj must be in 0..1000, got %d", q.OOMScoreAdj)
	}
	if err := q.Cgroup.Validate(); err != nil {
		return err
	}
	return nil
}

func (c CgroupQoSConfig) Validate() error {
	if c.WorkloadCPUMaxPercent < 0 || c.WorkloadCPUMaxPercent > 99 {
		return fmt.Errorf("qos.cgroup: workload_cpu_max_percent must be in 0..99, got %d", c.WorkloadCPUMaxPercent)
	}
	if c.MemoryReserveBytes < 0 {
		return fmt.Errorf("qos.cgroup: memory_reserve_bytes must be >= 0, got %d", c.MemoryReserveBytes)
	}
	if c.WorkloadPIDsMax < 0 {
		return fmt.Errorf("qos.cgroup: workload_pids_max must be >= 0, got %d", c.WorkloadPIDsMax)
	}
	return nil
}

// LandlockConfig controls Landlock filesystem confinement (OSEP-0018 §5).
type LandlockConfig struct {
	// Enabled applies a Landlock allowlist to user-code processes, on top
	// of the [hardening] floor.
	Enabled bool `toml:"enabled"`
	// ExtraWritable grants read+write (and file creation) beneath extra
	// paths beyond the built-in set (system paths, /proc/self, /tmp, /run,
	// allowed_writable).
	ExtraWritable []string `toml:"extra_writable"`
	// ExtraReadable grants read+exec beneath extra paths beyond the
	// built-in read set.
	ExtraReadable []string `toml:"extra_readable"`
}

// EbpfConfig controls the eBPF observation layer (OSEP-0018 §5).
type EbpfConfig struct {
	// Enabled turns observation on (requires the execd-ebpf build variant
	// and CAP_BPF + CAP_PERFMON).
	Enabled bool `toml:"enabled"`
	// Observe lists the event kinds to record: "exec" | "connect" |
	// "privilege". Default: all three.
	Observe []string `toml:"observe"`
	// AuditFile is the append-only JSONL audit sink (rotated). Default:
	// /var/log/opensandbox/ebpf-audit.jsonl.
	AuditFile string `toml:"audit_file"`
}

// DefaultConfig returns the built-in defaults used when no config file is
// provided or when individual fields are missing from the file.
func DefaultConfig() Config {
	return Config{
		UpperRoot:       "/var/lib/execd/isolation",
		UpperMaxBytes:   8 * 1024 * 1024 * 1024, // 8 GiB
		DiffMaxBytes:    4 * 1024 * 1024 * 1024, // 4 GiB
		AllowedWritable: []string{"/workspace", "/mnt", "/media", "/data"},
		Seccomp:         nil,
		Hardening:       nil,
		QoS: QoSConfig{
			Entrypoint:  "standard",
			Nice:        19,
			Scheduler:   "other",
			OOMScoreAdj: 500,
			Cgroup: CgroupQoSConfig{
				AutoMount: true,
			},
		},
		Landlock: nil,
		Ebpf:     nil,
	}
}

// LoadConfig reads isolation configuration from a TOML file at path.
//
//   - Empty path or file-not-found → DefaultConfig(), nil.
//   - Existing file with invalid TOML → error.
//   - Existing file → parsed values override defaults; missing fields keep
//     their default values.
func LoadConfig(path string) (Config, error) {
	cfg := DefaultConfig()
	if path == "" {
		return cfg, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("isolation config: read %s: %w", path, err)
	}

	if err := toml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("isolation config: parse %s: %w", path, err)
	}
	if cfg.DiffMaxBytes < 0 {
		return Config{}, fmt.Errorf("isolation config: %s: diff_max_bytes must be >= 0, got %d", path, cfg.DiffMaxBytes)
	}
	if err := cfg.QoS.Validate(); err != nil {
		return Config{}, fmt.Errorf("isolation config: %s: %w", path, err)
	}

	return cfg, nil
}
