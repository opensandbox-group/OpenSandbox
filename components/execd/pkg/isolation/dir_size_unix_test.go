//go:build unix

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
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDirSizeDepthBudget(t *testing.T) {
	cases := []struct {
		softLimit uint64
		want      int
	}{
		{0, 0},
		{64, 0},
		{dirSizeFDReserve, 0},
		{dirSizeFDReserve + 3, 0},
		{dirSizeFDReserve + 4, 1},
		{dirSizeFDReserve + 40, 10},
		{1024, dirSizeMaxOpenDepth},
		{1 << 20, dirSizeMaxOpenDepth},
	}
	for _, tc := range cases {
		if got := dirSizeDepthBudget(tc.softLimit); got != tc.want {
			t.Errorf("dirSizeDepthBudget(%d) = %d, want %d", tc.softLimit, got, tc.want)
		}
	}
}

func TestDirSize_ZeroRetainedDepth(t *testing.T) {
	root := t.TempDir()
	cur := root
	for range 32 {
		cur = filepath.Join(cur, "d")
		if err := os.Mkdir(cur, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cur, "leaf.bin"), make([]byte, 42), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := dirSizeWithMaxDepth(root, 0)
	if err != nil {
		t.Fatalf("dirSizeWithMaxDepth(0) error = %v", err)
	}
	if got != 42 {
		t.Fatalf("dirSizeWithMaxDepth(0) = %d, want 42", got)
	}
}

func TestOpenChildDir_EMFILEFallsBackToClosingParent(t *testing.T) {
	parentClosed := false
	var calls []int
	openFn := func(parentFD int, name string) (int, error) {
		calls = append(calls, parentFD)
		if parentFD != unix.AT_FDCWD {
			return -1, unix.EMFILE
		}
		return 99, nil
	}

	opened, err := openChildDir(true, 7, "child", "/tmp/child", func() {
		parentClosed = true
	}, openFn)
	if err != nil {
		t.Fatalf("openChildDir() error = %v, want nil after fallback", err)
	}
	if !parentClosed {
		t.Fatal("expected parent directory FD to be closed before fallback retry")
	}
	if !opened.fellBack || opened.fd != 99 {
		t.Fatalf("opened = %+v, want {fd:99 fellBack:true}", opened)
	}
	if len(calls) != 2 || calls[0] != 7 || calls[1] != unix.AT_FDCWD {
		t.Fatalf("open calls = %v, want [7 AT_FDCWD]", calls)
	}
}
