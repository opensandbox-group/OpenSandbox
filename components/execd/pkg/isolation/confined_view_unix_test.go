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

//go:build unix

package isolation

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// ConfinedView opens through os.Root; the non-blocking flag must be accepted
// there too, otherwise opening a FIFO would still park the handler.
func TestConfinedView_OpenFIFODoesNotBlock(t *testing.T) {
	view, root := newConfinedView(t)
	fifo := filepath.Join(root, "pipe")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("pipe", filepath.Join(root, "pipe-link")); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/tmp/pipe", "/tmp/pipe-link"} {
		t.Run(path, func(t *testing.T) {
			done := make(chan error, 1)
			go func() {
				file, err := view.Open(path)
				if err != nil {
					done <- err
					return
				}
				defer file.Close()
				info, err := file.Stat()
				if err != nil {
					done <- err
					return
				}
				if info.Mode().IsRegular() {
					done <- fmt.Errorf("opened FIFO reported as regular file: %s", info.Mode())
					return
				}
				done <- nil
			}()

			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("ConfinedView.Open(%s) blocked on FIFO", path)
			}
		})
	}
}
