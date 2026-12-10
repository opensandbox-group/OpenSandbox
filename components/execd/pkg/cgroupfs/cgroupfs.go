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

// Package cgroupfs provides the cgroup filesystem primitives shared by
// execd components: /proc/self/cgroup parsing, hierarchy path resolution,
// and cgroup mount discovery. One shared implementation keeps the resource
// metrics and the OOM watcher from drifting apart on which cgroup scopes
// the sandbox.
package cgroupfs

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// SandboxV2Scope records the sandbox's base cgroup v2 directory before execd
// moves itself into opensandbox-system (OSEP-0031 Phase 2), so resource
// metrics, OOM watching, and eBPF observation stay anchored to the full
// sandbox rather than narrowing to opensandbox-system.
type SandboxV2Scope struct {
	Mount                      string
	BaseRelPath                string
	BaseDir                    string
	SystemDir                  string
	WorkloadDir                string
	ExternalDir                string
	WorkloadCPUQuotaConfigured bool
}

var (
	sandboxV2Mu    sync.RWMutex
	sandboxV2Scope SandboxV2Scope
)

// SetSandboxV2Scope registers the sandbox base cgroup v2 scope.
func SetSandboxV2Scope(scope SandboxV2Scope) {
	sandboxV2Mu.Lock()
	sandboxV2Scope = scope
	sandboxV2Mu.Unlock()
}

// GetSandboxV2Scope returns the registered sandbox base cgroup v2 scope.
func GetSandboxV2Scope() (SandboxV2Scope, bool) {
	sandboxV2Mu.RLock()
	scope := sandboxV2Scope
	sandboxV2Mu.RUnlock()
	return scope, scope.BaseRelPath != ""
}

// ResetSandboxV2Scope clears the registered scope (intended for tests).
func ResetSandboxV2Scope() {
	sandboxV2Mu.Lock()
	sandboxV2Scope = SandboxV2Scope{}
	sandboxV2Mu.Unlock()
}

// Test-overridable input path.
var mountsFile = "/proc/self/mounts"

// Entry is one line of /proc/self/cgroup.
type Entry struct {
	Controllers []string // v1 controller names; empty for the "0::" v2 line
	Path        string
}

// ParseEntries parses /proc/self/cgroup lines of the form
// "hierarchy:controllers:path". Malformed lines are skipped.
func ParseEntries(data []byte) []Entry {
	var entries []Entry
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 || parts[2] == "" {
			continue
		}
		entry := Entry{Path: parts[2]}
		if parts[1] != "" {
			for _, name := range strings.Split(parts[1], ",") {
				if name != "" {
					entry.Controllers = append(entry.Controllers, name)
				}
			}
		}
		entries = append(entries, entry)
	}
	return entries
}

// V2RelPath returns the unified path if memory is not on a v1 hierarchy.
func V2RelPath(entries []Entry) string {
	for _, entry := range entries {
		if slices.Contains(entry.Controllers, "memory") {
			return ""
		}
	}
	return UnifiedRelPath(entries)
}

// UnifiedRelPath returns the unified hierarchy path even on hybrid hosts.
func UnifiedRelPath(entries []Entry) string {
	for _, entry := range entries {
		if len(entry.Controllers) == 0 {
			return entry.Path
		}
	}
	return ""
}

// V1RelPath returns the v1 hierarchy path of the first entry whose
// controller list contains any of the given names.
func V1RelPath(entries []Entry, names ...string) string {
	for _, entry := range entries {
		if len(entry.Controllers) == 0 {
			continue
		}
		for _, name := range names {
			if slices.Contains(entry.Controllers, name) {
				return entry.Path
			}
		}
	}
	return ""
}

// Dir resolves a /proc/self/cgroup path to its directory under the
// controller hierarchy mounted at mountPoint. A cgroup v1 mount can expose a
// subtree instead of the hierarchy root (Docker on v1 without a cgroup
// namespace mounts the container's own cgroup, e.g. root "/docker/<id>"),
// and the process path then already names the mount's top directory. The
// mount root comes from the /proc/self/mountinfo data; when the mount is
// absent there, or the path lies outside its root, the path is joined to
// the mount point unchanged.
func Dir(mountinfo []byte, mountPoint, cgroupPath string) string {
	if root := mountAt(mountinfo, mountPoint, "").root; root != "" && root != "/" {
		cgroupPath = cleanSlash(cgroupPath)
		if cgroupPath == root {
			return mountPoint
		}
		if rel, found := strings.CutPrefix(cgroupPath, root+"/"); found {
			return filepath.Join(mountPoint, filepath.FromSlash(rel))
		}
	}
	return filepath.Join(mountPoint, filepath.FromSlash(cgroupPath))
}

// SubmountCoverage reports whether paths under mountPoint are covered by
// another mount. Callers checking control files can allow an exact self-bind.
// A nil function means mountinfo does not identify the mount.
func SubmountCoverage(mountinfo []byte, mountPoint string) func(path string, allowSelfBind bool) bool {
	mount := mountAt(mountinfo, mountPoint, "")
	if mount.id == "" {
		return nil
	}
	var submounts []string
	for line := range strings.SplitSeq(string(mountinfo), "\n") {
		fields := strings.SplitN(line, " ", 6)
		// A deeper mount is already covered by its first mount below point.
		// Match parent IDs so mounts hidden below a stacked mount are ignored.
		if len(fields) < 5 || fields[1] != mount.id {
			continue
		}
		rel, err := filepath.Rel(mount.point, unescapeMountField(fields[4]))
		if err == nil && rel != "." && filepath.IsLocal(rel) {
			submounts = append(submounts, rel)
		}
	}
	return func(path string, allowSelfBind bool) bool {
		rel, err := filepath.Rel(mountPoint, path)
		if err != nil {
			return false
		}
		for _, submount := range submounts {
			if strings.HasPrefix(rel, submount+string(filepath.Separator)) || (rel == submount && !allowSelfBind) {
				return true
			}
			if rel == submount {
				// The top mount must expose the same filesystem and file as the uncovered path.
				visible := mountAt(mountinfo, filepath.Join(mount.point, rel), mount.id)
				if visible.device != mount.device || visible.root != filepath.ToSlash(filepath.Join(mount.root, rel)) {
					return true
				}
			}
		}
		return false
	}
}

type mountEntry struct{ id, parent, device, root, point string }

// mountAt finds the visible entry for mountPoint. When parentID is known,
// only mounts reachable from that parent at the given point are visible.
func mountAt(mountinfo []byte, mountPoint, parentID string) mountEntry {
	var matches []mountEntry
	targets := []string{filepath.Clean(mountPoint)}
	if parentID == "" {
		if resolved, err := filepath.EvalSymlinks(mountPoint); err == nil && resolved != targets[0] {
			targets = append(targets, resolved)
		}
	}
	for line := range strings.SplitSeq(string(mountinfo), "\n") {
		// mountinfo separates fields with ASCII spaces and leaves Unicode whitespace in paths.
		fields := strings.SplitN(line, " ", 6)
		if len(fields) < 5 {
			continue
		}
		if target := unescapeMountField(fields[4]); slices.Contains(targets, target) {
			matches = append(matches, mountEntry{fields[0], fields[1], fields[2], cleanSlash(unescapeMountField(fields[3])), target})
		}
	}
	if parentID != "" {
		var visible mountEntry
		for {
			child := slices.IndexFunc(matches, func(entry mountEntry) bool {
				return entry.parent == parentID && entry.id != parentID
			})
			if child < 0 {
				return visible
			}
			visible = matches[child]
			parentID = visible.id
		}
	}
	for i := len(matches) - 1; i >= 0; i-- {
		entry := matches[i]
		covered := slices.ContainsFunc(matches, func(other mountEntry) bool {
			return other.id != entry.id && other.parent == entry.id && other.point == entry.point
		})
		if !covered {
			return entry
		}
	}
	return mountEntry{}
}

// cleanSlash cleans a slash-separated cgroup or mount root path.
func cleanSlash(p string) string {
	return filepath.ToSlash(filepath.Clean(filepath.FromSlash(p)))
}

// unescapeMountField decodes the octal escapes (\040 for space, \134 for
// backslash, ...) the kernel uses for paths in mount tables.
func unescapeMountField(field string) string {
	if !strings.Contains(field, "\\") {
		return field
	}
	var b strings.Builder
	for i := 0; i < len(field); i++ {
		if field[i] == '\\' && i+4 <= len(field) {
			if v, err := strconv.ParseUint(field[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(field[i])
	}
	return b.String()
}

// ScanMounts reads /proc/self/mounts and returns the mount point of the
// first entry the matcher accepts.
func ScanMounts(match func(mountPoint, fstype string, options []string) bool) (string, error) {
	data, err := os.ReadFile(mountsFile)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		if match(fields[1], fields[2], fields[3:]) {
			return fields[1], nil
		}
	}
	return "", errors.New("no matching mount in " + mountsFile)
}

// OptionsHave reports whether the mount options contain the given option.
// /proc/self/mounts packs options into one comma-separated field, e.g.
// "rw,nosuid,nodev,memory"; option prefixes do not match.
func OptionsHave(options []string, want string) bool {
	for _, field := range options {
		for _, opt := range strings.Split(field, ",") {
			if opt == want {
				return true
			}
		}
	}
	return false
}
