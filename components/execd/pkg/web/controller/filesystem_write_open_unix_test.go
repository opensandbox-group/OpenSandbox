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

package controller

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func TestOpenRegularFileNonBlockingRejectsFIFO(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "pipe")
	require.NoError(t, unix.Mkfifo(fifo, 0o644))

	// O_WRONLY on a FIFO without a reader is the exact probe that used to
	// block the handler when the target was swapped after stat.
	done := make(chan error, 1)
	go func() {
		file, _, err := openRegularFileNonBlocking(fifo, os.O_WRONLY, 0)
		if file != nil {
			_ = file.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, errNotRegularFile)
	case <-time.After(5 * time.Second):
		t.Fatal("openRegularFileNonBlocking blocked on FIFO")
	}
}

func TestOpenRegularFileNonBlockingRejectsFIFOWithReader(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "pipe")
	require.NoError(t, unix.Mkfifo(fifo, 0o644))

	// With a reader present O_WRONLY succeeds; the descriptor check must still
	// reject the FIFO before the caller can truncate or write it.
	reader, err := unix.Open(fifo, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	require.NoError(t, err)
	defer unix.Close(reader)

	file, _, err := openRegularFileNonBlocking(fifo, os.O_WRONLY, 0)
	require.ErrorIs(t, err, errNotRegularFile)
	require.Nil(t, file)
}

func TestWriteUploadInPlaceRejectsFIFO(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "pipe")
	require.NoError(t, unix.Mkfifo(fifo, 0o644))

	done := make(chan *uploadError, 1)
	go func() {
		done <- writeUploadInPlace(fifo, strings.NewReader("new"), nil)
	}()
	select {
	case uerr := <-done:
		require.NotNil(t, uerr)
		require.Equal(t, http.StatusBadRequest, uerr.status)
		require.Equal(t, model.ErrorCodeInvalidFileMetadata, uerr.code)
		require.Contains(t, uerr.message, "not a regular file")
	case <-time.After(5 * time.Second):
		t.Fatal("writeUploadInPlace blocked on FIFO")
	}
}

func TestWriteUploadStreamRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	require.NoError(t, unix.Mkfifo(fifo, 0o644))

	done := make(chan *uploadError, 1)
	go func() {
		done <- writeUploadStream(fifo, strings.NewReader("new"), nil)
	}()
	select {
	case uerr := <-done:
		require.NotNil(t, uerr)
		require.Equal(t, http.StatusBadRequest, uerr.status)
		require.Equal(t, model.ErrorCodeInvalidFileMetadata, uerr.code)
		require.Contains(t, uerr.message, "not a regular file")
	case <-time.After(5 * time.Second):
		t.Fatal("writeUploadStream blocked on FIFO")
	}
	info, err := os.Lstat(fifo)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeNamedPipe, "the FIFO must survive a rejected upload")
	requireNoUploadStaging(t, dir)
}
