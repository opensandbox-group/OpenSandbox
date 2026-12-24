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

// Package terminationlog writes a container's final exit reason to the
// Kubernetes termination message file so it surfaces in
// status.containerStatuses[].state.terminated.message.
package terminationlog

import (
	"os"
	"unicode/utf8"
)

const (
	// DefaultPath is the kubelet default terminationMessagePath.
	DefaultPath = "/dev/termination-log"
	// MaxBytes is the kubelet per-message limit; longer messages are cut.
	MaxBytes = 4096
)

// Write replaces the content of path with msg truncated to MaxBytes. The file
// is never created: outside Kubernetes the path usually does not exist and
// Write returns the open error, which callers on an exit path ignore.
func Write(path, msg string) error {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(truncate(msg))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// WriteIfEmpty is like Write but keeps a non-empty message already present at
// path, so a parent process does not clobber a more specific child message.
func WriteIfEmpty(path, msg string) error {
	if path == "" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Size() > 0 {
		return nil
	}
	return Write(path, msg)
}

// Clear empties path, without creating it, so that a later WriteIfEmpty is not
// fooled by a message left by an earlier process.
func Clear(path string) error {
	return Write(path, "")
}

// truncate cuts msg to at most MaxBytes without splitting a UTF-8 sequence.
func truncate(msg string) string {
	if len(msg) <= MaxBytes {
		return msg
	}
	n := MaxBytes
	for n > 0 && !utf8.RuneStart(msg[n]) {
		n--
	}
	return msg[:n]
}
