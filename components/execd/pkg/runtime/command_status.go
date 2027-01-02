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
	"fmt"
	"io"
	"sort"
	"time"
)

// CommandStatus describes the lifecycle state of a command.
type CommandStatus struct {
	Session    string     `json:"session"`
	Running    bool       `json:"running"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	Error      string     `json:"error,omitempty"`
	StartedAt  time.Time  `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Content    string     `json:"content,omitempty"`
}

// CommandOutput contains non-streamed stdout/stderr plus status.
type CommandOutput struct {
	CommandStatus
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
}

func (c *Controller) commandSnapshot(session string) *commandKernel {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var kernel *commandKernel
	if v, ok := c.commandClientMap.Load(session); ok {
		kernel, _ = v.(*commandKernel)
	}
	if kernel == nil {
		return nil
	}

	cp := *kernel
	return &cp
}

func (c *Controller) GetCommandStatus(session string) (*CommandStatus, error) {
	kernel := c.commandSnapshot(session)
	if kernel == nil {
		return nil, fmt.Errorf("%w: %s", ErrCommandNotFound, session)
	}

	status := &CommandStatus{
		Session:    session,
		Running:    kernel.running,
		ExitCode:   kernel.exitCode,
		Error:      kernel.errMsg,
		StartedAt:  kernel.startedAt,
		FinishedAt: kernel.finishedAt,
		Content:    kernel.content,
	}
	return status, nil
}

// CommandListPosition is a place in the running-command list order.
type CommandListPosition struct {
	StartedAt time.Time
	ID        string
}

// ListRunningCommands returns up to limit running commands ordered by start
// time and then ID, newest first. When after is set, only commands that come
// after that position are returned. hasMore reports whether more running
// commands follow the returned ones. Command content is left out.
func (c *Controller) ListRunningCommands(after *CommandListPosition, limit int) (commands []CommandStatus, hasMore bool) {
	c.mu.RLock()
	c.commandClientMap.Range(func(key, value any) bool {
		kernel, ok := value.(*commandKernel)
		if !ok || !kernel.running {
			return true
		}
		id, _ := key.(string)
		if after != nil && !listedBefore(after.StartedAt, after.ID, kernel.startedAt, id) {
			return true
		}
		commands = append(commands, CommandStatus{
			Session:   id,
			Running:   true,
			StartedAt: kernel.startedAt,
		})
		return true
	})
	c.mu.RUnlock()

	sort.Slice(commands, func(i, j int) bool {
		return listedBefore(commands[i].StartedAt, commands[i].Session, commands[j].StartedAt, commands[j].Session)
	})
	if len(commands) > limit {
		return commands[:limit], true
	}
	return commands, false
}

// listedBefore reports whether command a comes before command b in list
// order. It compares wall-clock nanoseconds so positions decoded from a
// cursor, which carry no monotonic reading, order the same way.
func listedBefore(aStartedAt time.Time, aID string, bStartedAt time.Time, bID string) bool {
	if a, b := aStartedAt.UnixNano(), bStartedAt.UnixNano(); a != b {
		return a > b
	}
	return aID > bID
}

// SeekBackgroundCommandOutput returns accumulated stdout/stderr and status for a session.
//
// The cursor is a byte offset into the combined output file. A cursor beyond
// the current end of the file is clamped to the file size, so polling at (or
// past) the tail returns empty output with the real end offset instead of
// echoing back an offset that later writes would silently skip.
//
// At most maxBackgroundLogReadBytes are returned per call; the returned
// cursor points past the bytes in this response, so clients page through
// larger output by polling again with that cursor. When the cap splits a
// UTF-8 sequence, the response ends at the sequence start and the cursor
// stays there too, so each page decodes on its own.
func (c *Controller) SeekBackgroundCommandOutput(session string, cursor int64) ([]byte, int64, error) {
	kernel := c.commandSnapshot(session)
	if kernel == nil {
		return nil, -1, fmt.Errorf("%w: %s", ErrCommandNotFound, session)
	}

	if !kernel.isBackground {
		return nil, -1, fmt.Errorf("command %s is not running in background", session)
	}

	if cursor < 0 {
		return nil, -1, fmt.Errorf("cursor cannot be negative")
	}

	file, err := openCommandOutputForRead(kernel.stdoutPath)
	if err != nil {
		return nil, -1, fmt.Errorf("error open combined output file for command %s: %w", session, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, -1, fmt.Errorf("error stat combined output file for command %s: %w", session, err)
	}
	if cursor > info.Size() {
		cursor = info.Size()
	}

	readStart := cursor

	_, err = file.Seek(cursor, 0)
	if err != nil {
		return nil, -1, fmt.Errorf("error seek file: %w", err)
	}

	data, err := io.ReadAll(io.LimitReader(file, maxBackgroundLogReadBytes))
	if err != nil {
		return nil, -1, fmt.Errorf("error read file: %w", err)
	}

	// The response is labeled charset=utf-8 and clients decode each page on
	// its own, so a read that filled the cap must not end inside a UTF-8
	// sequence; step back to the sequence start and leave those bytes for
	// the next page. Reads below the cap stopped at EOF, not at a boundary
	// of ours, so they are returned as-is.
	if len(data) == maxBackgroundLogReadBytes {
		data = data[:lastRuneBoundary(data)]
	}

	return data, readStart + int64(len(data)), nil
}

// markCommandFinished updates bookkeeping when a command exits.
func (c *Controller) markCommandFinished(session string, exitCode int, errMsg string) {
	now := time.Now()

	c.mu.Lock()
	defer c.mu.Unlock()

	var kernel *commandKernel
	if v, ok := c.commandClientMap.Load(session); ok {
		kernel, _ = v.(*commandKernel)
	}
	if kernel == nil {
		return
	}

	kernel.exitCode = &exitCode
	kernel.errMsg = errMsg
	kernel.running = false
	kernel.finishedAt = &now
	// Clear the PID so a late or retried Interrupt cannot signal a recycled
	// process. Group-wide kill would otherwise amplify the impact of a
	// stale-PID hit to every process in the unrelated process group.
	kernel.pid = 0
	kernel.process = nil
	kernel.managed = nil
	kernel.waitDone = nil
	kernel.groupTracker = nil
}
