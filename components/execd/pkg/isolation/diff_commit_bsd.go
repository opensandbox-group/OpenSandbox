//go:build unix && !linux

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

import "golang.org/x/sys/unix"

// openUnreadableChildDirForRemoval unlocks a mode-0000 real child directory on
// BSD/macOS using AT_SYMLINK_NOFOLLOW before opening it with O_DIRECTORY.
func openUnreadableChildDirForRemoval(parentFD int, name string) (int, error) {
	if err := validateSingleComponent(name); err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return -1, err
	}
	if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFDIR {
		return -1, unix.ENOTDIR
	}
	_ = unix.Fchmodat(parentFD, name, 0o700, unix.AT_SYMLINK_NOFOLLOW)
	return openChildDirNoFollow(parentFD, name)
}
