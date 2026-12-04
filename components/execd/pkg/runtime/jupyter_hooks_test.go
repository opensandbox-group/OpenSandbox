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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
)

func TestDispatchExecutionResultHooks_ErrorSkipsComplete(t *testing.T) {
	var (
		errorCalls    int
		completeCalls int
	)

	req := &ExecuteCodeRequest{
		Hooks: ExecuteResultHook{
			OnExecuteError: func(_ *execute.ErrorOutput) {
				errorCalls++
			},
			OnExecuteComplete: func(_ time.Duration) {
				completeCalls++
			},
		},
	}

	dispatchExecutionResultHooks(req, &execute.ExecutionResult{
		ExecutionTime: 35 * time.Millisecond,
		Error: &execute.ErrorOutput{
			EName:  "RuntimeError",
			EValue: "boom",
		},
	})

	require.Equal(t, 1, errorCalls)
	require.Equal(t, 0, completeCalls)
}

func TestDispatchExecutionResultHooks_SuccessEmitsComplete(t *testing.T) {
	var (
		errorCalls    int
		completeCalls int
	)

	req := &ExecuteCodeRequest{
		Hooks: ExecuteResultHook{
			OnExecuteError: func(_ *execute.ErrorOutput) {
				errorCalls++
			},
			OnExecuteComplete: func(_ time.Duration) {
				completeCalls++
			},
		},
	}

	dispatchExecutionResultHooks(req, &execute.ExecutionResult{
		ExecutionTime: 50 * time.Millisecond,
	})

	require.Equal(t, 0, errorCalls)
	require.Equal(t, 1, completeCalls)
}

func TestDispatchExecutionResultHooks_TerminalEventFollowsOutput(t *testing.T) {
	for _, failed := range []bool{false, true} {
		name := "success"
		terminalEvent := "complete"
		var errOutput *execute.ErrorOutput
		if failed {
			name = "failure"
			terminalEvent = "error"
			errOutput = &execute.ErrorOutput{EName: "ValueError", EValue: "failed cell"}
		}
		t.Run(name, func(t *testing.T) {
			var events []string
			req := &ExecuteCodeRequest{Hooks: ExecuteResultHook{
				OnExecuteResult: func(_ map[string]interface{}, _ int) {
					events = append(events, "result")
				},
				OnExecuteStdout: func(_ string) { events = append(events, "stdout") },
				OnExecuteStderr: func(_ string) { events = append(events, "stderr") },
				OnExecuteError: func(_ *execute.ErrorOutput) {
					events = append(events, "error")
				},
				OnExecuteComplete: func(_ time.Duration) {
					events = append(events, "complete")
				},
			}}

			dispatchExecutionResultHooks(req, &execute.ExecutionResult{
				ExecutionCount: 1,
				ExecutionData:  map[string]interface{}{"text/plain": "4"},
				Stream: []*execute.StreamOutput{
					{Name: execute.StreamStdout, Text: "output"},
					{Name: execute.StreamStderr, Text: "diagnostic"},
				},
				Error:         errOutput,
				ExecutionTime: 50 * time.Millisecond,
			})

			require.Equal(t, []string{"result", "stdout", "stderr", terminalEvent}, events)
		})
	}
}

// deliverQueuedResults is what the loop runs once it has picked the grace
// period or the timeout. A terminal result already queued behind output must
// still be delivered and end the execution, whatever select picked first.
func TestDeliverQueuedResults_QueuedTerminalEndsExecution(t *testing.T) {
	var events []string
	req := &ExecuteCodeRequest{Hooks: ExecuteResultHook{
		OnExecuteStdout:   func(text string) { events = append(events, "stdout:"+text) },
		OnExecuteError:    func(e *execute.ErrorOutput) { events = append(events, "error:"+e.EName) },
		OnExecuteComplete: func(time.Duration) { events = append(events, "complete") },
	}}
	req.SetDefaultHooks()
	stdout := &execute.ExecutionResult{Stream: []*execute.StreamOutput{{Name: execute.StreamStdout, Text: "out"}}}

	results := make(chan *execute.ExecutionResult, 10)
	results <- stdout
	results <- &execute.ExecutionResult{Error: &execute.ErrorOutput{EName: "KernelDied"}}
	close(results)
	require.True(t, deliverQueuedResults(req, results))
	require.Equal(t, []string{"stdout:out", "error:KernelDied"}, events)

	events = nil
	results = make(chan *execute.ExecutionResult, 10)
	results <- stdout
	require.False(t, deliverQueuedResults(req, results))
	require.Equal(t, []string{"stdout:out"}, events)
}

// A kernel that keeps printing must not keep the loop from giving up: each
// delivered output queues another one, and the drain still stops after
// cap(results)+1 results.
func TestDeliverQueuedResults_StopsWhileOutputKeepsComing(t *testing.T) {
	results := make(chan *execute.ExecutionResult, 2)
	output := &execute.ExecutionResult{Stream: []*execute.StreamOutput{{Name: execute.StreamStdout, Text: "x"}}}
	delivered := 0
	req := &ExecuteCodeRequest{}
	req.SetDefaultHooks()
	req.Hooks.OnExecuteStdout = func(string) {
		delivered++
		results <- output
	}

	results <- output
	require.False(t, deliverQueuedResults(req, results))
	require.Equal(t, cap(results)+1, delivered)
}
