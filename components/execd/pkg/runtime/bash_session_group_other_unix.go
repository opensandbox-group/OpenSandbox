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

import (
	"os"
	"os/exec"
)

// bashSessionGroupTracker is a no-op off Linux: init mode (and its async
// leader reaping) only exists there.
type bashSessionGroupTracker struct{}

func newBashSessionGroupTracker(_ *os.File) *bashSessionGroupTracker {
	return &bashSessionGroupTracker{}
}

func (*bashSessionGroupTracker) preReapOption(_ *exec.Cmd) launchOption {
	return withPreReap(func() {})
}

func (*bashSessionGroupTracker) killRemaining(_ int) {}

func (*bashSessionGroupTracker) close() {}
