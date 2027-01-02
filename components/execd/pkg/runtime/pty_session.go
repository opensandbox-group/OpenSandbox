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
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/internal/safego"
	"github.com/creack/pty"

	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/util/pathutil"
)

// PTYSession is the public interface for an interactive PTY/pipe session.
// The concrete implementation (*ptySession) is unexported; callers outside
// this package must use this interface.
type PTYSession interface {
	LockWS() bool
	UnlockWS()
	TakeoverWS(timeout time.Duration) bool
	SetEvictHandler(fn func()) uint64
	ClearEvictHandler(gen uint64)
	IsRunning() bool
	IsPTY() bool
	ExitCode() int
	Done() <-chan struct{}
	StartPTY() error
	StartPipe() error
	WriteStdin(p []byte) (int, error)
	AttachOutput() (io.Reader, io.Reader, func())
	AttachOutputWithSnapshot(since int64) (io.Reader, io.Reader, func(), []byte, int64)
	ReadOutput(since int64) ([]byte, int64, <-chan struct{})
	SendSignal(name string)
	ResizePTY(cols, rows uint16) error
}

func IsPTYSessionSupported() bool { return true }

func NewPTYSessionID() string {
	return uuidString()
}

type ptySession struct {
	id      string
	cwd     string
	command string // optional custom command interpreted by the selected shell

	mu      sync.Mutex
	closing bool

	// Process tracking (guarded by mu)
	pid           int           // PID of the running bash process (0 = not running)
	lastExitCode  int           // exit code; -1 until process exits
	doneCh        chan struct{} // closed when process exits (non-nil after Start*)
	outputDoneCh  chan struct{} // closed after output broadcasters finish writing to replay
	proc          *managedProcess
	viewer        *ptyViewer
	closeDone     bool // set once close() finishes killing jobs so late onExit reaps immediately
	residualPID   int  // exited shell PID reserved via WNOWAIT until close/restart
	residualIsPTY bool
	reapCh        chan struct{} // closed to release the WNOWAIT reap barrier
	reapDone      chan struct{} // closed after the exited shell is reaped
	cleanupDone   chan struct{} // non-nil while an out-of-lock residual cleanup is running

	// Stdin (PTY master in PTY mode; write end of os.Pipe in pipe mode)
	stdin io.WriteCloser

	// PTY-specific
	isPTY bool
	ptmx  *os.File // PTY master fd; nil in pipe mode

	// Replay
	replay *replayBuffer

	// WS exclusive lock: only one WebSocket client at a time.
	wsConnected atomic.Bool

	// Eviction hook for session takeover. The active WS handler registers a function
	// that closes its own connection (and stops its pumps) so a newer client can take
	// over the session. Guarded by evictMu; evictGen lets a handler clear only its own
	// hook and never a successor's (see SetEvictHandler / ClearEvictHandler).
	evictMu  sync.Mutex
	evict    func()
	evictGen uint64

	// Output broadcast (guards stdoutW / stderrW).
	// The broadcast goroutine holds outMu only while reading the pointer; writes
	// to the pipe happen outside the lock to avoid blocking broadcast on slow clients.
	outMu   sync.Mutex
	stdoutW *io.PipeWriter // current per-connection sink; nil when no client attached
	stderrW *io.PipeWriter // nil in PTY mode
}

func newPTYSession(id, cwd, command string) *ptySession {
	return &ptySession{
		id:           id,
		cwd:          cwd,
		command:      command,
		replay:       newReplayBuffer(),
		lastExitCode: -1,
	}
}

// LockWS attempts to acquire the exclusive WebSocket connection lock.
// Returns true on success, false if another client is already connected.
func (s *ptySession) LockWS() bool {
	return s.wsConnected.CompareAndSwap(false, true)
}

func (s *ptySession) UnlockWS() {
	s.wsConnected.Store(false)
}

// SetEvictHandler registers fn as the current connection's eviction hook and returns
// a generation token. A newer handler calling this overwrites the previous hook. Pass
// the returned token to ClearEvictHandler on teardown.
func (s *ptySession) SetEvictHandler(fn func()) uint64 {
	s.evictMu.Lock()
	defer s.evictMu.Unlock()
	s.evictGen++
	s.evict = fn
	return s.evictGen
}

// ClearEvictHandler removes the eviction hook only if it still belongs to gen, so a
// handler tearing down never clears a successor's hook (which would race after a
// takeover hands the session to a new connection).
func (s *ptySession) ClearEvictHandler(gen uint64) {
	s.evictMu.Lock()
	defer s.evictMu.Unlock()
	if s.evictGen == gen {
		s.evict = nil
	}
}

// triggerEvict invokes the current eviction hook, if any. The hook is expected to be
// idempotent (closing an already-closed WS is a no-op), so repeated calls are safe.
func (s *ptySession) triggerEvict() {
	s.evictMu.Lock()
	fn := s.evict
	s.evictMu.Unlock()
	if fn != nil {
		fn()
	}
}

// TakeoverWS forcibly acquires the WS lock for a new client. It repeatedly evicts the
// current holder (closing its WS) and retries LockWS until it wins or timeout elapses.
// The shell process keeps running throughout; the new client reattaches with replay.
// Returns true if the lock was acquired.
func (s *ptySession) TakeoverWS(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if s.LockWS() {
			return true
		}
		s.triggerEvict()
		if time.Now().After(deadline) {
			// One last attempt in case the holder released just now.
			return s.LockWS()
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// IsRunning returns true if the shell process is currently alive.
func (s *ptySession) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pid != 0
}

// IsPTY returns true when the session was started in PTY mode.
func (s *ptySession) IsPTY() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isPTY
}

// ExitCode returns the exit code of the last process, or -1 if it has not exited yet.
func (s *ptySession) ExitCode() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastExitCode
}

// Done returns a channel that is closed when the bash process exits.
// Returns nil if the process has not been started yet.
func (s *ptySession) Done() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.doneCh
}

// OutputDone closes after all output broadcasters have written their final
// bytes to the replay buffer. It is non-nil after StartPTY or StartPipe.
func (s *ptySession) OutputDone() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outputDoneCh
}

// ptyViewer is for read-only use. Only the signals, mode and exit code stay
// with the original shell. Promoted methods, including ReadOutput, use the live session.
type ptyViewer struct {
	*ptySession
	// The channels and mode are immutable after publication under the session lock.
	done, outputDone <-chan struct{}
	isPTY            bool
	exitCode         int // guarded by mu
}

func (s *ptySession) ViewerSession() PTYSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pid == 0 {
		return nil
	}
	if s.viewer == nil {
		s.viewer = &ptyViewer{
			ptySession: s,
			done:       s.doneCh,
			outputDone: s.outputDoneCh,
			isPTY:      s.isPTY,
			exitCode:   -1,
		}
	}
	return s.viewer
}

func (v *ptyViewer) Done() <-chan struct{}       { return v.done }
func (v *ptyViewer) OutputDone() <-chan struct{} { return v.outputDone }
func (v *ptyViewer) IsPTY() bool                 { return v.isPTY }
func (v *ptyViewer) ExitCode() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.exitCode
}

// ReplayBuffer returns the session's replay buffer (thread-safe).
func (s *ptySession) ReplayBuffer() *replayBuffer {
	return s.replay
}

// ReadOutput returns replay bytes starting at since and a notification channel
// that closes when more output is appended. Snapshot and subscription are
// atomic, so read-only viewers cannot miss output between the two operations.
func (s *ptySession) ReadOutput(since int64) ([]byte, int64, <-chan struct{}) {
	return s.replay.ReadFromAndSubscribe(since)
}

// buildPTYCommand selects Bash when available and otherwise falls back to sh.
// Bash startup flags must not be passed to sh because they are not portable.
func buildPTYCommand(command string) *exec.Cmd {
	var extra []string
	if command != "" {
		extra = []string{"-c", command}
	}
	shell, args := shellCommand(extra...)
	return exec.Command(shell, args...)
}

// defaultPTYTerm backs the TERM default in ptySessionEnv: execd runs as a
// daemon whose environment normally carries no TERM, which makes interactive
// programs disable colors and terminfo features.
const defaultPTYTerm = "xterm-256color"

// ptySessionEnv returns the user process environment with TERM defaulted for
// the interactive PTY side; pipe mode is not a terminal and gets no default.
func ptySessionEnv() []string {
	env := UserProcessEnvironment()
	for i, kv := range env {
		if name, value, ok := strings.Cut(kv, "="); ok && name == "TERM" {
			if value != "" {
				return env
			}
			env[i] = "TERM=" + defaultPTYTerm
			return env
		}
	}
	return append(env, "TERM="+defaultPTYTerm)
}

// StartPTY launches the preferred shell via pty.StartWithSize.
// Must be called with the WS lock held.
func (s *ptySession) StartPTY() error {
	if err := s.prepareStart(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pid != 0 {
		return errors.New("pty session already started")
	}
	if s.closing {
		return errors.New("pty session is closing")
	}

	cmd := buildPTYCommand(s.command)
	// Resolve through the shared user-env layering (sandbox binding envs from
	// /init < EXECD_ENVS file) instead of inheriting execd's raw environment.
	cmd.Env = ptySessionEnv()
	if s.cwd != "" {
		cmd.Dir = s.cwd
	}
	// Do NOT set Setpgid: pty.StartWithSize sets Setsid+Setctty internally.
	// Combining Setsid+Setpgid causes EPERM (setpgid is illegal for a session leader).

	var ptmx *os.File
	mp, err := launchManagedWith(cmd, func() error {
		attrs := &syscall.SysProcAttr{}
		if cmd.SysProcAttr != nil {
			*attrs = *cmd.SysProcAttr
		}
		attrs.Setsid = true
		attrs.Setctty = true
		var perr error
		ptmx, perr = pty.StartWithAttrs(cmd, &pty.Winsize{Cols: 80, Rows: 24}, attrs)
		return perr
	}, withDeferredReap())
	if err != nil {
		if ptmx != nil {
			_ = ptmx.Close()
		}
		return fmt.Errorf("pty.StartWithSize: %w", err)
	}

	s.ptmx = ptmx
	s.isPTY = true
	s.pid = cmd.Process.Pid
	s.proc = mp
	s.doneCh = make(chan struct{})
	outputDoneCh := make(chan struct{})
	s.outputDoneCh = outputDoneCh
	s.stdin = ptmx

	safego.Go(func() {
		defer close(outputDoneCh)
		s.broadcastPTY(ptmx)
	})
	safego.Go(func() { s.waitAndExit(mp, ptmx, outputDoneCh) })

	return nil
}

// StartPipe launches the preferred shell with plain stdin/stdout/stderr os.Pipes.
// Must be called with the WS lock held.
func (s *ptySession) StartPipe() error {
	if err := s.prepareStart(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pid != 0 {
		return errors.New("pty session already started")
	}
	if s.closing {
		return errors.New("pty session is closing")
	}

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("stdin pipe: %w", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return fmt.Errorf("stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return fmt.Errorf("stderr pipe: %w", err)
	}

	cmd := buildPTYCommand(s.command)
	cmd.Env = UserProcessEnvironment()
	if s.cwd != "" {
		cmd.Dir = s.cwd
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	mp, err := launchManagedWith(cmd, cmd.Start, withDeferredReap())
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return fmt.Errorf("cmd.Start: %w", err)
	}

	// Close the child-side ends in the parent — the child has its own copies.
	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = stderrW.Close()

	s.isPTY = false
	s.pid = cmd.Process.Pid
	s.proc = mp
	s.doneCh = make(chan struct{})
	outputDoneCh := make(chan struct{})
	s.outputDoneCh = outputDoneCh
	s.stdin = stdinW

	var outputWg sync.WaitGroup
	outputWg.Add(2)
	safego.Go(func() {
		defer outputWg.Done()
		s.broadcastPipe(stdoutR, true)
	})
	safego.Go(func() {
		defer outputWg.Done()
		s.broadcastPipe(stderrR, false)
	})
	safego.Go(func() {
		outputWg.Wait()
		close(outputDoneCh)
	})
	safego.Go(func() { s.waitAndExitPipe(mp, stdinW, stdoutR, stderrR) })

	return nil
}

// broadcastPTY reads from the PTY master and fans out to replay + active WS client.
func (s *ptySession) broadcastPTY(ptmx *os.File) {
	buf := make([]byte, 32*1024)
	for {
		n, err := ptmx.Read(buf)
		if n > 0 {
			s.writeAndFanout(buf[:n], true)
		}
		if err != nil {
			// EIO or EOF when the child exits — normal termination
			break
		}
	}
}

// broadcastPipe reads from a pipe (stdout or stderr) and fans out to replay + active WS client.
func (s *ptySession) broadcastPipe(r *os.File, isStdout bool) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			s.writeAndFanout(buf[:n], isStdout)
		}
		if err != nil {
			break
		}
	}
	_ = r.Close()
}

// Replay insertion and fanout selection share outMu with snapshot attachment; pipe writes remain outside it.
func (s *ptySession) writeAndFanout(chunk []byte, isStdout bool) {
	s.outMu.Lock()
	s.replay.write(chunk) // acquires replay.mu inside (outMu → replay.mu)
	var w *io.PipeWriter
	if isStdout {
		w = s.stdoutW
	} else {
		w = s.stderrW
	}
	s.outMu.Unlock()

	if w != nil {
		if _, err := w.Write(chunk); err != nil {
			// Pipe was closed (client detached) — ignore.
			log.Warn("pty: fanout write: %v", err)
		}
	}
}

// ptyDrainTimeout bounds how long the session waits for buffered PTY output
// after the shell exits, in case an attached client stopped reading.
const ptyDrainTimeout = 2 * time.Second

func (s *ptySession) popResidualLocked() (int, bool, chan struct{}, chan struct{}) {
	pid := s.residualPID
	isPTY := s.residualIsPTY
	reapCh := s.reapCh
	reapDone := s.reapDone
	s.residualPID = 0
	s.residualIsPTY = false
	s.reapCh = nil
	s.reapDone = nil
	return pid, isPTY, reapCh, reapDone
}

func (s *ptySession) prepareStart() error {
	for {
		s.mu.Lock()
		if s.pid != 0 {
			s.mu.Unlock()
			return errors.New("pty session already started")
		}
		if s.closing {
			s.mu.Unlock()
			return errors.New("pty session is closing")
		}
		if waitCh := s.cleanupDone; waitCh != nil {
			s.mu.Unlock()
			<-waitCh
			continue
		}
		resPID, resIsPTY, reapCh, reapDone := s.popResidualLocked()
		if resPID == 0 && reapCh == nil {
			s.mu.Unlock()
			return nil
		}
		cleanupDone := make(chan struct{})
		s.cleanupDone = cleanupDone
		s.mu.Unlock()

		cleanupResidualPTY(resPID, resIsPTY, reapCh, reapDone)

		s.mu.Lock()
		s.cleanupDone = nil
		s.mu.Unlock()
		close(cleanupDone)
	}
}

func cleanupResidualPTY(pid int, isPTY bool, reapCh, reapDone chan struct{}) {
	if pid != 0 {
		killResidualPTYJobs(pid, isPTY)
	}
	if reapCh != nil {
		close(reapCh)
	}
	if reapDone != nil {
		select {
		case <-reapDone:
		case <-time.After(ptyDrainTimeout + 2*time.Second):
		}
	}
}

func (s *ptySession) recordExitLocked(exitCode int, canHoldReap, hasResidual bool) (doneCh, reapCh, reapDone chan struct{}, hold bool) {
	exitedPID := s.pid
	isPTY := s.isPTY
	s.lastExitCode = exitCode
	if s.viewer != nil {
		s.viewer.exitCode = exitCode
		s.viewer = nil
	}
	s.pid = 0
	doneCh = s.doneCh
	// Hold the WNOWAIT reap barrier only when either (a) live background jobs
	// remain to be cleaned up on close()/restart, or (b) close() is actively
	// running hangUp/killResidualPTYJobs and needs exitedPID reserved until it
	// finishes. Sessions with no background jobs reap immediately.
	if canHoldReap && exitedPID != 0 && !s.closeDone && (hasResidual || s.closing) {
		reapCh = make(chan struct{})
		reapDone = make(chan struct{})
		s.residualPID = exitedPID
		s.residualIsPTY = isPTY
		s.reapCh = reapCh
		s.reapDone = reapDone
		hold = true
	}
	return doneCh, reapCh, reapDone, hold
}

func (s *ptySession) waitForReap(reapCh chan struct{}, forceRelease <-chan struct{}) {
	if reapCh == nil {
		return
	}
	select {
	case <-reapCh:
		return
	case <-forceRelease:
		s.cleanupResidualForForceRelease(reapCh)
	}
}

// cleanupResidualForForceRelease handles init-mode shutdown releasing a held
// exited shell without racing close() or prepareStart() on the reserved PID.
func (s *ptySession) cleanupResidualForForceRelease(targetReapCh chan struct{}) {
	s.mu.Lock()
	if (s.closing && !s.closeDone) || s.reapCh != targetReapCh {
		// close() or prepareStart() owns cleanup of this PID and will close
		// targetReapCh as soon as killResidualPTYJobs finishes.
		s.mu.Unlock()
		<-targetReapCh
		return
	}
	resPID, resIsPTY, reapCh, _ := s.popResidualLocked()
	s.mu.Unlock()

	if resPID != 0 {
		killResidualPTYJobs(resPID, resIsPTY)
	}
	if reapCh != nil {
		close(reapCh)
	}
}

// waitAndExit waits for the PTY-mode process and updates session state on exit.
func (s *ptySession) waitAndExit(mp *managedProcess, ptmx *os.File, outputDone <-chan struct{}) {
	var (
		reapCh   chan struct{}
		reapDone chan struct{}
	)
	defer func() {
		if reapDone != nil {
			close(reapDone)
		}
	}()
	forceRelease := mp.forceReleaseCh()
	waitPTYProcessExitBarrier(mp, true, func(exitCode int, canHoldReap, hasResidual bool) bool {
		s.mu.Lock()
		var doneCh chan struct{}
		var hold bool
		doneCh, reapCh, reapDone, hold = s.recordExitLocked(exitCode, canHoldReap, hasResidual)
		s.mu.Unlock()

		select {
		case <-outputDone:
		case <-forceRelease:
		case <-time.After(ptyDrainTimeout):
		}
		_ = ptmx.Close()

		close(doneCh)
		return hold
	}, func() {
		s.waitForReap(reapCh, forceRelease)
	})
}

// waitAndExitPipe waits for the pipe-mode process and updates session state on exit.
func (s *ptySession) waitAndExitPipe(mp *managedProcess, stdinW, stdoutR, stderrR *os.File) {
	var (
		reapCh   chan struct{}
		reapDone chan struct{}
	)
	defer func() {
		if reapDone != nil {
			close(reapDone)
		}
	}()
	forceRelease := mp.forceReleaseCh()
	waitPTYProcessExitBarrier(mp, false, func(exitCode int, canHoldReap, hasResidual bool) bool {
		// Close stdin write-end so the child (if still running) sees EOF.
		_ = stdinW.Close()

		s.mu.Lock()
		var doneCh chan struct{}
		var hold bool
		doneCh, reapCh, reapDone, hold = s.recordExitLocked(exitCode, canHoldReap, hasResidual)
		s.mu.Unlock()

		close(doneCh)
		return hold
	}, func() {
		s.waitForReap(reapCh, forceRelease)
	})
}

// WriteStdin writes p to shell stdin (PTY master or pipe write-end).
// Input that arrives once the shell is reaped is dropped, as a terminal would:
// while the output drains the master is still open, and a write to it would
// block once the tty input queue is full and then fail.
func (s *ptySession) WriteStdin(p []byte) (int, error) {
	s.mu.Lock()
	w := s.stdin
	exited := s.pid == 0
	s.mu.Unlock()
	if w == nil {
		return 0, errors.New("session not started")
	}
	if exited {
		return len(p), nil
	}
	return w.Write(p)
}

// Separate replay reads and attachment can lose output; use AttachOutputWithSnapshot for an atomic handoff.
func (s *ptySession) AttachOutput() (io.Reader, io.Reader, func()) {
	stdoutR, stdoutW := io.Pipe()

	s.outMu.Lock()
	s.stdoutW = stdoutW
	s.outMu.Unlock()

	if s.isPTY {
		detach := func() {
			s.outMu.Lock()
			s.stdoutW = nil
			s.outMu.Unlock()
			_ = stdoutW.Close()
		}
		return stdoutR, nil, detach
	}

	// Pipe mode: also attach stderr.
	stderrR, stderrW := io.Pipe()

	s.outMu.Lock()
	s.stderrW = stderrW
	s.outMu.Unlock()

	detach := func() {
		s.outMu.Lock()
		s.stdoutW = nil
		s.stderrW = nil
		s.outMu.Unlock()
		_ = stdoutW.Close()
		_ = stderrW.Close()
	}
	return stdoutR, stderrR, detach
}

// Atomic replay/live handoff with writeAndFanout uses outMu → replay.mu; stderr is nil in PTY mode.
func (s *ptySession) AttachOutputWithSnapshot(since int64) (io.Reader, io.Reader, func(), []byte, int64) {
	stdoutR, stdoutW := io.Pipe()
	var stderrR io.Reader
	var stderrW *io.PipeWriter
	if !s.isPTY {
		stderrR, stderrW = io.Pipe()
	}

	s.outMu.Lock()
	snapshotBytes, snapshotOffset := s.replay.ReadFrom(since) // acquires replay.mu inside
	s.stdoutW = stdoutW
	if stderrW != nil {
		s.stderrW = stderrW
	}
	s.outMu.Unlock()

	detach := func() {
		s.outMu.Lock()
		s.stdoutW = nil
		if stderrW != nil {
			s.stderrW = nil
		}
		s.outMu.Unlock()
		_ = stdoutW.Close()
		if stderrW != nil {
			_ = stderrW.Close()
		}
	}
	return stdoutR, stderrR, detach, snapshotBytes, snapshotOffset
}

// SendSignal sends the named signal to the process group.
// Recognised names: SIGINT, SIGTERM, SIGKILL, SIGQUIT, SIGHUP.
func (s *ptySession) SendSignal(name string) {
	s.mu.Lock()
	pid := s.pid
	s.mu.Unlock()
	if pid == 0 {
		return
	}

	sig := parseSignalName(name)
	if sig == 0 {
		log.Warn("pty: send signal: unknown signal %q", name)
		return
	}

	// In PTY mode (setsid), pgid == pid automatically.
	// In pipe mode (Setpgid), pgid is also == pid.
	// Either way, Kill(-pid, sig) sends to the process group.
	if err := syscall.Kill(-pid, sig); err != nil {
		log.Warn("pty: send signal kill(-%d, %v): %v", pid, sig, err)
	}
}

func parseSignalName(name string) syscall.Signal {
	switch name {
	case "SIGINT":
		return syscall.SIGINT
	case "SIGTERM":
		return syscall.SIGTERM
	case "SIGKILL":
		return syscall.SIGKILL
	case "SIGQUIT":
		return syscall.SIGQUIT
	case "SIGHUP":
		return syscall.SIGHUP
	default:
		return 0
	}
}

// ResizePTY updates the terminal window size (PTY mode only; no-op in pipe mode).
func (s *ptySession) ResizePTY(cols, rows uint16) error {
	s.mu.Lock()
	ptmx := s.ptmx
	s.mu.Unlock()
	if ptmx == nil {
		return nil // pipe mode or not started
	}
	return pty.Setsize(ptmx, &pty.Winsize{Cols: cols, Rows: rows})
}

// ptyHangUpGrace bounds how long close waits for the shell to exit after
// SIGHUP before killing its process group.
const ptyHangUpGrace = 500 * time.Millisecond

// hangUp sends SIGHUP to the PTY shell, as closing a terminal does, and waits
// up to ptyHangUpGrace for it to exit. Interactive bash passes SIGHUP on to its
// jobs, which job control puts in their own process groups; killing the
// shell's group alone leaves them running and holding the terminal open.
func (s *ptySession) hangUp(pid int) {
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		return
	}
	deadline := time.Now().Add(ptyHangUpGrace)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		exited := s.pid != pid
		s.mu.Unlock()
		if exited {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// close terminates the session and releases all resources.
// Safe to call multiple times.
func (s *ptySession) close() {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return
	}
	s.closing = true
	// Keep s.viewer until recordExitLocked publishes the exit code, even if close returns first.
	pid := s.pid
	ptmx := s.ptmx
	stdin := s.stdin
	isPTY := s.isPTY
	prevCleanup := s.cleanupDone
	resPID, resIsPTY, reapCh, reapDone := s.popResidualLocked()
	s.mu.Unlock()

	// Detach any active WS output pipe first so blocked broadcast goroutines
	// unblock immediately instead of stalling for ptyDrainTimeout.
	s.outMu.Lock()
	stdoutW := s.stdoutW
	stderrW := s.stderrW
	s.stdoutW = nil
	s.stderrW = nil
	s.outMu.Unlock()
	if stdoutW != nil {
		_ = stdoutW.Close()
	}
	if stderrW != nil {
		_ = stderrW.Close()
	}

	if prevCleanup != nil {
		<-prevCleanup
	}

	if pid != 0 {
		if isPTY {
			s.hangUp(pid)
		}
		killResidualPTYJobs(pid, isPTY)
	}
	if ptmx != nil {
		_ = ptmx.Close()
	} else if stdin != nil {
		_ = stdin.Close()
	}

	// Mark closeDone and pop any reap barrier registered while hangUp/kill ran.
	s.mu.Lock()
	s.closeDone = true
	if resPID == 0 && reapCh == nil {
		resPID, resIsPTY, reapCh, reapDone = s.popResidualLocked()
	}
	s.mu.Unlock()

	if resPID != 0 || reapCh != nil {
		cleanupResidualPTY(resPID, resIsPTY, reapCh, reapDone)
	}
}

// CreatePTYSession creates a new PTY session and stores it in the map.
func (c *Controller) CreatePTYSession(id, cwd, command string) (PTYSession, error) {
	resolvedCwd, err := pathutil.ExpandPath(cwd)
	if err != nil {
		return nil, fmt.Errorf("%w %q: %w", ErrInvalidContextCwd, cwd, err)
	}
	if resolvedCwd != "" {
		err := os.MkdirAll(resolvedCwd, os.ModePerm)
		if err != nil {
			return nil, fmt.Errorf("%w %q: %w", ErrInvalidContextCwd, cwd, err)
		}
	}
	s := newPTYSession(id, resolvedCwd, command)
	c.ptySessionMap.Store(id, s)
	log.Info("pty: created session %s", id)
	return s, nil
}

// getPTYSession looks up a PTY session by ID. Returns nil if not found.
// For internal use only; outside callers should use GetPTYSession.
func (c *Controller) getPTYSession(id string) *ptySession {
	if v, ok := c.ptySessionMap.Load(id); ok {
		if s, ok := v.(*ptySession); ok {
			return s
		}
	}
	return nil
}

// GetPTYSession looks up a PTY session by ID. Returns nil if not found.
func (c *Controller) GetPTYSession(id string) PTYSession {
	s := c.getPTYSession(id)
	if s == nil {
		return nil
	}
	return s
}

// DeletePTYSession terminates and removes a PTY session.
// Returns ErrContextNotFound if the session does not exist.
func (c *Controller) DeletePTYSession(id string) error {
	s := c.getPTYSession(id)
	if s == nil {
		return ErrContextNotFound
	}
	s.close()
	c.ptySessionMap.Delete(id)
	log.Info("pty: deleted session %s", id)
	return nil
}

func (c *Controller) GetPTYSessionStatus(id string) (running bool, outputOffset int64, err error) {
	s := c.getPTYSession(id)
	if s == nil {
		return false, 0, ErrContextNotFound
	}
	return s.IsRunning(), s.replay.Total(), nil
}
