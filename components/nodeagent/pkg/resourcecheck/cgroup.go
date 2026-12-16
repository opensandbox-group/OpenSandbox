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
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	procCgroupPath         = "/proc/self/cgroup"
	procMountInfoPath      = "/proc/self/mountinfo"
	defaultNsCgroupRoot    = "/sys/fs/cgroup"
	defaultHostCgroupRoot  = "/host/sys/fs/cgroup"
	cgroupUnlimitedCeiling = uint64(1) << 60
)

var errFoundHostCgroup = errors.New("found matching host cgroup")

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

type cgroupProber struct {
	nsCgroupRoot     string
	hostCgroupRoot   string
	readFile         func(string) ([]byte, error)
	stat             func(string) (fs.FileInfo, error)
	findHostRelative func(hostRoot, nsLeafDir string) (string, bool, error)
}

func (p cgroupProber) memoryLimit() (uint64, bool, error) {
	nsRoot := path.Clean(p.nsCgroupRoot)
	if nsRoot == "" || nsRoot == "." {
		nsRoot = defaultNsCgroupRoot
	}
	hostRoot := path.Clean(p.hostCgroupRoot)
	if hostRoot == "" || hostRoot == "." {
		hostRoot = defaultHostCgroupRoot
	}

	rawCgroup, err := p.readFile(procCgroupPath)
	if err != nil {
		return 0, false, fmt.Errorf("read %s: %w", procCgroupPath, err)
	}

	var v2MountRoot, v1MemMountRoot string
	if rawMountInfo, mountErr := p.readFile(procMountInfoPath); mountErr == nil {
		v2MountRoot, v1MemMountRoot = parseCgroupMountRoots(rawMountInfo, nsRoot)
	} else if !errors.Is(mountErr, os.ErrNotExist) {
		return 0, false, fmt.Errorf("read %s: %w", procMountInfoPath, mountErr)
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

	collectV1Files := func(memRoot, rel string) error {
		leafDir := path.Join(memRoot, rel)
		exactPaths = append(exactPaths, path.Join(leafDir, "memory.limit_in_bytes"))

		// Honor the kernel-computed hierarchical_memory_limit when available.
		statPath := path.Join(leafDir, "memory.stat")
		if rawStat, err := p.readFile(statPath); err == nil {
			if hierLimit, found, parseErr := parseCgroupV1HierarchicalStat(rawStat); parseErr != nil {
				return fmt.Errorf("parse %s: %w", statPath, parseErr)
			} else if found {
				recordLimit(hierLimit)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read %s: %w", statPath, err)
		}

		for _, parentDir := range cgroupParentDirs(memRoot, rel) {
			useHierPath := path.Join(parentDir, "memory.use_hierarchy")
			rawHier, hierErr := p.readFile(useHierPath)
			if errors.Is(hierErr, os.ErrNotExist) {
				break
			}
			if hierErr != nil {
				return fmt.Errorf("read %s: %w", useHierPath, hierErr)
			}
			switch strings.TrimSpace(string(rawHier)) {
			case "1":
				exactPaths = append(exactPaths, path.Join(parentDir, "memory.limit_in_bytes"))
			case "0":
				return nil
			default:
				return fmt.Errorf("parse %s: unexpected value %q", useHierPath, strings.TrimSpace(string(rawHier)))
			}
		}
		return nil
	}

	for _, line := range strings.Split(string(rawCgroup), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		relative := strings.TrimPrefix(path.Clean("/"+parts[2]), "/")
		if parts[0] == "0" && parts[1] == "" {
			nsRel, hostRel := cgroupRelativePaths(relative, v2MountRoot)
			nsLeafDir := path.Join(nsRoot, nsRel)
			nsInfo, err := p.cgroupDirInfo(nsLeafDir)
			if err != nil {
				return 0, false, err
			}
			// Cgroup v2 enforces memory.max hierarchically across all ancestors.
			if nsInfo != nil {
				exactPaths = append(exactPaths, cgroupAncestorFiles(nsRoot, nsRel, "memory.max")...)
			}
			if hostRel, ok, hostErr := p.resolveHostRelative(hostRoot, nsLeafDir, hostRel, nsInfo); hostErr != nil {
				return 0, false, hostErr
			} else if ok {
				exactPaths = append(exactPaths, cgroupAncestorFiles(hostRoot, hostRel, "memory.max")...)
			}
		}
		for _, controller := range strings.Split(parts[1], ",") {
			if controller != "memory" {
				continue
			}
			nsMemRoot := path.Join(nsRoot, "memory")
			nsRel, hostRel := cgroupRelativePaths(relative, v1MemMountRoot)
			leafDir := path.Join(nsMemRoot, nsRel)
			nsInfo, err := p.cgroupDirInfo(leafDir)
			if err != nil {
				return 0, false, err
			}
			if nsInfo != nil {
				if err := collectV1Files(nsMemRoot, nsRel); err != nil {
					return 0, false, err
				}
			}
			for _, hostMemRoot := range []string{path.Join(hostRoot, "memory"), hostRoot} {
				if hostMemRoot == nsMemRoot {
					continue
				}
				resolvedRel, ok, hostErr := p.resolveHostRelative(hostMemRoot, leafDir, hostRel, nsInfo)
				if hostErr != nil {
					return 0, false, hostErr
				}
				if ok {
					if err := collectV1Files(hostMemRoot, resolvedRel); err != nil {
						return 0, false, err
					}
					break
				}
			}
		}
	}

	seen := make(map[string]struct{}, len(exactPaths)+2)
	evalCandidate := func(filePath string) error {
		if _, ok := seen[filePath]; ok {
			return nil
		}
		seen[filePath] = struct{}{}
		raw, err := p.readFile(filePath)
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
			path.Join(nsRoot, "memory.max"),
			path.Join(nsRoot, "memory/memory.limit_in_bytes"),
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

func (p cgroupProber) cgroupDirInfo(dir string) (fs.FileInfo, error) {
	stat := p.stat
	if stat == nil {
		stat = os.Stat
	}
	info, err := stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, nil
	}
	return info, nil
}

func (p cgroupProber) resolveHostRelative(hostRoot, nsLeafDir, relative string, nsInfo fs.FileInfo) (string, bool, error) {
	if hostRoot == "" || hostRoot == path.Clean(p.nsCgroupRoot) {
		return "", false, nil
	}
	if relative != "" {
		hostInfo, err := p.cgroupDirInfo(path.Join(hostRoot, relative))
		if err != nil {
			return relative, false, err
		}
		// A path derived from mountinfo may name a different cgroup on the host.
		if hostInfo != nil && (nsInfo == nil || os.SameFile(nsInfo, hostInfo)) {
			return relative, true, nil
		}
	}
	if p.findHostRelative != nil {
		return p.findHostRelative(hostRoot, nsLeafDir)
	}
	return "", false, nil
}

// cgroupRelativePaths maps membership to the namespace mount and derives a
// candidate path in the host hierarchy. An empty host path leaves host
// resolution to the inode lookup.
func cgroupRelativePaths(membership, mountRoot string) (nsRel, hostRel string) {
	mountRel, ok := cleanConcreteMountRoot(mountRoot)
	if !ok {
		return membership, ""
	}
	// In the host cgroup namespace, membership already includes the mount root.
	if membership == mountRel {
		return "", membership
	}
	if suffix, ok := strings.CutPrefix(membership, mountRel+"/"); ok {
		return suffix, membership
	}
	// With a namespace-relative membership, the mount root locates it on the host.
	return membership, path.Join(mountRel, membership)
}

func parseCgroupMountRoots(raw []byte, nsCgroupRoot string) (v2Root, v1MemoryRoot string) {
	cleanNsRoot := path.Clean(nsCgroupRoot)
	cleanNsMemRoot := path.Join(cleanNsRoot, "memory")
	for _, line := range strings.Split(string(raw), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		leftFields := strings.Fields(left)
		rightFields := strings.Fields(right)
		if len(leftFields) < 5 || len(rightFields) < 1 {
			continue
		}
		mountRoot := unescapeMountInfoPath(leftFields[3])
		mountPoint := path.Clean(unescapeMountInfoPath(leftFields[4]))
		fsType := rightFields[0]
		var superOpts string
		if len(rightFields) >= 3 {
			superOpts = rightFields[2]
		}
		if mountPoint == cleanNsRoot && fsType == "cgroup2" {
			v2Root = mountRoot
		} else if mountPoint == cleanNsMemRoot && fsType == "cgroup" && hasCSVOption(superOpts, "memory") {
			v1MemoryRoot = mountRoot
		}
	}
	return v2Root, v1MemoryRoot
}

func hasCSVOption(csv, target string) bool {
	for _, opt := range strings.Split(csv, ",") {
		if opt == target {
			return true
		}
	}
	return false
}

func cleanConcreteMountRoot(mountRoot string) (string, bool) {
	// Mountinfo fields are already split and unescaped. Spaces belong to the cgroup name.
	if mountRoot == "" || mountRoot == "/" {
		return "", false
	}
	for _, seg := range strings.Split(mountRoot, "/") {
		if seg == ".." {
			return "", false
		}
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+mountRoot), "/")
	if cleaned == "" || cleaned == "." {
		return "", false
	}
	return cleaned, true
}

func unescapeMountInfoPath(s string) string {
	if strings.IndexByte(s, '\\') < 0 {
		return s
	}
	replacer := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return replacer.Replace(s)
}

func defaultFindHostCgroupRelative(hostRoot, nsLeafDir string) (string, bool, error) {
	nsInfo, err := os.Stat(nsLeafDir)
	if err != nil {
		return "", false, nil
	}
	hostInfo, err := os.Stat(hostRoot)
	if err != nil || os.SameFile(nsInfo, hostInfo) {
		return "", false, nil
	}
	var matched string
	walkErr := filepath.WalkDir(hostRoot, func(candidate string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) || errors.Is(walkErr, fs.ErrPermission) {
				return nil
			}
			return walkErr
		}
		if !entry.IsDir() || candidate == hostRoot {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return nil
		}
		if os.SameFile(nsInfo, info) {
			rel, relErr := filepath.Rel(hostRoot, candidate)
			if relErr == nil {
				matched = filepath.ToSlash(rel)
				return errFoundHostCgroup
			}
		}
		return nil
	})
	if errors.Is(walkErr, errFoundHostCgroup) && matched != "" {
		return matched, true, nil
	}
	if walkErr != nil {
		return "", false, fmt.Errorf("walk %s: %w", hostRoot, walkErr)
	}
	return "", false, nil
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
