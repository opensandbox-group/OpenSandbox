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

package checkpointagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// These cases catch lost trailing holes, incorrect logical size/hash, and
// changes to nonzero content when the copy writer preserves zero extents.
func TestCopyRestoreObjectLogicalContents(t *testing.T) {
	trailing := make([]byte, (2<<20)+123)
	copy(trailing, "first extent")
	copy(trailing[1<<20:], "middle extent")
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"all-zero", make([]byte, 2<<20)},
		{"trailing-zero-unaligned", trailing},
		{"short", []byte{1, 0, 0}},
		{"nonzero", bytes.Repeat([]byte{0xa5}, (2<<20)+17)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			source, target := filepath.Join(root, "source"), filepath.Join(root, "target")
			if err := os.WriteFile(source, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := copyRestoreObject(context.Background(), "memory", source, target)
			if err != nil {
				t.Fatal(err)
			}
			want := RestoreObject{Name: "memory", Size: uint64(len(tc.data)), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(tc.data))}
			if got != want {
				t.Fatalf("descriptor=%+v, want %+v", got, want)
			}
			if err := os.Remove(source); err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(target)
			if err != nil || !bytes.Equal(body, tc.data) {
				t.Fatalf("independent copy differs: size=%d, err=%v", len(body), err)
			}
		})
	}
}

// Cancel on the next read after real bytes have reached resolver staging.
// Checking staging avoids canceling during the earlier source hashing pass.
type cancelDuringRestoreCopyContext struct {
	context.Context
	root   string
	cancel context.CancelFunc
	copied atomic.Int64
}

func (c *cancelDuringRestoreCopyContext) Done() <-chan struct{} {
	paths, _ := filepath.Glob(filepath.Join(c.root, "artifacts", ".restore-artifact-*", "memory"))
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil && info.Size() > 0 {
			c.copied.Store(info.Size())
			c.cancel()
		}
	}
	return c.Context.Done()
}

func TestStageRestoreArtifactsCancellationDuringCopyDoesNotPublish(t *testing.T) {
	source, _ := flatKataCheckpointFixture(t)
	body := bytes.Repeat([]byte{0xa5}, 2<<20)
	if err := os.WriteFile(filepath.Join(source, "memory"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := &cancelDuringRestoreCopyContext{Context: base, root: root, cancel: cancel}
	digest, raw, err := StageRestoreArtifacts(ctx, root, source, validRestoreManifestInput(source))
	if !errors.Is(err, context.Canceled) || digest != "" || len(raw) != 0 {
		t.Fatalf("canceled staging returned digest=%q, raw=%d bytes, err=%v", digest, len(raw), err)
	}
	if copied := ctx.copied.Load(); copied <= 0 || copied >= int64(len(body)) {
		t.Fatalf("cancellation did not interrupt a partial memory copy: copied=%d", copied)
	}
	assertNoRestorePublication(t, root)
}

func TestCopyRestoreObjectFailureDoesNotReturnDescriptor(t *testing.T) {
	root := t.TempDir()
	source, target := filepath.Join(root, "source"), filepath.Join(root, "target")
	if err := os.WriteFile(source, make([]byte, 2<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := copyRestoreObject(ctx, "memory", source, target)
	if !errors.Is(err, context.Canceled) || got != (RestoreObject{}) {
		t.Fatalf("canceled copy returned %+v, %v", got, err)
	}
	// The incomplete destination may remain until the staging owner removes it;
	// an exclusive second copy must not replace it or report success.
	if err := os.WriteFile(target, []byte("preserve existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = copyRestoreObject(context.Background(), "memory", source, target)
	if !errors.Is(err, os.ErrExist) || got != (RestoreObject{}) {
		t.Fatalf("existing destination returned %+v, %v", got, err)
	}
	body, err := os.ReadFile(target)
	if err != nil || string(body) != "preserve existing" {
		t.Fatalf("existing destination changed: %q, %v", body, err)
	}
}
