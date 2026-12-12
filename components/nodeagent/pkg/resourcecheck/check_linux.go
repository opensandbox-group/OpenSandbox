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

//go:build linux

package resourcecheck

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/config"
	"golang.org/x/sys/unix"
)

func validateHost(cfg config.Config) error {
	return validateHostWithCgroupMemoryLimit(cfg, cgroupMemoryLimit)
}

func validateHostWithCgroupMemoryLimit(cfg config.Config, memoryLimitForRoot func(string) (uint64, bool, error)) error {
	var errs []error
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		errs = append(errs, fmt.Errorf("read file-descriptor limit: %w", err))
	} else if limit.Cur < 1024 {
		errs = append(errs, fmt.Errorf("file-descriptor soft limit %d is below 1024", limit.Cur))
	}
	if cfg.HasSource(api.SourceNameContainerLogs) {
		for path, minimum := range map[string]uint64{
			"/proc/sys/fs/inotify/max_user_instances": 16,
			"/proc/sys/fs/inotify/max_user_watches":   1024,
		} {
			value, err := readUint(path)
			if err != nil {
				errs = append(errs, err)
			} else if value < minimum {
				errs = append(errs, fmt.Errorf("%s=%d is below required reserve %d", path, value, minimum))
			}
		}
	}
	if err := checkDiskReserve(cfg.StateDir, reserveFor(cfg.StateMaxBytes)); err != nil {
		errs = append(errs, fmt.Errorf("state disk reserve: %w", err))
	}
	if cfg.Sink == config.SinkFile && cfg.FilePath != "" {
		if err := checkDiskReserve(cfg.FilePath, reserveFor(cfg.FileMaxTotalBytes)); err != nil {
			errs = append(errs, fmt.Errorf("durable-file disk reserve: %w", err))
		}
	}
	if memoryLimit, limited, err := memoryLimitForRoot(cfg.SyscallCgroupRoot); err != nil {
		errs = append(errs, err)
	} else if limited && cfg.MemoryBudgetBytes > int64(memoryLimit*3/4) {
		errs = append(errs, fmt.Errorf("queue memory budget %d exceeds 75%% of cgroup memory limit %d", cfg.MemoryBudgetBytes, memoryLimit))
	}
	return errors.Join(errs...)
}

func readUint(path string) (uint64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}
	value, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", path, err)
	}
	return value, nil
}

func checkDiskReserve(path string, reserve uint64) error {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return err
	}
	available := stat.Bavail * uint64(stat.Bsize)
	if available < reserve {
		return fmt.Errorf("available bytes %d are below reserve %d", available, reserve)
	}
	return nil
}

func cgroupMemoryLimit(hostCgroupRoot string) (uint64, bool, error) {
	return (cgroupProber{
		nsCgroupRoot:     defaultNsCgroupRoot,
		hostCgroupRoot:   hostCgroupRoot,
		readFile:         os.ReadFile,
		findHostRelative: defaultFindHostCgroupRelative,
	}).memoryLimit()
}
