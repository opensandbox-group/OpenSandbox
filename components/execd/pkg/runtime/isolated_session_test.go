// Copyright 2026 The OpenSandbox Authors

//go:build !windows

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

package runtime

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
)

// stubIsolator returns Available=true but Wrap is a no-op (for happy-path tests).
type stubIsolator struct {
	available bool
	caps      isolation.Capabilities
}

func (s *stubIsolator) Name() string                                    { return "stub" }
func (s *stubIsolator) Available() bool                                 { return s.available }
func (s *stubIsolator) Capabilities() isolation.Capabilities            { return s.caps }
func (s *stubIsolator) Wrap(_ *exec.Cmd, _ isolation.WrapOptions) error { return nil }
func (s *stubIsolator) WrapWithLifecycle(
	cmd *exec.Cmd,
	opts isolation.WrapOptions,
) (isolation.WorkloadLifecycle, error) {
	if err := s.Wrap(cmd, opts); err != nil {
		return nil, err
	}
	return newStubWorkloadLifecycle(cmd), nil
}

type stubWorkloadLifecycle struct {
	// cmd is the unwrapped shell, which is therefore also the workload and
	// leads its own process group.
	cmd  *exec.Cmd
	done chan struct{}
	once sync.Once
}

func newStubWorkloadLifecycle(cmd *exec.Cmd) *stubWorkloadLifecycle {
	return &stubWorkloadLifecycle{cmd: cmd, done: make(chan struct{})}
}

func (s *stubWorkloadLifecycle) WaitForIdentity(context.Context) (isolation.WorkloadIdentity, error) {
	return isolation.WorkloadIdentity{
		PID:                   s.cmd.Process.Pid,
		SandboxPID:            1,
		NetNamespaceID:        1,
		ProcessStartTimeTicks: 1,
	}, nil
}
func (*stubWorkloadLifecycle) MarkReady() error { return nil }
func (s *stubWorkloadLifecycle) Abort() {
	s.once.Do(func() {
		close(s.done)
	})
}
func (s *stubWorkloadLifecycle) DrainDone() <-chan struct{} { return s.done }
func (*stubWorkloadLifecycle) DrainError() error            { return nil }
func (*stubWorkloadLifecycle) ExitCode() (int, bool)        { return 0, true }
func (s *stubWorkloadLifecycle) Close() error {
	s.Abort()
	return nil
}

func newStubIsolator() *stubIsolator {
	return &stubIsolator{
		available: true,
		caps: isolation.Capabilities{
			Available:              true,
			Isolator:               "stub",
			SetprivAvailable:       true,
			SetprivSwitchAvailable: true,
			SetprivNetAvailable:    true,
			UsernsAvailable:        true,
			UsernsNetAvailable:     true,
		},
	}
}

func newTestRunner(t *testing.T) *IsolatedRunner {
	t.Helper()
	ctrl := NewController("", "")
	mgr, err := isolation.NewUpperManager(t.TempDir(), 8<<30)
	if err != nil {
		t.Fatal(err)
	}
	return &IsolatedRunner{
		ctrl:     ctrl,
		isolator: newStubIsolator(),
		upperMgr: mgr,
	}
}

func TestNewIsolatedRunner(t *testing.T) {
	runner := newTestRunner(t)
	if runner == nil {
		t.Fatal("runner is nil")
	}
	if !runner.Available() {
		t.Error("runner should be available with stub isolator")
	}
}

func TestCreateIsolatedSession_RejectsOnlyUnavailableUidMode(t *testing.T) {
	customUID := uint32(424242)
	tests := []struct {
		name              string
		mode              string
		setprivAvailable  bool
		identityAvailable bool
		usernsAvailable   bool
		uid               *uint32
		wantUnavailable   bool
	}{
		{name: "setpriv supported", mode: "setpriv", setprivAvailable: true},
		{name: "setpriv custom identity supported", mode: "setpriv", setprivAvailable: true, identityAvailable: true, uid: &customUID},
		{name: "setpriv custom identity unsupported", mode: "setpriv", setprivAvailable: true, uid: &customUID, wantUnavailable: true},
		{name: "setpriv unsupported", mode: "setpriv", usernsAvailable: true, wantUnavailable: true},
		{name: "default setpriv unsupported", mode: "", usernsAvailable: true, wantUnavailable: true},
		{name: "userns supported", mode: "userns", usernsAvailable: true},
		{name: "userns unsupported", mode: "userns", setprivAvailable: true, wantUnavailable: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := newTestRunner(t)
			stub := runner.isolator.(*stubIsolator)
			stub.caps.SetprivAvailable = tt.setprivAvailable
			stub.caps.SetprivSwitchAvailable = tt.identityAvailable
			stub.caps.UsernsAvailable = tt.usernsAvailable

			opts := &IsolatedSessionOptions{
				WorkspacePath: filepath.Join(t.TempDir(), "workspace"),
				WorkspaceMode: "rw",
				UidMode:       tt.mode,
				Uid:           tt.uid,
			}
			id, err := runner.CreateIsolatedSession(opts)
			if tt.wantUnavailable {
				if !errors.Is(err, ErrUidModeUnavailable) {
					t.Fatalf("error = %v, want ErrUidModeUnavailable", err)
				}
				if id != "" {
					t.Errorf("session id = %q, want empty", id)
				}
				return
			}

			if err != nil {
				t.Fatalf("CreateIsolatedSession: %v", err)
			}
			defer runner.DeleteIsolatedSession(id)
		})
	}
}

func TestValidateUidModeAvailable_RejectsUnknownMode(t *testing.T) {
	runner := newTestRunner(t)
	err := runner.validateUidModeAvailable(&IsolatedSessionOptions{UidMode: "bogus"})
	if !errors.Is(err, ErrUidModeUnavailable) {
		t.Fatalf("error = %v, want ErrUidModeUnavailable", err)
	}
}

func TestValidateUidModeAvailable_EmptyModeUsesSetpriv(t *testing.T) {
	runner := newTestRunner(t)
	stub := runner.isolator.(*stubIsolator)
	stub.caps.SetprivAvailable = false
	stub.caps.UsernsAvailable = true

	err := runner.validateUidModeAvailable(&IsolatedSessionOptions{})
	if !errors.Is(err, ErrUidModeUnavailable) {
		t.Fatalf("error = %v, want ErrUidModeUnavailable", err)
	}
}

func TestSetprivIdentitySwitchRequired(t *testing.T) {
	currentUID, currentGID := uint32(1000), uint32(1001)
	otherUID, otherGID := uint32(2000), uint32(2001)
	tests := []struct {
		name string
		opts *IsolatedSessionOptions
		want bool
	}{
		{name: "omitted identity", opts: &IsolatedSessionOptions{}},
		{name: "same identity", opts: &IsolatedSessionOptions{Uid: &currentUID, Gid: &currentGID}},
		{name: "different uid", opts: &IsolatedSessionOptions{Uid: &otherUID}, want: true},
		{name: "different gid", opts: &IsolatedSessionOptions{Gid: &otherGID}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := setprivIdentitySwitchRequired(tt.opts, currentUID, currentGID); got != tt.want {
				t.Errorf("setprivIdentitySwitchRequired() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsolatedSession_FallsBackToSh(t *testing.T) {
	useShOnlyPath(t)

	runner := newTestRunner(t)
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: filepath.Join(t.TempDir(), "workspace"),
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatalf("CreateIsolatedSession: %v", err)
	}
	defer runner.DeleteIsolatedSession(id)

	var lines []string
	err = runner.RunInIsolatedSession(context.Background(), id, "printf 'fallback_isolated\\n'", nil, func(line string) {
		lines = append(lines, line)
	})
	if err != nil {
		t.Fatalf("RunInIsolatedSession: %v", err)
	}
	if len(lines) != 1 || lines[0] != "fallback_isolated" {
		t.Fatalf("output = %v, want [fallback_isolated]", lines)
	}
}

func TestCreateIsolatedSession_HappyPath(t *testing.T) {
	runner := newTestRunner(t)

	opts := &IsolatedSessionOptions{
		Profile:       "strict",
		WorkspacePath: filepath.Join(t.TempDir(), "workspace"),
		WorkspaceMode: "rw",
	}

	id, err := runner.CreateIsolatedSession(opts)
	if err != nil {
		t.Fatalf("CreateIsolatedSession: %v", err)
	}
	if id == "" {
		t.Error("expected non-empty session ID")
	}

	s := runner.lookup(id)
	if s == nil {
		t.Fatal("session not found after create")
	}
	if s.opts.Profile != "strict" {
		t.Errorf("profile = %q, want strict", s.opts.Profile)
	}

	if err := runner.DeleteIsolatedSession(id); err != nil {
		t.Errorf("DeleteIsolatedSession: %v", err)
	}
}

func TestGetIsolatedSession_NotFound(t *testing.T) {
	runner := newTestRunner(t)
	_, err := runner.GetIsolatedSession("nonexistent")
	if err != ErrContextNotFound {
		t.Errorf("expected ErrContextNotFound, got %v", err)
	}
}

func TestGetIsolatedSession_Found(t *testing.T) {
	runner := newTestRunner(t)

	opts := &IsolatedSessionOptions{
		Profile:       "balanced",
		WorkspacePath: filepath.Join(t.TempDir(), "ws"),
		WorkspaceMode: "overlay",
	}

	id, err := runner.CreateIsolatedSession(opts)
	if err != nil {
		t.Fatal(err)
	}

	state, err := runner.GetIsolatedSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != "active" {
		t.Errorf("status = %q, want active", state.Status)
	}
	if state.CreatedAt.IsZero() {
		t.Error("CreatedAt is zero")
	}

	runner.DeleteIsolatedSession(id)
}

// TestGetIsolatedSession_ReturnsCreationParams verifies GetIsolatedSession
// echoes back the parameters the session was created with, so a
// stateless client (that only holds the sessionId) can rebuild a session
// handle without needing to have retained the original create request.
func TestGetIsolatedSession_ReturnsCreationParams(t *testing.T) {
	runner := newTestRunner(t)

	// Extend the runner's writable allowlist so a bind can be validated.
	bindSrc := filepath.Join(t.TempDir(), "bind-src")
	if err := os.MkdirAll(bindSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	extraDir := filepath.Join(t.TempDir(), "extra")
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runner.allowedWritable = []string{bindSrc, extraDir}

	shareNet := true
	uid := uint32(1234)
	gid := uint32(5678)

	opts := &IsolatedSessionOptions{
		Profile:            "balanced",
		WorkspacePath:      filepath.Join(t.TempDir(), "ws"),
		WorkspaceMode:      "overlay",
		ExtraWritable:      []string{extraDir},
		Binds:              []isolation.BindMount{{Source: bindSrc, Dest: "/mnt/in", ReadOnly: true}},
		ShareNet:           &shareNet,
		EnvPassthroughMode: "allow",
		EnvPassthroughKeys: []string{"HOME", "PATH"},
		Uid:                &uid,
		Gid:                &gid,
		UidMode:            "setpriv",
		IdleTimeoutSeconds: 900,
	}

	id, err := runner.CreateIsolatedSession(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.DeleteIsolatedSession(id)

	state, err := runner.GetIsolatedSession(id)
	if err != nil {
		t.Fatal(err)
	}

	if state.Profile != "balanced" {
		t.Errorf("Profile = %q, want balanced", state.Profile)
	}
	if len(state.Overlays) != 1 {
		t.Fatalf("Overlays len = %d, want 1", len(state.Overlays))
	}
	if state.Overlays[0].Path == "" {
		t.Error("Overlays[0].Path is empty")
	}
	if state.Overlays[0].Mode != "overlay" {
		t.Errorf("Overlays[0].Mode = %q, want overlay", state.Overlays[0].Mode)
	}
	if state.Overlays[0].Persist == nil || !*state.Overlays[0].Persist {
		t.Error("Overlays[0].Persist not defaulted to true")
	}
	if len(state.ExtraWritable) != 1 {
		t.Errorf("ExtraWritable len = %d, want 1", len(state.ExtraWritable))
	}
	if len(state.Binds) != 1 || state.Binds[0].Dest != "/mnt/in" || !state.Binds[0].ReadOnly {
		t.Errorf("Binds = %+v, want [{Source:%s Dest:/mnt/in ReadOnly:true}]", state.Binds, bindSrc)
	}
	if state.ShareNet == nil || !*state.ShareNet {
		t.Error("ShareNet not echoed")
	}
	if state.EnvPassthroughMode != "allow" {
		t.Errorf("EnvPassthroughMode = %q, want allow", state.EnvPassthroughMode)
	}
	if len(state.EnvPassthroughKeys) != 2 {
		t.Errorf("EnvPassthroughKeys len = %d, want 2", len(state.EnvPassthroughKeys))
	}
	if state.Uid == nil || *state.Uid != 1234 {
		t.Errorf("Uid = %v, want 1234", state.Uid)
	}
	if state.Gid == nil || *state.Gid != 5678 {
		t.Errorf("Gid = %v, want 5678", state.Gid)
	}
	if state.UidMode != "setpriv" {
		t.Errorf("UidMode = %q, want setpriv", state.UidMode)
	}
	if state.IdleTimeoutSeconds != 900 {
		t.Errorf("IdleTimeoutSeconds = %d, want 900", state.IdleTimeoutSeconds)
	}
	if state.IdleRemainingSeconds == nil {
		t.Error("IdleRemainingSeconds nil despite IdleTimeoutSeconds > 0")
	}
}

// TestGetIsolatedSession_EchoesEffectiveDefaults verifies that a session
// created with omitted Profile/WorkspaceMode/EnvPassthroughMode/UidMode
// is echoed back with the effective values execd actually applied, not
// the empty strings the caller sent. This lets a stateless client
// (attaching by sessionId only) rebuild handle info that matches the
// running configuration.
func TestGetIsolatedSession_EchoesEffectiveDefaults(t *testing.T) {
	runner := newTestRunner(t)

	opts := &IsolatedSessionOptions{
		WorkspacePath: filepath.Join(t.TempDir(), "ws"),
	}

	id, err := runner.CreateIsolatedSession(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.DeleteIsolatedSession(id)

	state, err := runner.GetIsolatedSession(id)
	if err != nil {
		t.Fatal(err)
	}

	if state.Profile != "strict" {
		t.Errorf("Profile = %q, want strict (execd default)", state.Profile)
	}
	if len(state.Overlays) != 1 || state.Overlays[0].Mode != "overlay" {
		t.Errorf("Overlays = %+v, want a single overlay (execd default mode)", state.Overlays)
	}
	if state.EnvPassthroughMode != "deny" {
		t.Errorf("EnvPassthroughMode = %q, want deny (execd default)", state.EnvPassthroughMode)
	}
	if state.UidMode != "setpriv" {
		t.Errorf("UidMode = %q, want setpriv (execd default)", state.UidMode)
	}
}

// TestNormalize_EnvPassthroughEmptyModeDropsKeys verifies that a create
// request supplying env_passthrough.keys without an explicit mode has
// its keys dropped during normalization. Rationale: the pre-normalize
// behavior of start() forwarded EnvSpec{Mode: deny, Keys: nil} to
// bwrap on empty mode, which bwrapEnvSegment interprets as "apply the
// built-in secret blacklist". Normalizing mode to "deny" while
// preserving keys would flip bwrap to "unset only those keys, skip
// the blacklist" — a silent security regression. Keys must be
// dropped so the effective config (blacklist wins) is echoed and run
// unchanged.
func TestNormalize_EnvPassthroughEmptyModeDropsKeys(t *testing.T) {
	runner := newTestRunner(t)

	opts := &IsolatedSessionOptions{
		WorkspacePath:      filepath.Join(t.TempDir(), "ws"),
		EnvPassthroughMode: "",
		EnvPassthroughKeys: []string{"USER_TOKEN", "AWS_SECRET_ACCESS_KEY"},
	}

	id, err := runner.CreateIsolatedSession(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.DeleteIsolatedSession(id)

	state, err := runner.GetIsolatedSession(id)
	if err != nil {
		t.Fatal(err)
	}

	if state.EnvPassthroughMode != "deny" {
		t.Errorf("EnvPassthroughMode = %q, want deny", state.EnvPassthroughMode)
	}
	if len(state.EnvPassthroughKeys) != 0 {
		t.Errorf("EnvPassthroughKeys should be dropped when mode was omitted, got %v", state.EnvPassthroughKeys)
	}

	opts2 := &IsolatedSessionOptions{
		WorkspacePath:      filepath.Join(t.TempDir(), "ws2"),
		EnvPassthroughMode: "deny",
		EnvPassthroughKeys: []string{"USER_TOKEN"},
	}
	id2, err := runner.CreateIsolatedSession(opts2)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.DeleteIsolatedSession(id2)

	state2, err := runner.GetIsolatedSession(id2)
	if err != nil {
		t.Fatal(err)
	}
	if state2.EnvPassthroughMode != "deny" {
		t.Errorf("explicit deny: mode = %q, want deny", state2.EnvPassthroughMode)
	}
	if len(state2.EnvPassthroughKeys) != 1 || state2.EnvPassthroughKeys[0] != "USER_TOKEN" {
		t.Errorf("explicit deny should preserve keys, got %v", state2.EnvPassthroughKeys)
	}
}

func TestDeleteIsolatedSession_NotFound(t *testing.T) {
	runner := newTestRunner(t)
	err := runner.DeleteIsolatedSession("nonexistent")
	if err != ErrContextNotFound {
		t.Errorf("expected ErrContextNotFound, got %v", err)
	}
}

func TestDeleteIsolatedSession_Success(t *testing.T) {
	runner := newTestRunner(t)

	opts := &IsolatedSessionOptions{
		WorkspacePath: "/tmp",
		WorkspaceMode: "rw",
	}

	id, err := runner.CreateIsolatedSession(opts)
	if err != nil {
		t.Fatal(err)
	}

	if err := runner.DeleteIsolatedSession(id); err != nil {
		t.Fatal(err)
	}

	if s := runner.lookup(id); s != nil {
		t.Error("session should be removed after delete")
	}
}

func TestRunInIsolatedSession_HappyPath(t *testing.T) {
	runner := newTestRunner(t)

	opts := &IsolatedSessionOptions{
		Profile:       "strict",
		WorkspacePath: filepath.Join(t.TempDir(), "workspace"),
		WorkspaceMode: "rw",
	}

	id, err := runner.CreateIsolatedSession(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.DeleteIsolatedSession(id)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err = runner.RunInIsolatedSession(ctx, id, "echo hello", nil, nil)
	if err != nil {
		t.Errorf("RunInIsolatedSession: %v", err)
	}

	s := runner.lookup(id)
	if s == nil {
		t.Fatal("session disappeared")
	}
	if s.lastRunAt.Before(s.createdAt) {
		t.Error("lastRunAt should be >= createdAt after run")
	}
}

func TestRunInIsolatedSession_NotFound(t *testing.T) {
	runner := newTestRunner(t)
	ctx := context.Background()
	err := runner.RunInIsolatedSession(ctx, "nonexistent", "echo hi", nil, nil)
	if err != ErrContextNotFound {
		t.Errorf("expected ErrContextNotFound, got %v", err)
	}
}

func TestRunInIsolatedSession_ExitCode(t *testing.T) {
	runner := newTestRunner(t)

	opts := &IsolatedSessionOptions{
		WorkspacePath: "/tmp",
		WorkspaceMode: "rw",
	}

	id, err := runner.CreateIsolatedSession(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.DeleteIsolatedSession(id)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// bash -c 'exit 42' produces exit code 42 without killing the session.
	err = runner.RunInIsolatedSession(ctx, id, "bash -c 'exit 42'", nil, nil)
	if err == nil {
		t.Error("expected error for non-zero exit code")
	}
}

// TestRunInIsolatedSession_StdinDetached verifies that user code cannot read
// the rest of the run script (including its end marker) from the shell's
// stdin, with and without envs.
func TestRunInIsolatedSession_StdinDetached(t *testing.T) {
	for _, envs := range []map[string]string{nil, {"RUN_ENVELOPE": "1"}} {
		runner, id := newInterruptTestSession(t)
		run := func(code string) ([]string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var lines []string
			err := runner.RunInIsolatedSession(ctx, id, code, envs, func(line string) {
				lines = append(lines, line)
			})
			return lines, err
		}

		lines, err := run(`read x; echo "got:$x"; false`)
		if err == nil || !strings.Contains(err.Error(), "code 1") {
			t.Errorf("envs=%v: read run error = %v, want exit code 1", envs, err)
		}
		if len(lines) != 1 || lines[0] != "got:" {
			t.Errorf("envs=%v: read run output = %v, want [got:]", envs, lines)
		}

		if _, err := run("cat"); err != nil {
			t.Errorf("envs=%v: cat run: %v", envs, err)
		}
		lines, err = run("echo next")
		if err != nil || len(lines) != 1 || lines[0] != "next" {
			t.Errorf("envs=%v: follow-up run = %v, %v; want [next]", envs, lines, err)
		}
	}
}

// TestRunInIsolatedSession_ParsesCodeIncrementally verifies that each
// command of a run is parsed after the previous ones ran, as at top level, so
// a shell option set early in the code applies to the lines after it.
func TestRunInIsolatedSession_ParsesCodeIncrementally(t *testing.T) {
	if getShell() != bashShell {
		t.Skip("extglob needs bash")
	}
	runner, id := newInterruptTestSession(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var lines []string
	code := "shopt -s extglob\ncase aa in +(a)) echo matched;; esac"
	err := runner.RunInIsolatedSession(ctx, id, code, nil, func(line string) {
		lines = append(lines, line)
	})
	if err != nil || len(lines) != 1 || lines[0] != "matched" {
		t.Fatalf("run = %v, %v; want [matched]", lines, err)
	}
}

// TestRunInIsolatedSession_IgnoresEvalOverrides verifies that a function or
// alias named eval left behind by one run cannot swallow the code of the
// next: the runner must still reach the builtin.
func TestRunInIsolatedSession_IgnoresEvalOverrides(t *testing.T) {
	if getShell() != bashShell {
		t.Skip("overriding eval with a function needs bash")
	}
	for _, override := range []string{
		"eval() { :; }",
		"shopt -s expand_aliases; alias eval=true",
	} {
		runner, id := newInterruptTestSession(t)
		run := func(code string) ([]string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var lines []string
			err := runner.RunInIsolatedSession(ctx, id, code, nil, func(line string) {
				lines = append(lines, line)
			})
			return lines, err
		}

		if _, err := run(override); err != nil {
			t.Fatalf("%s: %v", override, err)
		}
		lines, err := run("echo next; false")
		if err == nil || !strings.Contains(err.Error(), "code 1") {
			t.Errorf("after %q: error = %v, want exit code 1", override, err)
		}
		if len(lines) != 1 || lines[0] != "next" {
			t.Errorf("after %q: output = %v, want [next]", override, lines)
		}
	}
}

func TestCapabilities(t *testing.T) {
	runner := newTestRunner(t)
	caps := runner.Capabilities()
	if !caps.Available {
		t.Error("caps.Available should be true")
	}
	if caps.Isolator != "stub" {
		t.Errorf("Isolator = %q, want stub", caps.Isolator)
	}
}

func TestRunInIsolatedSession_StdoutCallback(t *testing.T) {
	runner := newTestRunner(t)

	opts := &IsolatedSessionOptions{
		WorkspacePath: "/tmp",
		WorkspaceMode: "rw",
	}

	id, err := runner.CreateIsolatedSession(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.DeleteIsolatedSession(id)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var lines []string
	onStdout := func(line string) {
		lines = append(lines, line)
	}

	err = runner.RunInIsolatedSession(ctx, id, "echo hello", nil, onStdout)
	if err != nil {
		t.Fatalf("RunInIsolatedSession: %v", err)
	}

	if len(lines) != 1 || lines[0] != "hello" {
		t.Errorf("expected [hello], got %v", lines)
	}
}

func TestRunInIsolatedSession_MultiLine(t *testing.T) {
	runner := newTestRunner(t)

	opts := &IsolatedSessionOptions{
		WorkspacePath: "/tmp",
		WorkspaceMode: "rw",
	}

	id, err := runner.CreateIsolatedSession(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.DeleteIsolatedSession(id)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var lines []string
	onStdout := func(line string) {
		lines = append(lines, line)
	}

	code := "echo one\necho two\necho three"
	err = runner.RunInIsolatedSession(ctx, id, code, nil, onStdout)
	if err != nil {
		t.Fatalf("RunInIsolatedSession: %v", err)
	}

	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d: %v", len(lines), lines)
	}
	for i, want := range []string{"one", "two", "three"} {
		if lines[i] != want {
			t.Errorf("line[%d] = %q, want %q", i, lines[i], want)
		}
	}
}

// The shell runs the script while it reads it, so a script larger than the
// stdin pipe whose early commands print more than the stdout pipe holds must
// still complete.
func TestRunInIsolatedSession_LargeScriptWithEarlyOutput(t *testing.T) {
	runner := newTestRunner(t)

	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: t.TempDir(),
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runner.DeleteIsolatedSession(id)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var lines int
	code := "seq 1 100000\n#" + strings.Repeat("x", 150*1024) + "\necho done"
	err = runner.RunInIsolatedSession(ctx, id, code, nil, func(string) { lines++ })
	if err != nil {
		t.Fatalf("RunInIsolatedSession: %v", err)
	}
	if lines != 100001 {
		t.Fatalf("got %d output lines, want 100001", lines)
	}
}

// A run whose script stops the shell from reading its stdin, while another
// process keeps stdout open, must report the failed write instead of waiting
// for an end marker that never comes.
func TestRunInIsolatedSession_ReportsFailedScriptWrite(t *testing.T) {
	runner := newTestRunner(t)

	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: t.TempDir(),
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runner.DeleteIsolatedSession(id)

	// Simulate a shell that no longer reads its stdin (e.g. it was killed):
	// sleep takes its place and keeps stdout open, and the script goes to a
	// pipe whose read end is already closed.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = pr.Close()
	s := runner.lookup(id)
	s.mu.Lock()
	shellStdin := s.stdin
	s.stdin = pw
	s.mu.Unlock()
	defer shellStdin.Close()
	if _, err := io.WriteString(shellStdin, "exec sleep 30\n"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err = runner.RunInIsolatedSession(ctx, id, "echo unreachable", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "write stdin") {
		t.Fatalf("RunInIsolatedSession error = %v, want a write stdin error", err)
	}
	if ctx.Err() != nil {
		t.Fatal("run waited for its deadline instead of reporting the failed write")
	}
}

func TestRunInIsolatedSession_EnvPersistence(t *testing.T) {
	runner := newTestRunner(t)

	opts := &IsolatedSessionOptions{
		WorkspacePath: "/tmp",
		WorkspaceMode: "rw",
	}

	id, err := runner.CreateIsolatedSession(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.DeleteIsolatedSession(id)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err = runner.RunInIsolatedSession(ctx, id, "export MY_VAR=hello_from_session", nil, nil)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}

	var lines []string
	onStdout := func(line string) {
		lines = append(lines, line)
	}
	err = runner.RunInIsolatedSession(ctx, id, "echo $MY_VAR", nil, onStdout)
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}

	if len(lines) != 1 || lines[0] != "hello_from_session" {
		t.Errorf("env not persisted: got %v", lines)
	}
}

func TestRunInIsolatedSession_ConcurrentSessions(t *testing.T) {
	runner := newTestRunner(t)

	opts := &IsolatedSessionOptions{
		WorkspacePath: "/tmp",
		WorkspaceMode: "rw",
	}

	id1, err := runner.CreateIsolatedSession(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.DeleteIsolatedSession(id1)

	id2, err := runner.CreateIsolatedSession(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.DeleteIsolatedSession(id2)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	runner.RunInIsolatedSession(ctx, id1, "export SESSION=one", nil, nil)
	runner.RunInIsolatedSession(ctx, id2, "export SESSION=two", nil, nil)

	var out1, out2 []string
	runner.RunInIsolatedSession(ctx, id1, "echo $SESSION", nil, func(l string) { out1 = append(out1, l) })
	runner.RunInIsolatedSession(ctx, id2, "echo $SESSION", nil, func(l string) { out2 = append(out2, l) })

	if len(out1) != 1 || out1[0] != "one" {
		t.Errorf("session 1: expected [one], got %v", out1)
	}
	if len(out2) != 1 || out2[0] != "two" {
		t.Errorf("session 2: expected [two], got %v", out2)
	}
}

// TestValidateBinds_SymlinkBypass verifies that a symlink placed inside an
// allowed directory cannot be used to smuggle a bind source whose real target
// lies outside the allowlist.
func TestValidateBinds_SymlinkBypass(t *testing.T) {
	allowed := t.TempDir()
	outside := t.TempDir()

	link := filepath.Join(allowed, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	r := &IsolatedRunner{allowedWritable: []string{allowed}}

	if err := r.validateBinds([]isolation.BindMount{{Source: allowed}}); err != nil {
		t.Errorf("direct allowlisted source should be accepted: %v", err)
	}

	// The symlink resolves outside the allowlist and must be rejected.
	err := r.validateBinds([]isolation.BindMount{{Source: link}})
	if err == nil {
		t.Fatal("expected symlinked source resolving outside allowlist to be rejected")
	}
	if !strings.Contains(err.Error(), "not in allowlist") {
		t.Errorf("expected allowlist rejection, got: %v", err)
	}

	innerTarget := filepath.Join(allowed, "real")
	if err := os.Mkdir(innerTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	innerLink := filepath.Join(allowed, "inner")
	if err := os.Symlink(innerTarget, innerLink); err != nil {
		t.Fatal(err)
	}
	binds := []isolation.BindMount{{Source: innerLink}}
	if err := r.validateBinds(binds); err != nil {
		t.Errorf("symlink resolving inside allowlist should be accepted: %v", err)
	}
	wantResolved, _ := filepath.EvalSymlinks(innerLink)
	if binds[0].Source != wantResolved {
		t.Errorf("bind source should be rewritten to resolved path %q, got %q", wantResolved, binds[0].Source)
	}

	missing := filepath.Join(allowed, "does-not-exist-yet")
	err = r.validateBinds([]isolation.BindMount{{Source: missing}})
	if err == nil {
		t.Fatal("expected non-existent bind source to be rejected")
	}
	if !strings.Contains(err.Error(), "must be an existing path") {
		t.Errorf("expected existing-path rejection, got: %v", err)
	}
}

func TestScanUntilMarker_LineLongerThanMaxScanLine(t *testing.T) {
	const marker = isolatedRunEndMarkerPrefix + "_test"
	// The output has no trailing newline, so the marker follows it on the
	// same line and arrives in the last piece.
	output := strings.Repeat("a", maxScanLineBytes+100*1024)
	input := output + marker + " 7\nnext run output\n"

	var stdout []string
	exitCode, err := scanUntilMarker(context.Background(), io.NopCloser(strings.NewReader(input)), marker, func(text string) {
		stdout = append(stdout, text)
	})
	if err != nil {
		t.Fatalf("scanUntilMarker: %v", err)
	}
	if exitCode != 7 {
		t.Fatalf("exit code = %d, want 7", exitCode)
	}
	if got := strings.Join(stdout, ""); got != output {
		t.Fatalf("stdout has %d bytes, want the %d output bytes before the marker", len(got), len(output))
	}
}

// The line passes the limit on its last read, by its own length or by the
// marker that follows it.
func TestScanUntilMarker_LineJustOverMaxScanLine(t *testing.T) {
	const marker = isolatedRunEndMarkerPrefix + "_test"
	cases := []struct {
		name   string
		output string
		end    string
	}{
		{"output over the limit", strings.Repeat("a", maxScanLineBytes+1), "\n"},
		{"limit inside the marker", strings.Repeat("a", maxScanLineBytes-5), ""},
		{"limit inside the exit code", strings.Repeat("a", maxScanLineBytes-len(marker)-2), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := tc.output + tc.end + marker + " 17\nnext run output\n"
			var stdout []string
			exitCode, err := scanUntilMarker(context.Background(), io.NopCloser(strings.NewReader(input)), marker, func(text string) {
				stdout = append(stdout, text)
			})
			if err != nil {
				t.Fatalf("scanUntilMarker: %v", err)
			}
			if exitCode != 17 {
				t.Fatalf("exit code = %d, want 17", exitCode)
			}
			for i, text := range stdout {
				if len(text) > maxScanLineBytes {
					t.Errorf("callback %d received %d bytes, want at most %d", i, len(text), maxScanLineBytes)
				}
			}
			if got := strings.Join(stdout, ""); got != tc.output {
				t.Fatalf("stdout has %d bytes, want the %d output bytes before the marker", len(got), len(tc.output))
			}
		})
	}
}

func TestScanUntilMarker_KeepsEmptyLines(t *testing.T) {
	const marker = isolatedRunEndMarkerPrefix + "_test"
	input := "a\n\nb\n" + marker + " 0\n"

	var stdout []string
	if _, err := scanUntilMarker(context.Background(), io.NopCloser(strings.NewReader(input)), marker, func(text string) {
		stdout = append(stdout, text)
	}); err != nil {
		t.Fatalf("scanUntilMarker: %v", err)
	}
	if got := strings.Join(stdout, "|"); got != "a||b" {
		t.Fatalf("stdout = %q, want a, empty line, b", got)
	}
}

func TestRunOutputScanner_MarkerAtPieceBoundary(t *testing.T) {
	const marker = isolatedRunEndMarkerPrefix + "_test"
	output := strings.Repeat("a", 64)
	cases := []struct {
		name   string
		pieces []string
	}{
		{"boundary inside the marker", []string{output + marker[:5], marker[5:] + " 17"}},
		{"boundary right after the marker", []string{output + marker, " 17"}},
		{"boundary inside the exit code", []string{output + marker + " 1", "7"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout []string
			scanner := &runOutputScanner{marker: marker, onStdout: func(text string) {
				stdout = append(stdout, text)
			}}
			if !scanner.onLine(tc.pieces[0], false) {
				t.Fatal("scanner stopped before the marker line was complete")
			}
			if scanner.onLine(tc.pieces[1], true) {
				t.Fatal("scanner kept going after the marker line")
			}
			if !scanner.markerSeen || scanner.exitCode != 17 {
				t.Fatalf("markerSeen = %v, exit code = %d, want true, 17", scanner.markerSeen, scanner.exitCode)
			}
			if got := strings.Join(stdout, ""); got != output {
				t.Fatalf("stdout = %q, want %q", got, output)
			}
		})
	}
}

func TestRunInIsolatedSession_NonZeroExitIsExitCodeError(t *testing.T) {
	runner := newTestRunner(t)
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: t.TempDir(),
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(id) })

	err = runner.RunInIsolatedSession(context.Background(), id, "(exit 13)", nil, nil)

	var exitErr *ExitCodeError
	if !errors.As(err, &exitErr) || exitErr.Code != 13 {
		t.Fatalf("run error = %v, want ExitCodeError with code 13", err)
	}
	if got, want := err.Error(), "command exited with code 13"; got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
}
