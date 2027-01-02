// Copyright 2025 The OpenSandbox Authors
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
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
)

// ExecuteResultHook groups execution callbacks.
type ExecuteResultHook struct {
	// OnCommandAllocated runs once before every other command callback or goroutine.
	// It binds internal correlation without emitting init or committing headers.
	OnCommandAllocated func(commandID string)
	OnExecuteInit      func(context string)
	OnExecuteResult    func(result map[string]any, count int)
	OnExecuteStatus    func(status string)
	OnExecuteStdout    func(stdout string) //nolint:predeclared
	OnExecuteStderr    func(stderr string) //nolint:predeclared
	OnExecuteError     func(err *execute.ErrorOutput)
	OnExecuteComplete  func(executionTime time.Duration)
}

// ExecuteCodeRequest represents a code execution request with context and hooks.
type ExecuteCodeRequest struct {
	Language Language          `json:"language"`
	Code     string            `json:"code"`
	Argv     []string          `json:"argv,omitempty"`
	Context  string            `json:"context"`
	Timeout  time.Duration     `json:"timeout"`
	Cwd      string            `json:"cwd"`
	Envs     map[string]string `json:"envs"`
	Uid      *uint32           `json:"uid,omitempty"`
	Gid      *uint32           `json:"gid,omitempty"`
	// RequestID is the ingress request id (X-Request-Id header). It is wrapped
	// into the launched shell argv so runtime audit events (Tetragon
	// process_exec) can be correlated to the ingress request.
	RequestID string `json:"request_id,omitempty"`
	// CancelOnDisconnect binds a foreground execution to RequestContext so a
	// client disconnect cancels it. The default leaves execution detached.
	CancelOnDisconnect bool `json:"cancel_on_disconnect,omitempty"`
	// RequestContext is the caller's HTTP request context. It is only used
	// when CancelOnDisconnect is true and the execution is foreground; it is
	// not part of the wire schema.
	RequestContext context.Context `json:"-"`
	Hooks          ExecuteResultHook
}

// SetDefaultHooks installs stdout logging fallbacks for unset hooks.
func (req *ExecuteCodeRequest) SetDefaultHooks() {
	if req.Hooks.OnExecuteResult == nil {
		req.Hooks.OnExecuteResult = func(result map[string]any, count int) { fmt.Printf("OnExecuteResult: %d, %++v\n", count, result) }
	}
	if req.Hooks.OnExecuteStatus == nil {
		req.Hooks.OnExecuteStatus = func(status string) { fmt.Printf("OnExecuteStatus: %s\n", status) }
	}
	if req.Hooks.OnExecuteStdout == nil {
		req.Hooks.OnExecuteStdout = func(stdout string) { fmt.Printf("OnExecuteStdout: %s\n", stdout) }
	}
	if req.Hooks.OnExecuteStderr == nil {
		req.Hooks.OnExecuteStderr = func(stderr string) { fmt.Printf("OnExecuteStderr: %s\n", stderr) }
	}
	if req.Hooks.OnExecuteError == nil {
		req.Hooks.OnExecuteError = func(err *execute.ErrorOutput) { fmt.Printf("OnExecuteError: %++v\n", err) }
	}
	if req.Hooks.OnExecuteComplete == nil {
		req.Hooks.OnExecuteComplete = func(executionTime time.Duration) {
			fmt.Printf("OnExecuteComplete: %v\n", executionTime)
		}
	}
	if req.Hooks.OnExecuteInit == nil {
		req.Hooks.OnExecuteInit = func(session string) { fmt.Printf("OnExecuteInit: %s\n", session) }
	}
}

// CreateContextRequest represents a stateful session creation request.
type CreateContextRequest struct {
	Language Language `json:"language"`
	Cwd      string   `json:"cwd"`
}

type CodeContext struct {
	ID       string   `json:"id,omitempty"`
	Language Language `json:"language"`
}

type bashSessionConfig struct {
	// StartupSource is a list of scripts sourced on startup.
	StartupSource  []string
	Session        string
	StartupTimeout time.Duration
	Cwd            string
}

type bashSession struct {
	config  *bashSessionConfig
	mu      sync.Mutex
	started bool
	env     map[string]string
	// unset holds inherited variables the session removed.
	unset []string
	cwd   string

	// activeRuns holds a termination callback for each active run. Runs may
	// overlap, so each run adds its callback after cmd.Start() and removes it
	// once the process is reaped. interrupt() and close() snapshot and invoke
	// the callbacks after releasing mu.
	activeRuns map[uint64]func()
	nextRunID  uint64
	// interrupts counts interrupt() calls. A run that sees it change before its
	// process is tracked was interrupted while starting.
	interrupts uint64
}
