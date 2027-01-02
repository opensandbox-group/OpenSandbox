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

package supervisor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alibaba/opensandbox/internal/logger"
)

// The test binary re-execs itself to act as a fake child process. The mode
// is selected by env so callers do not need a separate helper binary on disk.
const childModeEnv = "SUPERVISOR_TEST_CHILD"

func TestMain(m *testing.M) {
	switch os.Getenv(childModeEnv) {
	case "":
		os.Exit(m.Run())
	case "exit0":
		os.Exit(0)
	case "exit1":
		os.Exit(1)
	case "exit78":
		if marker := os.Getenv("CHILD_WRITE_MARKER"); marker != "" {
			_ = WriteFailureMarker(marker, os.Getenv("CHILD_MARKER_MSG"))
		}
		os.Exit(78)
	case "crash-after-100ms":
		time.Sleep(100 * time.Millisecond)
		os.Exit(2)
	case "sleep-then-exit0":
		dur, _ := time.ParseDuration(os.Getenv("CHILD_SLEEP"))
		time.Sleep(dur)
		os.Exit(0)
	case "hang-until-sigterm":
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGTERM)
		<-c
		os.Exit(0)
	case "hang-ignore-sigterm":
		signal.Ignore(syscall.SIGTERM)
		time.Sleep(time.Hour)
		os.Exit(99)
	case "write-stdout":
		fmt.Println("hello from child")
		os.Exit(0)
	case "write-termlog-exit1":
		msg := os.Getenv("CHILD_TERMLOG_MSG")
		if os.Getenv("CHILD_TERMLOG_OVERSIZED") == "1" {
			msg = "fatal policy: " + strings.Repeat("x", logger.MaxTerminationLogBytes)
		}
		logger.WriteTerminationLog(os.Getenv("CHILD_TERMLOG_PATH"), msg)
		os.Exit(1)
	case "write-termlog-once-then-hang":
		marker := os.Getenv("CHILD_MARKER_PATH")
		if _, err := os.Stat(marker); os.IsNotExist(err) {
			_ = os.WriteFile(marker, []byte("1"), 0o644)
			logger.WriteTerminationLog(os.Getenv("CHILD_TERMLOG_PATH"), "transient attempt 1 error")
			os.Exit(1)
		}
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGTERM)
		if ready := os.Getenv("CHILD_READY_PATH"); ready != "" {
			_ = os.WriteFile(ready, []byte("1"), 0o644)
		}
		<-c
		os.Exit(0)
	case "self-sigkill":
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		time.Sleep(time.Second)
		os.Exit(1)
	default:
		os.Exit(99)
	}
}

// childCmd builds the args needed to re-invoke the test binary in a given
// child mode. The supervisor sees this as a normal external command.
func childCmd(mode string, extraEnv ...string) (cmd string, args []string, env []string) {
	// Under go test -race the detector has the child sleep a second before it
	// exits, past the budget of the tests that time a run. The child has no
	// reports to wait for, so it does not sleep; other GORACE options are kept.
	env = make([]string, 0, len(os.Environ())+len(extraEnv)+2)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GORACE=") {
			env = append(env, kv)
		}
	}
	env = append(env, childModeEnv+"="+mode,
		"GORACE="+strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	env = append(env, extraEnv...)
	return os.Args[0], []string{"-test.run=TestMain"}, env
}

// fakeClock implements Clock with controllable time advancement. After is
// implemented as a real-time short sleep so we don't have to build a full
// scheduler; tests use sub-second backoffs.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Unix(0, 0)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
	ch := make(chan time.Time, 1)
	ch <- time.Now()
	return ch
}

func parseEvents(t *testing.T, buf *bytes.Buffer) []Event {
	t.Helper()
	var out []Event
	sc := bufio.NewScanner(strings.NewReader(buf.String()))
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var e Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("bad event JSON: %v\nline=%q", err, sc.Text())
		}
		out = append(out, e)
	}
	return out
}

func filterEvents(events []Event, kind string) []Event {
	var out []Event
	for _, e := range events {
		if e.Event == kind {
			out = append(out, e)
		}
	}
	return out
}

func baseSpec(buf *bytes.Buffer, clk Clock) Spec {
	false_ := false
	jitter := 0.01
	return Spec{
		Name:          "test-worker",
		BackoffMin:    10 * time.Millisecond,
		BackoffMax:    20 * time.Millisecond,
		BackoffJitter: &jitter,
		StableAfter:   50 * time.Millisecond,
		BurstWindow:   time.Second,
		BurstMax:      1000, // disabled by default for most tests
		OnBurstExit:   &false_,
		GracePeriod:   200 * time.Millisecond,
		EventLog:      buf,
		WorkerStdout:  &bytes.Buffer{},
		WorkerStderr:  &bytes.Buffer{},
		Clock:         clk,
	}
}

func TestRun_CrashRestartsThenShutdown(t *testing.T) {
	var buf bytes.Buffer
	spec := baseSpec(&buf, newFakeClock())
	spec.Cmd, spec.Args, spec.Env = childCmd("exit1")

	ctx, cancel := context.WithCancel(context.Background())
	// Let it crash a couple of times then cancel.
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	err := Run(ctx, spec)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}

	events := parseEvents(t, &buf)
	starts := filterEvents(events, EventStart)
	exits := filterEvents(events, EventExit)
	if len(starts) < 2 {
		t.Fatalf("expected ≥2 starts, got %d", len(starts))
	}
	if len(exits) < 2 {
		t.Fatalf("expected ≥2 exits, got %d", len(exits))
	}
	// The last exit may be a SIGTERM-on-shutdown race where the child gets
	// killed before its os.Exit(1) runs. Only assert on completed exits.
	for i, e := range exits {
		if e.Reason == "shutdown" || e.Reason == "signaled" {
			continue
		}
		if e.ExitCode == nil || *e.ExitCode != 1 {
			code := "<nil>"
			if e.ExitCode != nil {
				code = strconv.Itoa(*e.ExitCode)
			}
			t.Errorf("exit[%d] code = %s reason=%q, want exit code 1", i, code, e.Reason)
		}
	}
	if len(filterEvents(events, EventBackoff)) < 1 {
		t.Errorf("expected backoff events")
	}
	if len(filterEvents(events, EventShutdown)) != 1 {
		t.Errorf("expected one shutdown event")
	}
}

func TestRun_GracefulShutdownOnSIGTERM(t *testing.T) {
	var buf bytes.Buffer
	spec := baseSpec(&buf, newFakeClock())
	spec.Cmd, spec.Args, spec.Env = childCmd("hang-until-sigterm")
	spec.GracePeriod = 2 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	err := Run(ctx, spec)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	events := parseEvents(t, &buf)
	exits := filterEvents(events, EventExit)
	if len(exits) != 1 {
		t.Fatalf("expected 1 exit, got %d", len(exits))
	}
	if exits[0].ExitCode == nil || *exits[0].ExitCode != 0 {
		t.Errorf("expected clean exit 0 after SIGTERM, got code=%v signal=%q", exits[0].ExitCode, exits[0].Signal)
	}
}

func TestRun_SIGKILLAfterGracePeriod(t *testing.T) {
	var buf bytes.Buffer
	spec := baseSpec(&buf, newFakeClock())
	spec.Cmd, spec.Args, spec.Env = childCmd("hang-ignore-sigterm")
	spec.GracePeriod = 250 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	err := Run(ctx, spec)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	events := parseEvents(t, &buf)
	exits := filterEvents(events, EventExit)
	if len(exits) != 1 {
		t.Fatalf("expected 1 exit, got %d", len(exits))
	}
	if exits[0].Signal != syscall.SIGKILL.String() {
		t.Errorf("expected SIGKILL, got %q", exits[0].Signal)
	}
}

func TestRun_StableResetsBackoff(t *testing.T) {
	var buf bytes.Buffer
	spec := baseSpec(&buf, newFakeClock())
	// Sleep child for longer than StableAfter so we mark stable.
	spec.Cmd, spec.Args, spec.Env = childCmd("sleep-then-exit0", "CHILD_SLEEP=100ms")
	spec.StableAfter = 50 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	_ = Run(ctx, spec)

	events := parseEvents(t, &buf)
	if len(filterEvents(events, EventStable)) == 0 {
		t.Fatalf("expected at least one stable event\nall events: %+v", events)
	}
}

func TestRun_BurstExitTriggers(t *testing.T) {
	var buf bytes.Buffer
	spec := baseSpec(&buf, newFakeClock())
	spec.Cmd, spec.Args, spec.Env = childCmd("exit1")
	spec.BurstMax = 3
	spec.BurstWindow = 5 * time.Second
	true_ := true
	spec.OnBurstExit = &true_

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := Run(ctx, spec)
	if !errors.Is(err, ErrBurstExceeded) {
		t.Fatalf("want ErrBurstExceeded, got %v", err)
	}
	events := parseEvents(t, &buf)
	if len(filterEvents(events, EventBurstExit)) != 1 {
		t.Fatalf("expected 1 burst_exit event\nevents: %+v", events)
	}
}

func TestRun_PreStartFailureCountsAsBurst(t *testing.T) {
	var buf bytes.Buffer
	spec := baseSpec(&buf, newFakeClock())
	spec.Cmd, spec.Args, spec.Env = childCmd("exit0")
	spec.PreStart = []Hook{{Argv: []string{"/bin/false"}}}
	spec.BurstMax = 2
	spec.BurstWindow = 5 * time.Second
	true_ := true
	spec.OnBurstExit = &true_

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := Run(ctx, spec)
	if !errors.Is(err, ErrBurstExceeded) {
		t.Fatalf("want ErrBurstExceeded, got %v", err)
	}
	events := parseEvents(t, &buf)
	ps := filterEvents(events, EventPreStart)
	if len(ps) < 2 {
		t.Fatalf("expected ≥2 prestart events\nevents: %+v", events)
	}
	for i, e := range ps {
		if e.ExitCode == nil || *e.ExitCode == 0 {
			t.Errorf("prestart[%d] expected non-zero exit, got %v", i, e.ExitCode)
		}
	}
	if got := filterEvents(events, EventStart); len(got) != 0 {
		t.Errorf("expected zero start events, got %d", len(got))
	}
}

func TestRun_PostExitHookRunsWithWorkerEnv(t *testing.T) {
	var buf bytes.Buffer
	spec := baseSpec(&buf, newFakeClock())
	spec.Cmd, spec.Args, spec.Env = childCmd("exit0")

	tmp, err := os.CreateTemp(t.TempDir(), "posthook-*.env")
	if err != nil {
		t.Fatal(err)
	}
	tmp.Close()
	script := fmt.Sprintf("#!/bin/sh\nenv | grep ^WORKER_ > %s\n", tmp.Name())
	hookPath := tmp.Name() + ".sh"
	if err := os.WriteFile(hookPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	spec.PostExit = []Hook{{Argv: []string{hookPath}}}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_ = Run(ctx, spec)

	got, err := os.ReadFile(tmp.Name())
	if err != nil {
		t.Fatal(err)
	}
	// The script truncates the file each invocation, so we see only the
	// last hook run's env. Assert the env var keys are present; the value
	// may be the shutdown iteration's (e.g. WORKER_EXIT_CODE=-1).
	needles := []string{"WORKER_EXIT_CODE=", "WORKER_PID=", "WORKER_ATTEMPT=", "WORKER_DURATION_MS="}
	for _, n := range needles {
		if !strings.Contains(string(got), n) {
			t.Errorf("hook env missing %q\nfile=\n%s", n, string(got))
		}
	}
}

func TestRun_WorkerStdoutForwarded(t *testing.T) {
	var buf bytes.Buffer
	var stdout bytes.Buffer
	spec := baseSpec(&buf, newFakeClock())
	spec.Cmd, spec.Args, spec.Env = childCmd("write-stdout")
	spec.WorkerStdout = &stdout

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_ = Run(ctx, spec)

	if !strings.Contains(stdout.String(), "hello from child") {
		t.Errorf("expected child stdout, got %q", stdout.String())
	}
}

func TestRun_RejectsEmptyCmd(t *testing.T) {
	err := Run(context.Background(), Spec{})
	if err == nil {
		t.Fatal("expected error for empty Cmd")
	}
	if !strings.Contains(err.Error(), "Cmd") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestSanity(t *testing.T) {
	_, err := strconv.Atoi("1")
	if err != nil {
		t.Fatal(err)
	}
}

func TestRun_BurstExitPreservesWorkerTerminationLog(t *testing.T) {
	var buf bytes.Buffer
	termLog := filepath.Join(t.TempDir(), "termination-log")
	spec := baseSpec(&buf, newFakeClock())
	spec.Cmd, spec.Args, spec.Env = childCmd(
		"write-termlog-exit1",
		"CHILD_TERMLOG_PATH="+termLog,
		"CHILD_TERMLOG_MSG=failed to load initial egress policy: invalid CIDR",
	)
	spec.TerminationLog = termLog
	spec.BurstMax = 3
	spec.BurstWindow = 5 * time.Second
	true_ := true
	spec.OnBurstExit = &true_

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := Run(ctx, spec)
	if !errors.Is(err, ErrBurstExceeded) {
		t.Fatalf("want ErrBurstExceeded, got %v", err)
	}

	got := logger.ReadTerminationLog(termLog)
	want := "supervisor: crashloop budget exceeded; last error: failed to load initial egress policy: invalid CIDR"
	if got != want {
		t.Fatalf("termination log = %q, want %q", got, want)
	}
}

func TestRun_BurstExitIncludesPreStartFailureAlongsidePriorWorkerError(t *testing.T) {
	var buf bytes.Buffer
	dir := t.TempDir()
	termLog := filepath.Join(dir, "termination-log")
	hookOnceMarker := filepath.Join(dir, "prestart.once")
	hookScript := filepath.Join(dir, "prestart.sh")
	script := fmt.Sprintf("#!/bin/sh\nif [ ! -f %q ]; then\n  touch %q\n  exit 0\nfi\nexit 1\n", hookOnceMarker, hookOnceMarker)
	if err := os.WriteFile(hookScript, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	spec := baseSpec(&buf, newFakeClock())
	spec.Cmd, spec.Args, spec.Env = childCmd(
		"write-termlog-exit1",
		"CHILD_TERMLOG_PATH="+termLog,
		"CHILD_TERMLOG_MSG=failed to load initial egress policy: invalid CIDR",
	)
	spec.PreStart = []Hook{{Argv: []string{hookScript}}}
	spec.TerminationLog = termLog
	spec.BurstMax = 2
	spec.BurstWindow = 5 * time.Second
	true_ := true
	spec.OnBurstExit = &true_

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := Run(ctx, spec); !errors.Is(err, ErrBurstExceeded) {
		t.Fatalf("want ErrBurstExceeded, got %v", err)
	}

	got := logger.ReadTerminationLog(termLog)
	for _, sub := range []string{
		"supervisor: crashloop budget exceeded; prestart hook",
		hookScript,
		"last error: failed to load initial egress policy: invalid CIDR",
	} {
		if !strings.Contains(got, sub) {
			t.Fatalf("termination log %q missing %q", got, sub)
		}
	}
}

func TestRun_BurstExitCapsWrappedWorkerTerminationLogTo4096(t *testing.T) {
	var buf bytes.Buffer
	termLog := filepath.Join(t.TempDir(), "termination-log")
	spec := baseSpec(&buf, newFakeClock())
	spec.Cmd, spec.Args, spec.Env = childCmd(
		"write-termlog-exit1",
		"CHILD_TERMLOG_PATH="+termLog,
		"CHILD_TERMLOG_OVERSIZED=1",
	)
	spec.TerminationLog = termLog
	spec.BurstMax = 2
	spec.BurstWindow = 5 * time.Second
	true_ := true
	spec.OnBurstExit = &true_

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := Run(ctx, spec); !errors.Is(err, ErrBurstExceeded) {
		t.Fatalf("want ErrBurstExceeded, got %v", err)
	}

	raw, err := os.ReadFile(termLog)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > logger.MaxTerminationLogBytes {
		t.Fatalf("len(raw) = %d, want <= %d", len(raw), logger.MaxTerminationLogBytes)
	}
	if !utf8.Valid(raw) {
		t.Fatal("termination log is not valid UTF-8")
	}
	if !strings.HasPrefix(string(raw), "supervisor: crashloop budget exceeded; last error: fatal policy: xxx") {
		t.Fatalf("unexpected prefix: %q", string(raw[:80]))
	}
	if !strings.HasSuffix(string(raw), "...") {
		t.Fatalf("expected ellipsis suffix, got %q", string(raw[len(raw)-10:]))
	}
}

func TestRun_BurstExitPopulatesSummaryWhenTerminationLogEmpty(t *testing.T) {
	cases := []struct {
		name       string
		configure  func(s *Spec)
		wantSubstr []string
	}{
		{
			name: "worker exit code without termination message",
			configure: func(s *Spec) {
				s.Cmd, s.Args, s.Env = childCmd("exit1")
			},
			wantSubstr: []string{"supervisor: crashloop budget exceeded;", "exit_code=1", "reason=crashed"},
		},
		{
			name: "worker killed by signal",
			configure: func(s *Spec) {
				s.Cmd, s.Args, s.Env = childCmd("self-sigkill")
			},
			wantSubstr: []string{"supervisor: crashloop budget exceeded;", "signal=killed", "reason=signaled"},
		},
		{
			name: "worker launch failed",
			configure: func(s *Spec) {
				s.Cmd = filepath.Join(t.TempDir(), "does-not-exist-binary")
			},
			wantSubstr: []string{"supervisor: crashloop budget exceeded;", "reason=launch_failed"},
		},
		{
			name: "pre-start hook failed",
			configure: func(s *Spec) {
				s.Cmd, s.Args, s.Env = childCmd("exit0")
				s.PreStart = []Hook{{Argv: []string{"/bin/false"}}}
			},
			wantSubstr: []string{"supervisor: crashloop budget exceeded;", `prestart hook "/bin/false"`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			termLog := filepath.Join(t.TempDir(), "termination-log")
			spec := baseSpec(&buf, newFakeClock())
			tc.configure(&spec)
			spec.TerminationLog = termLog
			spec.BurstMax = 2
			spec.BurstWindow = 5 * time.Second
			true_ := true
			spec.OnBurstExit = &true_

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := Run(ctx, spec); !errors.Is(err, ErrBurstExceeded) {
				t.Fatalf("want ErrBurstExceeded, got %v", err)
			}

			got := logger.ReadTerminationLog(termLog)
			for _, sub := range tc.wantSubstr {
				if !strings.Contains(got, sub) {
					t.Errorf("termination log %q missing %q", got, sub)
				}
			}
		})
	}
}

func TestRun_ClearsStaleWorkerTerminationLogOnNextLaunch(t *testing.T) {
	var buf bytes.Buffer
	dir := t.TempDir()
	termLog := filepath.Join(dir, "termination-log")
	marker := filepath.Join(dir, "attempt1.done")
	ready := filepath.Join(dir, "attempt2.ready")

	spec := baseSpec(&buf, newFakeClock())
	spec.Cmd, spec.Args, spec.Env = childCmd(
		"write-termlog-once-then-hang",
		"CHILD_TERMLOG_PATH="+termLog,
		"CHILD_MARKER_PATH="+marker,
		"CHILD_READY_PATH="+ready,
	)
	spec.TerminationLog = termLog
	spec.GracePeriod = 2 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(ready); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()

	if err := Run(ctx, spec); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if got := logger.ReadTerminationLog(termLog); got != "" {
		t.Fatalf("expected stale termination log to be cleared on healthy restart, got %q", got)
	}
}

func TestRun_MissingOrUnwritableTerminationLogDoesNotFail(t *testing.T) {
	dir := t.TempDir()
	for _, path := range []string{
		filepath.Join(dir, "missing-parent", "termination-log"),
		dir,
	} {
		var buf bytes.Buffer
		spec := baseSpec(&buf, newFakeClock())
		spec.Cmd, spec.Args, spec.Env = childCmd("exit1")
		spec.TerminationLog = path
		spec.BurstMax = 2
		spec.BurstWindow = 5 * time.Second
		true_ := true
		spec.OnBurstExit = &true_

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := Run(ctx, spec)
		cancel()
		if !errors.Is(err, ErrBurstExceeded) {
			t.Fatalf("path=%q: want ErrBurstExceeded, got %v", path, err)
		}
	}
}

func TestRun_NoRetryExitCodeStopsImmediatelyAndPreservesWorkerMarker(t *testing.T) {
	var buf bytes.Buffer
	spec := baseSpec(&buf, newFakeClock())
	dir := t.TempDir()
	markerPath := filepath.Join(dir, "state", "egress.failed")
	termLog := filepath.Join(dir, "termination-log")
	if err := WriteFailureMarker(markerPath, "stale marker from previous container"); err != nil {
		t.Fatalf("seed stale marker: %v", err)
	}

	spec.Cmd, spec.Args, spec.Env = childCmd(
		"exit78",
		"CHILD_WRITE_MARKER="+markerPath,
		"CHILD_MARKER_MSG=failed to load initial egress policy: invalid target",
	)
	spec.NoRetryExitCodes = []int{78}
	spec.FailureMarker = markerPath
	spec.TerminationLog = termLog

	err := Run(context.Background(), spec)
	if !errors.Is(err, ErrNoRetryExit) {
		t.Fatalf("want ErrNoRetryExit, got %v", err)
	}
	var nre *NoRetryExitError
	if !errors.As(err, &nre) || nre.ExitCode != 78 {
		t.Fatalf("want NoRetryExitError{78}, got %#v", err)
	}

	events := parseEvents(t, &buf)
	if got := len(filterEvents(events, EventStart)); got != 1 {
		t.Fatalf("expected exactly 1 launch attempt, got %d", got)
	}
	if got := len(filterEvents(events, EventBackoff)); got != 0 {
		t.Fatalf("expected 0 backoff sleeps, got %d", got)
	}
	noRetry := filterEvents(events, EventNoRetryExit)
	if len(noRetry) != 1 || noRetry[0].ExitCode == nil || *noRetry[0].ExitCode != 78 {
		t.Fatalf("expected 1 no_retry_exit event with code 78, got %+v", noRetry)
	}

	data, readErr := os.ReadFile(markerPath)
	if readErr != nil {
		t.Fatalf("read failure marker: %v", readErr)
	}
	if got := strings.TrimSpace(string(data)); got != "failed to load initial egress policy: invalid target" {
		t.Fatalf("marker content = %q, want worker message preserved", got)
	}
	if got := logger.ReadTerminationLog(termLog); !strings.Contains(got, "non-retryable code 78") {
		t.Fatalf("termination log = %q, want fallback summary when worker did not write termination log", got)
	}
}

func TestRun_NoRetryExitCodeWritesFallbackMarkerWhenWorkerDidNot(t *testing.T) {
	var buf bytes.Buffer
	spec := baseSpec(&buf, newFakeClock())
	markerPath := filepath.Join(t.TempDir(), "state", "egress.failed")
	if err := WriteFailureMarker(markerPath, "stale marker"); err != nil {
		t.Fatalf("seed stale marker: %v", err)
	}

	spec.Cmd, spec.Args, spec.Env = childCmd("exit78")
	spec.NoRetryExitCodes = []int{78}
	spec.FailureMarker = markerPath

	err := Run(context.Background(), spec)
	if !errors.Is(err, ErrNoRetryExit) {
		t.Fatalf("want ErrNoRetryExit, got %v", err)
	}

	data, readErr := os.ReadFile(markerPath)
	if readErr != nil {
		t.Fatalf("read failure marker: %v", readErr)
	}
	if got := strings.TrimSpace(string(data)); !strings.Contains(got, "non-retryable code 78") {
		t.Fatalf("marker content = %q, want supervisor fallback reason", got)
	}
}

func TestRun_BurstExitWritesFailureMarker(t *testing.T) {
	var buf bytes.Buffer
	spec := baseSpec(&buf, newFakeClock())
	onBurst := true
	spec.OnBurstExit = &onBurst
	spec.BurstMax = 3
	spec.BurstWindow = time.Minute
	markerPath := filepath.Join(t.TempDir(), "state", "egress.failed")
	spec.FailureMarker = markerPath
	spec.Cmd, spec.Args, spec.Env = childCmd("exit1")

	err := Run(context.Background(), spec)
	if !errors.Is(err, ErrBurstExceeded) {
		t.Fatalf("want ErrBurstExceeded, got %v", err)
	}

	data, readErr := os.ReadFile(markerPath)
	if readErr != nil {
		t.Fatalf("read failure marker: %v", readErr)
	}
	got := strings.TrimSpace(string(data))
	if !strings.Contains(got, "crashloop budget exceeded") || !strings.Contains(got, "last exit code 1") {
		t.Fatalf("unexpected burst marker content: %q", got)
	}
}

func TestFailureMarker_RejectsSymlinkDirectoryEscape(t *testing.T) {
	vol := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(vol, "state")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	markerPath := filepath.Join(vol, "state", "egress.failed")
	if err := WriteFailureMarker(markerPath, "must not escape"); err == nil {
		t.Fatal("expected symlink directory escape to fail")
	}
	if _, err := os.Stat(filepath.Join(outside, "egress.failed")); !os.IsNotExist(err) {
		t.Fatalf("marker leaked outside volume root: err=%v", err)
	}
}
