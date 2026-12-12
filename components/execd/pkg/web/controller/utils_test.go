// Copyright 2025 The OpenSandbox Authors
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

package controller

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
	"github.com/stretchr/testify/require"
)

func TestDeleteFile(t *testing.T) {
	tmp := t.TempDir()
	file := filepath.Join(tmp, "sample.txt")
	require.NoError(t, os.WriteFile(file, []byte("hello"), 0o644))

	require.NoError(t, DeleteFile(file))
	_, err := os.Stat(file)
	require.True(t, os.IsNotExist(err), "expected file removed, got err=%v", err)

	// removing a non-existent file should be a no-op
	require.NoError(t, DeleteFile(file), "expected no error deleting missing file")
}

func TestDeleteFileKeepsDollarDigitLiteral(t *testing.T) {
	tmp := t.TempDir()
	inner := filepath.Join(tmp, "Outer$1.class")
	outer := filepath.Join(tmp, "Outer.class")
	require.NoError(t, os.WriteFile(inner, []byte("inner"), 0o644))
	require.NoError(t, os.WriteFile(outer, []byte("outer"), 0o644))

	require.NoError(t, DeleteFile(inner))

	_, err := os.Stat(inner)
	require.True(t, os.IsNotExist(err), "expected %s removed, got err=%v", inner, err)
	_, err = os.Stat(outer)
	require.NoError(t, err, "deleting Outer$1.class must not touch Outer.class")
}

func TestRenameFile(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src.txt")
	require.NoError(t, os.WriteFile(src, []byte("data"), 0o644))

	dst := filepath.Join(tmp, "nested", "renamed.txt")
	require.NoError(t, RenameFile(model.RenameFileItem{Src: src, Dest: dst}))

	_, err := os.Stat(dst)
	require.NoError(t, err)
	_, err = os.Stat(src)
	require.True(t, os.IsNotExist(err), "expected source removed, got err=%v", err)

	require.NoError(t, os.WriteFile(src, []byte("data"), 0o644))
	require.Error(t, RenameFile(model.RenameFileItem{Src: src, Dest: dst}), "expected error when destination already exists")
}

// A symbolic link is removed and moved itself, as os.Remove and os.Rename
// do, whether its target is a directory or missing.
func TestDeleteFileRemovesSymlinkItself(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "dir")
	require.NoError(t, os.Mkdir(dir, 0o755))
	for name, target := range map[string]string{"to-dir": dir, "dangling": filepath.Join(tmp, "missing")} {
		t.Run(name, func(t *testing.T) {
			link := filepath.Join(tmp, name)
			require.NoError(t, os.Symlink(target, link))

			require.NoError(t, DeleteFile(link))
			_, err := os.Lstat(link)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
	_, err := os.Stat(dir)
	require.NoError(t, err, "the link's target must stay")
}

func TestRenameFileMovesSymlinkItself(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	require.NoError(t, os.Symlink(filepath.Join(tmp, "missing"), src))
	dst := filepath.Join(tmp, "dst")

	require.NoError(t, RenameFile(model.RenameFileItem{Src: src, Dest: dst}))
	_, err := os.Lstat(dst)
	require.NoError(t, err)

	// A dangling link at the destination is taken too.
	other := filepath.Join(tmp, "other.txt")
	require.NoError(t, os.WriteFile(other, []byte("data"), 0o644))
	err = RenameFile(model.RenameFileItem{Src: other, Dest: dst})
	require.ErrorIs(t, err, errDestinationExists)
	_, err = os.Stat(other)
	require.NoError(t, err)
}

func TestMakeDir_PreExistingDir(t *testing.T) {
	tmp := t.TempDir()
	existing := filepath.Join(tmp, "existing")
	require.NoError(t, os.Mkdir(existing, 0o755))

	origInfo, err := os.Stat(existing)
	require.NoError(t, err)
	origMode := origInfo.Mode().Perm()

	err = MakeDir(existing, model.Permission{Mode: 700})
	require.NoError(t, err, "MakeDir on pre-existing dir should not fail")

	afterInfo, err := os.Stat(existing)
	require.NoError(t, err)
	require.Equal(t, origMode, afterInfo.Mode().Perm(), "permissions of pre-existing dir should be unchanged")
}

func TestMakeDir_NewDir(t *testing.T) {
	tmp := t.TempDir()
	newDir := filepath.Join(tmp, "brand-new")

	err := MakeDir(newDir, model.Permission{Mode: 755})
	require.NoError(t, err)

	info, err := os.Stat(newDir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o755), info.Mode().Perm())
	}
}

func TestMkdirAllWithOwnership_NewNestedDirs(t *testing.T) {
	tmp := t.TempDir()
	nested := filepath.Join(tmp, "a", "b", "c")

	err := MkdirAllWithOwnership(nested, 0o755, "", "")
	require.NoError(t, err)

	for _, seg := range []string{"a", "a/b", "a/b/c"} {
		info, err := os.Stat(filepath.Join(tmp, seg))
		require.NoError(t, err)
		require.True(t, info.IsDir())
	}
}

func TestMkdirAllWithOwnership_PreExistingParent(t *testing.T) {
	tmp := t.TempDir()
	existing := filepath.Join(tmp, "existing")
	require.NoError(t, os.Mkdir(existing, 0o755))

	origInfo, err := os.Stat(existing)
	require.NoError(t, err)
	origMode := origInfo.Mode().Perm()

	nested := filepath.Join(existing, "new-child", "deep")
	err = MkdirAllWithOwnership(nested, 0o755, "", "")
	require.NoError(t, err)

	afterInfo, err := os.Stat(existing)
	require.NoError(t, err)
	require.Equal(t, origMode, afterInfo.Mode().Perm(), "pre-existing dir should be unchanged")

	info, err := os.Stat(nested)
	require.NoError(t, err)
	require.True(t, info.IsDir())
}

func TestMkdirAllWithOwnership_AllExist(t *testing.T) {
	tmp := t.TempDir()
	existing := filepath.Join(tmp, "already")
	require.NoError(t, os.MkdirAll(existing, 0o755))

	err := MkdirAllWithOwnership(existing, 0o755, "", "")
	require.NoError(t, err, "all dirs exist — should be no-op")
}

func TestSetFileOwnership_EmptyOwnerGroup(t *testing.T) {
	tmp := t.TempDir()
	file := filepath.Join(tmp, "test.txt")
	require.NoError(t, os.WriteFile(file, []byte("data"), 0o644))

	err := SetFileOwnership(file, "", "")
	require.NoError(t, err, "empty owner and group should be a no-op")
}

func TestSetFileOwnership_MissingFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SetFileOwnership is a no-op on Windows")
	}
	err := SetFileOwnership("/nonexistent/path/file.txt", "root", "")
	require.Error(t, err, "chown on missing file should return error")
}

func TestSetFileOwnership_InvalidOwner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SetFileOwnership is a no-op on Windows")
	}
	tmp := t.TempDir()
	file := filepath.Join(tmp, "test.txt")
	require.NoError(t, os.WriteFile(file, []byte("data"), 0o644))

	err := SetFileOwnership(file, "nonexistent_user_xyz", "")
	require.Error(t, err, "invalid owner should return error")
}

func TestParseRange(t *testing.T) {
	tests := []struct {
		name      string
		header    string
		size      int64
		want      []httpRange
		expectErr bool
	}{
		{
			name:      "past end",
			header:    "bytes=99-",
			size:      10,
			expectErr: true,
		},
		{
			name:   "past end with neighbour",
			header: "bytes=99-,0-1",
			size:   10,
			want:   []httpRange{{start: 0, length: 2}},
		},
		{
			name:   "past end empty file",
			header: "bytes=99-",
			size:   0,
			want:   []httpRange{},
		},
		{
			name:   "empty file at one",
			header: "bytes=1-",
			size:   0,
			want:   []httpRange{},
		},
		{
			name:   "empty file start-end",
			header: "bytes=2-5",
			size:   0,
			want:   []httpRange{},
		},
		{
			name:   "empty file suffix",
			header: "bytes=-5",
			size:   0,
			want:   []httpRange{},
		},
		{
			name:   "empty file at zero",
			header: "bytes=0-",
			size:   0,
			want:   []httpRange{},
		},
		{
			name:      "zero suffix",
			header:    "bytes=-0",
			size:      10,
			expectErr: true,
		},
		{
			name:      "empty file zero suffix",
			header:    "bytes=-0",
			size:      0,
			expectErr: true,
		},
		{
			name:   "zero suffix with neighbour",
			header: "bytes=-0,0-1",
			size:   10,
			want:   []httpRange{{start: 0, length: 2}},
		},
		{
			name:   "start-end",
			header: "bytes=0-9",
			size:   20,
			want:   []httpRange{{start: 0, length: 10}},
		},
		{
			name:   "suffix",
			header: "bytes=-5",
			size:   10,
			want:   []httpRange{{start: 5, length: 5}},
		},
		{
			name:   "end past size is clamped",
			header: "bytes=5-100",
			size:   10,
			want:   []httpRange{{start: 5, length: 5}},
		},
		{
			name:   "end at max int64",
			header: "bytes=0-9223372036854775807",
			size:   10,
			want:   []httpRange{{start: 0, length: 10}},
		},
		{
			name:      "start past size",
			header:    "bytes=20-30",
			size:      10,
			expectErr: true,
		},
		{
			name:   "start plus end overflows",
			header: "bytes=1-9223372036854775807",
			size:   10,
			want:   []httpRange{{start: 1, length: 9}},
		},
		{
			name:      "200 unsatisfiable ranges",
			header:    "bytes=" + strings.Repeat("99-,", 199) + "99-",
			size:      10,
			expectErr: true,
		},
		{
			name:   "201 ranges ignored",
			header: "bytes=" + strings.Repeat("99-,", 200) + "99-",
			size:   10,
		},
		{
			name:      "invalid",
			header:    "bytes=foo",
			size:      10,
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseRange(tt.header, tt.size)
			if tt.expectErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.True(t, reflect.DeepEqual(got, tt.want), "got %+v want %+v", got, tt.want)
		})
	}
}

func TestRangeErrorStatusHead(t *testing.T) {
	modtime := time.Unix(1_700_000_000, 500_000_000)
	tests := []struct {
		name       string
		header     string
		value      string
		wantStatus int
	}{
		{name: "matching If-Range", header: "If-Range", value: modtime.UTC().Format(http.TimeFormat), wantStatus: http.StatusRequestedRangeNotSatisfiable},
		{name: "future If-Range", header: "If-Range", value: modtime.Add(time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusOK},
		{name: "invalid If-Range", header: "If-Range", value: "invalid", wantStatus: http.StatusOK},
		{name: "If-Match etag", header: "If-Match", value: `"etag"`, wantStatus: http.StatusPreconditionFailed},
		{name: "If-Match wildcard", header: "If-Match", value: " * ", wantStatus: http.StatusRequestedRangeNotSatisfiable},
		{name: "If-None-Match wildcard", header: "If-None-Match", value: " * ", wantStatus: http.StatusNotModified},
		{name: "old If-Unmodified-Since", header: "If-Unmodified-Since", value: modtime.Add(-time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusPreconditionFailed},
		{name: "matching If-Unmodified-Since", header: "If-Unmodified-Since", value: modtime.UTC().Format(http.TimeFormat), wantStatus: http.StatusRequestedRangeNotSatisfiable},
		{name: "If-Modified-Since", header: "If-Modified-Since", value: modtime.UTC().Format(http.TimeFormat), wantStatus: http.StatusNotModified},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodHead, "/files/download", nil)
			request.Header.Set("Range", "bytes=99-")
			request.Header.Set(tt.header, tt.value)
			require.Equal(t, tt.wantStatus, rangeErrorStatus(request, modtime, errRangeUnsatisfiable))
		})
	}
}
