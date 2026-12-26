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

package supervisor

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// MaxFailureMarkerBytes caps the failure marker payload written to shared volumes.
const MaxFailureMarkerBytes = 4096

// WriteFailureMarker atomically writes reason to path with world-readable (0644)
// permissions so non-root sidecar/main containers sharing the volume can read it.
// Symlink components inside the target volume are rejected via os.Root.
func WriteFailureMarker(path, reason string) error {
	return writeFailureMarker(path, reason, false)
}

// WriteFailureMarkerIfEmpty writes reason to path only when no non-empty regular
// file already exists there, preserving a more specific message written by the worker.
func WriteFailureMarkerIfEmpty(path, reason string) error {
	return writeFailureMarker(path, reason, true)
}

// RemoveFailureMarker removes path if it exists. Missing paths and missing parent
// roots are treated as a no-op.
func RemoveFailureMarker(path string) error {
	root, relDir, relFile, err := openMarkerRoot(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer root.Close()

	if relDir != "." {
		fi, err := root.Lstat(relDir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("failure marker directory %q is not a directory", relDir)
		}
	}

	if err := root.Remove(relFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func writeFailureMarker(path, reason string, preserveExisting bool) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	root, relDir, relFile, err := openMarkerRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()

	if relDir != "." {
		if err := root.Mkdir(relDir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		fi, err := root.Lstat(relDir)
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("failure marker directory %q is not a directory", relDir)
		}
		_ = root.Chmod(relDir, 0o755)
	}

	if preserveExisting && hasNonEmptyRegularMarker(root, relFile) {
		return nil
	}

	payload := formatFailureMarkerPayload(reason)
	tmpName := fmt.Sprintf(".%s.tmp.%d", filepath.Base(relFile), os.Getpid())
	tmpRel := tmpName
	if relDir != "." {
		tmpRel = filepath.Join(relDir, tmpName)
	}
	_ = root.Remove(tmpRel)

	f, err := root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmpRel) }()

	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if fi, err := root.Lstat(relFile); err == nil && fi.IsDir() {
		return fmt.Errorf("failure marker path %q is a directory", relFile)
	}
	return root.Rename(tmpRel, relFile)
}

func hasNonEmptyRegularMarker(root *os.Root, relFile string) bool {
	fi, err := root.Lstat(relFile)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return false
	}
	f, err := root.Open(relFile)
	if err != nil {
		return false
	}
	defer f.Close()
	buf, err := io.ReadAll(io.LimitReader(f, MaxFailureMarkerBytes))
	if err != nil {
		return false
	}
	return len(bytes.TrimSpace(buf)) > 0
}

func formatFailureMarkerPayload(reason string) []byte {
	msg := strings.TrimSpace(reason)
	if msg == "" {
		msg = "unknown fatal error"
	}
	const maxBody = MaxFailureMarkerBytes - 1
	if len(msg) > maxBody {
		msg = msg[:maxBody]
		for len(msg) > 0 && !utf8.ValidString(msg) {
			msg = msg[:len(msg)-1]
		}
		msg = strings.TrimRight(msg, " \t\r\n")
	}
	return append([]byte(msg), '\n')
}

func openMarkerRoot(markerPath string) (*os.Root, string, string, error) {
	trimmed := strings.TrimSpace(markerPath)
	if trimmed == "" {
		return nil, "", "", fs.ErrNotExist
	}
	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		return nil, "", "", err
	}
	dir := filepath.Dir(absPath)
	base := filepath.Base(absPath)
	if base == "" || base == "." || base == string(filepath.Separator) {
		return nil, "", "", fmt.Errorf("invalid failure marker path %q", markerPath)
	}
	parentDir := filepath.Dir(dir)
	dirName := filepath.Base(dir)
	if parentDir == dir || parentDir == string(filepath.Separator) {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return nil, "", "", err
		}
		return root, ".", base, nil
	}
	root, err := os.OpenRoot(parentDir)
	if err != nil {
		return nil, "", "", err
	}
	return root, dirName, filepath.Join(dirName, base), nil
}
