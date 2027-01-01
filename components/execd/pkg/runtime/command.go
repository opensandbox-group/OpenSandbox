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

//go:build !windows
// +build !windows

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/internal/safego"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/alibaba/opensandbox/execd/pkg/log"
)

const bashShell = "bash"

var forwardSignals = []os.Signal{
	syscall.SIGINT,
	syscall.SIGTERM,
	syscall.SIGHUP,
	syscall.SIGQUIT,
	syscall.SIGUSR1,
	syscall.SIGUSR2,
	syscall.SIGWINCH,
}

// Init mode reserves application signals for the entrypoint; another subscription would also forward them to unrelated commands.
func subscribeCommandSignals() (chan os.Signal, func()) {
	if initModeActive() {
		return nil, func() {}
	}
	signals := make(chan os.Signal, len(forwardSignals)+1)
	signal.Notify(signals, forwardSignals...)
	return signals, func() {
		signal.Stop(signals)
		close(signals)
	}
}

// getShell returns "bash" if available, otherwise "sh". The result is cached
// for the process lifetime; tests that mutate PATH must call
// resetShellCacheForTest.
var (
	shellCacheOnce sync.Once
	shellCacheVal  string
)

func getShell() string {
	shellCacheOnce.Do(func() {
		if _, err := exec.LookPath(bashShell); err == nil {
			shellCacheVal = bashShell
		} else {
			shellCacheVal = "sh"
		}
	})
	return shellCacheVal
}

// shellCommand returns (shell, argv) for launching the preferred shell,
// prepending --noprofile --norc when Bash is selected. Extra positional
// arguments (script path, or "-c" + code) are appended after.
func shellCommand(extra ...string) (string, []string) {
	shell := getShell()
	args := make([]string, 0, 2+len(extra))
	if shell == bashShell {
		args = append(args, "--noprofile", "--norc")
	}
	args = append(args, extra...)
	return shell, args
}

func buildCredential(uid, gid *uint32) (*syscall.Credential, error) {
	if uid == nil && gid == nil {
		return nil, nil //nolint:nilnil
	}

	// An explicit uid/gid matching the identity execd already runs as needs
	// no credential switch: return nil so the launch stays on the plain exec
	// path, which is also what the no-uid request already does (#1802).
	if sameIdentityRequest(uid, gid) {
		return nil, nil //nolint:nilnil
	}

	cred := &syscall.Credential{}
	if uid != nil {
		cred.Uid = *uid
		u, err := user.LookupId(strconv.FormatUint(uint64(*uid), 10))
		if err == nil {
			if gid == nil {
				primaryGid, err := strconv.ParseUint(u.Gid, 10, 32)
				if err == nil {
					cred.Gid = uint32(primaryGid)
				}
			}

			gids, err := u.GroupIds()
			if err == nil {
				for _, g := range gids {
					id, err := strconv.ParseUint(g, 10, 32)
					if err == nil {
						cred.Groups = append(cred.Groups, uint32(id))
					}
				}
			}
		}
	}

	if gid != nil {
		cred.Gid = *gid
	}

	return cred, nil
}

// sameIdentityRequest reports whether the requested uid/gid matches the
// identity execd already runs with, making the credential machinery a
// provable no-op. A non-nil Credential always makes the child call setgroups
// (even when every id matches), and setgroups requires CAP_SETGID no matter
// what values are requested — so same-identity credentials fail with
// "fork/exec ...: operation not permitted" inside sandboxes that drop
// capabilities (#1802). A uid-only request skips the switch only when the
// user entry's primary GID and supplemental groups match the daemon's own.
func sameIdentityRequest(uid, gid *uint32) bool {
	currentUID := uint32(os.Getuid())
	currentGID := uint32(os.Getgid())
	if (uid == nil || *uid == currentUID) && (gid == nil || *gid == currentGID) {
		if gid != nil || uid == nil {
			return true
		}
		return sameProcessGroups(*uid)
	}
	return false
}

// credentialStartHint annotates command launch failures that happen while
// switching identity. With capabilities dropped the kernel rejects the
// child's setgroups/setgid/setuid calls, and the raw error surfaces as a
// bare "fork/exec ...: operation not permitted" that gives the caller no
// way to discover the missing grant (#1802).
func credentialStartHint(err error, cred *syscall.Credential) error {
	if cred == nil || !errors.Is(err, os.ErrPermission) {
		return err
	}
	return fmt.Errorf(
		"%w (switching to uid=%d gid=%d requires CAP_SETUID/CAP_SETGID, which this sandbox may not have — check the server's docker.drop_capabilities configuration; dropping these capabilities makes every identity switch fail)",
		err, cred.Uid, cred.Gid,
	)
}

// sameProcessGroups reports whether the given uid's user entry resolves to
// the primary GID and supplemental groups the daemon already runs with, i.e.
// whether building a credential for that uid would be a no-op group-wise.
func sameProcessGroups(uid uint32) bool {
	return sameProcessGroupsWith(uid, user.LookupId, (*user.User).GroupIds, syscall.Getgroups)
}

func sameProcessGroupsWith(
	uid uint32,
	lookupUser func(string) (*user.User, error),
	accountGroups func(*user.User) ([]string, error),
	getProcessGroups func() ([]int, error),
) bool {
	u, err := lookupUser(strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return false
	}
	primaryGid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil || uint32(primaryGid) != uint32(os.Getgid()) {
		return false
	}
	entryGroups, err := accountGroups(u)
	if err != nil {
		return false
	}
	processGroups, err := getProcessGroups()
	if err != nil || len(entryGroups) != len(processGroups) {
		return false
	}
	seen := make(map[uint32]bool, len(processGroups))
	for _, g := range processGroups {
		seen[uint32(g)] = true
	}
	for _, g := range entryGroups {
		id, err := strconv.ParseUint(g, 10, 32)
		if err != nil || !seen[uint32(id)] {
			return false
		}
	}
	return true
}

// runCommand executes shell commands and streams their output.
func (c *Controller) runCommand(ctx context.Context, request *ExecuteCodeRequest) error {
	session := c.newCommandID(request)

	signals, stopSignals := subscribeCommandSignals()
	defer stopSignals()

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
		return fmt.Errorf("resolve request cwd %s: %w", request.Cwd, err)
	}

	cred, err := buildCredential(request.Uid, request.Gid)
	if err != nil {
		return fmt.Errorf("failed to build credential: %w", err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:    true,
		Credential: cred,
	}

	// The group watcher owns cancellation, including timeout classification.
	// Disable the competing exec.Cmd watcher, which kills only the leader.
	cmd.Cancel = nil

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

	groupTracker := newCommandGroupTracker()
	mp, err := launchManaged(cmd, withBeforeReap(groupTracker.beforeReapHook(cmd)))
	if err != nil {
		groupTracker.release()
		close(done)
		wg.Wait()
		startErr := credentialStartHint(err, cred)
		// Recorded as finished, as a background command is, so the id the
		// init event reports has a status.
		c.storeCommandKernel(session, &commandKernel{
			stdoutPath: stdoutPath,
			stderrPath: stderrPath,
			startedAt:  startAt,
			content:    request.commandContent(),
		})
		c.markCommandFinished(session, 255, startErr.Error())
		request.Hooks.OnExecuteInit(session)
		request.Hooks.OnExecuteError(&execute.ErrorOutput{
			EName:     "CommandExecError",
			EValue:    startErr.Error(),
			Traceback: []string{startErr.Error()},
		})
		log.ErrorWithCommandID(session, "command: start failed: %v", startErr)
		return nil
	}

	defer groupTracker.release()

	pid := cmd.Process.Pid
	kernel := &commandKernel{
		pid:          pid,
		stdoutPath:   stdoutPath,
		stderrPath:   stderrPath,
		startedAt:    startAt,
		running:      true,
		content:      request.commandContent(),
		isBackground: false,
		managed:      mp,
		waitDone:     done,
		groupTracker: groupTracker,
	}
	c.storeCommandKernel(session, kernel)

	var timedOut bool
	watcherDone := make(chan struct{})
	safego.Go(func() {
		defer close(watcherDone)
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				// Fast path when Wait has already closed done; mp.Cancel below
				// serializes signaling with the pre-reap barrier / reaper lock.
				select {
				case <-done:
					return
				default:
				}
				// Foreground commands are detached from the SSE connection
				// by default; CancelOnDisconnect binds them to the request
				// context. Kill the group on cancellation (timeout, opt-in
				// disconnect, or Interrupt) so children don't outlive it.
				timedOut = cancelCommandProcessGroup(ctx, mp, pid, killCommandProcessGroup)
				return
			case sig := <-signals:
				forwardCommandSignal(mp, pid, sig, killCommandProcessGroup)
			}
		}
	})

	waitErr := errors.New("command wait did not complete")
	safego.Go(func() {
		defer close(done)
		// Observe exit independently of blocked init or output callbacks.
		waitErr = mp.Wait()
	})

	request.Hooks.OnExecuteInit(session)
	<-done
	<-watcherDone
	wg.Wait()
	outputErrors := commandOutputErrors(session, stdoutErr, stderrErr)
	if waitErr == nil {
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
	var eCode int
	var exitCodePtr *int

	var exitCodeErr exitCoder
	if errors.As(waitErr, &exitCodeErr) {
		exitCode := exitCodeErr.ExitCode()
		eName = "CommandExecError"
		eValue = strconv.Itoa(exitCode)
		eCode = exitCode
		exitCodePtr = &exitCode
	} else {
		eName = "CommandExecError"
		eValue = waitErr.Error()
		eCode = 1
	}
	errorMessage := waitErr.Error()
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

// runBackgroundCommand executes shell commands in detached mode.
func (c *Controller) runBackgroundCommand(ctx context.Context, cancel context.CancelFunc, request *ExecuteCodeRequest) error {
	session := c.newCommandID(request)
	request.Hooks.OnExecuteInit(session)

	pipe, err := c.combinedOutputDescriptor(session)
	if err != nil {
		cancel()
		return fmt.Errorf("failed to get combined output descriptor: %w", err)
	}
	stdoutPath := c.combinedOutputFileName(session)
	stderrPath := c.combinedOutputFileName(session)

	// Classic-mode signal subscription (no-op in init mode; the channel is
	// never consumed, keeping today's behavior of not dying on SIGHUP etc.).
	_, stopSignals := subscribeCommandSignals()
	defer stopSignals()

	startAt := time.Now()
	log.InfoWithCommandID(session, "command: received %v", log.SanitizeCommand(request.commandContent()))
	cmd, err := prepareCommand(ctx, request)
	if err != nil {
		cancel()
		_ = pipe.Close()
		return fmt.Errorf("resolve cwd: %w", err)
	}

	cred, err := buildCredential(request.Uid, request.Gid)
	if err != nil {
		cancel()
		_ = pipe.Close()
		return fmt.Errorf("build credential: %w", err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:    true,
		Credential: cred,
	}

	// The group watcher below owns cancellation. Disable the competing
	// exec.Cmd watcher, which kills only the leader and, in init mode where
	// Cmd.Wait is never called, never exits.
	cmd.Cancel = nil

	cmd.Stdout = pipe
	cmd.Stderr = pipe

	// use DevNull as stdin so interactive programs exit immediately.
	devNull, err := os.Open(os.DevNull)
	if err == nil {
		cmd.Stdin = devNull
		defer devNull.Close()
	}

	groupTracker := newCommandGroupTracker()
	mp, err := launchManaged(cmd, withBeforeReap(groupTracker.beforeReapHook(cmd)))
	kernel := &commandKernel{
		pid:          -1,
		stdoutPath:   stdoutPath,
		stderrPath:   stderrPath,
		startedAt:    startAt,
		running:      true,
		content:      request.commandContent(),
		isBackground: true,
	}
	if err != nil {
		groupTracker.release()
		cancel()
		_ = pipe.Close()
		startErr := credentialStartHint(err, cred)
		log.ErrorWithCommandID(session, "command: start failed: %v", startErr)
		kernel.running = false
		c.storeCommandKernel(session, kernel)
		c.markCommandFinished(session, 255, startErr.Error())
		return fmt.Errorf("failed to start commands: %w", startErr)
	}

	// Register the kernel synchronously so that GetCommandStatus callers
	// can find the session immediately after Execute returns. Previously
	// this happened inside the goroutine, creating a race where the HTTP
	// handler could return before the kernel was stored.
	done := make(chan struct{})
	pid := cmd.Process.Pid
	kernel.pid = pid
	kernel.managed = mp
	kernel.waitDone = done
	kernel.groupTracker = groupTracker
	c.storeCommandKernel(session, kernel)

	watcherDone := make(chan struct{})
	var timedOut bool
	safego.Go(func() {
		defer groupTracker.release()
		defer pipe.Close()

		waitErr := mp.Wait()
		close(done)
		cancel()
		// The watcher has decided whether it killed the command at its
		// deadline.
		<-watcherDone
		if waitErr != nil {
			errorMessage := waitErr.Error()
			if timedOut {
				errorMessage = fmt.Sprintf("command timed out after %s: %s", request.Timeout, errorMessage)
			}
			log.ErrorWithCommandID(session, "command: run failed: %s", errorMessage)
			exitCode := 1
			var exitCodeErr exitCoder
			if errors.As(waitErr, &exitCodeErr) {
				exitCode = exitCodeErr.ExitCode()
			}
			c.markCommandFinished(session, exitCode, errorMessage)
			return
		}
		c.markCommandFinished(session, 0, "")
	})

	// ensure we kill the whole process group if the context is cancelled (e.g., timeout).
	safego.Go(func() {
		defer close(watcherDone)
		select {
		case <-done:
			// The command exited on its own (the cancel() above also fires
			// ctx). Leave the group alone, as the foreground path does: its
			// children keep running, and an empty group's pgid may be reused.
			return
		case <-ctx.Done():
			// Fast path when Wait has already closed done; mp.Cancel below
			// serializes signaling with the pre-reap barrier / reaper lock.
			select {
			case <-done:
				return
			default:
			}
			timedOut = cancelCommandProcessGroup(ctx, mp, pid, killCommandProcessGroup)
		}
	})

	request.Hooks.OnExecuteComplete(time.Since(startAt))
	return nil
}

func killCommandProcessGroup(pid int, sig syscall.Signal) error {
	return syscall.Kill(-pid, sig)
}

// cancelCommandProcessGroup sends SIGKILL to the command's process group while
// mp still owns the numeric PID/PGID, reporting whether a deadline cancellation
// delivered the signal. On Linux without init mode, mp.Cancel relies on
// managedProcess.Wait's waitid(WNOWAIT) exit barrier, which fails closed and
// disables signaling if waitid is unavailable or denied (matching
// RunManagedCommand).
func cancelCommandProcessGroup(
	ctx context.Context,
	mp *managedProcess,
	pid int,
	signalFn func(int, syscall.Signal) error,
) bool {
	deadline := errors.Is(ctx.Err(), context.DeadlineExceeded)
	var timedOut bool
	mp.Cancel(func() {
		// Record delivered cancellation, not a deadline observed after Wait.
		// An independent exit can still coincide with a successful signal.
		killErr := signalFn(pid, syscall.SIGKILL)
		timedOut = deadline && killErr == nil
	})
	return timedOut
}

// forwardCommandSignal forwards non-ignored signals to the command's process
// group while mp still owns the numeric PID/PGID.
func forwardCommandSignal(
	mp *managedProcess,
	pid int,
	sig os.Signal,
	signalFn func(int, syscall.Signal) error,
) {
	// DO NOT forward syscall.SIGURG to children processes.
	s, ok := sig.(syscall.Signal)
	if !ok || s == syscall.SIGCHLD || s == syscall.SIGURG {
		return
	}
	mp.Cancel(func() {
		_ = signalFn(pid, s)
	})
}

func newShellCommand(ctx context.Context, code string) *exec.Cmd {
	return exec.CommandContext(ctx, getShell(), "-c", code)
}
