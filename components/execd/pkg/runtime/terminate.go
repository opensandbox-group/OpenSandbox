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

import "sync"

var terminateHook struct {
	sync.Mutex
	hook func() <-chan struct{}
}

// SetTerminateHook registers the preTerminate runner of OSEP-0020. In init mode
// it is started when SIGTERM shuts the sandbox down and returns a channel that
// is closed once the hook has finished; the run is bounded by its own timeout.
func SetTerminateHook(hook func() <-chan struct{}) {
	terminateHook.Lock()
	defer terminateHook.Unlock()
	terminateHook.hook = hook
}

func startTerminateHook() <-chan struct{} {
	terminateHook.Lock()
	hook := terminateHook.hook
	terminateHook.Unlock()
	if hook == nil {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return hook()
}
