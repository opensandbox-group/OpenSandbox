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

// SetModifiedTime uses the caller's filesystem so confined uploads stay
// relative to their os.Root. A zero access time preserves the existing atime.
func SetModifiedTime(_ *os.File, mtime time.Time, chtimes func(time.Time, time.Time) error) error {
	return chtimes(time.Time{}, mtime)
}
