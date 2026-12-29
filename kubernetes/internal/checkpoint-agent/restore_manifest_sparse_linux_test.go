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

package checkpointagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// File-size limits are confined to a subprocess. The dense case fails while
// copying; the all-zero case only fails at the final Truncate after seeks.
func TestCopyRestoreObjectFileSizeFailures(t *testing.T) {
	if source := os.Getenv("OSB_TEST_RESTORE_COPY_FAILURE"); source != "" {
		limit := &syscall.Rlimit{Cur: 512 << 10, Max: 512 << 10}
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, limit); err != nil {
			t.Fatal(err)
		}
		got, err := copyRestoreObject(context.Background(), "memory", source, source+".copy")
		if !errors.Is(err, syscall.EFBIG) || got != (RestoreObject{}) {
			t.Fatalf("limited copy returned %+v, %v", got, err)
		}
		return
	}
	for _, nonzero := range []bool{false, true} {
		t.Run(fmt.Sprintf("nonzero=%t", nonzero), func(t *testing.T) {
			body := make([]byte, 2<<20)
			if nonzero {
				for i := range body {
					body[i] = 0xa5
				}
			}
			path := filepath.Join(t.TempDir(), "source")
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestCopyRestoreObjectFileSizeFailures$", "-test.count=1")
			cmd.Env = append(os.Environ(), "OSB_TEST_RESTORE_COPY_FAILURE="+path)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("limited subprocess: %v\n%s", err, output)
			}
		})
	}
}

// Run the actual resolver publication, not only a sparse fixture or writer.
// Dense copying must fail allocation checks even when all hashes still match.
func TestStageRestoreArtifactsPreservesSparseObjects(t *testing.T) {
	source, files := flatKataCheckpointFixture(t)
	want := make([]byte, (8<<20)+123)
	copy(want, "first extent")
	copy(want[4<<20:], "middle extent")
	// Leave a large trailing zero range to require final Truncate.
	for _, name := range []string{"memory", "rootfs-diff.drive_0", "rootfs-diff.drive_1"} {
		body := want
		if name == "rootfs-diff.drive_1" {
			body = make([]byte, len(want))
		}
		if err := os.WriteFile(filepath.Join(source, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
		files[name] = string(body)
	}
	root := t.TempDir()
	digest, _, err := StageRestoreArtifacts(context.Background(), root, source, validRestoreManifestInput(source))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "artifacts", strings.TrimPrefix(digest, "sha256:"))
	record := PublicationRecord{Owner: PublicationOwner{ResolverRoot: root}, ManifestDigest: digest}
	for _, name := range []string{"memory", "state", "config.dump", "rootfs-diff.drive_0", "rootfs-diff.drive_1"} {
		body := []byte(files[name])
		path := filepath.Join(dir, name)
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, body) {
			t.Fatalf("published %s differs after source deletion: %v", name, err)
		}
		record.Files = append(record.Files, RestoreObject{Name: name, Size: uint64(len(body)), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(body))})
		if len(body) >= 8<<20 {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			allocated := info.Sys().(*syscall.Stat_t).Blocks * 512
			t.Logf("%s logical=%d allocated=%d", name, info.Size(), allocated)
			if allocated >= info.Size()/2 {
				t.Errorf("resolver %s expanded zero extents: allocated=%d logical=%d", name, allocated, info.Size())
			}
			if info.Mode().Perm() != 0o640 {
				t.Errorf("resolver %s mode=%o, want 640", name, info.Mode().Perm())
			}
		}
	}
	if _, err := verifyCompleteResolverPublication(context.Background(), record); err != nil {
		t.Fatalf("independent resolver validation: %v", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "memory"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteAt([]byte{1}, 6<<20)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		t.Fatalf("tamper zero extent: %v, %v", writeErr, closeErr)
	}
	if _, err := verifyCompleteResolverPublication(context.Background(), record); err == nil {
		t.Fatal("zero-extent tampering passed complete resolver validation")
	}
}
