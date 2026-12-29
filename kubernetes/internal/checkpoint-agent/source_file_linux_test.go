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
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSourceFileDigestRejectsPostCreationChanges(t *testing.T) {
	for _, kind := range []string{"ctime-only", "symlink", "parent-symlink", "backdated-replacement"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("KATA_EVIDENCE_ROOT", dir)
			path := filepath.Join(dir, "config.toml")
			if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-time.Hour)
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
			// Establish a valid pre-creation file before exercising the mutation.
			time.Sleep(1100 * time.Millisecond)
			created := time.Now()
			if _, err := sourceFileDigest(context.Background(), path, created); err != nil {
				t.Fatalf("baseline rejected: %v", err)
			}
			switch kind {
			case "ctime-only":
				if err := os.Chmod(path, 0o640); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				link := filepath.Join(dir, "link.toml")
				if err := os.Symlink(path, link); err != nil {
					t.Fatal(err)
				}
				path = link
			case "parent-symlink":
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(dir, link); err != nil {
					t.Fatal(err)
				}
				path = filepath.Join(link, "config.toml")
			case "backdated-replacement":
				// Replacing content while restoring mtime must still fail ctime.
				if err := os.WriteFile(path, []byte("replaced"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, old, old); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := sourceFileDigest(context.Background(), path, created); err == nil {
				t.Fatal("changed source evidence admitted")
			}
		})
	}
}

func TestSourceFileDigestRejectsAtomicDirectoryPublication(t *testing.T) {
	root := t.TempDir()
	t.Setenv("KATA_EVIDENCE_ROOT", root)
	for _, name := range []string{"active", "candidate"} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(1100 * time.Millisecond)
	created := time.Now()
	path := filepath.Join(root, "active", "config.toml")
	if _, err := sourceFileDigest(context.Background(), path, created); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "active"), filepath.Join(root, "previous")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "candidate"), filepath.Join(root, "active")); err != nil {
		t.Fatal(err)
	}
	if _, err := sourceFileDigest(context.Background(), path, created); err == nil {
		t.Fatal("post-creation directory publication admitted")
	}
}
