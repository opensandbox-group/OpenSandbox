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

package mitmproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

type caFileOpener func(*os.Root, string) (*os.File, error)

// One deadline covers discovery and projected-version removal. Every attempt
// reads the same descriptor whose identity was checked during rooted traversal.
func readPrivateCACert(candidates []string, exportRoot string, deadline time.Time, openFile caFileOpener) ([]byte, error) {
	return readPrivateCACertContext(context.Background(), candidates, exportRoot, deadline, openFile)
}

func readPrivateCACertContext(ctx context.Context, candidates []string, exportRoot string, deadline time.Time, openFile caFileOpener) ([]byte, error) {
	lastErr := os.ErrNotExist
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, candidate := range candidates {
			info, err := os.Stat(candidate)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					lastErr = err
					continue
				}
				return nil, fmt.Errorf("stat mitm CA source: %w", err)
			}
			if info.IsDir() || info.Size() == 0 {
				continue
			}
			file, openedInfo, err := openPrivateCACert(candidate, exportRoot, openFile)
			if err == nil {
				if openedInfo.Size() <= 0 || openedInfo.Size() > MAX_CA_CERT_BYTES {
					_ = file.Close()
					return nil, fmt.Errorf("mitm CA certificate size is invalid for %s: got %d bytes, want 1..%d", candidate, openedInfo.Size(), MAX_CA_CERT_BYTES)
				}
				var cert []byte
				cert, err = readCACertSnapshot(file, int(openedInfo.Size()))
				if closeErr := file.Close(); err == nil {
					err = closeErr
				}
				if err == nil {
					return cert, nil
				}
				err = fmt.Errorf("read mitm CA source: %w", err)
			}
			if !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			lastErr = err
			break
		}
		wait := min(pollInterval, time.Until(deadline))
		if wait <= 0 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	return nil, fmt.Errorf("mitmproxy CA not readable before startup deadline (tried: %v): %w", candidates, lastErr)
}

func readCACertSnapshot(reader io.Reader, size int) ([]byte, error) {
	cert := make([]byte, size)
	if _, err := io.ReadFull(reader, cert); err != nil {
		return nil, err
	}
	var extra [1]byte
	if n, err := io.ReadFull(reader, extra[:]); n != 0 {
		return nil, fmt.Errorf("mitm CA source changed while reading")
	} else if err != io.EOF {
		return nil, err
	}
	return cert, nil
}

func openPrivateCACert(path, exportRoot string, openFile caFileOpener) (*os.File, os.FileInfo, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, err
	}
	var exportInfo os.FileInfo
	exportDir, exportErr := os.OpenRoot(exportRoot)
	if exportErr == nil {
		defer exportDir.Close()
		exportInfo, exportErr = exportDir.Stat(".")
	}
	if exportErr != nil && !errors.Is(exportErr, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("inspect shared CA export directory: %w", exportErr)
	}
	root, err := os.OpenRoot("/")
	if err != nil {
		return nil, nil, err
	}
	var storage [8]*os.Root
	roots := append(storage[:0], root)
	defer func() {
		for i := len(roots) - 1; i >= 0; i-- {
			_ = roots[i].Close()
		}
	}()
	resolved, remaining := "/", path[1:]
	links := 0
	for {
		for len(remaining) > 0 && os.IsPathSeparator(remaining[0]) {
			remaining = remaining[1:]
		}
		if remaining == "" {
			return nil, nil, fmt.Errorf("mitm CA source is a directory")
		}
		end := 0
		for end < len(remaining) && !os.IsPathSeparator(remaining[end]) {
			end++
		}
		component := remaining[:end]
		remaining = remaining[end:]
		switch component {
		case ".":
			continue
		case "..":
			if len(roots) > 1 {
				_ = roots[len(roots)-1].Close()
				roots = roots[:len(roots)-1]
				resolved = filepath.Dir(resolved)
			}
			continue
		}
		next := filepath.Join(resolved, component)
		rel, err := filepath.Rel(exportRoot, next)
		if err != nil {
			return nil, nil, err
		}
		if filepath.IsLocal(rel) {
			return nil, nil, fmt.Errorf("refusing to install shared CA source into system trust")
		}
		parent := roots[len(roots)-1]
		info, err := parent.Lstat(component)
		if err != nil {
			return nil, nil, fmt.Errorf("inspect mitm CA source: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			links++
			if links > 255 {
				return nil, nil, fmt.Errorf("too many mitm CA source symlinks")
			}
			target, err := parent.Readlink(component)
			if err != nil {
				return nil, nil, err
			}
			if filepath.IsAbs(target) {
				for len(roots) > 1 {
					_ = roots[len(roots)-1].Close()
					roots = roots[:len(roots)-1]
				}
				resolved, target = "/", target[1:]
			}
			remaining = target + remaining
			continue
		}
		if info.IsDir() {
			child, err := parent.OpenRoot(component)
			if err != nil {
				return nil, nil, err
			}
			opened, err := child.Stat(".")
			if err != nil || !os.SameFile(info, opened) {
				_ = child.Close()
				if err != nil {
					return nil, nil, err
				}
				return nil, nil, fmt.Errorf("mitm CA source directory changed during open")
			}
			if exportInfo != nil && os.SameFile(exportInfo, opened) {
				_ = child.Close()
				return nil, nil, fmt.Errorf("refusing to install shared CA source through matching directory identity")
			}
			roots = append(roots, child)
			resolved = next
			continue
		}
		if remaining != "" || !info.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("mitm CA source is not a regular certificate file")
		}
		file, err := openFile(parent, component)
		if err != nil {
			return nil, nil, err
		}
		opened, err := file.Stat()
		if err != nil || !os.SameFile(info, opened) {
			_ = file.Close()
			if err != nil {
				return nil, nil, err
			}
			return nil, nil, fmt.Errorf("mitm CA source changed during open")
		}
		return file, opened, nil
	}
}
