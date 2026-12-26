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
// +build !windows

package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/alibaba/opensandbox/internal/safego"
	"github.com/google/uuid"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/util/pathutil"
)

func containsStr(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

const (
	envDumpStartMarker = "__ENV_DUMP_START__"
	envDumpEndMarker   = "__ENV_DUMP_END__"
	exitMarkerPrefix   = "__EXIT_CODE__"
	pwdMarkerPrefix    = "__PWD__"
)

// runMarkers are the protocol lines one run's wrapper prints after the user's
// code. A fresh nonce keeps user output and env values that contain marker
// text from being read as protocol; like the isolated session's end marker, it
// is not an authentication boundary.
type runMarkers struct {
	envStart, envEnd, pwd, exitCode string
}

func newRunMarkers() runMarkers {
	nonce := uuidString()
	return runMarkers{
		envStart: envDumpStartMarker + nonce,
		envEnd:   envDumpEndMarker + nonce,
		pwd:      pwdMarkerPrefix + nonce + ":",
		exitCode: exitMarkerPrefix + nonce + ":",
	}
}

func (c *Controller) createBashSession(req *CreateContextRequest) (string, error) {
	env := newBashSessionEnv()
	resolvedCwd, err := pathutil.ExpandPathWithEnv(req.Cwd, env)
	if err != nil {
		return "", fmt.Errorf("%w %q: %w", ErrInvalidContextCwd, req.Cwd, err)
	}
	if resolvedCwd != "" {
		err := os.MkdirAll(resolvedCwd, os.ModePerm)
		if err != nil {
			return "", fmt.Errorf("%w %q: %w", ErrInvalidContextCwd, req.Cwd, err)
		}
	}

	session := newBashSession(resolvedCwd, env)
	if err := session.start(); err != nil {
		return "", fmt.Errorf("failed to start bash session: %w", err)
	}

	c.bashSessionClientMap.Store(session.config.Session, session)
	log.Info("bash session: created %s", session.config.Session)
	return session.config.Session, nil
}

func (c *Controller) runBashSession(ctx context.Context, request *ExecuteCodeRequest) error {
	session := c.getBashSession(request.Context)
	if session == nil {
		return ErrContextNotFound
	}

	return session.run(ctx, request)
}

func (c *Controller) getBashSession(sessionId string) *bashSession {
	if v, ok := c.bashSessionClientMap.Load(sessionId); ok {
		if s, ok := v.(*bashSession); ok {
			return s
		}
	}
	return nil
}

func (c *Controller) interruptBashSession(sessionId string) error {
	session := c.getBashSession(sessionId)
	if session == nil {
		return ErrContextNotFound
	}
	session.interrupt()
	return nil
}

func (c *Controller) closeBashSession(sessionId string) error {
	session := c.getBashSession(sessionId)
	if session == nil {
		return ErrContextNotFound
	}

	err := session.close()
	if err != nil {
		return err
	}

	c.bashSessionClientMap.Delete(sessionId)
	return nil
}

func (c *Controller) CreateBashSession(req *CreateContextRequest) (string, error) {
	return c.createBashSession(req)
}

func (c *Controller) RunInBashSession(ctx context.Context, req *ExecuteCodeRequest) error {
	return c.runBashSession(ctx, req)
}

// ValidateBashSessionCwd validates a run's cwd against the target session's
// environment (daemon env, EXECD_ENVS file values, and variables exported in
// earlier runs of the session), so requests referencing session-scoped
// variables pass web-layer validation instead of failing at expansion time.
// Returns ErrContextNotFound when the session does not exist.
func (c *Controller) ValidateBashSessionCwd(sessionID, cwd string) error {
	session := c.getBashSession(sessionID)
	if session == nil {
		return ErrContextNotFound
	}
	session.mu.Lock()
	envSnapshot := copyEnvMap(session.env)
	session.mu.Unlock()
	return ValidateWorkingDirWithEnv(cwd, envSnapshot)
}

func (c *Controller) DeleteBashSession(sessionID string) error {
	return c.closeBashSession(sessionID)
}

func newBashSession(cwd string, env map[string]string) *bashSession {
	config := &bashSessionConfig{
		Session:        uuidString(),
		StartupTimeout: 5 * time.Second,
	}

	return &bashSession{
		config: config,
		env:    env,
		cwd:    cwd,
	}
}

// newBashSessionEnv builds the initial environment for a new bash session:
// execd's process environment minus its own config/credential vars, overlaid
// with the standard user env (sandbox binding envs from /init < EXECD_ENVS
// file values — the same source the command path applies, with the same
// precedence over the daemon environment).
func newBashSessionEnv() map[string]string {
	// The session env snapshot is exported into the wrapped script at the
	// top, after the launcher has stripped the process environment — so it
	// must not carry execd's own config/credential vars or a session user
	// could recover them with a plain `echo`.
	blacklist := isolation.ExecdConfigEnvBlacklist()
	env := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := splitEnvPair(kv); ok && !containsStr(blacklist, k) {
			env[k] = v
		}
	}

	// Sandbox binding vars and EXECD_ENVS file vars are user-code
	// environment, not execd config. Blacklisted names stay excluded even if
	// a layer redefines them, so the snapshot cannot be used to smuggle
	// execd credentials back in.
	for k, v := range UserEnvOverlay() {
		if containsStr(blacklist, k) {
			continue
		}
		env[k] = v
	}

	return env
}

func (s *bashSession) start() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.started {
		return errors.New("session already started")
	}

	s.started = true
	return nil
}

// trackRun records a run's termination callback. interrupts is the count the
// run saw when it started.
func (s *bashSession) trackRun(cancel func(), interrupts uint64) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.interrupts != interrupts {
		return 0, false
	}
	s.nextRunID++
	runID := s.nextRunID
	if s.activeRuns == nil {
		s.activeRuns = make(map[uint64]func())
	}
	s.activeRuns[runID] = cancel
	return runID, true
}

func (s *bashSession) untrackRun(runID uint64) {
	if runID == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.activeRuns, runID)
}

// snapshotRunCancelsLocked returns the cancellation callbacks of every active
// run. s.mu must be held.
func (s *bashSession) snapshotRunCancelsLocked() []func() {
	if len(s.activeRuns) == 0 {
		return nil
	}
	cancels := make([]func(), 0, len(s.activeRuns))
	for _, cancel := range s.activeRuns {
		cancels = append(cancels, cancel)
	}
	return cancels
}

//nolint:gocognit
func (s *bashSession) run(ctx context.Context, request *ExecuteCodeRequest) error {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return errors.New("session not started")
	}

	envSnapshot := copyEnvMap(s.env)

	cwd := s.cwd
	if request.Cwd != "" {
		expandedCwd, err := pathutil.ExpandPathWithEnv(request.Cwd, envSnapshot)
		if err != nil {
			s.mu.Unlock()
			return fmt.Errorf("resolve cwd: %w", err)
		}
		cwd = expandedCwd
	}
	sessionID := s.config.Session
	interrupts := s.interrupts
	s.mu.Unlock()

	startAt := time.Now()
	if request.Hooks.OnExecuteInit != nil {
		request.Hooks.OnExecuteInit(sessionID)
	}

	wait := request.Timeout
	if wait <= 0 {
		wait = 24 * 3600 * time.Second
	}

	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	markers := newRunMarkers()
	script := buildWrappedScript(request.Code, envSnapshot, cwd, markers)
	scriptFile, err := os.CreateTemp("", "execd_bash_*.sh")
	if err != nil {
		return fmt.Errorf("create script file: %w", err)
	}
	scriptPath := scriptFile.Name()
	// The script embeds the session environment; do not leave it behind.
	defer os.Remove(scriptPath)
	if _, err := scriptFile.WriteString(script); err != nil {
		_ = scriptFile.Close()
		return fmt.Errorf("write script file: %w", err)
	}
	if err := scriptFile.Close(); err != nil {
		return fmt.Errorf("close script file: %w", err)
	}

	shell, args := shellCommand(scriptPath)
	cmd := exec.CommandContext(ctx, shell, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// killProcessGroupOnDone owns cancellation. Disable the competing exec.Cmd
	// watcher, which kills only the leader and, in init mode where Cmd.Wait is
	// never called, never exits.
	cmd.Cancel = nil
	// Do not pass envSnapshot via cmd.Env to avoid "argument list too long" when session env is large.
	// Child inherits parent env (nil => default in Go). The script file already has "export K=V" for
	// all session vars at the top, so the session environment is applied when the script runs.
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stdoutW

	groupTracker := newBashSessionGroupTracker(stdoutR)
	mp, err := launchManaged(cmd, groupTracker.preReapOption(cmd))
	if err != nil {
		groupTracker.close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		log.Error("bash session: start %s: %v (command: %q)", shell, err, log.SanitizeCommand(request.Code))
		return fmt.Errorf("start %s: %w", shell, err)
	}
	// The child holds its own copy of the write end; closing ours lets the
	// scanner below see EOF as soon as the child (and its descendants that
	// inherited stdout) exit.
	_ = stdoutW.Close()
	defer stdoutR.Close()
	defer groupTracker.close()
	runPid := cmd.Process.Pid

	var terminated atomic.Bool
	terminateRun := func() {
		terminated.Store(true)
		signaled := false
		mp.Cancel(func() {
			signaled = true
			if err := syscall.Kill(-runPid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				log.Warn("bash session: kill process group %d: %v", runPid, err)
			}
		})
		if !signaled {
			// The leader was already reaped asynchronously by initReaper, so
			// the reaper lock can no longer authorize a numeric group kill.
			groupTracker.killRemaining(runPid)
		}
		// A detached descendant in a new session/process group can keep the
		// write end of stdout open after the shell is killed or already
		// reaped; expire the read deadline so scanLineFragments cannot block.
		_ = stdoutR.SetReadDeadline(time.Now())
	}
	runID, tracked := s.trackRun(terminateRun, interrupts)
	if tracked {
		defer s.untrackRun(runID)
	} else {
		// close() or interrupt() ran after this run passed its started check,
		// so nothing else will stop this process group.
		terminateRun()
	}

	stopGroupKill := killProcessGroupOnDone(ctx, terminateRun)
	defer stopGroupKill()

	envLines, pwdLine, exitCode, scanErr := scanBashSessionOutput(stdoutR, markers, request.Hooks.OnExecuteStdout)

	waitErr := mp.Wait()
	stopGroupKill()
	s.untrackRun(runID)
	groupTracker.close()

	interruptedRead := terminated.Load() && errors.Is(scanErr, os.ErrDeadlineExceeded)
	if scanErr != nil && !interruptedRead {
		log.Error("bash session: read stdout: %v (command: %q)", scanErr, log.SanitizeCommand(request.Code))
		return fmt.Errorf("read stdout: %w", scanErr)
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		log.Error("bash session: timeout after %s (command: %q)", wait, log.SanitizeCommand(request.Code))
		return fmt.Errorf("timeout after %s", wait)
	}

	if exitCode == nil && mp.ExitCode() >= 0 {
		code := mp.ExitCode()
		exitCode = &code
	}

	if !terminated.Load() {
		updatedEnv := parseExportDump(envLines)
		s.mu.Lock()
		if s.started {
			if len(updatedEnv) > 0 {
				s.env = updatedEnv
			}
			if pwdLine != "" {
				s.cwd = pwdLine
			}
		}
		s.mu.Unlock()
	}

	return reportRunResult(request, waitErr, exitCode, startAt)
}

// scanBashSessionOutput streams user stdout fragments to onStdout while
// extracting the wrapper script's env dump, working directory, and exit code.
func scanBashSessionOutput(r io.Reader, markers runMarkers, onStdout func(string)) ([]string, string, *int, error) {
	out := &runOutput{
		markers: markers,
		emit: func(fragment string) {
			if onStdout != nil {
				onStdout(fragment)
			}
		},
	}
	// carry holds the tail of an unfinished piece of a long line: a marker may
	// follow output that lacks a trailing newline on the same line, so it can
	// be split across two pieces. The start marker is the longest, so holding
	// back for it covers every marker. The scanner always passes another
	// fragment after an unfinished piece, so carry is never left over.
	var carry string
	scanErr := scanLineFragments(r, func(fragment string, complete bool) {
		fragment = carry + fragment
		carry = ""
		if !complete {
			fragment, carry = holdBackMarkerPrefix(fragment, markers.envStart)
		}
		out.handleFragment(fragment)
	})
	// A dump cut short (the shell died while printing it) would drop the
	// variables after the cut, so only a complete one replaces the env.
	var envLines []string
	if out.phase >= phaseTrailer {
		envLines = out.envLines
	}
	return envLines, out.pwd, out.exitCode, scanErr
}

// runOutputPhase is the part of a run's output being read, in the order the
// wrapper prints them.
type runOutputPhase int

const (
	phaseUserOutput runOutputPhase = iota
	phaseEnvDump
	phaseTrailer
	phaseDone
)

// runOutput splits a run's output into user output, which it forwards to
// emit, and the wrapper's protocol lines.
type runOutput struct {
	markers runMarkers
	emit    func(fragment string)

	phase runOutputPhase
	// envRecord reassembles an env-dump line from raw fragments and is only
	// finalized on LF: values may contain literal CR bytes (dash quotes them
	// verbatim), so CR-split fragments are joined first. trailer collects the
	// pwd and the exit code the same way.
	envRecord, trailer strings.Builder
	inTrailer          bool

	envLines []string
	pwd      string
	exitCode *int
}

// handleFragment forwards user output while intercepting the wrapper's
// protocol lines. The markers carry this run's nonce, so they are searched
// for in order (start, end, pwd, exit code) wherever they fall on a line, and
// everything between them is data: the export -p records and the pwd are
// never read as protocol, whatever they hold. Bytes that share a line with a
// marker but are not part of the wrapper's output (user output without a
// trailing newline, a background job's partial line) are forwarded.
func (o *runOutput) handleFragment(fragment string) {
	switch o.phase {
	case phaseUserOutput:
		if prefix, ok := strings.CutSuffix(fragment, o.markers.envStart+"\n"); ok {
			o.phase = phaseEnvDump
			o.emitNonEmpty(prefix)
			return
		}
	case phaseEnvDump:
		if prefix, ok := strings.CutSuffix(fragment, o.markers.envEnd+"\n"); ok {
			// export -p output ends with LF, so whatever precedes the marker
			// on its line came from a background job.
			o.emitNonEmpty(o.envRecord.String() + prefix)
			o.envRecord.Reset()
			o.phase = phaseTrailer
			return
		}
		o.envRecord.WriteString(fragment)
		if strings.HasSuffix(fragment, "\n") {
			o.envLines = append(o.envLines, strings.TrimSuffix(o.envRecord.String(), "\n"))
			o.envRecord.Reset()
		}
		return
	case phaseTrailer:
		if !o.inTrailer {
			i := strings.Index(fragment, o.markers.pwd)
			if i < 0 {
				break
			}
			o.emitNonEmpty(fragment[:i])
			o.inTrailer = true
			fragment = fragment[i+len(o.markers.pwd):]
		}
		o.trailer.WriteString(fragment)
		if !strings.HasSuffix(fragment, "\n") {
			return
		}
		pwd, code, ok := strings.Cut(o.trailer.String(), o.markers.exitCode)
		if !ok {
			// The pwd holds a newline; the exit code is still to come.
			return
		}
		o.pwd = pwd
		if n, err := strconv.Atoi(strings.TrimSuffix(code, "\n")); err == nil {
			o.exitCode = &n
		}
		o.phase = phaseDone
		return
	}
	o.emit(fragment)
}

func (o *runOutput) emitNonEmpty(s string) {
	if s != "" {
		o.emit(s)
	}
}

// scanLineFragments reads r and calls onFragment for each fragment terminated
// by \n or \r, passing the terminator through; a final unterminated fragment
// is flushed at EOF. A line longer than maxScanLineBytes is passed in pieces
// with complete=false for all but the last piece; pieces never split a UTF-8
// sequence. Concatenating the fragments reproduces the exact byte stream,
// including blank lines and \r-only progress output.
func scanLineFragments(r io.Reader, onFragment func(fragment string, complete bool)) error {
	buf := make([]byte, 64*1024)
	var pending []byte
	for {
		n, readErr := r.Read(buf)
		for i := range n {
			b := buf[i]
			pending = append(pending, b)
			if b == '\n' || b == '\r' {
				onFragment(string(pending), true)
				pending = pending[:0]
			} else if len(pending) > maxScanLineBytes {
				// The byte just read stays pending, so the last piece is never
				// empty.
				cut := lastRuneBoundary(pending[:maxScanLineBytes])
				onFragment(string(pending[:cut]), false)
				pending = pending[:copy(pending, pending[cut:])]
			}
		}
		if readErr != nil {
			if len(pending) > 0 {
				onFragment(string(pending), true)
			}
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

// reportRunResult maps the shell's wait result and parsed exit code onto the
// request hooks: a non-exit wait error is returned, a non-zero exit code is
// reported via OnExecuteError, and a clean run via OnExecuteComplete.
func reportRunResult(request *ExecuteCodeRequest, waitErr error, exitCode *int, startAt time.Time) error {
	var exitCodeErr exitCoder
	if waitErr != nil && !errors.As(waitErr, &exitCodeErr) {
		log.Error("bash session: wait: %v (command: %q)", waitErr, log.SanitizeCommand(request.Code))
		return waitErr
	}
	// A shell terminated by a signal (e.g. `kill -TERM $$`) never prints the
	// exit marker and reports ExitCode() == -1, which the >= 0 check above
	// skips. Take the code from the wait error so the run is reported as a
	// failure (exit_code -1) rather than as a successful completion.
	if exitCode == nil && exitCodeErr != nil {
		code := exitCodeErr.ExitCode()
		exitCode = &code
	}

	userExitCode := 0
	if exitCode != nil {
		userExitCode = *exitCode
	}

	if userExitCode != 0 {
		errMsg := fmt.Sprintf("command exited with code %d", userExitCode)
		if waitErr != nil {
			errMsg = waitErr.Error()
		}
		if request.Hooks.OnExecuteError != nil {
			request.Hooks.OnExecuteError(&execute.ErrorOutput{
				EName:     "CommandExecError",
				EValue:    strconv.Itoa(userExitCode),
				Traceback: []string{errMsg},
				ExitCode:  &userExitCode,
			})
		}
		log.Error("bash session: command error: %s (command: %q)", errMsg, log.SanitizeCommand(request.Code))
		return nil
	}

	if request.Hooks.OnExecuteComplete != nil {
		request.Hooks.OnExecuteComplete(time.Since(startAt))
	}

	return nil
}

// killProcessGroupOnDone invokes cancel if ctx is done before stop is called.
// stop blocks until both the watcher goroutine and any in-flight cancel
// callback (including mp.Cancel and any post-reap killRemaining scan) finish,
// so cleanup work cannot outlive the run that owns the process group even when
// context cancellation races normal command exit.
func killProcessGroupOnDone(ctx context.Context, cancel func()) (stop func()) {
	done := make(chan struct{})
	watcherDone := make(chan struct{})
	safego.Go(func() {
		defer close(watcherDone)
		select {
		case <-done:
		case <-ctx.Done():
			// Re-check done: the run may be returning concurrently, after
			// which the process group may already be reaped.
			select {
			case <-done:
				return
			default:
			}
			cancel()
		}
	})
	var once sync.Once
	return func() {
		once.Do(func() { close(done) })
		<-watcherDone
	}
}

func buildWrappedScript(command string, env map[string]string, cwd string, markers runMarkers) string {
	var b strings.Builder

	keys := make([]string, 0, len(env))
	for k := range env {
		v := env[k]
		if isValidEnvKey(k) && !envKeysNotPersisted[k] && len(v) <= maxPersistedEnvValueSize {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteString("export ")
		b.WriteString(k)
		b.WriteString("=")
		b.WriteString(shellEscape(env[k]))
		b.WriteString("\n")
	}

	if cwd != "" {
		// A directory removed since the last run must not leave the command
		// running in execd's own working directory.
		b.WriteString("cd ")
		b.WriteString(shellEscape(cwd))
		b.WriteString(" || exit\n")
	}

	b.WriteString(command)
	if !strings.HasSuffix(command, "\n") {
		b.WriteString("\n")
	}

	// stderr shares the pipe, so a set -x or set -v left on by the user would
	// echo the lines below, nonce included, and the trace would be read as
	// protocol. The options do not outlive the run anyway.
	b.WriteString("{ __USER_EXIT_CODE__=$?; set +xv; } 2>/dev/null\n")
	b.WriteString("printf \"%s\\n\" \"" + markers.envStart + "\"\n")
	b.WriteString("export -p\n")
	b.WriteString("printf \"%s\\n\" \"" + markers.envEnd + "\"\n")
	// Command substitution strips trailing newlines from `pwd`, so append a
	// sentinel inside it and remove only the sentinel and pwd's own trailing
	// newline. Keeping `pwd` instead of reading `$PWD` preserves the real
	// working directory even if the user unsets or overwrites PWD.
	b.WriteString("__SESSION_PWD__=$(pwd; printf x)\n")
	b.WriteString("__SESSION_PWD__=${__SESSION_PWD__%x}\n")
	b.WriteString("__SESSION_PWD__=${__SESSION_PWD__%\n}\n")
	// The pwd and the exit code share one line, so unless the pwd holds a
	// newline they are written at once and a background job's output cannot
	// fall between them.
	b.WriteString("printf \"" + markers.pwd + "%s" + markers.exitCode + "%s\\n\" \"$__SESSION_PWD__\" \"$__USER_EXIT_CODE__\"\n")
	b.WriteString("exit \"$__USER_EXIT_CODE__\"\n")

	return b.String()
}

// envKeysNotPersisted are not carried across runs (prompt/display vars).
var envKeysNotPersisted = map[string]bool{
	"PS1": true, "PS2": true, "PS3": true, "PS4": true,
	"PROMPT_COMMAND": true,
}

// maxPersistedEnvValueSize caps single env value length as a safeguard.
const maxPersistedEnvValueSize = 8 * 1024

func parseExportDump(lines []string) map[string]string {
	if len(lines) == 0 {
		return nil
	}
	env := make(map[string]string, len(lines))
	join := true
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if join {
			end, closed := exportRecordEnd(lines, i)
			if !closed {
				// Not a shell's output; read the rest line by line as before
				// instead of rescanning it for every later record.
				join = false
			} else if end > i {
				line = strings.Join(lines[i:end+1], "\n")
				i = end
			}
		}
		k, v, ok := parseExportLine(line)
		if !ok || envKeysNotPersisted[k] || len(v) > maxPersistedEnvValueSize {
			continue
		}
		env[k] = v
	}
	return env
}

// exportRecordEnd returns the index of the last line of the record that
// starts at lines[start]. dash and BusyBox ash print a value holding a newline
// verbatim inside single quotes, so the record continues until its quote
// closes; bash 3.2 does the same inside double quotes, also for records such
// as declare -rx that are not restored. Other lines are not records and stand
// alone. It reports false when the quote never closes.
func exportRecordEnd(lines []string, start int) (int, bool) {
	if !strings.HasPrefix(lines[start], "export ") && !strings.HasPrefix(lines[start], "declare -") {
		return start, true
	}
	q := scanShellQuotes(lines[start], quoteNone)
	for end := start; end < len(lines); end++ {
		if end > start {
			q = scanShellQuotes(lines[end], q)
		}
		if q == quoteNone {
			return end, true
		}
	}
	return 0, false
}

type quoteState int

const (
	quoteNone quoteState = iota
	quoteSingle
	quoteDouble
	quoteANSIC
)

// scanShellQuotes returns the quoting state after reading s from state q.
func scanShellQuotes(s string, q quoteState) quoteState {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch q {
		case quoteSingle:
			if c == '\'' {
				q = quoteNone
			}
		case quoteDouble, quoteANSIC:
			switch {
			case c == '\\':
				i++
			case q == quoteDouble && c == '"', q == quoteANSIC && c == '\'':
				q = quoteNone
			}
		default:
			switch c {
			case '\\':
				i++
			case '\'':
				q = quoteSingle
			case '"':
				q = quoteDouble
			case '$':
				if i+1 < len(s) && s[i+1] == '\'' {
					q = quoteANSIC
					i++
				}
			}
		}
	}
	return q
}

func parseExportLine(line string) (string, string, bool) {
	var rest string
	switch {
	case strings.HasPrefix(line, "declare -x "):
		rest = strings.TrimSpace(strings.TrimPrefix(line, "declare -x "))
	case strings.HasPrefix(line, "export "):
		rest = strings.TrimSpace(strings.TrimPrefix(line, "export "))
	default:
		return "", "", false
	}
	if rest == "" {
		return "", "", false
	}

	name, value := rest, ""
	if eq := strings.Index(rest, "="); eq >= 0 {
		name = rest[:eq]
		raw := rest[eq+1:]
		// Only a double-quoted value is a Go-compatible literal. A single-quoted
		// one is verbatim shell text: strconv.Unquote would read '\t' or '\\'
		// as a Go rune literal and turn it into a tab or a single backslash.
		// It also replaces invalid UTF-8, which bash 3.2 prints raw inside
		// double quotes, with U+FFFD.
		if unquoted, err := strconv.Unquote(raw); err == nil && strings.HasPrefix(raw, `"`) && utf8.ValidString(raw) {
			value = unquoted
		} else if unquoted, ok := unquoteShellWord(raw); ok {
			// POSIX shell word: a concatenation of '...' and "..." segments
			// possibly with backslash escapes outside quotes. bash writes
			// embedded quotes as '\'' while dash/BusyBox ash write '"'"',
			// and neither wraps the whole value in a single pair of quotes
			// when it starts or ends with a quote character.
			value = unquoted
		} else {
			// Malformed word (an unterminated quote): keep the previous
			// best-effort behavior.
			value = strings.Trim(raw, `"`)
		}
	}
	if !isValidEnvKey(name) {
		return "", "", false
	}
	return name, value, true
}

func shellEscape(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

// unquoteShellWord decodes a concatenation of POSIX shell word segments as
// produced by `export -p` across bash, zsh, dash, and BusyBox ash. It returns
// the raw value and true on success, or ("", false) when input is not a
// well-formed shell word (unterminated quote, dangling backslash, etc.).
//
// Recognized segments:
//   - '...'          Verbatim single-quoted content (no escapes allowed).
//   - "..."          Double-quoted content with POSIX escapes: \\ \" \$ \` \newline.
//   - \c             Backslash-escaped character outside quotes.
//   - any other rune Literal character.
func unquoteShellWord(raw string) (string, bool) {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); {
		switch raw[i] {
		case '\'':
			end := strings.IndexByte(raw[i+1:], '\'')
			if end < 0 {
				return "", false
			}
			b.WriteString(raw[i+1 : i+1+end])
			i += 1 + end + 1
		case '"':
			j := i + 1
			for j < len(raw) && raw[j] != '"' {
				if raw[j] == '\\' && j+1 < len(raw) {
					next := raw[j+1]
					switch next {
					case '\\', '"', '$', '`':
						b.WriteByte(next)
						j += 2
						continue
					case '\n':
						j += 2
						continue
					}
				}
				b.WriteByte(raw[j])
				j++
			}
			if j >= len(raw) {
				return "", false
			}
			i = j + 1
		case '\\':
			if i+1 >= len(raw) {
				return "", false
			}
			b.WriteByte(raw[i+1])
			i += 2
		case '$':
			next, ok := decodeDollarSegment(&b, raw, i)
			if !ok {
				return "", false
			}
			i = next
		default:
			b.WriteByte(raw[i])
			i++
		}
	}
	return b.String(), true
}

// decodeDollarSegment decodes the word segment starting with the '$' at
// raw[i] into b and returns the index after it. bash writes values holding
// control characters (newline, tab, CR, ...) as ANSI-C quoted $'...'
// segments; any other '$' is a literal character.
func decodeDollarSegment(b *strings.Builder, raw string, i int) (int, bool) {
	if !strings.HasPrefix(raw[i+1:], "'") {
		b.WriteByte('$')
		return i + 1, true
	}
	for j := i + 2; j < len(raw); j++ {
		switch c := raw[j]; {
		case c == '\'':
			return j + 1, true
		case c != '\\':
			b.WriteByte(c)
		case j+1 == len(raw):
			return 0, false
		default:
			j++
			if v, ok := ansiCEscapes[raw[j]]; ok {
				b.WriteByte(v)
			} else if v, n := octalEscape(raw[j:]); n > 0 {
				b.WriteByte(v)
				j += n - 1
			} else {
				b.WriteByte('\\')
				b.WriteByte(raw[j])
			}
		}
	}
	return 0, false
}

// ansiCEscapes are bash's single-character ANSI-C escapes. Together with
// \NNN octal they cover everything bash's export -p emits: it prints every
// other byte that needs quoting as an octal escape.
var ansiCEscapes = map[byte]byte{
	'a': '\a', 'b': '\b', 'e': 0x1b, 'E': 0x1b, 'f': '\f', 'n': '\n',
	'r': '\r', 't': '\t', 'v': '\v', '\\': '\\', '\'': '\'', '"': '"', '?': '?',
}

// octalEscape decodes the one to three octal digits at the start of s.
func octalEscape(s string) (byte, int) {
	v, n := 0, 0
	for n < 3 && n < len(s) && s[n] >= '0' && s[n] <= '7' {
		v = v*8 + int(s[n]-'0')
		n++
	}
	return byte(v), n
}

func isValidEnvKey(key string) bool {
	if key == "" {
		return false
	}

	for i, r := range key {
		if i == 0 {
			if (r < 'A' || (r > 'Z' && r < 'a') || r > 'z') && r != '_' {
				return false
			}
			continue
		}
		if (r < 'A' || (r > 'Z' && r < 'a') || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}

	return true
}

func copyEnvMap(src map[string]string) map[string]string {
	if src == nil {
		return map[string]string{}
	}

	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func splitEnvPair(kv string) (string, string, bool) {
	parts := strings.SplitN(kv, "=", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	if !isValidEnvKey(parts[0]) {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// interrupt stops every active run and keeps the session, so the next run
// still sees its environment and working directory.
func (s *bashSession) interrupt() {
	s.mu.Lock()
	s.interrupts++
	cancels := s.snapshotRunCancelsLocked()
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (s *bashSession) close() error {
	s.mu.Lock()
	cancels := s.snapshotRunCancelsLocked()
	s.activeRuns = nil
	s.started = false
	s.env = nil
	s.cwd = ""
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return nil
}

func uuidString() string {
	return uuid.New().String()
}
