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

	"github.com/google/uuid"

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

// start launches bwrap and the preferred shell inside a namespace.
func (s *isolatedSession) start() error {
	shell, args := shellCommand()
	cmd := exec.Command(shell, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	s.cmd = cmd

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
		return fmt.Errorf("unknown isolation profile %q", s.opts.Profile)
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

	releaseMountSetup := sessionresource.HoldPinsForMountSetup()
	defer releaseMountSetup()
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
		releaseMountSetup,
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

	// Detect a workload that cannot run (missing shell inside the namespace,
	// setpriv failure, lifecycle trust loss, etc.) here instead of returning a
	// terminal session to the caller.
	if err := s.probeShell(); err != nil {
		return s.failStartup(errors.Join(err, s.startupTerminalError(lifecycle)))
	}
	// DrainDone can close while the probe runs. Recheck it before publishing
	// the session so a lifecycle failure cannot become a successful Create.
	if err := s.startupTerminalError(lifecycle); err != nil {
		return s.failStartup(err)
	}

	return nil
}

// probeShell proves the released workload reached a shell that executes
// commands. A workload that failed to exec or died during startup closes the
// session output before answering the probe; bwrap's stderr, merged into that
// output, is returned as evidence.
func (s *isolatedSession) probeShell() error {
	return s.probeShellWithTimeout(isolatedSessionStartupTimeout)
}

func (s *isolatedSession) probeShellWithTimeout(timeout time.Duration) error {
	probePrefix := isolatedRunEndMarkerPrefix + "_PROBE_"
	probeSuffix := uuid.New().String()
	expected := probePrefix + probeSuffix

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// scanOutputLines only returns once stdout closes or the expected line
	// arrives, so a shell that never answers must be killed to end the probe.
	killDone := make(chan struct{})
	stopKill := context.AfterFunc(ctx, func() {
		defer close(killDone)
		_ = s.signalProcessGroupIfRunning(syscall.SIGKILL)
	})

	written := make(chan error, 1)
	go func() {
		// Split the token across two arguments so echoing or reporting the
		// command text cannot match the exact line produced by executing it.
		_, err := io.WriteString(s.stdin, "printf '%s%s\\n' "+probePrefix+" "+probeSuffix+"\n")
		if err != nil {
			cancel()
		}
		written <- err
	}()

	var output []byte
	matched := false
	inLongLine := false
	scanErr := scanOutputLines(s.stdout, func(text string, complete bool) bool {
		if !inLongLine && complete && text == expected {
			matched = true
			return false
		}
		output = appendBoundedTail(output, []byte(text), startupStderrTailBytes)
		if complete {
			output = appendBoundedTail(output, []byte{'\n'}, startupStderrTailBytes)
		}
		inLongLine = !complete
		return true
	})

	// Stop the timeout killer before cancelling ctx. If the callback has
	// already started, wait for it to finish and reject startup even if a
	// late probe reply raced with the deadline.
	killTriggered := !stopKill()
	if killTriggered {
		<-killDone
	}
	writeErr := <-written

	if matched && scanErr == nil && writeErr == nil && !killTriggered {
		return nil
	}

	var probeErr error
	switch {
	case killTriggered:
		probeErr = errors.Join(ctx.Err(), scanErr, writeErr)
	case scanErr != nil || writeErr != nil:
		probeErr = errors.Join(scanErr, writeErr)
	default:
		probeErr = errors.New("session process exited without answering shell probe")
	}
	err := fmt.Errorf("isolated session shell did not start: %w", probeErr)
	if tail := strings.TrimSpace(string(output)); tail != "" {
		err = fmt.Errorf("%w: session output (bwrap stderr merged): %s", err, tail)
	}
	return err
}

func (s *isolatedSession) prepareStartupIdentity(
	ctx context.Context,
	lifecycle isolation.WorkloadLifecycle,
	wrapOpts isolation.WrapOptions,
	releaseMountSetup func(),
) error {
	// The native gate announces its identity only after bwrap has finished
	// mounting, so other sessions may remove pins again from here on.
	identity, err := lifecycle.WaitForIdentity(ctx)
	releaseMountSetup()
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
		return fmt.Errorf("bwrap process exited immediately after start")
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
	var collected []byte
	buf := make([]byte, 512)
	for {
		n, err := file.Read(buf)
		collected = appendBoundedTail(collected, buf[:n], startupStderrTailBytes)
		if err != nil {
			break
		}
	}
	return strings.TrimSpace(string(collected))
}

// appendBoundedTail appends chunk to dst and retains at most the last limit
// bytes, advancing the head cut to a UTF-8 rune boundary so truncation never
// splits a multi-byte character.
func appendBoundedTail(dst, chunk []byte, limit int) []byte {
	if limit <= 0 {
		return dst[:0]
	}
	if len(chunk) >= limit {
		start := len(chunk) - limit
		for start < len(chunk) && !utf8.RuneStart(chunk[start]) {
			start++
		}
		return append(dst[:0], chunk[start:]...)
	}
	dst = append(dst, chunk...)
	if excess := len(dst) - limit; excess > 0 {
		for excess < len(dst) && !utf8.RuneStart(dst[excess]) {
			excess++
		}
		dst = dst[excess:]
	}
	return dst
}

func closeCommandExtraFiles(cmd *exec.Cmd) {
	for _, file := range cmd.ExtraFiles {
		if file != nil {
			_ = file.Close()
		}
	}
	cmd.ExtraFiles = nil
}
