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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/internal/safego"
)

// runCommand executes shell commands and streams their output on Windows.
func (c *Controller) runCommand(ctx context.Context, request *ExecuteCodeRequest) error {
	session := c.newCommandID(request)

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
		// Recorded as finished, so the id the init event reports has a status.
		c.storeCommandKernel(session, &commandKernel{
			stdoutPath: stdoutPath,
			stderrPath: stderrPath,
			startedAt:  startAt,
			content:    request.commandContent(),
		})
		c.markCommandFinished(session, 255, err.Error())
		request.Hooks.OnExecuteInit(session)
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "CommandExecError", EValue: err.Error()})
		log.ErrorWithCommandID(session, "command: start failed: %v", err)
		return nil
	}

	kernel := &commandKernel{
		pid:          cmd.Process.Pid,
		process:      cmd.Process,
		stdoutPath:   stdoutPath,
		stderrPath:   stderrPath,
		startedAt:    startAt,
		content:      request.commandContent(),
		running:      true,
		isBackground: false,
	}
	c.storeCommandKernel(session, kernel)

	err = errors.New("command wait did not complete")
	safego.Go(func() {
		defer close(done)
		// Observe exit independently of blocked init or output callbacks.
		err = cmd.Wait()
	})

	request.Hooks.OnExecuteInit(session)
	<-done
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

	cmd.Stdout = pipe
	cmd.Stderr = pipe

	devNull, _ := os.OpenFile(os.DevNull, os.O_RDWR, 0) // best-effort, ignore error
	cmd.Stdin = devNull
	// Wait below calls Cancel when ctx ends.
	cmd.Cancel = func() error {
		return killProcessTree(session, cmd.Process)
	}

	// Start the process synchronously so that the command kernel can be
	// registered before the init event reports the session.
	err = cmd.Start()
	if err != nil {
		log.ErrorWithCommandID(session, "command: start failed: %v", err)
		pipe.Close() // best-effort
		cancel()
		c.storeCommandKernel(session, &commandKernel{
			stdoutPath:   stdoutPath,
			stderrPath:   stderrPath,
			startedAt:    startAt,
			content:      request.commandContent(),
			isBackground: true,
		})
		c.markCommandFinished(session, 255, err.Error())
		request.Hooks.OnExecuteInit(session)
		return fmt.Errorf("failed to start commands: %w", err)
	}

	kernel := &commandKernel{
		pid:          cmd.Process.Pid,
		process:      cmd.Process,
		content:      request.commandContent(),
		stdoutPath:   stdoutPath,
		stderrPath:   stderrPath,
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

	request.Hooks.OnExecuteInit(session)
	request.Hooks.OnExecuteComplete(time.Since(startAt))
	return nil
}

// newShellCommand passes code to cmd.exe unchanged. cmd.exe parses its own
// command line instead of using CommandLineToArgvW rules, so the backslash
// escaping that os/exec adds to quotes would reach the command as literal
// text. With /S, cmd.exe removes only the outer pair of quotes.
func newShellCommand(ctx context.Context, code string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "cmd")
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd /S /C "` + code + `"`}
	return cmd
}
