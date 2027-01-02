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

//go:build windows
// +build windows

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/internal/safego"
)

// runCommand executes shell commands and streams their output on Windows.
func (c *Controller) runCommand(ctx context.Context, request *ExecuteCodeRequest) error {
	session := c.newCommandID(request)
	request.Hooks.OnExecuteInit(session)

	stdout, stderr, err := c.stdLogDescriptor(session)
	if err != nil {
		return fmt.Errorf("failed to get stdlog descriptor: %w", err)
	}
	stdoutPath := c.stdoutFileName(session)
	stderrPath := c.stderrFileName(session)
	defer func() {
		_ = stdout.Close()
		_ = stderr.Close()
		removeCommandOutputFilesWithID(session, stdoutPath, stderrPath)
	}()

	startAt := time.Now()
	log.InfoWithCommandID(session, "command: received %v", log.SanitizeCommand(request.commandContent()))
	cmd, err := prepareCommand(ctx, request)
	if err != nil {
		return fmt.Errorf("resolve cwd: %w", err)
	}
	scriptPath, err := c.useBatchScript(cmd, session, request)
	if err != nil {
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "CommandExecError", EValue: err.Error()})
		log.ErrorWithCommandID(session, "command: start failed: %v", err)
		return nil
	}
	defer removeCommandOutputFilesWithID(session, scriptPath)

	var timedOut bool
	cmd.Cancel = func() error {
		deadline := errors.Is(ctx.Err(), context.DeadlineExceeded)
		err := killProcessTree(session, cmd.Process)
		// Wait joins this callback before reading timedOut. A successful kill
		// can still coincide with an independent process exit.
		timedOut = deadline && err == nil
		return err
	}

	cmd.Stdout = stdout
	cmd.Stderr = stderr

	done := make(chan struct{}, 1)
	var stdoutErr, stderrErr error
	var wg sync.WaitGroup
	wg.Add(2)
	safego.Go(func() {
		defer wg.Done()
		stdoutErr = c.tailStdPipe(stdoutPath, request.Hooks.OnExecuteStdout, done)
	})
	safego.Go(func() {
		defer wg.Done()
		stderrErr = c.tailStdPipe(stderrPath, request.Hooks.OnExecuteStderr, done)
	})

	err = cmd.Start()
	if err != nil {
		close(done)
		wg.Wait()
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "CommandExecError", EValue: err.Error()})
		log.ErrorWithCommandID(session, "command: start failed: %v", err)
		return nil
	}

	kernel := &commandKernel{
		pid:          cmd.Process.Pid,
		process:      cmd.Process,
		stdoutPath:   stdoutPath,
		stderrPath:   stderrPath,
		scriptPath:   scriptPath,
		startedAt:    startAt,
		content:      request.commandContent(),
		running:      true,
		isBackground: false,
	}
	c.storeCommandKernel(session, kernel)

	err = cmd.Wait()
	close(done)
	wg.Wait()
	outputErrors := commandOutputErrors(session, stdoutErr, stderrErr)
	if err == nil {
		message := strings.Join(outputErrors, "; ")
		// Preserve the process exit code even if execd failed to collect its output.
		c.markCommandFinished(session, 0, message)
		if message != "" {
			return errors.New(message)
		}
		request.Hooks.OnExecuteComplete(time.Since(startAt))
		return nil
	}

	var eName, eValue string
	eCode := 1
	var exitCodePtr *int

	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		exitCode := exitError.ExitCode()
		eName = "CommandExecError"
		eValue = strconv.Itoa(exitCode)
		eCode = exitCode
		exitCodePtr = &exitCode
	} else {
		eName = "CommandExecError"
		eValue = err.Error()
	}
	errorMessage := err.Error()
	if timedOut {
		eName = "CommandTimeout"
		errorMessage = fmt.Sprintf("command timed out after %s: %s", request.Timeout, errorMessage)
	} else if clientDisconnected(request) {
		errorMessage = "client disconnected: " + errorMessage
	}

	request.Hooks.OnExecuteError(&execute.ErrorOutput{
		EName:     eName,
		EValue:    eValue,
		Traceback: append([]string{errorMessage}, outputErrors...),
		ExitCode:  exitCodePtr,
	})

	log.ErrorWithCommandID(session, "command: run failed: %s", errorMessage)
	c.markCommandFinished(session, eCode, errorMessage)
	return nil
}

// runBackgroundCommand executes shell commands in detached mode on Windows.
func (c *Controller) runBackgroundCommand(ctx context.Context, cancel context.CancelFunc, request *ExecuteCodeRequest) error {
	session := c.newCommandID(request)
	request.Hooks.OnExecuteInit(session)

	pipe, err := c.combinedOutputDescriptor(session)
	if err != nil {
		return fmt.Errorf("failed to get combined output descriptor: %w", err)
	}
	stdoutPath := c.combinedOutputFileName(session)
	stderrPath := c.combinedOutputFileName(session)

	startAt := time.Now()
	log.InfoWithCommandID(session, "command: received %v", log.SanitizeCommand(request.commandContent()))
	cmd, err := prepareCommand(ctx, request)
	if err != nil {
		pipe.Close() // best-effort
		return fmt.Errorf("resolve cwd: %w", err)
	}
	scriptPath, err := c.useBatchScript(cmd, session, request)
	if err != nil {
		log.ErrorWithCommandID(session, "command: start failed: %v", err)
		pipe.Close() // best-effort
		cancel()
		return fmt.Errorf("failed to start commands: %w", err)
	}

	cmd.Stdout = pipe
	cmd.Stderr = pipe

	devNull, _ := os.OpenFile(os.DevNull, os.O_RDWR, 0) // best-effort, ignore error
	cmd.Stdin = devNull
	// Wait below calls Cancel when ctx ends.
	cmd.Cancel = func() error {
		return killProcessTree(session, cmd.Process)
	}

	// Start the process synchronously so that the command kernel can be
	// registered before Execute returns. This lets GetCommandStatus
	// callers find the session immediately.
	err = cmd.Start()
	if err != nil {
		log.ErrorWithCommandID(session, "command: start failed: %v", err)
		pipe.Close() // best-effort
		removeCommandOutputFilesWithID(session, scriptPath)
		cancel()
		return fmt.Errorf("failed to start commands: %w", err)
	}

	kernel := &commandKernel{
		pid:          cmd.Process.Pid,
		process:      cmd.Process,
		content:      request.commandContent(),
		stdoutPath:   stdoutPath,
		stderrPath:   stderrPath,
		scriptPath:   scriptPath,
		startedAt:    startAt,
		running:      true,
		isBackground: true,
	}
	c.storeCommandKernel(session, kernel)

	safego.Go(func() {
		err := cmd.Wait()
		cancel()
		pipe.Close()    // best-effort
		devNull.Close() // best-effort
		removeCommandOutputFilesWithID(session, scriptPath)

		if err != nil {
			log.ErrorWithCommandID(session, "command: run failed: %v", err)
			exitCode := 1
			var exitError *exec.ExitError
			if errors.As(err, &exitError) {
				exitCode = exitError.ExitCode()
			}
			c.markCommandFinished(session, exitCode, err.Error())
			return
		}
		c.markCommandFinished(session, 0, "")
	})

	request.Hooks.OnExecuteComplete(time.Since(startAt))
	return nil
}

// newShellCommand passes code to cmd.exe unchanged. cmd.exe parses its own
// command line instead of using CommandLineToArgvW rules, so the backslash
// escaping that os/exec adds to quotes would reach the command as literal
// text. With /S, cmd.exe removes only the outer pair of quotes.
// Line breaks around the command are dropped: cmd.exe stops at the first one.
func newShellCommand(ctx context.Context, code string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "cmd")
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd /S /C "` + strings.Trim(code, "\r\n") + `"`}
	return cmd
}

// useBatchScript makes cmd run a shell command of several lines from a batch
// file and returns the file's path, or "" for any other command. cmd.exe /C
// runs only the first line and drops the rest without an error. The file must
// stay until cmd.exe exits, because cmd.exe reads it line by line.
func (c *Controller) useBatchScript(cmd *exec.Cmd, session string, request *ExecuteCodeRequest) (string, error) {
	code := strings.Trim(request.Code, "\r\n")
	if request.Argv != nil || !strings.Contains(code, "\n") {
		return "", nil
	}
	// cmd.exe decodes batch files with the console code page, and loses its
	// place in UTF-8 files, so it could run parts of a line.
	if strings.IndexFunc(code, func(r rune) bool { return r > unicode.MaxASCII }) >= 0 {
		return "", errors.New("a multi-line command must be ASCII on Windows; upload a script and run it, or send one line")
	}

	path := filepath.Join(c.commandOutputDir(), session+".cmd")
	file, err := openNewCommandOutput(path)
	if err != nil {
		return "", err
	}
	lines := strings.ReplaceAll(code, "\r\n", "\n")
	_, err = file.WriteString(strings.ReplaceAll(lines, "\n", "\r\n") + "\r\n")
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		removeCommandOutputFilesWithID(session, path)
		return "", fmt.Errorf("write command script %s: %w", path, err)
	}
	cmd.SysProcAttr.CmdLine = `cmd /Q /S /C ""` + path + `""`
	return path, nil
}
