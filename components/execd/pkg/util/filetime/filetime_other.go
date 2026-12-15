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

//go:build !linux
// +build !linux

// Package filetime applies caller-supplied file timestamps.
package filetime

import (
	"os"
	"time"
)

// SetModifiedTime sets path's modification time. Platforms other than Linux
// have no UTIME_OMIT equivalent in the portable API, so the access time is set
// to the current modification time rather than preserved.
func SetModifiedTime(path string, mtime time.Time) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return os.Chtimes(path, info.ModTime(), mtime)
}
