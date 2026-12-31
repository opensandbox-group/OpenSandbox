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
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/alibaba/opensandbox/internal/safego"

	"github.com/alibaba/opensandbox/execd/pkg/log"
)

const (
	commandOutputDirName       = "opensandbox-execd"
	commandOutputRetention     = 24 * time.Hour
	commandOutputSweepInterval = time.Hour
)

var legacyCommandOutputPattern = regexp.MustCompile(`^[0-9a-f]{32}\.(stdout|stderr|output)$`)

// newCommandID assigns correlation once, before all callbacks and goroutines.
// Allocation does not emit init or commit response headers.
func (c *Controller) newCommandID(request *ExecuteCodeRequest) string {
	session := c.newContextID()
	if request.Hooks.OnCommandAllocated != nil {
		request.Hooks.OnCommandAllocated(session)
	}
	return session
}

// tailStdPipe streams appended log data until the process finishes.
func (c *Controller) tailStdPipe(file *os.File, onExecute func(text string), done <-chan struct{}) error {
	var tail commandOutputTail
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			return tail.read(file, onExecute, true)
		case <-ticker.C:
			// A later poll can resume from the last byte consumed.
			_ = tail.read(file, onExecute, false)
		}
	}
}

// Keep file paths in the server log, out of command status and SSE events.
func commandOutputErrors(session string, stdoutErr, stderrErr error) []string {
	var messages []string
	report := func(stream string, err error) {
		if err == nil {
			return
		}
		log.ErrorWithCommandID(session, "command: %s output unavailable: %v", stream, err)
		op := "read"
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			op = pathErr.Op
		}
		messages = append(messages, fmt.Sprintf("failed to %s %s", op, stream))
	}
	report("stdout", stdoutErr)
	report("stderr", stderrErr)
	return messages
}

func (c *Controller) getCommandKernel(sessionID string) *commandKernel {
	if v, ok := c.commandClientMap.Load(sessionID); ok {
		if kernel, ok := v.(*commandKernel); ok {
			return kernel
		}
	}
	return nil
}

func (c *Controller) storeCommandKernel(sessionID string, kernel *commandKernel) {
	c.commandClientMap.Store(sessionID, kernel)
}

// Recheck the output directory on each command because a workload can remove
// or replace it after execd starts.
func (c *Controller) stdLogDescriptor(session string) (io.WriteCloser, io.WriteCloser, error) {
	logDir := c.commandOutputDir()
	if err := ensurePrivateCommandOutputDir(logDir); err != nil {
		return nil, nil, err
	}

	stdout, err := openNewCommandOutput(c.stdoutFileName(session))
	if err != nil {
		return nil, nil, err
	}
	stderr, err := openNewCommandOutput(c.stderrFileName(session))
	if err != nil {
		_ = stdout.Close()
		removeCommandOutputFilesWithID(session, c.stdoutFileName(session))
		return nil, nil, err
	}

	return stdout, stderr, nil
}

// openStdLogReaders opens the files stdLogDescriptor created for reading. Call
// it before the command starts: the command may remove them, and an open
// descriptor still reads everything written.
func (c *Controller) openStdLogReaders(session string) (stdout, stderr *os.File, err error) {
	stdout, err = os.Open(c.stdoutFileName(session))
	if err != nil {
		return nil, nil, err
	}
	stderr, err = os.Open(c.stderrFileName(session))
	if err != nil {
		_ = stdout.Close()
		return nil, nil, err
	}
	return stdout, stderr, nil
}

func (c *Controller) combinedOutputDescriptor(session string) (io.WriteCloser, error) {
	logDir := c.commandOutputDir()
	if err := ensurePrivateCommandOutputDir(logDir); err != nil {
		return nil, err
	}
	return openNewCommandOutput(c.combinedOutputFileName(session))
}

func (c *Controller) commandOutputDir() string {
	if c.outputDir != "" {
		return c.outputDir
	}
	return filepath.Join(os.TempDir(), commandOutputDirName)
}

func (c *Controller) stdoutFileName(session string) string {
	return filepath.Join(c.commandOutputDir(), session+".stdout")
}

func (c *Controller) stderrFileName(session string) string {
	return filepath.Join(c.commandOutputDir(), session+".stderr")
}

func (c *Controller) combinedOutputFileName(session string) string {
	return filepath.Join(c.commandOutputDir(), session+".output")
}

func removeCommandOutputFiles(paths ...string) {
	removeCommandOutputFilesWithID("", paths...)
}

func removeCommandOutputFilesWithID(commandID string, paths ...string) {
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		removeCommandOutputFile(commandID, path)
	}
}

func removeCommandOutputFile(commandID, path string) {
	// Truncate before unlinking: forked children may outlive the command
	// while still holding the output fd, so the unlinked inode's data
	// blocks would stay allocated (invisible "(deleted)" growth) until the
	// last holder exits. Truncation releases them immediately, without
	// needing to track or kill grandchildren. The helper never follows
	// symlinks: a workload can swap the entry between a directory scan and
	// this call, and a following truncate would zero an arbitrary file
	// where the remove below would only unlink the link.
	// See opensandbox-group/OpenSandbox#2291.
	if err := truncateCommandOutputFile(path); err != nil && !os.IsNotExist(err) {
		log.WarnWithCommandID(commandID, "command output: truncate %s: %v", path, err)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.WarnWithCommandID(commandID, "command output: remove %s: %v", path, err)
	}
}

func cleanupStaleCommandOutputFiles(dir string, cutoff time.Time, match func(string) bool, protected map[string]struct{}) {
	directory, err := os.Open(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Warn("command output: read dir %s: %v", dir, err)
		}
		return
	}
	defer directory.Close()

	for {
		entries, readErr := directory.Readdir(256)
		for _, info := range entries {
			if !info.Mode().IsRegular() || !match(info.Name()) || !info.ModTime().Before(cutoff) {
				continue
			}
			path := filepath.Join(dir, info.Name())
			if _, ok := protected[path]; ok {
				continue
			}
			removeCommandOutputFiles(path)
		}
		if readErr != nil {
			if readErr != io.EOF {
				log.Warn("command output: read dir %s: %v", dir, readErr)
			}
			return
		}
	}
}

func (c *Controller) protectedCommandOutputPaths() map[string]struct{} {
	protected := make(map[string]struct{})
	c.mu.RLock()
	c.commandClientMap.Range(func(_, value any) bool {
		kernel, ok := value.(*commandKernel)
		if !ok {
			return true
		}
		for _, path := range []string{kernel.stdoutPath, kernel.stderrPath} {
			if path != "" {
				protected[path] = struct{}{}
			}
		}
		return true
	})
	c.mu.RUnlock()
	return protected
}

func (c *Controller) cleanupFinishedCommands(cutoff time.Time) {
	var outputs []struct{ commandID, path string }
	c.mu.Lock()
	c.commandClientMap.Range(func(key, value any) bool {
		kernel, ok := value.(*commandKernel)
		if !ok || kernel.running || kernel.finishedAt == nil || !kernel.finishedAt.Before(cutoff) {
			return true
		}

		commandID, _ := key.(string)
		for _, path := range []string{kernel.stdoutPath, kernel.stderrPath} {
			outputs = append(outputs, struct{ commandID, path string }{commandID, path})
		}
		c.commandClientMap.Delete(key)
		return true
	})
	c.mu.Unlock()
	seen := make(map[string]struct{}, len(outputs))
	for _, output := range outputs {
		if output.path == "" {
			continue
		}
		if _, ok := seen[output.path]; ok {
			continue
		}
		seen[output.path] = struct{}{}
		removeCommandOutputFile(output.commandID, output.path)
	}
}

func (c *Controller) cleanupOrphanedCommandOutputs(now time.Time) {
	cutoff := now.Add(-commandOutputRetention)
	protected := c.protectedCommandOutputPaths()
	dir := c.commandOutputDir()
	if err := ensurePrivateCommandOutputDir(dir); err != nil {
		log.Warn("command output: skip private cleanup: %v", err)
	} else {
		cleanupStaleCommandOutputFiles(dir, cutoff, legacyCommandOutputPattern.MatchString, protected)
	}
	// An explicit default path still uses the layout that owns legacy files in the temp root.
	if tmp := os.TempDir(); dir == filepath.Join(tmp, commandOutputDirName) {
		cleanupStaleCommandOutputFiles(tmp, cutoff, legacyCommandOutputPattern.MatchString, nil)
	}
}

// StartCommandOutputJanitor bounds command metadata and output retention.
func (c *Controller) StartCommandOutputJanitor(ctx context.Context) error {
	// Create and validate the private directory synchronously, before init mode
	// launches the sandbox workload. A workload may otherwise pre-create the
	// fixed temp path and make execd follow an unsafe directory or symlink.
	if err := ensurePrivateCommandOutputDir(c.commandOutputDir()); err != nil {
		return err
	}
	safego.Go(func() {
		c.cleanupOrphanedCommandOutputs(time.Now())
		c.cleanupFinishedCommands(time.Now().Add(-commandOutputRetention))
		ticker := time.NewTicker(commandOutputSweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				c.cleanupFinishedCommands(now.Add(-commandOutputRetention))
				c.cleanupOrphanedCommandOutputs(now)
			}
		}
	})
	return nil
}

// commandOutputTail retains an unfinished line while reading only appended bytes.
// Each stdout/stderr tail goroutine owns its own state.
type commandOutputTail struct {
	offset  int64
	pending bytes.Buffer
}

func (t *commandOutputTail) read(file *os.File, onExecute func(string), flushIncomplete bool) error {
	err := t.readAvailable(file, onExecute)
	// Flush pending bytes even on I/O errors. A deferred flush would retry a panicking callback.
	if flushIncomplete && t.pending.Len() > 0 {
		onExecute(t.pending.String())
		t.pending = bytes.Buffer{}
	}
	return err
}

func (t *commandOutputTail) readAvailable(file *os.File, onExecute func(string)) error {
	if _, err := file.Seek(t.offset, io.SeekStart); err != nil {
		return err
	}

	reader := bufio.NewReader(file)
	for {
		b, err := reader.ReadByte()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		t.offset++
		t.pending.WriteByte(b)
		if b == '\n' || b == '\r' {
			onExecute(t.pending.String())
			t.pending.Reset()
		} else if t.pending.Len() > maxScanLineBytes {
			// Deliver an overlong line in pieces, as session output does, so a
			// command that never writes a newline cannot grow this buffer
			// until execd runs out of memory.
			pending := t.pending.Bytes()
			cut := lastRuneBoundary(pending[:maxScanLineBytes])
			onExecute(string(pending[:cut]))
			rest := bytes.Clone(pending[cut:])
			t.pending.Reset()
			t.pending.Write(rest)
		}
	}
	// Reuse storage within a poll, but release completed long lines between polls.
	if t.pending.Len() == 0 {
		t.pending = bytes.Buffer{}
	} else if t.pending.Cap() > 4096 && t.pending.Len() < t.pending.Cap()/2 {
		// Keep a short trailing fragment without retaining a completed long line's storage.
		t.pending = *bytes.NewBuffer(bytes.Clone(t.pending.Bytes()))
	}
	return nil
}
