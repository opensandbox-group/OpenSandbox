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

package opensandbox

import (
	"context"
	"errors"
	"fmt"
)

// ErrIncompleteCommand indicates that a foreground command stream ended
// without a completion or execution error event.
var ErrIncompleteCommand = errors.New("opensandbox: foreground command stream ended without a terminal event")

func isIncompleteCommandStream(exec *Execution, err error) bool {
	return (err == nil || errors.Is(err, errEmptySSEStream)) && exec.Complete == nil && exec.Error == nil
}

// RunCommand executes a foreground shell command using [Sandbox.RunCommandWithOpts].
func (s *Sandbox) RunCommand(ctx context.Context, command string, handlers *ExecutionHandlers) (*Execution, error) {
	return s.RunCommandWithOpts(ctx, RunCommandRequest{Command: command}, handlers)
}

// RunCommandWithOpts executes a command with full options.
// If a foreground stream ends normally without a completion or execution error
// event, it returns the result collected so far and [ErrIncompleteCommand].
func (s *Sandbox) RunCommandWithOpts(ctx context.Context, req RunCommandRequest, handlers *ExecutionHandlers) (*Execution, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}

	exec := &Execution{}
	if !req.Background {
		exec.commandOutput = commandOutputCommand
	}
	err := s.execd.RunCommand(ctx, req, func(event StreamEvent) error {
		return processStreamEvent(exec, event, handlers)
	})
	if req.Background {
		// Completion acknowledges startup, not the background process exit.
		exec.ExitCode = nil
	} else if isIncompleteCommandStream(exec, err) {
		err = ErrIncompleteCommand
	}
	return exec, err
}

// ExecuteCode executes code in a context and streams output via SSE.
// If a foreground stream ends normally without a completion or execution error
// event, it returns the result collected so far and [ErrIncompleteCommand].
func (s *Sandbox) ExecuteCode(ctx context.Context, req RunCodeRequest, handlers *ExecutionHandlers) (*Execution, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}
	exec := &Execution{}
	background := false
	if req.Context != nil {
		// An omitted language selects shell execution in execd, as do the
		// explicit command modes. Keep their legacy line separators.
		switch req.Context.Language {
		case "", "command":
		case "background-command":
			background = true
		default:
			exec.codeExecution = true
		}
	}
	err := s.execd.ExecuteCode(ctx, req, func(event StreamEvent) error {
		return processStreamEvent(exec, event, handlers)
	})
	if background {
		// Always clear the fallback because neither background startup nor launch failure carries an exit status.
		exec.ExitCode = nil
	} else if isIncompleteCommandStream(exec, err) {
		err = ErrIncompleteCommand
	}
	return exec, err
}

// InterruptCode interrupts the currently running code execution. executionID is
// the session ID from the execution's init event (Execution.ID).
func (s *Sandbox) InterruptCode(ctx context.Context, executionID string) error {
	if s.execd == nil {
		return fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.InterruptCode(ctx, executionID)
}

// CreateContext creates a code execution context.
func (s *Sandbox) CreateContext(ctx context.Context, req CreateContextRequest) (*CodeContext, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.CreateContext(ctx, req)
}

// ListContexts lists active code execution contexts for a language.
func (s *Sandbox) ListContexts(ctx context.Context, language string) ([]CodeContext, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.ListContexts(ctx, language)
}

// GetContext retrieves the details of an existing code execution context by ID.
func (s *Sandbox) GetContext(ctx context.Context, contextID string) (*CodeContext, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.GetContext(ctx, contextID)
}

// DeleteContext deletes a code execution context.
func (s *Sandbox) DeleteContext(ctx context.Context, contextID string) error {
	if s.execd == nil {
		return fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.DeleteContext(ctx, contextID)
}

// DeleteContextsByLanguage deletes all code execution contexts for the given language.
func (s *Sandbox) DeleteContextsByLanguage(ctx context.Context, language string) error {
	if s.execd == nil {
		return fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.DeleteContextsByLanguage(ctx, language)
}

// CreateSession creates a new bash session.
func (s *Sandbox) CreateSession(ctx context.Context) (*Session, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.CreateSession(ctx)
}

// RunInSession executes a command in an existing session with structured output.
// If the stream ends normally without a completion or execution error event,
// it returns the result collected so far and [ErrIncompleteCommand].
func (s *Sandbox) RunInSession(ctx context.Context, sessionID string, req RunInSessionRequest, handlers *ExecutionHandlers) (*Execution, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}
	exec := &Execution{commandOutput: commandOutputSession}
	err := s.execd.RunInSession(ctx, sessionID, req, func(event StreamEvent) error {
		return processStreamEvent(exec, event, handlers)
	})
	if isIncompleteCommandStream(exec, err) {
		err = ErrIncompleteCommand
	}
	return exec, err
}

// DeleteSession deletes a bash session.
func (s *Sandbox) DeleteSession(ctx context.Context, sessionID string) error {
	if s.execd == nil {
		return fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.DeleteSession(ctx, sessionID)
}

// GetLifecycleStatus returns the startup state and hook results without waiting
// for startup to finish. [Sandbox.Ping] can succeed while preStart is running.
func (s *Sandbox) GetLifecycleStatus(ctx context.Context) (*LifecycleStatus, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.GetLifecycleStatus(ctx)
}

// GetMetrics returns current system resource metrics from the sandbox.
func (s *Sandbox) GetMetrics(ctx context.Context) (*Metrics, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.GetMetrics(ctx)
}

// GetMetricsWithThrottling returns resource usage and optional CPU throttling counters.
func (s *Sandbox) GetMetricsWithThrottling(ctx context.Context) (*MetricsWithThrottling, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.GetMetricsWithThrottling(ctx)
}

// GetMetricsWithPressure returns resource usage, CPU throttling and pressure.
func (s *Sandbox) GetMetricsWithPressure(ctx context.Context) (*MetricsWithPressure, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.GetMetricsWithPressure(ctx)
}
