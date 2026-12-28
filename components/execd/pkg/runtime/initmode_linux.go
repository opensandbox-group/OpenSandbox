//go:build linux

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

// Init mode (OSEP-0018): execd is the sandbox init — it reaps children
// through a single reaper, forwards application signals to the entrypoint,
// and owns the container lifecycle (exit code propagated to the runtime).
//
// The reaper is the only wait4-family caller, so execd never calls
// os/exec.Cmd.Wait; managedProcess reproduces the pipe teardown Cmd.Wait
// would perform. The reaper registry lock spans child start and
// registration, closing the start/register race structurally; unowned
// children are reparented orphans, reaped and logged.

package runtime

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/alibaba/opensandbox/internal/safego"
	"golang.org/x/sys/unix"

	"github.com/alibaba/opensandbox/execd/pkg/log"
)

var (
	initShutdownGrace    = 10 * time.Second
	initReaper           *reaper
	reaperSweepInterval  = 200 * time.Millisecond
	initForwardedSignals = []os.Signal{
		syscall.SIGTERM,
		syscall.SIGHUP,
		syscall.SIGUSR1,
		syscall.SIGUSR2,
		syscall.SIGWINCH,
	}
)

// siginfoWait mirrors the kernel siginfo_t fields waitid fills. The vendored
// x/sys Siginfo only exposes the first three fields, and the union member
// offsets are arch-specific, so this struct is the 64-bit Linux layout
// (verified on amd64 and arm64): the union is 8-byte aligned, so si_pid sits
// at offset 16, si_uid at 20, si_status at 24. waitid's si_status is the raw
// exit code or signal number, not the wait4 status encoding.
type siginfoWait struct {
	signo  int32
	errno  int32
	code   int32
	_      int32
	pid    int32
	uid    uint32
	status int32
	_      [104]byte
}

// waitStatus converts waitid's si_status/si_code into the syscall.WaitStatus
// encoding the rest of the code base understands. si_code values are the
// stable UAPI CLD_* constants (linux/siginfo.h).
func (i *siginfoWait) waitStatus() syscall.WaitStatus {
	switch i.code {
	case 1: // CLD_EXITED
		return syscall.WaitStatus(uint32(i.status&0xff) << 8)
	case 2, 3: // CLD_KILLED, CLD_DUMPED
		return syscall.WaitStatus(uint32(i.status & 0x7f))
	default:
		return 0
	}
}

// CheckProcessWaitSupport checks the Linux wait operations needed at startup.
func CheckProcessWaitSupport(initMode bool) error {
	return checkProcessWaitSupport(initMode, unix.Waitid, unix.Wait4)
}

func checkProcessWaitSupport(
	initMode bool,
	waitid func(int, int, *unix.Siginfo, int, *unix.Rusage) error,
	wait4 func(int, *unix.WaitStatus, int, *unix.Rusage) (int, error),
) error {
	// Our own PID cannot be a child. PID-specific probes return
	// ECHILD without blocking or consuming another child's exit status.
	idType, id := unix.P_PID, os.Getpid()
	options := unix.WEXITED | unix.WNOWAIT
	if initMode {
		idType, id = unix.P_ALL, 0
		options |= unix.WNOHANG
	}
	if err := probeWait("waitid(WNOWAIT)", func() error {
		var info unix.Siginfo
		return waitid(idType, id, &info, options, nil)
	}); err != nil {
		return err
	}

	if initMode {
		// The reaper also needs consuming and non-consuming PID-targeted waits
		// (the latter is used while deferred children are held unreaped).
		if err := probeWait("waitid(P_PID) for init reaping", func() error {
			var info unix.Siginfo
			return waitid(unix.P_PID, os.Getpid(), &info, unix.WEXITED|unix.WNOHANG, nil)
		}); err != nil {
			return err
		}
		if err := probeWait("waitid(P_PID, WNOWAIT) for init reaping", func() error {
			var info unix.Siginfo
			return waitid(unix.P_PID, os.Getpid(), &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
		}); err != nil {
			return err
		}
	}

	// Go also uses wait4 to reap a child when exec fails, even with pidfds.
	return probeWait("wait4", func() error {
		var status unix.WaitStatus
		_, err := wait4(os.Getpid(), &status, 0, nil)
		return err
	})
}

func probeWait(name string, call func() error) error {
	for {
		err := call()
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err == nil || errors.Is(err, unix.ECHILD) {
			return nil
		}
		return fmt.Errorf("execd requires %s on Linux: %w", name, err)
	}
}

func waitidObserve(info *siginfoWait) error {
	_, _, errno := unix.Syscall6(unix.SYS_WAITID,
		uintptr(unix.P_ALL), 0,
		uintptr(unsafe.Pointer(info)),
		uintptr(unix.WEXITED|unix.WNOHANG|unix.WNOWAIT),
		0, 0)
	if errno == 0 {
		return nil
	}
	if errno == unix.EINTR {
		return unix.EINTR
	}
	return errno
}

func waitidObservePid(pid int, info *siginfoWait) error {
	_, _, errno := unix.Syscall6(unix.SYS_WAITID,
		uintptr(unix.P_PID), uintptr(pid),
		uintptr(unsafe.Pointer(info)),
		uintptr(unix.WEXITED|unix.WNOHANG|unix.WNOWAIT),
		0, 0)
	if errno == 0 {
		return nil
	}
	if errno == unix.EINTR {
		return unix.EINTR
	}
	return errno
}

func waitidConsume(pid int) (syscall.WaitStatus, bool, error) {
	var info siginfoWait
	_, _, errno := unix.Syscall6(unix.SYS_WAITID,
		uintptr(unix.P_PID), uintptr(pid),
		uintptr(unsafe.Pointer(&info)),
		uintptr(unix.WEXITED|unix.WNOHANG),
		0, 0)
	if errno == 0 {
		if info.pid == 0 {
			return 0, false, nil
		}
		return info.waitStatus(), true, nil
	}
	if errno == unix.EINTR {
		return 0, false, unix.EINTR
	}
	return 0, false, errno
}

// reaper is the single wait4-family caller while init mode is active.
type reaper struct {
	mu       sync.Mutex
	owned    map[int]*managedProcess
	held     map[int]*managedProcess
	sigchld  chan os.Signal
	wake     chan struct{}
	quit     chan struct{}
	quitOnce sync.Once //nolint:unused // test-only lifecycle; see stop
	done     chan struct{}
}

func newReaper() *reaper {
	return &reaper{
		owned: map[int]*managedProcess{},
		held:  map[int]*managedProcess{},
		wake:  make(chan struct{}, 1),
		quit:  make(chan struct{}),
		done:  make(chan struct{}),
	}
}

func waitidConsumeRetry(pid int) (syscall.WaitStatus, bool, error) {
	for {
		ws, consumed, err := waitidConsume(pid)
		if !errors.Is(err, unix.EINTR) {
			return ws, consumed, err
		}
	}
}

func (r *reaper) notifyWake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// start registers the SIGCHLD notification synchronously so no child can
// exit before the handler exists (a lost SIGCHLD would strand its status).
func (r *reaper) start() {
	r.sigchld = make(chan os.Signal, 1)
	signal.Notify(r.sigchld, syscall.SIGCHLD)
}

// stop terminates the reaper and waits until its signal subscription is
// removed.
//
//nolint:unused // test-only lifecycle; execd runs one reaper for its lifetime
func (r *reaper) stop() {
	r.quitOnce.Do(func() { close(r.quit) })
	<-r.done
}

func (r *reaper) run() {
	defer func() {
		signal.Stop(r.sigchld)
		close(r.done)
	}()
	// The ticker is a backstop: SIGCHLD may be coalesced or (in edge cases)
	// lost, so a periodic drain keeps the process table bounded regardless.
	sweep := time.NewTicker(reaperSweepInterval)
	defer sweep.Stop()
	for {
		select {
		case <-r.quit:
			return
		case <-r.sigchld:
			r.drain(false)
		case <-r.wake:
			r.drain(false)
		case <-sweep.C:
			r.drain(true)
		}
	}
}

func (r *reaper) holdLocked(pid int, mp *managedProcess, ws syscall.WaitStatus) {
	r.held[pid] = mp
	mp.markObserved(ws, true)
}

func (r *reaper) consumeHeldLocked(pid int, mp *managedProcess) {
	mp.runPreReapHooks()
	ws, consumed, err := waitidConsumeRetry(pid)
	if err != nil {
		log.Error("init: reaper consume held pid %d: %v", pid, err)
		ws = mp.observedWS
	} else if !consumed {
		// holdLocked only runs after waitid(WEXITED|WNOWAIT) already observed
		// pid as exited, so a non-consuming WNOHANG result should not happen.
		// Drop the hold without deleting r.owned or fabricating exit status 0
		// so normal drain passes can reap the child and deliver its real status.
		log.Error("init: reaper consume held pid %d: not consumed; releasing hold for retry", pid)
		mp.deferReap.Store(false)
		delete(r.held, pid)
		r.notifyWake()
		return
	}
	delete(r.held, pid)
	delete(r.owned, pid)
	mp.deliver(ws)
	if len(r.held) == 0 {
		r.notifyWake()
	}
}

func (r *reaper) reapHeld(mp *managedProcess) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pid := mp.pid()
	if r.held[pid] != mp {
		return
	}
	r.consumeHeldLocked(pid, mp)
}

func (r *reaper) cancelDeferredReap(mp *managedProcess) {
	r.mu.Lock()
	defer r.mu.Unlock()
	mp.deferReap.Store(false)
	pid := mp.pid()
	if r.held[pid] == mp {
		r.consumeHeldLocked(pid, mp)
	}
}

func (r *reaper) drain(sweepOrphans bool) {
	hasHeld := r.drainOwned()
	if hasHeld && sweepOrphans {
		r.drainOrphansFromProc()
	}
}

func (r *reaper) drainOwned() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(r.held) == 0 {
		var info siginfoWait
		if err := waitidObserve(&info); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if !errors.Is(err, unix.ECHILD) {
				log.Warn("init: reaper observe: %v", err)
			}
			return false
		}
		if info.pid == 0 {
			return false
		}
		pid := int(info.pid)
		if mp := r.owned[pid]; mp != nil {
			if mp.deferReap.Load() {
				r.holdLocked(pid, mp, info.waitStatus())
				// Switch to targeted draining so other exited children are
				// still reaped in this pass without looping on the held
				// zombie in P_ALL.
				break
			}
			// The pre-reap barrier runs between the WNOWAIT observe and the
			// consuming wait, while the kernel still reserves the PID/PGID
			// (isolated sessions rely on this to avoid signalling a recycled
			// process group).
			mp.runPreReapHooks()
			ws, consumed, err := waitidConsumeRetry(pid)
			if err != nil {
				log.Error("init: reaper consume pid %d: %v", pid, err)
				if errors.Is(err, unix.ECHILD) {
					delete(r.owned, pid)
					mp.markObserved(info.waitStatus(), false)
					mp.deliver(info.waitStatus())
					continue
				}
				return false
			}
			if !consumed {
				continue
			}
			// Drop the child from the registry once reaped: stale entries
			// would grow without bound and shutdown could signal a recycled
			// process group.
			delete(r.owned, pid)
			mp.deliver(ws)
			continue
		}
		if !reapOrphan(pid) {
			return false
		}
	}
	if len(r.held) > 0 {
		r.drainOwnedWithHeldLocked()
		return true
	}
	return false
}

// reapOrphan reaps a reparented child unknown to the registry so the process
// table stays bounded; its status is not delivered to anyone. It returns false
// when the consuming wait fails and draining should stop.
func reapOrphan(pid int) bool {
	ws, consumed, err := waitidConsumeRetry(pid)
	if err != nil {
		log.Error("init: reaper consume orphan pid %d: %v", pid, err)
		return false
	}
	if consumed {
		log.Info("init: reaped orphan pid=%d status=%s", pid, ws)
	}
	return true
}

// drainOwnedWithHeldLocked reaps non-held owned children while at least one
// child is intentionally kept unreaped via WNOWAIT. waitid(P_ALL, WNOWAIT)
// cannot be used here because Linux keeps returning the same held zombie on
// every call.
func (r *reaper) drainOwnedWithHeldLocked() {
	for pid, mp := range r.owned {
		if r.held[pid] != nil {
			continue
		}
		var (
			info       siginfoWait
			observeErr error
		)
		for {
			info = siginfoWait{}
			err := waitidObservePid(pid, &info)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			observeErr = err
			break
		}
		if observeErr != nil {
			if errors.Is(observeErr, unix.ECHILD) {
				// Another waiter already reaped this child, so its real status
				// is unobtainable. Drop the stale entry and unblock waiters
				// rather than leaking r.owned[pid] or signalling a recycled PGID.
				log.Error("init: reaper observe pid %d: %v", pid, observeErr)
				mp.runPreReapHooks()
				delete(r.owned, pid)
				ws := mp.observedWS
				mp.markObserved(ws, false)
				mp.deliver(ws)
				continue
			}
			log.Warn("init: reaper observe pid %d: %v", pid, observeErr)
			continue
		}
		if info.pid == 0 {
			continue
		}
		if mp.deferReap.Load() {
			r.holdLocked(pid, mp, info.waitStatus())
			continue
		}
		mp.runPreReapHooks()
		ws, consumed, err := waitidConsumeRetry(pid)
		if err != nil {
			log.Error("init: reaper consume pid %d: %v", pid, err)
			if errors.Is(err, unix.ECHILD) {
				delete(r.owned, pid)
				mp.markObserved(info.waitStatus(), false)
				mp.deliver(info.waitStatus())
			}
			continue
		}
		if !consumed {
			continue
		}
		delete(r.owned, pid)
		mp.deliver(ws)
	}
}

// drainOrphansFromProc sweeps reparented zombie orphans while held children
// prevent waitid(P_ALL, WNOWAIT). The /proc walk runs without holding r.mu so
// child launches, cancellations, and reap releases are not serialized behind
// an O(#procs) scan; r.mu is re-acquired only to verify ownership before
// consuming candidate zombie PIDs.
func (r *reaper) drainOrphansFromProc() {
	candidates := findZombieChildrenFromProc(os.Getpid())
	if len(candidates) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, pid := range candidates {
		if r.owned[pid] != nil {
			continue
		}
		ws, consumed, err := waitidConsumeRetry(pid)
		if err != nil {
			if !errors.Is(err, unix.ECHILD) {
				log.Error("init: reaper consume orphan pid %d: %v", pid, err)
			}
			continue
		}
		if consumed {
			log.Info("init: reaped orphan pid=%d status=%s", pid, ws)
		}
	}
}

func findZombieChildrenFromProc(selfPID int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		log.Warn("init: reaper read /proc: %v", err)
		return nil
	}
	var candidates []int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == selfPID {
			continue
		}
		state, ppid, _, _, ok := readProcStat(pid)
		if ok && ppid == selfPID && state == 'Z' {
			candidates = append(candidates, pid)
		}
	}
	return candidates
}

// managedProcess wraps an exec.Cmd whose status is delivered by the reaper.
// In non-init mode it falls back to plain Cmd.Start/Cmd.Wait, so callers
// share one launch path regardless of mode.
type managedProcess struct {
	cmd          *exec.Cmd
	reaper       *reaper
	stateMu      sync.Mutex
	exited       bool
	preReap      func()
	beforeReap   func()
	deferReap    atomic.Bool
	observed     chan struct{}
	observedOnce sync.Once
	observedWS   syscall.WaitStatus
	observedHeld bool
	forceRelease chan struct{}
	forceOnce    sync.Once
	noHardening  bool
	noQoS        bool
	entrypoint   bool
	stripEnv     []string // nil = default blacklist; explicit list overrides
	done         chan struct{}
	once         sync.Once
	ws           syscall.WaitStatus
	exitErr      error
}

func newManagedProcess(cmd *exec.Cmd) *managedProcess {
	return &managedProcess{cmd: cmd, done: make(chan struct{})}
}

func (mp *managedProcess) pid() int {
	return mp.cmd.Process.Pid
}

// runPreReapHooks runs the pre-reap hooks at most once. Caller must hold r.mu.
func (mp *managedProcess) runPreReapHooks() {
	if mp.preReap != nil {
		fn := mp.preReap
		mp.preReap = nil
		fn()
	}
	if mp.beforeReap != nil {
		fn := mp.beforeReap
		mp.beforeReap = nil
		fn()
	}
}

func (mp *managedProcess) markObserved(ws syscall.WaitStatus, held bool) {
	mp.observedOnce.Do(func() {
		mp.observedWS = ws
		mp.observedHeld = held
		if mp.observed != nil {
			close(mp.observed)
		}
	})
}

func (mp *managedProcess) triggerForceRelease() {
	if mp.forceRelease == nil {
		return
	}
	mp.forceOnce.Do(func() {
		close(mp.forceRelease)
	})
}

func (mp *managedProcess) forceReleaseCh() <-chan struct{} {
	if mp == nil {
		return nil
	}
	return mp.forceRelease
}

func (mp *managedProcess) isForceReleased() bool {
	if mp == nil || mp.forceRelease == nil {
		return false
	}
	select {
	case <-mp.forceRelease:
		return true
	default:
		return false
	}
}

func (mp *managedProcess) deliver(ws syscall.WaitStatus) {
	mp.once.Do(func() {
		mp.ws = ws
		mp.exitErr = exitStatusError(ws)
		close(mp.done)
	})
}

func (mp *managedProcess) Wait() error {
	if mp.reaper == nil {
		return waitCommandWithExitBarrier(mp.cmd, func(barrierErr error) {
			// Success marks exit before reap. A failed barrier cannot prove
			// ownership, so also disable signaling rather than risk PID reuse.
			mp.stateMu.Lock()
			mp.exited = true
			mp.stateMu.Unlock()
			// Run after mp.exited is visible so any Interrupt that delivered
			// SIGTERM under mp.stateMu has already armed beforeReap, while the
			// leader is still unreaped and still pins the numeric PGID.
			if barrierErr == nil && mp.beforeReap != nil {
				mp.beforeReap()
			}
		})
	}
	<-mp.done
	return mp.exitErr
}

func (mp *managedProcess) Cancel(cancel func()) {
	r := mp.reaper
	if r == nil {
		mp.stateMu.Lock()
		defer mp.stateMu.Unlock()
		if !mp.exited {
			cancel()
		}
		return
	}

	// Keep the reaper lock across signal delivery so the PID/PGID cannot be
	// recycled. cancel must only deliver a signal and must not block.
	r.mu.Lock()
	defer r.mu.Unlock()
	pid := mp.pid()
	if r.owned[pid] == mp && r.held[pid] == nil {
		cancel()
	}
}

// ExitCode returns the process exit code, or -1 if it has not exited (or was
// killed by a signal), matching os.ProcessState.ExitCode semantics.
func (mp *managedProcess) ExitCode() int {
	if mp.reaper == nil {
		if mp.cmd.ProcessState == nil {
			return -1
		}
		return mp.cmd.ProcessState.ExitCode()
	}
	select {
	case <-mp.done:
		return mp.ws.ExitStatus()
	default:
		return -1
	}
}

func (mp *managedProcess) exitStatus() syscall.WaitStatus {
	return mp.ws
}

type launchOption func(*managedProcess)

func withPreReap(fn func()) launchOption {
	return func(mp *managedProcess) {
		mp.preReap = fn
	}
}

// withBeforeReap registers a callback invoked right before the leader is
// reaped in both --init mode (under initReaper.mu) and non-init mode (after
// waitid WNOWAIT and mp.exited=true, before cmd.Wait reaps the child).
func withBeforeReap(fn func()) launchOption {
	return func(mp *managedProcess) {
		mp.beforeReap = fn
	}
}

// withDeferredReap keeps an exited child unreaped via WNOWAIT in init mode
// until the caller finishes post-exit cleanup and calls reaper.reapHeld.
func withDeferredReap() launchOption {
	return func(mp *managedProcess) {
		mp.deferReap.Store(true)
		mp.observed = make(chan struct{})
		mp.forceRelease = make(chan struct{})
	}
}

// withoutHardening exempts a launch from the hardening floor. Used for the
// bwrap process of isolated sessions, whose workload is already reduced
// inside the namespace and whose own syscalls (unshare) the floor would deny.
func withoutHardening() launchOption {
	return func(mp *managedProcess) {
		mp.noHardening = true
	}
}

func withoutQoS() launchOption {
	return func(mp *managedProcess) {
		mp.noQoS = true
	}
}

func asEntrypoint() launchOption {
	return func(mp *managedProcess) {
		mp.entrypoint = true
	}
}

// bootstrapEnv overrides the env strip for the user entrypoint: its scripts
// may need JUPYTER_TOKEN/EXECD_ENVS to configure themselves (e.g. the
// code-interpreter entrypoint), but credentials and lifecycle transport must
// never reach the long-lived entrypoint (its Jupyter kernels are user code).
func bootstrapEnv() launchOption {
	return func(mp *managedProcess) {
		mp.stripEnv = bootstrapStripEnv
	}
}

// bootstrapStripEnv names stripped from the entrypoint environment before
// launch (cmd.Env) and again at execve time (hardening launcher policy).
var bootstrapStripEnv = []string{
	"EXECD_ACCESS_TOKEN",
	"OPENSANDBOX_LIFECYCLE",
	"EXECD_LIFECYCLE_CONFIG",
	"EXECD_RUNTIME_INIT",
	"EXECD_INIT_AUTH",
}

// launchManagedWith applies eligible hardening/QoS policies and holds the reaper lock across start and registration.
func launchManagedWith(cmd *exec.Cmd, startFn func() error, opts ...launchOption) (*managedProcess, error) {
	mp := newManagedProcess(cmd)
	for _, o := range opts {
		o(mp)
	}
	noQoS := mp.noQoS || (mp.entrypoint && (qos.config.Entrypoint == "high" || cgroupQoS.isHighEntrypoint()))
	originalPath := cmd.Path
	var execErrorRead, execErrorWrite *os.File
	if !noQoS && qos.enabled.Load() && (mp.noHardening || !hardening.enabled.Load()) {
		var err error
		execErrorRead, execErrorWrite, err = os.Pipe()
		if err != nil {
			log.Warn("qos: exec error pipe unavailable, skipping QoS: %v", err)
			noQoS = true
		} else {
			defer execErrorRead.Close()
			defer execErrorWrite.Close()
		}
	}
	policyFile, err := hardenCmd(cmd, mp.noHardening, noQoS, mp.stripEnv)
	if err != nil {
		return nil, err
	}
	if policyFile != nil {
		defer policyFile.Close()
		if execErrorWrite != nil {
			cmd.Args[2] = strconv.Itoa(3 + len(cmd.ExtraFiles))
			cmd.ExtraFiles = append(cmd.ExtraFiles, execErrorWrite)
		}
	}
	r := initReaper
	if r != nil {
		r.mu.Lock()
	}
	cgroupErrRead, cgroupErrWrite, err := cgroupQoS.startWithPlacement(cmd, startFn, noQoS)
	if r != nil {
		if err == nil {
			mp.reaper = r
			r.owned[cmd.Process.Pid] = mp
		}
		r.mu.Unlock()
	}
	if err != nil {
		return nil, err
	}
	if cgroupErrRead != nil {
		defer cgroupErrRead.Close()
		defer cgroupErrWrite.Close()
		if err := awaitExecErrorPipe(mp, cmd, originalPath, cgroupErrRead, cgroupErrWrite); err != nil {
			return nil, err
		}
	}
	if policyFile != nil && execErrorWrite != nil {
		if err := awaitExecErrorPipe(mp, cmd, originalPath, execErrorRead, execErrorWrite); err != nil {
			return nil, err
		}
	}
	return mp, nil
}

// awaitExecErrorPipe waits for a pre-exec helper (opensandbox-launcher or
// --cgroup-wait) to either succeed (EOF via FD_CLOEXEC) or write a 4-byte
// native-endian errno. On failure the child is reaped before returning a
// synchronous PathError matching exec.Cmd.Start.
func awaitExecErrorPipe(mp *managedProcess, cmd *exec.Cmd, originalPath string, errRead, errWrite *os.File) error {
	_ = errWrite.Close()
	var value [4]byte
	n, readErr := io.ReadFull(errRead, value[:])
	if n == 0 && errors.Is(readErr, io.EOF) {
		return nil
	}
	if readErr == nil {
		readErr = syscall.Errno(binary.NativeEndian.Uint32(value[:]))
	}
	// The registered child must be reaped before reporting a synchronous start failure.
	if mp.reaper != nil && mp.deferReap.Load() {
		mp.reaper.cancelDeferredReap(mp)
	}
	_ = mp.Wait()
	if mp.reaper != nil {
		// Release the reaped process so Cmd.Wait only drains and closes its pipes.
		_ = cmd.Process.Release()
		_ = cmd.Wait()
	}
	cmd.Process = nil
	cmd.ProcessState = nil
	return &os.PathError{Op: "fork/exec", Path: originalPath, Err: readErr}
}

func launchManaged(cmd *exec.Cmd, opts ...launchOption) (*managedProcess, error) {
	return launchManagedWith(cmd, cmd.Start, opts...)
}

// waitManagedWithBarrier mirrors waitCommandWithExitBarrier: in init mode the
// pre-reap barrier was registered at launch and runs inside the reaper, so
// this just waits; otherwise the original WNOWAIT barrier path applies.
func waitManagedWithBarrier(mp *managedProcess, mark func(error)) error {
	if initReaper == nil {
		return waitCommandWithExitBarrier(mp.cmd, mark)
	}
	return mp.Wait()
}

// processExitError is the error returned by managedProcess.Wait in init mode
// when the child did not exit cleanly. It mirrors exec.ExitError's contract
// without needing a constructed os.ProcessState.
type processExitError struct {
	code int
	msg  string
}

func (e *processExitError) Error() string {
	return e.msg
}

func (e *processExitError) ExitCode() int {
	return e.code
}

func exitStatusError(ws syscall.WaitStatus) error {
	if ws.Exited() {
		if code := ws.ExitStatus(); code == 0 {
			return nil
		} else {
			return &processExitError{code: code, msg: fmt.Sprintf("exit status %d", code)}
		}
	}
	return &processExitError{code: -1, msg: fmt.Sprintf("signal: %v", ws.Signal())}
}

// PrepareInitMode activates the init/reaper duties and registers signal
// handling before any managed child starts. exit terminates the process
// with the supervised exit status. The returned function launches
// (or replaces) the user entrypoint; the legacy startup path calls it once
// and POST /internal/init calls it again when a RuntimeBinding reassigns the sandbox.
func PrepareInitMode(exit func(int)) func([]string) error {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		log.Warn("init: PR_SET_DUMPABLE(0) failed: %v", err)
	}
	if os.Getpid() != 1 {
		// Pool path (or a misconfigured background launch): execd is not the
		// kernel init, so orphaned descendants reparent to it only if it is a
		// subreaper. The kernel signal shield is lost in this mode.
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			log.Warn("init: PR_SET_CHILD_SUBREAPER failed: %v", err)
		}
	}
	initReaper = newReaper()
	initReaper.start()
	safego.Go(initReaper.run)
	log.Info("init: execd is the sandbox init (pid=%d mode=%s)", os.Getpid(), initModeName())

	// Register the application-signal subscription before the entrypoint
	// starts: an early SIGTERM must reach the forwarding loop instead of
	// hitting the runtime default handler.
	sigCh := make(chan os.Signal, 8)
	signal.Notify(sigCh, initForwardedSignals...)
	safego.Go(func() { forwardInitSignals(sigCh, exit) })

	return func(args []string) error { return launchUserEntrypoint(args, exit) }
}

// entrypointSupervisor tracks the current user entrypoint generation so
// application signals are forwarded to the active process and runtime init
// can retire and replace it without tearing down the container.
type entrypointSupervisor struct {
	mu         sync.Mutex
	current    *managedProcess
	retired    map[*managedProcess]struct{}
	restarting bool
	disabled   bool // no entrypoint will ever be supervised (no user command)
	started    chan struct{}
}

var entrypoints = &entrypointSupervisor{
	retired: map[*managedProcess]struct{}{},
	started: make(chan struct{}, 1),
}

func (s *entrypointSupervisor) currentEntry() *managedProcess {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

func (s *entrypointSupervisor) isRestarting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.restarting
}

func (s *entrypointSupervisor) isDisabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.disabled
}

func (s *entrypointSupervisor) markNoEntrypoint() {
	s.mu.Lock()
	s.disabled = true
	s.restarting = false
	s.mu.Unlock()
	s.notify()
}

func (s *entrypointSupervisor) setEntry(mp *managedProcess) {
	s.mu.Lock()
	s.current = mp
	s.restarting = false
	s.mu.Unlock()
	s.notify()
}

func (s *entrypointSupervisor) notify() {
	select {
	case s.started <- struct{}{}:
	default:
	}
}

func (s *entrypointSupervisor) isRetired(mp *managedProcess) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, wasRetired := s.retired[mp]
	return wasRetired
}

// signalEntryGroup delivers sig to the entrypoint process group while the
// reaper lock guarantees the PID/PGID is still owned (a recycled group can
// never be signalled).
func signalEntryGroup(mp *managedProcess, sig syscall.Signal) error {
	if initReaper == nil {
		return nil
	}
	initReaper.mu.Lock()
	defer initReaper.mu.Unlock()
	if initReaper.owned[mp.pid()] != mp {
		return nil
	}
	return killGroup(mp.pid(), sig)
}

// retireCurrent stops the active entrypoint (SIGTERM → grace → SIGKILL),
// marks it retired so its exit does not terminate the container, and waits
// for the reaper to collect it.
func (s *entrypointSupervisor) retireCurrent() {
	s.mu.Lock()
	entry := s.current
	s.current = nil
	s.restarting = true
	if entry != nil {
		s.retired[entry] = struct{}{}
	}
	s.mu.Unlock()
	if entry == nil {
		return
	}
	log.Info("init: stopping previous entrypoint pid=%d for runtime init", entry.pid())
	if err := signalEntryGroup(entry, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		log.Warn("init: SIGTERM previous entrypoint group: %v", err)
	}
	deadline := time.After(initShutdownGrace)
	select {
	case <-entry.done:
	case <-deadline:
		if err := signalEntryGroup(entry, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			log.Warn("init: SIGKILL previous entrypoint group: %v", err)
		}
		select {
		case <-entry.done:
		case <-time.After(5 * time.Second):
		}
	}
}

func launchUserEntrypoint(args []string, exit func(int)) error {
	if len(args) == 0 {
		log.Warn("init: --init set but no user command provided; no entrypoint to supervise")
		entrypoints.markNoEntrypoint()
		return nil
	}
	entrypoints.retireCurrent()
	entry, err := launchEntrypoint(args)
	if err != nil {
		return err
	}
	entrypoints.setEntry(entry)
	safego.Go(func() { waitEntrypointExit(entry, exit) })
	return nil
}

// EntrypointRunning reports whether a supervised entrypoint process is
// currently active.
func EntrypointRunning() bool {
	return entrypoints.currentEntry() != nil
}

// RetireEntrypoint stops and retires the supervised entrypoint (runtime
// init with entrypointPolicy=restart). Retirement must be visible before
// the process exits: waitEntrypointExit treats a non-retired exit as the
// container exiting. No-op when no entrypoint is running.
func RetireEntrypoint() {
	entrypoints.retireCurrent()
}

// StopUserProcesses terminates every reaper-tracked child, including the
// entrypoint. With keepEntrypoint the supervised entrypoint is spared
// (entrypointPolicy=keep adopts the running process). POST /internal/init
// uses this to stop pre-init workloads before applying the binding; outside
// init mode it is a no-op (sessions tear down through Controller.Reset).
func StopUserProcesses(keepEntrypoint bool) {
	if initReaper == nil {
		return
	}
	if keepEntrypoint {
		stopChildrenExcept(entrypoints.currentEntry())
		return
	}
	stopChildrenExcept(nil)
}

func forwardInitSignals(sigCh chan os.Signal, exit func(int)) {
	termPending := false
	for {
		if entrypoints.isDisabled() {
			signal.Stop(sigCh)
			return
		}
		entry := entrypoints.currentEntry()
		if entry != nil && termPending {
			terminateInit(entry, exit)
			return
		}
		select {
		case sig := <-sigCh:
			s, ok := sig.(syscall.Signal)
			if !ok {
				continue
			}
			if s == syscall.SIGTERM {
				if entry == nil && !entrypoints.isRestarting() {
					// No entrypoint has ever been launched (runtime-init
					// gating before POST /internal/init): the container is being
					// stopped before any workload exists.
					log.Info("init: received SIGTERM before any entrypoint; stopping children and exiting")
					stopChildrenExcept(nil)
					exit(128 + int(syscall.SIGTERM))
					return
				}
				termPending = true
				continue
			}
			if entry != nil {
				log.Info("init: forwarding %v to workload", s)
				if err := signalEntryGroup(entry, s); err != nil {
					log.Warn("init: forward %v to entrypoint group: %v", s, err)
				}
			}
			// With no entrypoint yet, non-TERM signals stay queued in sigCh
			// and are forwarded once the entrypoint starts.
		case <-entrypoints.started:
		}
	}
}

func launchEntrypoint(args []string) (*managedProcess, error) {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// Resolve through the shared user-env layering so the entrypoint sees the
	// /init RuntimeBinding envs; transport/credential names are stripped both
	// here and again by the launcher at execve time (bootstrapEnv).
	cmd.Env = mergeEnvs(filterEnvNames(os.Environ(), bootstrapStripEnv), UserEnvOverlay())
	mp, err := launchManaged(cmd, bootstrapEnv(), asEntrypoint())
	if err != nil {
		return nil, fmt.Errorf("start user entrypoint %q: %w", args[0], err)
	}
	log.Info("init: user entrypoint started pid=%d argv=%v", mp.pid(), args)
	return mp, nil
}

// waitEntrypointExit owns the container lifecycle: when the active
// entrypoint exits, the other children are stopped gracefully and execd
// exits with the entrypoint's status so Docker/kubelet observe it. A retired
// entrypoint (replaced by runtime init) must not tear the container down.
func waitEntrypointExit(entry *managedProcess, exit func(int)) {
	entryErr := entry.Wait()
	if entrypoints.isRetired(entry) {
		log.Info("init: previous entrypoint exited after runtime init: code=%d err=%v", initExitCode(entry), entryErr)
		return
	}
	code := initExitCode(entry)
	log.Info("init: user entrypoint exited: code=%d err=%v", code, entryErr)
	stopChildrenExcept(entry)
	log.Info("init: exiting with entrypoint status %d", code)
	exit(code)
}

// initExitCode converts a delivered status into the container exit code,
// following the shell convention of 128+signal for signalled processes.
func initExitCode(mp *managedProcess) int {
	ws := mp.exitStatus()
	if ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	if ws.Exited() {
		return ws.ExitStatus()
	}
	return 1
}

// terminateInit performs the SIGTERM shutdown: forward TERM to the entrypoint
// tree, stop the other children, then exit once the entrypoint is reaped
// (SIGKILL after a bounded grace).
func terminateInit(entry *managedProcess, exit func(int)) {
	if err := killGroup(entry.pid(), syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		log.Warn("init: SIGTERM entrypoint group: %v", err)
	}
	stopChildrenExcept(entry)
	deadline := time.After(initShutdownGrace)
	select {
	case <-entry.done:
	case <-deadline:
		if err := killGroup(entry.pid(), syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			log.Warn("init: SIGKILL entrypoint group: %v", err)
		}
		select {
		case <-entry.done:
		case <-time.After(5 * time.Second):
		}
	}
	log.Info("init: exiting after SIGTERM shutdown")
	exit(initExitCode(entry))
}

// stopChildrenExcept signals every other tracked child group with SIGTERM,
// waits up to the shutdown grace (total budget across all children), then
// SIGKILLs the survivors. Reaping is done by the reaper; the kernel reaps
// anything left when execd exits.
func stopChildrenExcept(keep *managedProcess) {
	// Signal while holding the reaper lock: the pid stays verified against
	// the owned map, so the reaper cannot release the PID/PGID between the
	// check and the kill (no recycled process group can be signalled).
	others := initReaper.signalOthers(keep, syscall.SIGTERM)
	if len(others) == 0 {
		return
	}
	deadline := time.Now().Add(initShutdownGrace)
	for _, mp := range others {
		select {
		case <-mp.done:
		case <-time.After(time.Until(deadline)):
		}
	}
	initReaper.signalOthers(keep, syscall.SIGKILL)
}

// signalOthers delivers sig to every still-tracked child group except keep,
// while holding the reaper lock. It returns the targets that were signalled.
func (r *reaper) signalOthers(keep *managedProcess, sig syscall.Signal) []*managedProcess {
	r.mu.Lock()
	defer r.mu.Unlock()
	var others []*managedProcess
	for pid, mp := range r.owned {
		if mp == keep {
			continue
		}
		if mp.deferReap.Load() {
			mp.triggerForceRelease()
		}
		others = append(others, mp)
		if r.held[pid] == mp {
			continue
		}
		if err := killGroup(pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			log.Warn("init: %v child group %d: %v", sig, pid, err)
		}
	}
	return others
}

// killGroup sends sig to the child's process group; all managed children are
// launched with Setpgid, so the group id equals the child pid.
func killGroup(pid int, sig syscall.Signal) error {
	return syscall.Kill(-pid, sig)
}

func initModeName() string {
	if os.Getpid() == 1 {
		return "pid1"
	}
	return "subreaper"
}

// InitModeReport reports the init mode actually in effect for the
// capabilities endpoint.
func InitModeReport() (mode string, signalShield bool) {
	if initReaper == nil {
		return "none", false
	}
	if os.Getpid() == 1 {
		return "pid1", true
	}
	return "subreaper", false
}

// initModeActive reports whether the init-mode signal/runtime ownership is in
// effect (execd started with --init). Shared launch paths consult it to avoid
// competing with forwardInitSignals.
func initModeActive() bool {
	return initReaper != nil
}
