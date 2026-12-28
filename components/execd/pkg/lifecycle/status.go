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

package lifecycle

import (
	"sync"
	"time"
)

type StartupState string

const (
	StartupPending   StartupState = "pending"
	StartupRunning   StartupState = "running"
	StartupSucceeded StartupState = "succeeded"
	StartupFailed    StartupState = "failed"
)

// Status is the GET /v1/lifecycle/status response. It covers the current execd
// process only: nothing in it is persisted.
type Status struct {
	Startup  StartupStatus        `json:"startup"`
	PreStart *HookStatus          `json:"preStart,omitempty"`
	Periodic []PeriodicHookStatus `json:"periodic,omitempty"`
}

type StartupStatus struct {
	State StartupState `json:"state"`
}

// HookStatus describes the most recent finished run of a hook.
type HookStatus struct {
	LastRunAt *time.Time `json:"lastRunAt,omitempty"`
	// LastExitCode is nil when the run has no exit code: the command could not
	// be started or was killed, e.g. on timeout.
	LastExitCode        *int `json:"lastExitCode,omitempty"`
	ConsecutiveFailures int  `json:"consecutiveFailures"`
}

type PeriodicHookStatus struct {
	Name string `json:"name"`
	HookStatus
	NextRunAt *time.Time `json:"nextRunAt,omitempty"`
}

func (s *HookStatus) record(result Result) {
	startedAt := result.StartedAt.UTC()
	s.LastRunAt = &startedAt
	s.LastExitCode = nil
	if result.ExitCode >= 0 {
		s.LastExitCode = &result.ExitCode
	}
	if result.Err != nil {
		s.ConsecutiveFailures++
	} else {
		s.ConsecutiveFailures = 0
	}
}

// Startup tracks lifecycle startup of the current execd process.
type Startup struct {
	mu       sync.Mutex
	state    StartupState
	preStart *HookStatus
}

func NewStartup() *Startup {
	return &Startup{state: StartupPending}
}

// Reset discards the previous outcome before startup runs again.
func (s *Startup) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = StartupPending
	s.preStart = nil
}

// AdoptRuntime completes startup that has not begun, for a runtime that is taken
// over as it is instead of being started.
func (s *Startup) AdoptRuntime() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == StartupPending {
		s.state = StartupSucceeded
	}
}

// Status reports the startup state and the preStart result.
func (s *Startup) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Status{Startup: StartupStatus{State: s.state}, PreStart: s.preStart}
}

func (s *Startup) setState(state StartupState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = state
}

func (s *Startup) finishPreStart(result Result) {
	status := &HookStatus{}
	status.record(result)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.preStart = status
	s.state = StartupSucceeded
	if result.Err != nil {
		s.state = StartupFailed
	}
}
