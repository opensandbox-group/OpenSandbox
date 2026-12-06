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
	"runtime"
	"slices"
	"strings"
	"testing"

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

func TestCgroupMemoryLimitWithReadFile(t *testing.T) {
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
			readFile := func(path string) ([]byte, error) {
				if err, ok := tt.readErrs[path]; ok {
					return nil, err
				}
				if contents, ok := tt.files[path]; ok {
					return []byte(contents), nil
				}
				return nil, fmt.Errorf("%s: %w", path, os.ErrNotExist)
			}

			limit, limited, err := cgroupMemoryLimitWithReadFile(readFile)
			if tt.wantErrPath != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrPath) {
					t.Fatalf("cgroupMemoryLimitWithReadFile() error = %v, want path %q", err, tt.wantErrPath)
				}
				return
			}
			if err != nil {
				t.Fatalf("cgroupMemoryLimitWithReadFile() error = %v", err)
			}
			if limit != tt.wantLimit || limited != tt.wantLimited {
				t.Fatalf("cgroupMemoryLimitWithReadFile() = (%d, %t), want (%d, %t)", limit, limited, tt.wantLimit, tt.wantLimited)
			}
		})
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

func TestValidateUnsupportedOnNonLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("Linux supports host resource validation")
	}
	if err := Validate(config.Config{}); err == nil || !strings.Contains(err.Error(), "only on Linux") {
		t.Fatalf("Validate() error = %v, want non-Linux unsupported error", err)
	}
}
