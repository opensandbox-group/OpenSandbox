//go:build !linux && !windows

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

package runtime

import "os/exec"

// commandGroupTracker is a no-op off Linux, where pidfd and /proc group
// anchoring are unavailable.
type commandGroupTracker struct{}

func newCommandGroupTracker() *commandGroupTracker {
	return nil
}

func (*commandGroupTracker) arm() {}

func (*commandGroupTracker) retain() bool {
	return false
}

func (*commandGroupTracker) release() {}

func (*commandGroupTracker) beforeReapOption(_ *exec.Cmd) launchOption {
	return withBeforeReap(func() {})
}

func (*commandGroupTracker) hasLiveMembers(_ int) bool {
	return false
}

func (*commandGroupTracker) killRemaining(_ int) bool {
	return false
}
