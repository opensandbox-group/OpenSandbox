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
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Containerd ingests only regular tar members. Old GNU sparse headers (type S)
// are skipped by its OCI importer, even though Go can read their contents.
func TestSparseTransportPreservesOCIRegularBlobAndBytes(t *testing.T) {
	for _, sparse := range []bool{true, false} {
		t.Run(map[bool]string{true: "sparse", false: "dense"}[sparse], func(t *testing.T) {
			root := t.TempDir()
			layout := filepath.Join(root, "layout")
			if err := os.MkdirAll(filepath.Join(layout, "blobs", "sha256"), 0o700); err != nil {
				t.Fatal(err)
			}
			want := make([]byte, 8<<20)
			copy(want, "first extent")
			copy(want[len(want)-4096:], "last extent")
			blob := filepath.Join(layout, "blobs", "sha256", "payload")
			if !sparse {
				if err := os.WriteFile(blob, want, 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				f, err := os.Create(blob)
				if err != nil {
					t.Fatal(err)
				}
				if err := f.Truncate(int64(len(want))); err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteAt(want[:4096], 0); err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteAt(want[len(want)-4096:], int64(len(want)-4096)); err != nil {
					t.Fatal(err)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			}
			transport := filepath.Join(root, "transport.tar")
			if err := SparseTarRunner(context.Background(), layout, transport); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(transport)
			if err != nil {
				t.Fatal(err)
			}
			if sparse && info.Size() >= int64(len(want))/2 {
				t.Errorf("transport expanded zero-filled blob: %d bytes", info.Size())
			}
			f, err := os.Open(transport)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			reader := tar.NewReader(f)
			found := false
			for {
				hdr, err := reader.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if filepath.ToSlash(filepath.Clean(hdr.Name)) != "blobs/sha256/payload" {
					continue
				}
				found = true
				if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
					t.Errorf("blob type %q would be ignored by containerd", hdr.Typeflag)
				}
				got, err := io.ReadAll(reader)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, want) {
					t.Fatal("OCI blob bytes changed")
				}
			}
			if !found {
				t.Fatal("OCI blob missing from transport")
			}
		})
	}
}

func TestSparseTransportRejectsLinksAndSpecialFiles(t *testing.T) {
	for _, kind := range []string{"symlink", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			layout := filepath.Join(root, "layout")
			if err := os.Mkdir(layout, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(layout, "unsafe")
			var err error
			if kind == "symlink" {
				err = os.Symlink("/etc/passwd", path)
			} else {
				err = syscall.Mkfifo(path, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := SparseTarRunner(context.Background(), layout, filepath.Join(root, "transport.tar")); err == nil {
				t.Fatal("unsafe OCI layout was archived")
			}
		})
	}
}
