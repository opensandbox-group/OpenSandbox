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

package resourcecheck

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
)

const (
	procCgroupPath         = "/proc/self/cgroup"
	cgroupUnlimitedCeiling = uint64(1) << 60
)

// reserveFor derives the disk reserve required before accepting a byte
// budget: 5% of the limit, clamped to [16 MiB, 256 MiB], so a small state
// directory still keeps headroom and a huge budget never withholds too much
// of the disk from other workloads.
func reserveFor(limit int64) uint64 {
	var reserve uint64
	if limit > 0 {
		reserve = uint64(limit / 20)
	}
	if reserve < 16<<20 {
		reserve = 16 << 20
	}
	if reserve > 256<<20 {
		reserve = 256 << 20
	}
	return reserve
}

// cgroupAncestorFiles returns the control file paths from the leaf cgroup
// directory up through every ancestor directory to mountRoot (inclusive).
func cgroupAncestorFiles(mountRoot, relative, controlFile string) []string {
	cleanRoot := path.Clean(mountRoot)
	cleanRel := strings.TrimPrefix(path.Clean("/"+relative), "/")
	var files []string
	for cur := cleanRel; cur != "" && cur != "."; cur = path.Dir(cur) {
		files = append(files, path.Join(cleanRoot, cur, controlFile))
	}
	files = append(files, path.Join(cleanRoot, controlFile))
	return files
}

// cgroupParentDirs returns the strict ancestor directories above relative up to
// mountRoot (inclusive), ordered from immediate parent to mountRoot.
func cgroupParentDirs(mountRoot, relative string) []string {
	cleanRoot := path.Clean(mountRoot)
	cleanRel := strings.TrimPrefix(path.Clean("/"+relative), "/")
	if cleanRel == "" || cleanRel == "." {
		return nil
	}
	var dirs []string
	for cur := path.Dir(cleanRel); cur != "" && cur != "."; cur = path.Dir(cur) {
		dirs = append(dirs, path.Join(cleanRoot, cur))
	}
	dirs = append(dirs, cleanRoot)
	return dirs
}

func cgroupMemoryLimitWithReadFile(readFile func(string) ([]byte, error)) (uint64, bool, error) {
	rawCgroup, err := readFile(procCgroupPath)
	if err != nil {
		return 0, false, fmt.Errorf("read %s: %w", procCgroupPath, err)
	}

	var (
		exactPaths    []string
		minLimit      uint64
		limited       bool
		recognizedAny bool
	)
	recordLimit := func(limit uint64) {
		recognizedAny = true
		if limit >= cgroupUnlimitedCeiling {
			return
		}
		if !limited || limit < minLimit {
			minLimit = limit
			limited = true
		}
	}

	for _, line := range strings.Split(strings.TrimSpace(string(rawCgroup)), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		relative := strings.TrimPrefix(path.Clean("/"+parts[2]), "/")
		if parts[0] == "0" && parts[1] == "" {
			// Cgroup v2 enforces memory.max hierarchically across all ancestors.
			exactPaths = append(exactPaths, cgroupAncestorFiles("/sys/fs/cgroup", relative, "memory.max")...)
		}
		for _, controller := range strings.Split(parts[1], ",") {
			if controller != "memory" {
				continue
			}
			leafDir := path.Join("/sys/fs/cgroup/memory", relative)
			exactPaths = append(exactPaths, path.Join(leafDir, "memory.limit_in_bytes"))

			// Honor kernel-computed hierarchical_memory_limit from leaf memory.stat when available.
			statPath := path.Join(leafDir, "memory.stat")
			if rawStat, statErr := readFile(statPath); statErr == nil {
				if hierLimit, found, parseErr := parseCgroupV1HierarchicalStat(rawStat); parseErr != nil {
					return 0, false, fmt.Errorf("parse %s: %w", statPath, parseErr)
				} else if found {
					recordLimit(hierLimit)
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return 0, false, fmt.Errorf("read %s: %w", statPath, statErr)
			}

			// In cgroup v1, a parent's memory.limit_in_bytes constrains its child
			// if and only if parent/memory.use_hierarchy == "1".
			for _, parentDir := range cgroupParentDirs("/sys/fs/cgroup/memory", relative) {
				useHierPath := path.Join(parentDir, "memory.use_hierarchy")
				rawHier, hierErr := readFile(useHierPath)
				if errors.Is(hierErr, os.ErrNotExist) {
					break
				}
				if hierErr != nil {
					return 0, false, fmt.Errorf("read %s: %w", useHierPath, hierErr)
				}
				switch strings.TrimSpace(string(rawHier)) {
				case "1":
					exactPaths = append(exactPaths, path.Join(parentDir, "memory.limit_in_bytes"))
				case "0":
					goto nextController
				default:
					return 0, false, fmt.Errorf("parse %s: unexpected value %q", useHierPath, strings.TrimSpace(string(rawHier)))
				}
			}
		nextController:
		}
	}

	seen := make(map[string]struct{}, len(exactPaths)+2)
	evalCandidate := func(filePath string) error {
		if _, ok := seen[filePath]; ok {
			return nil
		}
		seen[filePath] = struct{}{}
		raw, err := readFile(filePath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", filePath, err)
		}
		value := strings.TrimSpace(string(raw))
		if strings.HasSuffix(filePath, "/memory.max") && value == "max" {
			recognizedAny = true
			return nil
		}
		limit, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return fmt.Errorf("parse %s: %w", filePath, err)
		}
		recordLimit(limit)
		return nil
	}

	for _, filePath := range exactPaths {
		if err := evalCandidate(filePath); err != nil {
			return 0, false, err
		}
	}

	if !recognizedAny {
		var errs []error
		for _, fallbackPath := range []string{
			"/sys/fs/cgroup/memory.max",
			"/sys/fs/cgroup/memory/memory.limit_in_bytes",
		} {
			if err := evalCandidate(fallbackPath); err != nil {
				errs = append(errs, err)
			}
		}
		if !recognizedAny && len(errs) > 0 {
			return 0, false, errors.Join(errs...)
		}
	}
	return minLimit, limited, nil
}

func parseCgroupV1HierarchicalStat(raw []byte) (uint64, bool, error) {
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "hierarchical_memory_limit" {
			val, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0, false, err
			}
			return val, true, nil
		}
	}
	return 0, false, nil
}
