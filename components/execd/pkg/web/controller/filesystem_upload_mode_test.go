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

//go:build !windows

package controller

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
)

func withUmask(t *testing.T, mask int) {
	t.Helper()
	old := syscall.Umask(mask)
	t.Cleanup(func() { syscall.Umask(old) })
}

func uploadMultipart(t *testing.T, target string, metadata string, payload []byte) {
	t.Helper()
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	metadataPart, err := writer.CreateFormFile("metadata", "metadata")
	require.NoError(t, err)
	_, err = metadataPart.Write([]byte(metadata))
	require.NoError(t, err)
	filePart, err := writer.CreateFormFile("file", filepath.Base(target))
	require.NoError(t, err)
	_, err = filePart.Write(payload)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/upload", body.Bytes())
	ctrl.ctx.Request.Header.Set("Content-Type", writer.FormDataContentType())
	ctrl.UploadFile()
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestUploadFileWithoutModeUsesCreatMask(t *testing.T) {
	for _, tc := range []struct {
		mask int
		want os.FileMode
	}{
		{mask: 0o002, want: 0o664},
		{mask: 0o022, want: 0o644},
	} {
		t.Run(fmt.Sprintf("umask%03o", tc.mask), func(t *testing.T) {
			withUmask(t, tc.mask)
			dir := t.TempDir()
			target := filepath.Join(dir, "notes.txt")
			uploadMultipart(t, target, `{"path":"`+filepath.ToSlash(target)+`"}`, []byte("hello"))

			info, err := os.Stat(target)
			require.NoError(t, err)
			require.Equal(t, tc.want, info.Mode().Perm())
			requireNoUploadStaging(t, dir)
		})
	}
}

func TestUploadFileExplicitModeOverridesCreatMask(t *testing.T) {
	withUmask(t, 0o022)
	dir := t.TempDir()
	target := filepath.Join(dir, "run.sh")

	uploadMultipart(t, target, `{"path":"`+filepath.ToSlash(target)+`","mode":755}`, []byte("#!/bin/sh\n"))

	info, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm())
}

func TestUploadFileWithoutModeKeepsExistingMode(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "helper")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o750))

	uploadMultipart(t, target, `{"path":"`+filepath.ToSlash(target)+`"}`, []byte("new"))

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "new", string(got))
	info, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o750), info.Mode().Perm())
}

func TestUploadFileWithoutModeKeepsSpecialBitsInPlace(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "helper")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o600))
	require.NoError(t, os.Chmod(target, 0o750|os.ModeSetuid|os.ModeSetgid|os.ModeSticky))
	before, err := os.Stat(target)
	require.NoError(t, err)
	if before.Mode()&(os.ModeSetuid|os.ModeSetgid) == 0 {
		t.Skip("filesystem does not retain set-ID bits")
	}
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if probe, err := os.CreateTemp(dir, ".probe-"); err == nil {
		_ = probe.Close()
		t.Skip("directory stays writable for this process")
	}

	uploadMultipart(t, target, `{"path":"`+filepath.ToSlash(target)+`"}`, []byte("new"))

	after, err := os.Stat(target)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
	require.Equal(t, before.Mode(), after.Mode())
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "new", string(got))

	uploadMultipart(t, target, `{"path":"`+filepath.ToSlash(target)+`","mode":640}`, []byte("updated"))
	after, err = os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o640), after.Mode())
}

// isolatedUploadSession starts an isolated session whose workspace is visible
// to the test, and restores the package-level runner when the test ends.
func isolatedUploadSession(t *testing.T) (string, string) {
	t.Helper()
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	require.NoError(t, err)
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	workspace, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: workspace,
		WorkspaceMode: "rw",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })
	return sessionID, workspace
}

func uploadIsolatedMultipart(t *testing.T, sessionID, target, metadata string, payload []byte) {
	t.Helper()
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	metadataPart, err := writer.CreateFormFile("metadata", "metadata")
	require.NoError(t, err)
	_, err = metadataPart.Write([]byte(metadata))
	require.NoError(t, err)
	filePart, err := writer.CreateFormFile("file", filepath.Base(target))
	require.NoError(t, err)
	_, err = filePart.Write(payload)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/files/upload", body.Bytes())
	ctx.Request.Header.Set("Content-Type", writer.FormDataContentType())
	ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(ctx).UploadFile()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// Isolated uploads without a mode share the creat default of the ordinary
// upload route: 0666 masked by the process umask, not a fixed 0644.
func TestIsolatedUploadFileWithoutModeUsesCreatMask(t *testing.T) {
	sessionID, workspace := isolatedUploadSession(t)

	for _, tc := range []struct {
		mask int
		want os.FileMode
	}{
		{mask: 0o002, want: 0o664},
		{mask: 0o022, want: 0o644},
	} {
		t.Run(fmt.Sprintf("umask%03o", tc.mask), func(t *testing.T) {
			withUmask(t, tc.mask)
			target := filepath.Join(workspace, fmt.Sprintf("notes-%03o.txt", tc.mask))

			uploadIsolatedMultipart(t, sessionID, target, `{"path":"`+filepath.ToSlash(target)+`"}`, []byte("hello"))

			info, err := os.Stat(target)
			require.NoError(t, err)
			require.Equal(t, tc.want, info.Mode().Perm())
		})
	}
}

func TestIsolatedUploadFileExplicitModeOverridesCreatMask(t *testing.T) {
	sessionID, workspace := isolatedUploadSession(t)
	withUmask(t, 0o077)
	for _, name := range []string{"new", "existing"} {
		t.Run(name, func(t *testing.T) {
			target := filepath.Join(workspace, name)
			if name == "existing" {
				require.NoError(t, os.WriteFile(target, []byte("old"), 0o600))
			}
			uploadIsolatedMultipart(t, sessionID, target, `{"path":"`+filepath.ToSlash(target)+`","mode":755}`, []byte("#!/bin/sh\n"))

			info, err := os.Stat(target)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o755), info.Mode().Perm())
		})
	}
}

func TestIsolatedUploadFileWithoutModeKeepsExistingMode(t *testing.T) {
	sessionID, workspace := isolatedUploadSession(t)
	withUmask(t, 0o022)
	target := filepath.Join(workspace, "helper")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o750))

	uploadIsolatedMultipart(t, sessionID, target, `{"path":"`+filepath.ToSlash(target)+`"}`, []byte("new"))

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "new", string(got))
	info, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o750), info.Mode().Perm())
}
