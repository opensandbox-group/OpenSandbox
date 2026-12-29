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
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/internal/safego"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"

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

	tmp, err := filepath.Abs(os.TempDir())
	if err != nil {
		return fmt.Errorf("resolve session temp directory: %w", err)
	}
	dir, err := os.MkdirTemp(tmp, "execd_bash_*")
	if err != nil {
		return fmt.Errorf("create session directory: %w", err)
	}
	defer os.Remove(dir)

	// Open the FIFO by absolute path only for the state dump. Reserving a
	// descriptor across eval can overwrite a user's FD before an EXIT trap.
	statePath := filepath.Join(dir, "state")
	if err := unix.Mkfifo(statePath, 0o600); err != nil {
		return fmt.Errorf("create session state FIFO: %w", err)
	}
	defer os.Remove(statePath)
	// Opening both ends keeps the reader from seeing EOF before the
	// shell opens the FIFO, without blocking startup on a writer.
	stateHold, err := os.OpenFile(statePath, os.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open session state FIFO: %w", err)
	}
	defer stateHold.Close()
	stateR, err := os.Open(statePath)
	if err != nil {
		return fmt.Errorf("open session state reader: %w", err)
	}
	defer stateR.Close()

	script := buildWrappedScript(request.Code, envSnapshot, cwd, statePath)
	scriptPath := filepath.Join(dir, "run.sh")
	defer os.Remove(scriptPath)
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		return fmt.Errorf("write script file: %w", err)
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
	defer stdoutR.Close()
	cmd.Stdout = stdoutW
	cmd.Stderr = stdoutW

	groupTracker := newBashSessionGroupTracker(stdoutR)
	mp, err := launchManaged(cmd, groupTracker.preReapOption(cmd))
	if err != nil {
		groupTracker.close()
		_ = stdoutW.Close()
		log.Error("bash session: start %s: %v (command: %q)", shell, err, log.SanitizeCommand(request.Code))
		return fmt.Errorf("start %s: %w", shell, err)
	}
	// The child holds its own copy of the write end; closing ours lets the
	// scanner below see EOF as soon as the child (and its descendants that
	// inherited stdout) exit.
	_ = stdoutW.Close()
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
		_ = stateR.SetReadDeadline(time.Now())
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

	finishState := startBashSessionStateReader(stateR, stateHold)
	scanErr := scanLineFragments(stdoutR, func(fragment string, _ bool) {
		if request.Hooks.OnExecuteStdout != nil {
			request.Hooks.OnExecuteStdout(fragment)
		}
	})

	waitErr := mp.Wait()
	state, stateErr := finishState()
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

	exitCode := state.exitCode
	if exitCode == nil && mp.ExitCode() >= 0 {
		code := mp.ExitCode()
		exitCode = &code
	}

	if !terminated.Load() {
		if stateErr != nil {
			return fmt.Errorf("read session state: %w", stateErr)
		}
		updatedEnv := parseExportDump(state.envLines)
		s.mu.Lock()
		if s.started {
			if len(updatedEnv) > 0 {
				s.env = updatedEnv
			}
			if state.cwd != "" {
				s.cwd = state.cwd
			}
		}
		s.mu.Unlock()
	}

	return reportRunResult(request, waitErr, exitCode, startAt)
}

type bashSessionState struct {
	envLines []string
	cwd      string
	exitCode *int
}

// Drain the state pipe while stdout is being streamed: an export dump
// can exceed pipe capacity while the shell still holds stdout open.
// Call the returned function once, after the shell has been reaped.
func startBashSessionStateReader(stateR, stateHold *os.File) func() (bashSessionState, error) {
	var state bashSessionState
	var stateErr error
	stateDone := make(chan struct{})
	safego.Go(func() {
		defer close(stateDone)
		state, stateErr = readBashSessionState(stateR)
		if stateErr != nil {
			_ = stateR.Close()
		}
	})
	return func() (bashSessionState, error) {
		// Closing execd's last writer after the shell exits
		// lets the reader drain queued bytes and see EOF even on early exit.
		_ = stateHold.Close()
		<-stateDone
		return state, stateErr
	}
}

// Shell variables and paths cannot contain NUL. Keep newlines and carriage
// returns in paths, removing only the LF written by pwd.
func readBashSessionState(r io.Reader) (bashSessionState, error) {
	reader := bufio.NewReader(r)
	var fields [3]string
	for i := range fields {
		field, err := reader.ReadString(0)
		if errors.Is(err, io.EOF) {
			return bashSessionState{}, nil
		}
		if err != nil {
			return bashSessionState{}, err
		}
		fields[i] = strings.TrimSuffix(field, "\x00")
	}
	status, complete := strings.CutSuffix(fields[2], "\n")
	if !complete {
		return bashSessionState{}, nil
	}
	code, err := strconv.Atoi(status)
	if err != nil {
		return bashSessionState{}, err
	}
	return bashSessionState{
		envLines: strings.Split(strings.TrimSuffix(fields[0], "\n"), "\n"),
		cwd:      strings.TrimSuffix(fields[1], "\n"),
		exitCode: &code,
	}, nil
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

func buildWrappedScript(command string, env map[string]string, cwd, statePath string) string {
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

	// As in isolated sessions, eval parses the quoted script one command at
	// a time in this shell. A brace group would parse aliases before they
	// are defined.
	b.WriteString("\\command eval ")
	b.WriteString(shellEscape("\n" + command))
	b.WriteString("\n")
	stateTarget := shellEscape(statePath)
	b.WriteString(`{ __USER_EXIT_CODE__=$?; set +x; } 2>/dev/null
command test -p ` + stateTarget + ` || exit 1
`)
	// A group redirect would also send the user's DEBUG trap output
	// into the FIFO before each command, corrupting the state fields.
	redirect := " >" + stateTarget + " || exit 1\n"
	b.WriteString("export -p" + redirect)
	b.WriteString(`command printf '\000'` + redirect)
	b.WriteString("command pwd" + redirect)
	b.WriteString(`command printf '\000%s\n\000' "$__USER_EXIT_CODE__"` + redirect)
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
	for _, line := range lines {
		k, v, ok := parseExportLine(line)
		if !ok || envKeysNotPersisted[k] || len(v) > maxPersistedEnvValueSize {
			continue
		}
		env[k] = v
	}
	return env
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
		if unquoted, err := strconv.Unquote(raw); err == nil && strings.HasPrefix(raw, `"`) {
			value = unquoted
		} else if unquoted, ok := unquoteShellWord(raw); ok {
			// POSIX shell word: a concatenation of '...' and "..." segments
			// possibly with backslash escapes outside quotes. bash writes
			// embedded quotes as '\'' while dash/BusyBox ash write '"'"',
			// and neither wraps the whole value in a single pair of quotes
			// when it starts or ends with a quote character.
			value = unquoted
		} else {
			// Preserve the previous best-effort behavior for shell-specific
			// formats such as Bash ANSI-C quoting.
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
		default:
			b.WriteByte(raw[i])
			i++
		}
	}
	return b.String(), true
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
