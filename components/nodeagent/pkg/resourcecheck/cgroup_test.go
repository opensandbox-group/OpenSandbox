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
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/alibaba/opensandbox/nodeagent/pkg/config"
)

func TestCgroupAncestorFiles(t *testing.T) {
	got := cgroupAncestorFiles("/sys/fs/cgroup", "kubepods.slice/kubepods-burstable.slice/pod-a/container-b", "memory.max")
	want := []string{
		"/sys/fs/cgroup/kubepods.slice/kubepods-burstable.slice/pod-a/container-b/memory.max",
		"/sys/fs/cgroup/kubepods.slice/kubepods-burstable.slice/pod-a/memory.max",
		"/sys/fs/cgroup/kubepods.slice/kubepods-burstable.slice/memory.max",
		"/sys/fs/cgroup/kubepods.slice/memory.max",
		"/sys/fs/cgroup/memory.max",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("cgroupAncestorFiles() = %v, want %v", got, want)
	}

	rootOnly := cgroupAncestorFiles("/sys/fs/cgroup", "/", "memory.max")
	if !slices.Equal(rootOnly, []string{"/sys/fs/cgroup/memory.max"}) {
		t.Fatalf("cgroupAncestorFiles(root) = %v", rootOnly)
	}
}

func TestCgroupMemoryLimit(t *testing.T) {
	escapedRoot := subtreeV2CgroupFiles()
	escapedRoot[procCgroupPath] = "0::/kubepods.slice /pod.scope/container.scope\n"
	escapedRoot[procMountInfoPath] = "36 25 0:31 /kubepods.slice\\040 /sys/fs/cgroup ro - cgroup2 cgroup2 rw\n"
	hostOnlyLeaf := hostNamespaceV2CgroupFiles()
	delete(hostOnlyLeaf, "/sys/fs/cgroup/docker-123.scope/memory.max")
	missingHostLeaf := hostNamespaceV2CgroupFiles()
	delete(missingHostLeaf, "/host/sys/fs/cgroup/parent.slice/docker-123.scope/memory.max")
	missingHostLeaf["/host/sys/fs/cgroup/parent.slice/memory.max"] = "67108864\n"
	tests := []struct {
		name        string
		files       map[string]string
		readErrs    map[string]error
		wantLimit   uint64
		wantLimited bool
		wantErrPath string
	}{
		{
			name: "finite v2 limit",
			files: map[string]string{
				procCgroupPath: "0::/kubepods/pod-a\n",
				"/sys/fs/cgroup/kubepods/pod-a/memory.max": "536870912\n",
			},
			wantLimit:   536870912,
			wantLimited: true,
		},
		{
			name: "v2 leaf max bounded by ancestor pod limit",
			files: map[string]string{
				procCgroupPath: "0::/kubepods/pod-a/container-b\n",
				"/sys/fs/cgroup/kubepods/pod-a/container-b/memory.max": "max\n",
				"/sys/fs/cgroup/kubepods/pod-a/memory.max":             "134217728\n",
				"/sys/fs/cgroup/kubepods/memory.max":                   "max\n",
			},
			wantLimit:   134217728,
			wantLimited: true,
		},
		{
			name: "v2 larger leaf limit bounded by tighter ancestor pod limit",
			files: map[string]string{
				procCgroupPath: "0::/kubepods/pod-a/container-b\n",
				"/sys/fs/cgroup/kubepods/pod-a/container-b/memory.max": "536870912\n",
				"/sys/fs/cgroup/kubepods/pod-a/memory.max":             "134217728\n",
				"/sys/fs/cgroup/kubepods/memory.max":                   "268435456\n",
			},
			wantLimit:   134217728,
			wantLimited: true,
		},
		{
			name: "v2 tighter leaf limit wins over looser ancestor limit",
			files: map[string]string{
				procCgroupPath: "0::/kubepods/pod-a/container-b\n",
				"/sys/fs/cgroup/kubepods/pod-a/container-b/memory.max": "67108864\n",
				"/sys/fs/cgroup/kubepods/pod-a/memory.max":             "134217728\n",
				"/sys/fs/cgroup/kubepods/memory.max":                   "268435456\n",
			},
			wantLimit:   67108864,
			wantLimited: true,
		},
		{
			name: "v2 root cgroup namespace limit",
			files: map[string]string{
				procCgroupPath:              "0::/\n",
				"/sys/fs/cgroup/memory.max": "134217728\n",
			},
			wantLimit:   134217728,
			wantLimited: true,
		},
		{
			name:        "v2 subtree mount resolves pod limit without host mount",
			files:       subtreeV2CgroupFiles(),
			wantLimit:   128 << 20,
			wantLimited: true,
		},
		{
			name:        "v2 subtree mount preserves an escaped space at the end of the root",
			files:       escapedRoot,
			wantLimit:   128 << 20,
			wantLimited: true,
		},
		{
			name:        "v2 Docker host cgroup namespace with namespace mount rooted at the parent slice",
			files:       hostNamespaceV2CgroupFiles(),
			wantLimit:   128 << 20,
			wantLimited: true,
		},
		{
			name:        "v2 Docker host cgroup namespace leaf available only through the host mount",
			files:       hostOnlyLeaf,
			wantLimit:   128 << 20,
			wantLimited: true,
		},
		{
			name:        "v2 host parent limit ignored when the host mount has no matching descendant",
			files:       missingHostLeaf,
			wantLimit:   128 << 20,
			wantLimited: true,
		},
		{
			name: "v2 private cgroupns 0::/ resolves ancestor pod limit via mountinfo and host cgroup mount",
			files: map[string]string{
				procCgroupPath:              "0::/\n",
				"/sys/fs/cgroup/memory.max": "max\n",
				procMountInfoPath:           "36 25 0:31 /kubepods.slice/kubepods-burstable.slice/pod-123/cri-containerd-abc\\040def.scope /sys/fs/cgroup ro,nosuid,nodev,noexec,relatime - cgroup2 cgroup2 rw\n",
				"/host/sys/fs/cgroup/kubepods.slice/kubepods-burstable.slice/pod-123/cri-containerd-abc def.scope/memory.max": "max\n",
				"/host/sys/fs/cgroup/kubepods.slice/kubepods-burstable.slice/pod-123/memory.max":                              "268435456\n",
				"/host/sys/fs/cgroup/kubepods.slice/kubepods-burstable.slice/memory.max":                                      "max\n",
				"/host/sys/fs/cgroup/kubepods.slice/memory.max":                                                               "max\n",
				"/host/sys/fs/cgroup/memory.max":                                                                              "max\n",
			},
			wantLimit:   268435456,
			wantLimited: true,
		},
		{
			name: "v1 private cgroupns memory:/ resolves ancestor pod limit via mountinfo and host cgroup mount",
			files: map[string]string{
				procCgroupPath:    "5:memory:/\n",
				procMountInfoPath: "40 25 0:34 /kubepods/burstable/pod-123/container-abc /sys/fs/cgroup/memory ro,nosuid,nodev,noexec - cgroup cgroup rw,memory\n",
				"/host/sys/fs/cgroup/memory/kubepods/burstable/pod-123/container-abc/memory.limit_in_bytes": "1152921504606846976\n",
				"/sys/fs/cgroup/memory/memory.limit_in_bytes":                                               "1152921504606846976\n",
				"/host/sys/fs/cgroup/memory/kubepods/burstable/pod-123/memory.use_hierarchy":                "1\n",
				"/host/sys/fs/cgroup/memory/kubepods/burstable/pod-123/memory.limit_in_bytes":               "134217728\n",
				"/host/sys/fs/cgroup/memory/kubepods/burstable/memory.use_hierarchy":                        "1\n",
				"/host/sys/fs/cgroup/memory/kubepods/burstable/memory.limit_in_bytes":                       "1152921504606846976\n",
				"/host/sys/fs/cgroup/memory/kubepods/memory.use_hierarchy":                                  "0\n",
				"/host/sys/fs/cgroup/memory/kubepods/memory.limit_in_bytes":                                 "67108864\n",
			},
			wantLimit:   134217728,
			wantLimited: true,
		},
		{
			name: "v1 Docker host cgroup namespace with memory controller mount rooted at the parent slice",
			files: map[string]string{
				procCgroupPath:    "5:memory:/parent.slice/docker-123.scope\n",
				procMountInfoPath: "40 25 0:34 /parent.slice /sys/fs/cgroup/memory ro - cgroup cgroup rw,memory\n41 25 0:34 / /host/sys/fs/cgroup/memory ro - cgroup cgroup rw,memory\n",
				"/sys/fs/cgroup/memory/docker-123.scope/memory.limit_in_bytes":                   "134217728\n",
				"/sys/fs/cgroup/memory/memory.use_hierarchy":                                     "1\n",
				"/sys/fs/cgroup/memory/memory.limit_in_bytes":                                    "536870912\n",
				"/host/sys/fs/cgroup/memory/parent.slice/docker-123.scope/memory.limit_in_bytes": "134217728\n",
				"/host/sys/fs/cgroup/memory/parent.slice/memory.use_hierarchy":                   "1\n",
				"/host/sys/fs/cgroup/memory/parent.slice/memory.limit_in_bytes":                  "536870912\n",
			},
			wantLimit:   128 << 20,
			wantLimited: true,
		},
		{
			name: "v2 max across all ancestors is unlimited",
			files: map[string]string{
				procCgroupPath: "0::/kubepods/pod-a\n",
				"/sys/fs/cgroup/kubepods/pod-a/memory.max": "max\n",
				"/sys/fs/cgroup/kubepods/memory.max":       "max\n",
			},
		},
		{
			name: "v1 sentinel is unlimited",
			files: map[string]string{
				procCgroupPath: "5:memory:/kubepods/pod-a\n",
				"/sys/fs/cgroup/memory/kubepods/pod-a/memory.limit_in_bytes": "1152921504606846976\n",
			},
		},
		{
			name: "v1 leaf unlimited bounded by ancestor pod limit when use_hierarchy enabled",
			files: map[string]string{
				procCgroupPath: "5:memory:/kubepods/pod-a/container-b\n",
				"/sys/fs/cgroup/memory/kubepods/pod-a/container-b/memory.limit_in_bytes": "1152921504606846976\n",
				"/sys/fs/cgroup/memory/kubepods/pod-a/memory.use_hierarchy":              "1\n",
				"/sys/fs/cgroup/memory/kubepods/pod-a/memory.limit_in_bytes":             "134217728\n",
				"/sys/fs/cgroup/memory/kubepods/memory.use_hierarchy":                    "1\n",
				"/sys/fs/cgroup/memory/kubepods/memory.limit_in_bytes":                   "1152921504606846976\n",
				"/sys/fs/cgroup/memory/memory.use_hierarchy":                             "0\n",
			},
			wantLimit:   134217728,
			wantLimited: true,
		},
		{
			name: "v1 parent limit ignored when parent use_hierarchy disabled",
			files: map[string]string{
				procCgroupPath: "5:memory:/leaf\n",
				"/sys/fs/cgroup/memory/leaf/memory.limit_in_bytes": "1073741824\n",
				"/sys/fs/cgroup/memory/memory.use_hierarchy":       "0\n",
				"/sys/fs/cgroup/memory/memory.limit_in_bytes":      "134217728\n",
			},
			wantLimit:   1073741824,
			wantLimited: true,
		},
		{
			name: "v1 leaf memory.stat hierarchical_memory_limit enforces ancestor ceiling",
			files: map[string]string{
				procCgroupPath: "5:memory:/kubepods/pod-a/container-b\n",
				"/sys/fs/cgroup/memory/kubepods/pod-a/container-b/memory.limit_in_bytes": "1152921504606846976\n",
				"/sys/fs/cgroup/memory/kubepods/pod-a/container-b/memory.stat":           "cache 4096\nhierarchical_memory_limit 134217728\nrss 8192\n",
			},
			wantLimit:   134217728,
			wantLimited: true,
		},
		{
			name: "missing candidates are unlimited",
			files: map[string]string{
				procCgroupPath: "0::/kubepods/pod-a\n",
			},
		},
		{
			name: "invalid exact candidate fails despite valid fallback",
			files: map[string]string{
				procCgroupPath: "0::/kubepods/pod-a\n",
				"/sys/fs/cgroup/kubepods/pod-a/memory.max": "not-a-number\n",
				"/sys/fs/cgroup/memory.max":                "268435456\n",
			},
			wantErrPath: "/sys/fs/cgroup/kubepods/pod-a/memory.max",
		},
		{
			name: "invalid ancestor v2 candidate fails",
			files: map[string]string{
				procCgroupPath: "0::/kubepods/pod-a\n",
				"/sys/fs/cgroup/kubepods/pod-a/memory.max": "max\n",
				"/sys/fs/cgroup/kubepods/memory.max":       "corrupt\n",
			},
			wantErrPath: "/sys/fs/cgroup/kubepods/memory.max",
		},
		{
			name: "unreadable exact candidate fails despite valid fallback",
			files: map[string]string{
				procCgroupPath:              "0::/kubepods/pod-a\n",
				"/sys/fs/cgroup/memory.max": "max\n",
			},
			readErrs: map[string]error{
				"/sys/fs/cgroup/kubepods/pod-a/memory.max": errors.New("permission denied"),
			},
			wantErrPath: "/sys/fs/cgroup/kubepods/pod-a/memory.max",
		},
		{
			name: "unreadable ancestor v2 candidate fails",
			files: map[string]string{
				procCgroupPath: "0::/kubepods/pod-a\n",
				"/sys/fs/cgroup/kubepods/pod-a/memory.max": "max\n",
			},
			readErrs: map[string]error{
				"/sys/fs/cgroup/kubepods/memory.max": errors.New("permission denied"),
			},
			wantErrPath: "/sys/fs/cgroup/kubepods/memory.max",
		},
		{
			name: "proc cgroup read failure",
			readErrs: map[string]error{
				procCgroupPath: errors.New("I/O error"),
			},
			wantErrPath: procCgroupPath,
		},
		{
			name: "invalid sole candidate",
			files: map[string]string{
				procCgroupPath: "0::/kubepods/pod-a\n",
				"/sys/fs/cgroup/kubepods/pod-a/memory.max": "not-a-number\n",
			},
			wantErrPath: "/sys/fs/cgroup/kubepods/pod-a/memory.max",
		},
		{
			name: "unreadable sole candidate",
			files: map[string]string{
				procCgroupPath: "5:memory:/kubepods/pod-a\n",
			},
			readErrs: map[string]error{
				"/sys/fs/cgroup/memory/kubepods/pod-a/memory.limit_in_bytes": errors.New("permission denied"),
			},
			wantErrPath: "/sys/fs/cgroup/memory/kubepods/pod-a/memory.limit_in_bytes",
		},
		{
			name: "fallback candidate error surfaces when no exact cgroup matched",
			files: map[string]string{
				procCgroupPath: "2:cpu:/kubepods/pod-a\n",
				"/sys/fs/cgroup/memory/memory.limit_in_bytes": "not-a-number\n",
			},
			wantErrPath: "/sys/fs/cgroup/memory/memory.limit_in_bytes",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limit, limited, err := cgroupFixtureProber(t, tt.files, tt.readErrs).memoryLimit()
			if tt.wantErrPath != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrPath) {
					t.Fatalf("memoryLimit() error = %v, want path %q", err, tt.wantErrPath)
				}
				return
			}
			if err != nil {
				t.Fatalf("memoryLimit() error = %v", err)
			}
			if limit != tt.wantLimit || limited != tt.wantLimited {
				t.Fatalf("memoryLimit() = (%d, %t), want (%d, %t)", limit, limited, tt.wantLimit, tt.wantLimited)
			}
		})
	}
}

func cgroupFixtureProber(t *testing.T, files map[string]string, readErrs map[string]error) cgroupProber {
	t.Helper()
	// These fixtures model matching namespace and host views of an existing leaf.
	dirInfo, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fixture := make(fstest.MapFS, len(files)+len(readErrs))
	for filePath, contents := range files {
		fixture[strings.TrimPrefix(filePath, "/")] = &fstest.MapFile{Data: []byte(contents)}
	}
	for filePath := range readErrs {
		fixture[strings.TrimPrefix(filePath, "/")] = &fstest.MapFile{}
	}
	return cgroupProber{
		nsCgroupRoot:   defaultNsCgroupRoot,
		hostCgroupRoot: defaultHostCgroupRoot,
		readFile: func(filePath string) ([]byte, error) {
			if err, ok := readErrs[filePath]; ok {
				return nil, err
			}
			return fixture.ReadFile(strings.TrimPrefix(filePath, "/"))
		},
		stat: func(filePath string) (fs.FileInfo, error) {
			info, err := fixture.Stat(strings.TrimPrefix(filePath, "/"))
			if err == nil && info.IsDir() {
				return dirInfo, nil
			}
			return info, err
		},
	}
}

func subtreeV2CgroupFiles() map[string]string {
	return map[string]string{
		procCgroupPath:    "0::/kubepods.slice/pod.scope/container.scope\n",
		procMountInfoPath: "36 25 0:31 /kubepods.slice /sys/fs/cgroup ro - cgroup2 cgroup2 rw\n",
		"/sys/fs/cgroup/pod.scope/container.scope/memory.max": "268435456\n",
		"/sys/fs/cgroup/pod.scope/memory.max":                 "134217728\n",
		"/sys/fs/cgroup/memory.max":                           "536870912\n",
	}
}

func hostNamespaceV2CgroupFiles() map[string]string {
	return map[string]string{
		procCgroupPath:    "0::/parent.slice/docker-123.scope\n",
		procMountInfoPath: "36 25 0:31 /parent.slice /sys/fs/cgroup ro - cgroup2 cgroup2 rw\n37 25 0:31 / /host/sys/fs/cgroup ro - cgroup2 cgroup2 rw\n",
		"/sys/fs/cgroup/docker-123.scope/memory.max":                   "134217728\n",
		"/sys/fs/cgroup/memory.max":                                    "536870912\n",
		"/host/sys/fs/cgroup/parent.slice/docker-123.scope/memory.max": "134217728\n",
		"/host/sys/fs/cgroup/parent.slice/memory.max":                  "536870912\n",
	}
}

func TestReserveForClampsBounds(t *testing.T) {
	if got := reserveFor(-100); got != 16<<20 {
		t.Fatalf("reserveFor(-100) = %d, want %d", got, 16<<20)
	}
	if got := reserveFor(0); got != 16<<20 {
		t.Fatalf("reserveFor(0) = %d, want %d", got, 16<<20)
	}
	if got := reserveFor(1 << 30); got != (1<<30)/20 {
		t.Fatalf("reserveFor(1GiB) = %d, want %d", got, (1<<30)/20)
	}
	if got := reserveFor(100 << 30); got != 256<<20 {
		t.Fatalf("reserveFor(100GiB) = %d, want %d", got, 256<<20)
	}
}

func TestPrivateCgroupNamespaceVirtualizedMountInfoResolvesViaSameFile(t *testing.T) {
	tmp := t.TempDir()
	hostRoot := filepath.Join(tmp, "host-cgroup")
	podDir := filepath.Join(hostRoot, "kubepods.slice", "kubepods-burstable.slice", "pod-xyz")
	leafDir := filepath.Join(podDir, "cri-containerd-nodeagent.scope")
	if err := os.MkdirAll(leafDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leafDir, "memory.max"), []byte("max\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(podDir, "memory.max"), []byte("134217728\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostRoot, "kubepods.slice", "memory.max"), []byte("max\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate /sys/fs/cgroup mounted at the container leaf inside a private cgroup
	// namespace where Linux cgroup_show_path virtualizes mountinfo roots to "/" and "/../../..".
	nsRoot := filepath.Join(tmp, "ns-cgroup")
	if err := os.Symlink(leafDir, nsRoot); err != nil {
		t.Fatal(err)
	}

	virtualFiles := map[string]string{
		procCgroupPath:    "0::/\n",
		procMountInfoPath: fmt.Sprintf("36 25 0:31 / %s ro - cgroup2 cgroup2 rw\n37 25 0:31 /../../../.. %s ro - cgroup2 cgroup2 rw\n", nsRoot, hostRoot),
	}
	prober := cgroupProber{
		nsCgroupRoot:     nsRoot,
		hostCgroupRoot:   hostRoot,
		findHostRelative: defaultFindHostCgroupRelative,
		readFile: func(p string) ([]byte, error) {
			if raw, ok := virtualFiles[p]; ok {
				return []byte(raw), nil
			}
			return os.ReadFile(filepath.FromSlash(p))
		},
	}
	limit, limited, err := prober.memoryLimit()
	if err != nil {
		t.Fatalf("prober.memoryLimit() error = %v", err)
	}
	if !limited || limit != 134217728 {
		t.Fatalf("prober.memoryLimit() = (%d, %t), want (134217728, true)", limit, limited)
	}
}

func TestPrivateCgroupNamespaceRejectsCollidingHostLeaf(t *testing.T) {
	const service = "nodeagent.service"
	tmp := t.TempDir()
	hostRoot := filepath.ToSlash(filepath.Join(tmp, "host-cgroup"))
	delegatedRoot := filepath.Join(hostRoot, "delegated.slice", "outer.scope")
	subtree := filepath.Join(delegatedRoot, "system.slice")
	for dir, limit := range map[string]string{
		filepath.Join(hostRoot, "system.slice", service): "67108864\n",
		filepath.Join(subtree, service):                  "max\n",
		delegatedRoot:                                    "536870912\n",
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte(limit), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	nsRoot := filepath.ToSlash(filepath.Join(tmp, "ns-cgroup"))
	if err := os.Symlink(subtree, nsRoot); err != nil {
		t.Fatal(err)
	}
	prober := cgroupProber{
		nsCgroupRoot:     nsRoot,
		hostCgroupRoot:   hostRoot,
		findHostRelative: defaultFindHostCgroupRelative,
		readFile: func(p string) ([]byte, error) {
			switch p {
			case procCgroupPath:
				return []byte("0::/system.slice/" + service + "\n"), nil
			case procMountInfoPath:
				return fmt.Appendf(nil, "36 25 0:31 /system.slice %s ro - cgroup2 cgroup2 rw\n37 25 0:31 /../.. %s ro - cgroup2 cgroup2 rw\n", nsRoot, hostRoot), nil
			default:
				return os.ReadFile(p)
			}
		},
	}
	if limit, limited, err := prober.memoryLimit(); err != nil || !limited || limit != 512<<20 {
		t.Fatalf("memoryLimit() = (%d, %t, %v), want (%d, true, nil)", limit, limited, err, 512<<20)
	}
}

func TestValidateUnsupportedOnNonLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("Linux supports host resource validation")
	}
	if err := Validate(config.Config{}); err == nil || !strings.Contains(err.Error(), "only on Linux") {
		t.Fatalf("Validate() error = %v, want non-Linux unsupported error", err)
	}
}
