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
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// statRegularFS reports a regular destination for a path that is actually a
// FIFO, simulating a workload swapping the path after the pre-open stat.
type statRegularFS struct {
	osStagingFS
	info os.FileInfo
}

func (f statRegularFS) Stat(string) (os.FileInfo, error) { return f.info, nil }

func TestStagedWriteProbeDoesNotBlockOnFIFOAfterStat(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "regular")
	require.NoError(t, os.WriteFile(regular, []byte("ok"), 0o644))
	info, err := os.Stat(regular)
	require.NoError(t, err)

	fifo := filepath.Join(dir, "pipe")
	require.NoError(t, unix.Mkfifo(fifo, 0o644))

	fsys := statRegularFS{info: info}
	done := make(chan error, 1)
	go func() {
		_, err := stagedWrite(fsys, fifo, 0o644, false, fileOwner{}, func(io.Writer) (int64, error) {
			t.Error("write function must not run for a rejected FIFO")
			return 0, nil
		})
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrNotRegularFile)
	case <-time.After(5 * time.Second):
		t.Fatal("stagedWrite probe blocked on FIFO")
	}
}

func TestWriteInPlaceRejectsFIFO(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "pipe")
	require.NoError(t, unix.Mkfifo(fifo, 0o644))

	done := make(chan error, 1)
	go func() {
		_, err := writeInPlace(osStagingFS{}, fifo, 0o644, fileOwner{}, func(io.Writer) (int64, error) {
			t.Error("write function must not run for a rejected FIFO")
			return 0, nil
		})
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrNotRegularFile)
	case <-time.After(5 * time.Second):
		t.Fatal("writeInPlace blocked on FIFO")
	}
}
