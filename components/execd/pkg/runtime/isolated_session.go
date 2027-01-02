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

//go:build !windows

package runtime

import (
	"bytes"
	"context"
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
	"unicode/utf8"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/sessionresource"
)

// IsolatedOverlayOptions describes one overlay mount requested for a
// session. Mode defaults to overlay; Persist (overlay mode only) defaults
// to true.
type IsolatedOverlayOptions struct {
	Path    string
	Mode    string // "" (default overlay) | "rw" | "overlay" | "ro"
	Persist *bool  // overlay mode only; nil defaults to true
}

// IsolatedSessionOptions bundles the parameters for creating an isolated session.
type IsolatedSessionOptions struct {
	Profile string
	// Legacy single-workspace sugar, merged into Overlays by
	// normalizeIsolatedOptions.
	WorkspacePath      string
	WorkspaceMode      string
	Overlays           []IsolatedOverlayOptions
	ExtraWritable      []string
	Binds              []isolation.BindMount
	ShareNet           *bool
	EnvPassthroughMode string
	EnvPassthroughKeys []string
	Uid                *uint32
	Gid                *uint32
	UidMode            string // "setpriv" (default) or "userns"
	IdleTimeoutSeconds int
}

// sessionOverlay is one resolved overlay mount of a live session. For
// overlay-mode mounts persist reports whether a host upper directory was
// requested; upperDir/workDir are otherwise empty.
type sessionOverlay struct {
	path     string
	mode     isolation.WorkspaceMode
	persist  bool
	upperDir string
	workDir  string
}

// resolveSessionOverlays merges the legacy workspace fields into Overlays
// and applies the same defaults as normalizeIsolatedOptions.
func resolveSessionOverlays(opts *IsolatedSessionOptions) []sessionOverlay {
	raw := make([]IsolatedOverlayOptions, 0, len(opts.Overlays)+1)
	if opts.WorkspacePath != "" {
		raw = append(raw, IsolatedOverlayOptions{Path: opts.WorkspacePath, Mode: opts.WorkspaceMode})
	}
	raw = append(raw, opts.Overlays...)

	overlays := make([]sessionOverlay, 0, len(raw))
	for _, ov := range raw {
		mode := isolation.WorkspaceOverlay
		switch isolation.WorkspaceMode(ov.Mode) {
		case isolation.WorkspaceRW:
			mode = isolation.WorkspaceRW
		case isolation.WorkspaceRO:
			mode = isolation.WorkspaceRO
		}
		persist := mode == isolation.WorkspaceOverlay && (ov.Persist == nil || *ov.Persist)
		overlays = append(overlays, sessionOverlay{path: ov.Path, mode: mode, persist: persist})
	}
	return overlays
}

type sessionNamespacePins interface {
	Directory() string
	NetPath() string
	UserPath() string
	Identity() sessionresource.NamespaceIdentity
	Close() error
}

type sessionNamespacePinner func(
	context.Context,
	isolation.WorkloadIdentity,
) (sessionNamespacePins, error)

// isolatedSession holds a long-running shell process inside a bwrap namespace.
type isolatedSession struct {
	id                   string
	mu                   sync.RWMutex
	runMu                sync.Mutex // serializes concurrent Run calls
	operationMu          sync.Mutex // protects filesystem-operation admission
	activeOperations     int
	operationsDrained    chan struct{} // closed when activeOperations reaches zero
	opts                 *IsolatedSessionOptions
	cmd                  *exec.Cmd
	stdin                io.WriteCloser
	stdout               io.ReadCloser
	startupOutput        []byte        // tail of what was printed before the shell was ready; explains a failed startup
	processWaited        chan struct{} // closed immediately after cmd.Wait returns
	processSignalMu      sync.Mutex    // serializes process-group signals with the pre-reap barrier
	processExited        bool          // set before Linux can reap and reuse the numeric PID/PGID
	stopping             atomic.Bool   // once true, the session never admits another Run
	lifecycleInvalid     atomic.Bool   // trusted lifecycle accounting was lost unexpectedly
	doneCh               chan struct{} // closed after process wait and lifecycle drain
	lifecycleMonitorDone chan struct{} // closed after drain-failure monitor exits
	upperID              string        // key in UpperManager, used for Release/Remove
	// tmpDir is the host dir backing the namespace /tmp bind (strict
	// profile); empty when /tmp is not hosted. Served by the files view.
	// Immutable after allocation.
	tmpDir    string
	overlays  []sessionOverlay
	account   *isolation.PreparedAccount
	createdAt time.Time
	lastRunAt time.Time
	isolator  isolation.Isolator
	lifecycle isolation.WorkloadLifecycle
	identity  isolation.WorkloadIdentity
	// activeBackgroundRuns: in-flight detached runs. While non-zero, idle GC
	// must not collect the session (background processes die with the bwrap
	// process group).
	activeBackgroundRuns atomic.Int64
	namespacePinner      sessionNamespacePinner
	namespacePins        sessionNamespacePins
}

const isolatedSessionStartupTimeout = 10 * time.Second

// interruptTrapScript makes the SIGINT that cancels a run end the run's whole
// script, not only the running command, without ending the session shell.
//
// break leaves the loop RunInIsolatedSession puts around the code, but in bash 4.4
// and later it does not reach past a function. There the trap makes bash return
// from the function instead: with extdebug set, a DEBUG trap that fails keeps the
// next command from running, and status 2, which [ 1 -eq x ] gives, also returns.
// Skipping the rest without returning is not enough: a later loop head or
// redirection may expand a variable that a skipped command sets, which ends the
// shell under set -u.
//
// Outside functions the DEBUG trap breaks. At the end marker it removes itself
// and restores -E and -T, which extdebug turns on and off. A repeated SIGINT must
// not take the changed options for the original ones, so the first one replaces
// the INT trap. It also removes a RETURN trap that functions inherit, because the
// commands of that trap would return again without end. busybox ash sets FUNCNAME
// too, but it has no RETURN trap, so it goes on to the final break, which is
// enough there.
//
// A break that no loop takes up stops the shell from running anything else, so
// loop heads are special. `for x in` takes it up only after its body, so the
// trap lets the head pass. `for ((` may end without taking it up, so the trap
// does not break there; bash shows its parts like any other (( )) command.
//
// The script is one line so that the line numbers in shell errors stay as they
// are, and the outer redirection keeps it out of the output of set -x.
const interruptTrapScript = `{ trap '[ "${FUNCNAME-}" ] && ` +
	`trap "break 999 2>/dev/null" INT && trap - RETURN 2>/dev/null && ` +
	`trap "case \${FUNCNAME:+fn:}\$BASH_COMMAND in ` +
	`*` + isolatedRunEndMarkerPrefix + `*) trap - DEBUG; shopt -u extdebug; ` +
	`case x$- in *E*) set -E ;; esac; case x$- in *T*) set -T ;; esac ;; ` +
	`fn:*) [ 1 -eq x ] 2>/dev/null ;; ` +
	`for\ *) break 999 ;; ` +
	`\(\(*) ! : ;; ` +
	`*) ! break 999 2>/dev/null ;; ` +
	`esac" DEBUG && shopt -s extdebug || break 999 2>/dev/null' INT; } 2>/dev/null` + "\n"

// shellReadyMarker is what a new session shell prints once its interrupt trap
// is set.
const shellReadyMarker = "__EXECD_ISOLATED_SHELL_READY__"

const (
	// Startup evidence bounds: bwrap's stderr is merged into the session
	// stdout pipe and its exit code lands in the JSON status stream, but both
	// are otherwise lost when a failed startup tears the session down. The
	// limits keep failed-create handling fast and the reported evidence small.
	startupStderrTailBytes      = 2 * 1024
	startupStderrReadTimeout    = 250 * time.Millisecond
	startupEvidenceDrainTimeout = time.Second
)

var (
	isolatedSessionStopTimeout = 5 * time.Second
	signalSessionProcessGroup  = func(pid int, signal syscall.Signal) error {
		return syscall.Kill(-pid, signal)
	}
)

func newIsolatedSession(
	id string,
	opts *IsolatedSessionOptions,
	iso isolation.Isolator,
	namespacePinner sessionNamespacePinner,
) *isolatedSession {
	return &isolatedSession{
		id:              id,
		opts:            opts,
		overlays:        resolveSessionOverlays(opts),
		isolator:        iso,
		namespacePinner: namespacePinner,
		processWaited:   make(chan struct{}),
		doneCh:          make(chan struct{}),
		createdAt:       time.Now(),
		lastRunAt:       time.Now(),
	}
}

// wrapOptions converts the session's resolved configuration into isolation.WrapOptions.
func (s *isolatedSession) wrapOptions() (isolation.WrapOptions, error) {
	wrapOpts := isolation.WrapOptions{
		ExtraWritable: s.opts.ExtraWritable,
		Binds:         s.opts.Binds,
		// Empty when /tmp is not hosted; bwrap falls back to the profile
		// segment.
		TmpDir:   s.tmpDir,
		ShareNet: true,
	}

	switch s.opts.Profile {
	case string(isolation.ProfileBalanced):
		wrapOpts.Profile = isolation.ProfileBalanced
	case string(isolation.ProfileStrict), "":
		wrapOpts.Profile = isolation.ProfileStrict
	default:
		return isolation.WrapOptions{}, fmt.Errorf("unknown isolation profile %q", s.opts.Profile)
	}

	// One mount segment per resolved overlay.
	wrapOpts.Overlays = make([]isolation.OverlaySpec, 0, len(s.overlays))
	for _, ov := range s.overlays {
		wrapOpts.Overlays = append(wrapOpts.Overlays, isolation.OverlaySpec{
			Path:     ov.path,
			Mode:     ov.mode,
			UpperDir: ov.upperDir,
			WorkDir:  ov.workDir,
		})
	}

	if s.opts.ShareNet != nil {
		wrapOpts.ShareNet = *s.opts.ShareNet
	}
	if s.opts.EnvPassthroughMode != "" {
		wrapOpts.EnvPassthrough.Mode = isolation.EnvMode(s.opts.EnvPassthroughMode)
		wrapOpts.EnvPassthrough.Keys = s.opts.EnvPassthroughKeys
	} else {
		wrapOpts.EnvPassthrough.Mode = isolation.EnvModeDeny
	}
	wrapOpts.Uid = s.opts.Uid
	wrapOpts.Gid = s.opts.Gid
	if s.opts.UidMode != "" {
		wrapOpts.UidMode = isolation.UidMode(s.opts.UidMode)
	}
	return wrapOpts, nil
}

// start launches bwrap and the preferred shell inside a namespace.
func (s *isolatedSession) start() error {
	shell, args := shellCommand()
	cmd := exec.Command(shell, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	s.cmd = cmd

	wrapOpts, err := s.wrapOptions()
	if err != nil {
		return err
	}
	account := &isolation.PreparedAccount{}
	wrapOpts.Account = account
	s.account = account

	lifecycleIsolator, ok := s.isolator.(isolation.LifecycleIsolator)
	if !ok {
		return ErrSessionLifecycleUnavailable
	}
	lifecycle, err := lifecycleIsolator.WrapWithLifecycle(cmd, wrapOpts)
	if err != nil {
		closeCommandExtraFiles(cmd)
		if lifecycle != nil {
			s.lifecycle = lifecycle
			return s.failStartup(err)
		}
		return err
	}
	if lifecycle == nil {
		closeCommandExtraFiles(cmd)
		return ErrSessionLifecycleUnavailable
	}
	s.lifecycle = lifecycle

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		closeCommandExtraFiles(cmd)
		return s.failStartup(err)
	}
	s.stdin = stdinW
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		closeCommandExtraFiles(cmd)
		return s.failStartup(err)
	}
	s.stdout = stdoutR
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stdoutW

	mp, err := launchManaged(
		cmd,
		withPreReap(func() { s.markProcessExitedBeforeReap(nil) }),
		// bwrap needs unshare/mount + capabilities to build the namespace;
		// its workload is already reduced inside by bwrap's own seccomp and
		// the session gate.
		withoutHardening(),
	)
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		closeCommandExtraFiles(cmd)
		return s.failStartup(fmt.Errorf("start %s: %w", shell, err))
	}

	// Close the child-side ends in the parent — the child has its own copies.
	_ = stdinR.Close()
	_ = stdoutW.Close()
	closeCommandExtraFiles(cmd)

	go func() {
		_ = waitManagedWithBarrier(mp, s.markProcessExitedBeforeReap)
		// Publish process reaping before waiting for lifecycle accounting.
		// Once Wait returns, the numeric PID/PGID may be reused and must never
		// be signalled again.
		close(s.processWaited)
		// A session is not fully reaped until bubblewrap's status stream has
		// also reached a validated terminal state.
		<-lifecycle.DrainDone()
		close(s.doneCh)
	}()
	s.lifecycleMonitorDone = make(chan struct{})
	go func() {
		defer close(s.lifecycleMonitorDone)
		<-lifecycle.DrainDone()
		if lifecycle.DrainError() != nil &&
			!s.stopping.Load() &&
			cmd.Process != nil {
			// Losing trusted lifecycle accounting invalidates the workload
			// identity. Publish the terminal state before attempting the kill
			// so no later Run can enter even if signalling fails.
			s.lifecycleInvalid.Store(true)
			if err := s.signalProcessGroupIfRunning(syscall.SIGKILL); err != nil &&
				!errors.Is(err, syscall.ESRCH) {
				log.Error(
					"kill isolated session after lifecycle failure: %v",
					err,
				)
			}
		}
	}()

	startupCtx, cancelStartup := context.WithTimeout(
		context.Background(),
		isolatedSessionStartupTimeout,
	)
	prepareErr := s.prepareStartupIdentity(
		startupCtx,
		lifecycle,
		wrapOpts,
	)
	cancelStartup()
	if prepareErr != nil {
		return s.failStartup(prepareErr)
	}

	if err := lifecycle.MarkReady(); err != nil {
		return s.failStartup(fmt.Errorf("release isolated workload gate: %w", err))
	}
	if err := s.startupTerminalError(lifecycle); err != nil {
		return s.failStartup(err)
	}

	if err := s.waitForShell(stdoutR, lifecycle); err != nil {
		if terminalErr := s.startupTerminalError(lifecycle); terminalErr != nil {
			err = terminalErr
		}
		return s.failStartup(err)
	}
	// The lifecycle can fail while the shell starts. Recheck it before
	// publishing the session, so that failure cannot become a successful Create.
	if err := s.startupTerminalError(lifecycle); err != nil {
		return s.failStartup(err)
	}

	return nil
}

// errBwrapExitedEarly is a session whose process ended before its shell was ready.
var errBwrapExitedEarly = errors.New("bwrap process exited immediately after start")

// waitForShell installs the interrupt trap in the new shell and waits until the
// shell confirms it, so that cancelling the first run cannot kill the shell. It
// fails as soon as the output, the process or the lifecycle ends.
func (s *isolatedSession) waitForShell(stdout *os.File, lifecycle isolation.WorkloadLifecycle) error {
	if _, err := io.WriteString(s.stdin, interruptTrapScript+"echo "+shellReadyMarker+"\n"); err != nil {
		if !errors.Is(err, syscall.EPIPE) {
			return fmt.Errorf("write to isolated session shell: %w", err)
		}
		// Nothing read the script: the shell's end of the pipe is closed, so the
		// session has ended. Report that rather than the write, since the exit
		// may not be observed yet for start to name it instead.
		return errBwrapExitedEarly
	}
	if err := stdout.SetReadDeadline(time.Now().Add(isolatedSessionStartupTimeout)); err != nil {
		return fmt.Errorf("set isolated session startup deadline: %w", err)
	}
	defer func() { _ = stdout.SetReadDeadline(time.Time{}) }()

	// Another process may still hold stdout open after the session ends, so
	// end the read then instead of waiting for EOF.
	scanDone := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-s.processWaited:
		case <-lifecycle.DrainDone():
		case <-scanDone:
			return
		}
		_ = stdout.SetReadDeadline(time.Now())
	}()

	ready := false
	err := scanOutputLines(stdout, func(line string, complete bool) bool {
		s.startupOutput = appendOutputTail(s.startupOutput, line)
		if !complete {
			return true
		}
		// Look in the collected output, since a long line can split the marker.
		if bytes.HasSuffix(s.startupOutput, []byte(shellReadyMarker)) {
			ready = true
			return false
		}
		s.startupOutput = appendOutputTail(s.startupOutput, "\n")
		return true
	})
	close(scanDone)
	<-watchDone
	if err != nil {
		return fmt.Errorf("wait for isolated session shell: %w", err)
	}
	if !ready {
		return errBwrapExitedEarly
	}
	if output := bytes.TrimSuffix(s.startupOutput, []byte(shellReadyMarker)); len(output) > 0 {
		log.Warn("isolated session %s: output during startup: %s", s.id, output)
	}
	s.startupOutput = nil
	return nil
}

func (s *isolatedSession) prepareStartupIdentity(
	ctx context.Context,
	lifecycle isolation.WorkloadLifecycle,
	wrapOpts isolation.WrapOptions,
) error {
	identity, err := lifecycle.WaitForIdentity(ctx)
	if err != nil {
		return fmt.Errorf("wait for isolated workload identity: %w", err)
	}
	s.identity = identity

	if !s.requiresNamespacePins(wrapOpts) {
		return nil
	}
	if s.namespacePinner == nil {
		return ErrSessionNamespaceUnavailable
	}

	pins, err := s.namespacePinner(ctx, identity)
	if pins != nil {
		// A pinner can return ownership with an error when its rollback was
		// incomplete. Retain it so failStartup and later GC retries can finish
		// cleanup after the workload has stopped.
		s.namespacePins = pins
	}
	if err != nil {
		return errors.Join(
			ErrSessionNamespaceUnavailable,
			fmt.Errorf("pin isolated session namespaces: %w", err),
		)
	}
	if pins == nil {
		return ErrSessionNamespaceUnavailable
	}
	return nil
}

func (s *isolatedSession) requiresNamespacePins(
	wrapOpts isolation.WrapOptions,
) bool {
	return !wrapOpts.ShareNet
}

func (s *isolatedSession) startupTerminalError(
	lifecycle isolation.WorkloadLifecycle,
) error {
	select {
	case <-s.processWaited:
		return errBwrapExitedEarly
	default:
	}
	return lifecycleStartupError(lifecycle)
}

func lifecycleStartupError(lifecycle isolation.WorkloadLifecycle) error {
	select {
	case <-lifecycle.DrainDone():
		return lifecycleStartupErrorAfterDrain(lifecycle)
	default:
		return nil
	}
}

func lifecycleStartupErrorAfterDrain(lifecycle isolation.WorkloadLifecycle) error {
	if err := lifecycle.DrainError(); err != nil {
		return fmt.Errorf("isolated session lifecycle failed during startup: %w", err)
	}
	return fmt.Errorf("isolated session lifecycle ended during startup")
}

// stop kills the bwrap process group and waits for process reaping.
func (s *isolatedSession) stop() error {
	s.stopping.Store(true)

	hasProcess := s.cmd != nil && s.cmd.Process != nil
	if s.lifecycle != nil {
		// Deny an unreleased startup gate and mark the status stream as an
		// intentional teardown before killing the process. The Linux pre-reap
		// barrier below still prevents signalling a reused process group if the
		// gate exits between Abort and the signal.
		s.lifecycle.Abort()
	}
	processDone, processGroupKillErr := s.stopProcess(hasProcess)
	if hasProcess {
		if !processDone {
			// lifecycle.Close may wait for its status-drain goroutine. Do not
			// turn an unreapable workload into an unbounded session teardown.
			return errors.Join(
				processGroupKillErr,
				ErrSessionTeardownTimeout,
			)
		}
	} else if s.lifecycle != nil &&
		!waitForSessionDrain(s.lifecycle.DrainDone(), isolatedSessionStopTimeout) {
		return ErrSessionTeardownTimeout
	}
	if processDone && processGroupKillErr != nil {
		// A group signal can race a naturally exiting or already-zombie
		// leader and return EPERM on some kernels. Once both cmd.Wait and the
		// trusted lifecycle drain are complete, teardown is confirmed and the
		// transient signal error must not turn a successful delete into 500.
		log.Warn("isolated session: %v; process and lifecycle fully reaped", processGroupKillErr)
	}
	namespaceErr := s.closeNamespacePins()
	lifecycleErr := s.closeLifecycle()
	return errors.Join(namespaceErr, lifecycleErr)
}

func (s *isolatedSession) stopProcess(hasProcess bool) (bool, error) {
	processDone := false
	if hasProcess {
		select {
		case <-s.doneCh:
			processDone = true
		default:
		}
	}

	var processGroupKillErr error
	if hasProcess && !processDone {
		// Signal while the session pipes and lifecycle gate are still open.
		// Closing stdin first lets an interactive shell exit and be reaped just
		// before a group signal, creating a stale-PID window.
		if err := s.signalProcessGroupIfRunning(syscall.SIGKILL); err != nil &&
			!errors.Is(err, syscall.ESRCH) {
			processGroupKillErr = fmt.Errorf(
				"kill isolated session process group: %w",
				err,
			)
		}
	}

	s.closeProcessPipes()
	if hasProcess && !processDone {
		processDone = waitForSessionDrain(s.doneCh, isolatedSessionStopTimeout)
	}
	return processDone, processGroupKillErr
}

func (s *isolatedSession) closeProcessPipes() {
	if s.stdin != nil {
		_ = s.stdin.Close()
		s.stdin = nil
	}
	if s.stdout != nil {
		_ = s.stdout.Close()
		s.stdout = nil
	}
}

func waitForSessionDrain(done <-chan struct{}, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	select {
	case <-done:
		if !timer.Stop() {
			<-timer.C
		}
		return true
	case <-timer.C:
		return false
	}
}

func (s *isolatedSession) closeLifecycle() error {
	if s.lifecycleMonitorDone != nil {
		// DrainDone is closed before doneCh, so the monitor is guaranteed to
		// make progress here. Waiting gives teardown ownership of the monitor
		// and prevents it from outliving the session or test hooks it uses.
		<-s.lifecycleMonitorDone
	}

	var cleanupErr error
	if s.lifecycle != nil {
		if err := s.lifecycle.Close(); err != nil {
			cleanupErr = errors.Join(
				cleanupErr,
				fmt.Errorf("close isolated session lifecycle: %w", err),
			)
		}
		// Close owns and releases every lifecycle descriptor even when it
		// reports a terminal status-stream error. Retaining the pointer would
		// only make later retries return the same immutable drain error.
		s.lifecycle = nil
	}
	return cleanupErr
}

func (s *isolatedSession) closeNamespacePins() error {
	if s.namespacePins == nil {
		return nil
	}
	if err := s.namespacePins.Close(); err != nil {
		return errors.Join(
			ErrSessionNamespaceCleanup,
			fmt.Errorf("close isolated session namespace pins: %w", err),
		)
	}
	s.namespacePins = nil
	return nil
}

// markProcessExitedBeforeReap publishes the Linux WNOWAIT exit barrier before
// cmd.Wait can reap and release the numeric PID/PGID. If the kernel barrier
// itself fails, disable numeric group signals rather than risk targeting a
// reused identity; the bounded teardown path will force sandbox-level cleanup.
func (s *isolatedSession) markProcessExitedBeforeReap(barrierErr error) {
	s.processSignalMu.Lock()
	defer s.processSignalMu.Unlock()

	if barrierErr != nil {
		log.Error("isolated session: exit barrier failed: %v", barrierErr)
	}
	s.processExited = true
}

// signalProcessGroupIfRunning signals bubblewrap's process group. Killing it
// ends the whole session: bubblewrap's init is in that group, and the kernel
// kills the rest of the PID namespace when that init exits.
func (s *isolatedSession) signalProcessGroupIfRunning(signal syscall.Signal) error {
	if s.cmd == nil || s.cmd.Process == nil {
		return nil
	}
	return s.signalGroupIfRunning(s.cmd.Process.Pid, signal)
}

// interruptWorkloadIfRunning sends SIGINT to the workload's process group,
// which the session gate makes the workload lead before it announces itself.
// That group holds the shell and the commands it starts but not bubblewrap,
// which would exit on SIGINT and end the session; the shell's INT trap keeps
// the shell alive. The pre-reap barrier does not pin this PGID: bubblewrap's
// init reaps the workload and then exits, so the PGID can be released shortly
// before bubblewrap itself is reaped.
func (s *isolatedSession) interruptWorkloadIfRunning() error {
	if s.cmd == nil || s.cmd.Process == nil {
		return nil
	}
	if s.identity.PID <= 0 {
		// kill(0) would signal execd's own process group.
		return errors.New("isolated session has no workload identity")
	}
	return s.signalGroupIfRunning(s.identity.PID, syscall.SIGINT)
}

// signalGroupIfRunning serializes the signal syscall with the Linux pre-reap
// exit barrier. bubblewrap remains an unreaped child while this mutex is held,
// so its numeric PID/PGID cannot be reused for another session.
func (s *isolatedSession) signalGroupIfRunning(pgid int, signal syscall.Signal) error {
	s.processSignalMu.Lock()
	defer s.processSignalMu.Unlock()
	if s.processExited {
		return nil
	}
	select {
	case <-s.processWaited:
		s.processExited = true
		return nil
	default:
	}
	return signalSessionProcessGroup(pgid, signal)
}

// dead returns true once the session can no longer admit work. Process exit,
// lifecycle trust loss, and an in-progress teardown are all terminal states.
func (s *isolatedSession) dead() bool {
	if s.stopping.Load() || s.lifecycleInvalid.Load() {
		return true
	}
	if s.processWaited != nil {
		select {
		case <-s.processWaited:
			return true
		default:
		}
	}
	// Keep synthetic and pre-lifecycle tests compatible; production sessions
	// always have processWaited.
	if s.doneCh != nil {
		select {
		case <-s.doneCh:
			return true
		default:
		}
	}
	return false
}

// beginOperation admits one filesystem operation while the session is active.
// Delete sets stopping before waiting for admitted operations, so no new
// operation can appear after the drain snapshot.
func (s *isolatedSession) beginOperation() error {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()

	if s.dead() {
		return ErrSessionNotActive
	}
	if s.activeOperations == 0 {
		s.operationsDrained = make(chan struct{})
	}
	s.activeOperations++
	return nil
}

func (s *isolatedSession) endOperation() {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()

	if s.activeOperations == 0 {
		return
	}
	s.activeOperations--
	if s.activeOperations == 0 {
		close(s.operationsDrained)
	}
}

func (s *isolatedSession) waitForOperations(timeout time.Duration) error {
	s.operationMu.Lock()
	if s.activeOperations == 0 {
		s.operationMu.Unlock()
		return nil
	}
	drained := s.operationsDrained
	s.operationMu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-drained:
		return nil
	case <-timer.C:
		return fmt.Errorf(
			"%w: filesystem operations did not drain",
			ErrSessionTeardownTimeout,
		)
	}
}

func (s *isolatedSession) failStartup(startErr error) error {
	startErr = s.attachStartupEvidence(startErr)
	log.Error("isolated session startup failed: %v", startErr)
	if cleanupErr := s.stop(); cleanupErr != nil {
		return errors.Join(startErr, fmt.Errorf("clean up failed session startup: %w", cleanupErr))
	}
	return startErr
}

// attachStartupEvidence augments a startup failure with bubblewrap's exit
// code and the stderr tail buffered in the session output pipe. bwrap writes
// its setup failures (loopback setup, mount and overlay errors, execvp
// failures) to stderr, which start() merges into the session stdout pipe;
// without this, teardown closes the pipe and aborts the status drain before
// anyone reads them, leaving workload-gate EOFs without root-cause evidence.
func (s *isolatedSession) attachStartupEvidence(startErr error) error {
	if s.cmd == nil || s.cmd.Process == nil {
		return startErr
	}
	var evidence []error
	if code, ok := s.workloadExitCode(); ok {
		evidence = append(evidence, fmt.Errorf("bwrap exit code %d", code))
	}
	if tail := s.readStartupStderrTail(); tail != "" {
		evidence = append(evidence, fmt.Errorf("session output tail (bwrap stderr merged): %s", tail))
	}
	if len(evidence) == 0 {
		return startErr
	}
	return errors.Join(append([]error{startErr}, evidence...)...)
}

// workloadExitCode waits briefly for bubblewrap's JSON status stream to
// finish and returns its reported exit code. Setup-stage deaths end the
// stream without an exit-code document, in which case ok is false; the stderr
// tail is the surviving evidence for those.
func (s *isolatedSession) workloadExitCode() (int, bool) {
	if s.lifecycle == nil {
		return 0, false
	}
	timer := time.NewTimer(startupEvidenceDrainTimeout)
	defer timer.Stop()
	select {
	case <-s.lifecycle.DrainDone():
	case <-timer.C:
		return 0, false
	}
	return s.lifecycle.ExitCode()
}

// readStartupStderrTail returns the buffered session output tail (bwrap's
// stderr is merged into it), bounded by a short read deadline so a still-
// writing child cannot stall startup failure handling.
func (s *isolatedSession) readStartupStderrTail() string {
	file, ok := s.stdout.(*os.File)
	if !ok {
		return ""
	}
	// Never leave a still-open session pipe with an expired deadline.
	defer func() { _ = file.SetReadDeadline(time.Time{}) }()
	if err := file.SetReadDeadline(time.Now().Add(startupStderrReadTimeout)); err != nil {
		return ""
	}
	collected := s.startupOutput
	buf := make([]byte, 512)
	for {
		n, err := file.Read(buf)
		collected = appendOutputTail(collected, string(buf[:n]))
		if err != nil {
			break
		}
	}
	return strings.TrimSpace(string(collected))
}

// appendOutputTail appends output to tail and keeps only the last
// startupStderrTailBytes, so early output cannot evict the root-cause lines at
// the end of the stream.
func appendOutputTail(tail []byte, output string) []byte {
	tail = append(tail, output...)
	excess := len(tail) - startupStderrTailBytes
	if excess <= 0 {
		return tail
	}
	// Cut at a rune boundary so truncation cannot split a multi-byte character.
	for excess < len(tail) && !utf8.RuneStart(tail[excess]) {
		excess++
	}
	return tail[excess:]
}

func closeCommandExtraFiles(cmd *exec.Cmd) {
	for _, file := range cmd.ExtraFiles {
		if file != nil {
			_ = file.Close()
		}
	}
	cmd.ExtraFiles = nil
}
