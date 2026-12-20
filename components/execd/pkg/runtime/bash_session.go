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
	"syscall"
	"time"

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
	exitMarkerPrefix   = "__EXIT_CODE__:"
	pwdMarkerPrefix    = "__PWD__:"
)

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

// trackRunProcess records a run's process group. interrupts is the count the
// run saw when it started.
func (s *bashSession) trackRunProcess(pid int, interrupts uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.interrupts != interrupts {
		// close() or interrupt() ran after this run passed its started check,
		// so nothing else will stop this process group.
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
			log.Warn("bash session: kill process group %d started after close or interrupt: %v", pid, err)
		}
		return
	}
	if s.runPids == nil {
		s.runPids = make(map[int]struct{})
	}
	s.runPids[pid] = struct{}{}
}

func (s *bashSession) untrackRunProcess(pid int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runPids, pid)
}

// detachRun hands a returned run's process group and stdout pipe to the
// session while background jobs still hold the pipe. It reports false, after
// killing the group, if the session was closed in the meantime; the caller then
// keeps ownership of the pipe.
func (s *bashSession) detachRun(pid int, stdout *os.File) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
			log.Warn("bash session: kill process group %d after close: %v", pid, err)
		}
		return false
	}
	// A job can leave the run's process group (`setsid cmd &`) and still hold
	// the pipe. If the group is already empty, track only the pipe: its pid
	// could be reused as an unrelated group leader before the job ends, and
	// close() must not SIGKILL that group.
	pgid := pid
	if err := syscall.Kill(-pid, 0); errors.Is(err, syscall.ESRCH) {
		pgid = 0
	}
	if s.detached == nil {
		s.detached = make(map[*os.File]int)
	}
	s.detached[stdout] = pgid
	return true
}

// releaseDetachedRun drops a detached run once its pipe is drained to EOF (the
// jobs are gone) or closed by close().
func (s *bashSession) releaseDetachedRun(stdout *os.File) {
	s.mu.Lock()
	delete(s.detached, stdout)
	s.mu.Unlock()
	_ = stdout.Close()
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

	// The per-run nonce keeps user output from forging the final wrapper line.
	exitMarker := exitMarkerPrefix + uuidString() + ":"
	script := buildWrappedScript(request.Code, envSnapshot, cwd, exitMarker)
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

	mp, err := launchManaged(cmd)
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		log.Error("bash session: start %s: %v (command: %q)", shell, err, log.SanitizeCommand(request.Code))
		return fmt.Errorf("start %s: %w", shell, err)
	}
	// The child holds its own copy of the write end; closing ours lets the
	// scanner below see EOF as soon as the child (and its descendants that
	// inherited stdout) exit.
	_ = stdoutW.Close()
	closeStdout := true
	defer func() {
		if closeStdout {
			_ = stdoutR.Close()
		}
	}()
	runPid := cmd.Process.Pid
	s.trackRunProcess(runPid, interrupts)
	defer s.untrackRunProcess(runPid)

	stopGroupKill := killProcessGroupOnDone(ctx, cmd.Process.Pid)
	defer stopGroupKill()

	var (
		envLines []string
		pwdLine  string
		exitCode *int
		inEnv    bool
	)
	// Env-dump records are reassembled from raw fragment bytes and only
	// finalized on LF: values may contain literal CR bytes (dash quotes them
	// verbatim), so CR-split fragments must be joined before parseExportLine
	// sees a record.
	var envRecord strings.Builder
	flushEnvRecord := func() {
		if envRecord.Len() == 0 {
			return
		}
		envLines = append(envLines, strings.TrimSuffix(envRecord.String(), "\n"))
		envRecord.Reset()
	}

	emit := func(fragment string) {
		if request.Hooks.OnExecuteStdout != nil {
			request.Hooks.OnExecuteStdout(fragment)
		}
	}

	// handleFragment forwards user output while intercepting the wrapper's
	// protocol lines. The wrapper prints the env-dump marker on its own line,
	// so user output that lacks a trailing newline merges with the marker
	// line; stripping the marker suffix keeps that output byte-exact.
	handleFragment := func(fragment string) {
		content := lineContent(fragment)
		switch {
		case content == envDumpStartMarker:
			inEnv = true
			return
		case strings.HasSuffix(content, envDumpStartMarker):
			inEnv = true
			if prefix := strings.TrimSuffix(content, envDumpStartMarker); prefix != "" {
				emit(prefix)
			}
			return
		case content == envDumpEndMarker:
			inEnv = false
			return
		case exitCode == nil && strings.HasPrefix(content, exitMarker):
			if code, err := strconv.Atoi(strings.TrimPrefix(content, exitMarker)); err == nil {
				exitCode = &code //nolint:ineffassign
			}
			return
		case strings.HasPrefix(content, pwdMarkerPrefix):
			pwdLine = strings.TrimPrefix(content, pwdMarkerPrefix)
			return
		}
		if inEnv {
			envRecord.WriteString(fragment)
			if strings.HasSuffix(fragment, "\n") {
				flushEnvRecord()
			}
			return
		}
		emit(fragment)
	}

	waitErr, scanErr, detached := s.collectRunOutput(mp, stdoutR, runPid, handleFragment)
	if detached {
		closeStdout = false
	}
	if inEnv {
		// The run was killed before the dump ended. A partial dump must not
		// replace the session environment.
		envLines = nil
	}

	if scanErr != nil {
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

	s.applyRunState(envLines, pwdLine)

	return reportRunResult(request, waitErr, exitCode, startAt)
}

// applyRunState stores the environment and working directory the wrapper
// dumped at the end of a run, so the next run starts from them.
func (s *bashSession) applyRunState(envLines []string, pwdLine string) {
	updatedEnv := parseExportDump(envLines)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(updatedEnv) > 0 {
		s.env = updatedEnv
	}
	if pwdLine != "" {
		s.cwd = pwdLine
	}
}

// collectRunOutput feeds the run's stdout to handleFragment and waits for the
// shell to exit. If background jobs that inherited stdout keep the pipe open
// after the shell exits, the remaining output is drained briefly and the pipe
// is handed to the session. detached reports that the
// session now owns stdoutR, so the caller must not close it.
func (s *bashSession) collectRunOutput(
	mp *managedProcess,
	stdoutR *os.File,
	runPid int,
	handleFragment func(fragment string),
) (waitErr, scanErr error, detached bool) {
	// carry holds the tail of an unfinished piece of a long line: the wrapper's
	// env-dump marker follows output that lacks a trailing newline on the same
	// line, so it can be split across two pieces. The scanner always passes
	// another fragment after an unfinished piece, so carry is never left over.
	var carry string
	stdout := &sessionOutputReader{file: stdoutR}
	scanDone := make(chan error, 1)
	safego.Go(func() {
		scanDone <- scanLineFragments(stdout, func(fragment string, complete bool) {
			fragment = carry + fragment
			carry = ""
			if !complete {
				fragment, carry = holdBackMarkerPrefix(fragment, envDumpStartMarker)
			}
			handleFragment(fragment)
		})
	})

	waitErr = mp.Wait()

	select {
	case scanErr = <-scanDone:
	default:
		// The shell has exited, so the pipe stays open only for background
		// jobs that inherited stdout (`server &`). That holds whether or not
		// the wrapper printed its exit marker: a shell killed by a signal never
		// does. The jobs must not hold the run open until they exit or the run
		// times out; output they write shortly after (e.g. a `>(tee)`
		// flushing) is kept.
		stdout.startDrain()
		scanErr = <-scanDone
		if errors.Is(scanErr, os.ErrDeadlineExceeded) {
			scanErr = nil
			// Keep draining instead of closing: a closed read end would kill
			// the jobs with SIGPIPE on their next write. The session keeps
			// ownership of the jobs and the drain, so close() still ends them.
			_ = stdoutR.SetReadDeadline(time.Time{})
			if s.detachRun(runPid, stdoutR) {
				detached = true
				safego.Go(func() {
					_, _ = io.Copy(io.Discard, stdoutR)
					s.releaseDetachedRun(stdoutR)
				})
			}
		}
	}
	return waitErr, scanErr, detached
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

// lineContent strips the single line-ending byte from a fragment produced by
// scanLineFragments; unterminated fragments are returned unchanged.
func lineContent(fragment string) string {
	if fragment == "" {
		return ""
	}
	if c := fragment[len(fragment)-1]; c == '\n' || c == '\r' {
		return fragment[:len(fragment)-1]
	}
	return fragment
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

// killProcessGroupOnDone kills pid's process group, as close() does, if ctx is
// done before stop is called. exec.CommandContext only kills the leader, and
// children holding the output pipe would keep the run blocked until they exit.
func killProcessGroupOnDone(ctx context.Context, pid int) (stop func()) {
	done := make(chan struct{})
	safego.Go(func() {
		select {
		case <-done:
		case <-ctx.Done():
			// Re-check done: the run may be returning concurrently, after
			// which -pid may name a recycled process group.
			select {
			case <-done:
				return
			default:
			}
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	})
	return func() { close(done) }
}

func buildWrappedScript(command string, env map[string]string, cwd, exitMarker string) string {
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

	b.WriteString("__USER_EXIT_CODE__=$?\n")
	b.WriteString("printf \"%s\\n\" \"" + envDumpStartMarker + "\"\n")
	b.WriteString("export -p\n")
	b.WriteString("printf \"%s\\n\" \"" + envDumpEndMarker + "\"\n")
	b.WriteString("printf \"" + pwdMarkerPrefix + "%s\\n\" \"$(pwd)\"\n")
	b.WriteString("printf \"" + exitMarker + "%s\\n\" \"$__USER_EXIT_CODE__\"\n")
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
	defer s.mu.Unlock()
	s.interrupts++
	s.killRunsLocked()
}

func (s *bashSession) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.killRunsLocked()
	s.runPids = nil
	detached := s.detached
	s.detached = nil
	s.started = false
	s.env = nil
	s.cwd = ""
	for stdout, pgid := range detached {
		if pgid > 0 {
			if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil {
				log.Warn("bash session: kill background jobs of group %d: %v (they may have already exited)", pgid, err)
			}
		}
		// Unblocks the drain goroutine even if a job left the group.
		_ = stdout.Close()
	}
	return nil
}

// killRunsLocked kills the process group of every active run. s.mu must be held.
func (s *bashSession) killRunsLocked() {
	for pid := range s.runPids {
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
			log.Warn("bash session: kill process group %d: %v (process may have already exited)", pid, err)
		}
	}
}

func uuidString() string {
	return uuid.New().String()
}

const (
	// sessionDrainIdle ends a run once the shell has exited and its stdout has
	// been quiet this long; sessionDrainMax bounds the wait for a chatty job.
	sessionDrainIdle = 100 * time.Millisecond
	sessionDrainMax  = 2 * time.Second
)

// sessionOutputReader reads a run's stdout pipe. After startDrain, every read
// is bounded by an idle deadline (and an overall cap), so descendants that
// still hold the pipe cannot keep the run open.
type sessionOutputReader struct {
	file       *os.File
	mu         sync.Mutex
	drainUntil time.Time

	// queued counts the bytes that were already in the pipe when the drain
	// deadline first expired; they are still read (only by Read's goroutine).
	queued      int
	queuedKnown bool
}

func (r *sessionOutputReader) startDrain() {
	r.mu.Lock()
	r.drainUntil = time.Now().Add(sessionDrainMax)
	r.mu.Unlock()
	r.armDeadline()
}

func (r *sessionOutputReader) armDeadline() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drainUntil.IsZero() {
		return
	}
	deadline := time.Now().Add(sessionDrainIdle)
	if deadline.After(r.drainUntil) {
		deadline = r.drainUntil
	}
	_ = r.file.SetReadDeadline(deadline)
}

func (r *sessionOutputReader) Read(p []byte) (int, error) {
	r.armDeadline()
	n, err := r.file.Read(p)
	if n == 0 && errors.Is(err, os.ErrDeadlineExceeded) {
		return r.readQueued(p)
	}
	return n, err
}

// readQueued returns bytes that were already buffered in the pipe when the
// deadline expired. An expired deadline fails a read even if data is waiting,
// and the shell has exited by then, so that data includes the end of the
// foreground output (e.g. an EXIT trap that ran after the exit marker while a
// slow stdout hook held up the reader).
func (r *sessionOutputReader) readQueued(p []byte) (int, error) {
	if !r.queuedKnown {
		r.queuedKnown = true
		r.queued = pipeQueuedBytes(r.file)
	}
	if r.queued <= 0 {
		return 0, os.ErrDeadlineExceeded
	}
	if len(p) > r.queued {
		p = p[:r.queued]
	}
	// The bytes are already in the pipe, so this read does not block.
	_ = r.file.SetReadDeadline(time.Time{})
	n, err := r.file.Read(p)
	r.queued -= n
	return n, err
}
