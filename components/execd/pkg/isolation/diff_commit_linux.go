//go:build linux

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

package isolation

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// openUnreadableChildDirForRemoval pins a mode-0000 child directory (such as
// kernel overlayfs's work/work dir) with O_PATH|O_DIRECTORY|O_NOFOLLOW so a
// concurrent symlink swap can never redirect chmod outside the pinned tree.
func openUnreadableChildDirForRemoval(parentFD int, name string) (int, error) {
	if err := validateSingleComponent(name); err != nil {
		return -1, err
	}
	pathFD, err := unix.Openat(parentFD, name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	defer func() { _ = unix.Close(pathFD) }()

	procFDPath := fmt.Sprintf("/proc/self/fd/%d", pathFD)
	_ = unix.Chmod(procFDPath, 0o700)
	return unix.Open(procFDPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
}
