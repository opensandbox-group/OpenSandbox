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
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// Isolated routes report entry types as the ordinary routes do, so a FIFO is
// "other" rather than a file a client might try to download.
func TestBuildIsolatedFileInfoType(t *testing.T) {
	dir := t.TempDir()
	paths := map[string]string{
		"file":      filepath.Join(dir, "file"),
		"directory": filepath.Join(dir, "dir"),
		"symlink":   filepath.Join(dir, "link"),
		"other":     filepath.Join(dir, "fifo"),
	}
	require.NoError(t, os.WriteFile(paths["file"], nil, 0o644))
	require.NoError(t, os.Mkdir(paths["directory"], 0o755))
	require.NoError(t, os.Symlink(paths["file"], paths["symlink"]))
	require.NoError(t, syscall.Mkfifo(paths["other"], 0o644))

	for want, path := range paths {
		info, err := os.Lstat(path)
		require.NoError(t, err)
		require.Equal(t, want, buildIsolatedFileInfo(path, info).Type, path)
	}
}
