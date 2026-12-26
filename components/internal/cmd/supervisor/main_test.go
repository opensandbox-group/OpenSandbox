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

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSplitOnDoubleDash(t *testing.T) {
	cases := []struct {
		name           string
		in             []string
		wantSupArgs    []string
		wantWorkerArgs []string
	}{
		{
			name:           "typical: flags then worker",
			in:             []string{"--flag=a", "--", "/bin/egress", "-foo"},
			wantSupArgs:    []string{"--flag=a"},
			wantWorkerArgs: []string{"/bin/egress", "-foo"},
		},
		{
			name:           "no double-dash returns nil worker, args untouched",
			in:             []string{"--flag=a", "/bin/egress"},
			wantSupArgs:    []string{"--flag=a", "/bin/egress"},
			wantWorkerArgs: nil,
		},
		{
			name:        "trailing double-dash, no worker",
			in:          []string{"--flag=a", "--"},
			wantSupArgs: []string{"--flag=a"},
			// append(nil, emptySlice...) returns nil, not []string{}.
			wantWorkerArgs: nil,
		},
		{
			name:           "second '--' belongs to worker argv",
			in:             []string{"--flag=a", "--", "/bin/sh", "-c", "foo -- bar"},
			wantSupArgs:    []string{"--flag=a"},
			wantWorkerArgs: []string{"/bin/sh", "-c", "foo -- bar"},
		},
		{
			name:           "double-dash first means no supervisor flags",
			in:             []string{"--", "/bin/egress"},
			wantSupArgs:    []string{},
			wantWorkerArgs: []string{"/bin/egress"},
		},
		{
			name:           "empty input",
			in:             []string{},
			wantSupArgs:    nil, // append(nil, []string{}...) returns nil
			wantWorkerArgs: nil,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			args := append([]string(nil), c.in...)
			gotWorker := splitOnDoubleDash(&args)
			if !reflect.DeepEqual(args, c.wantSupArgs) {
				t.Errorf("supervisor args = %v, want %v", args, c.wantSupArgs)
			}
			if !reflect.DeepEqual(gotWorker, c.wantWorkerArgs) {
				t.Errorf("worker args = %v, want %v", gotWorker, c.wantWorkerArgs)
			}
		})
	}
}

func TestToHooks(t *testing.T) {
	if got := toHooks(nil); got != nil {
		t.Errorf("nil input: got %v, want nil", got)
	}
	if got := toHooks([]string{}); got != nil {
		t.Errorf("empty input: got %v, want nil", got)
	}
	got := toHooks([]string{"/a/b.sh", "/c/d.sh"})
	if len(got) != 2 || got[0].Argv[0] != "/a/b.sh" || got[1].Argv[0] != "/c/d.sh" {
		t.Errorf("unexpected hooks: %+v", got)
	}
}

func TestOpenEventLog_StderrWhenEmpty(t *testing.T) {
	w, closer, err := openEventLog("")
	if err != nil {
		t.Fatal(err)
	}
	defer closer()
	if w != os.Stderr {
		t.Errorf("empty path should return os.Stderr, got %T", w)
	}
}

func TestOpenEventLog_CreatesParentDir(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "nested", "deeper", "events.jsonl")
	w, closer, err := openEventLog(target)
	if err != nil {
		t.Fatal(err)
	}
	defer closer()
	if _, statErr := os.Stat(filepath.Dir(target)); statErr != nil {
		t.Errorf("parent dir not created: %v", statErr)
	}
	if w == nil {
		t.Error("writer is nil")
	}
}

func TestEventLogDest(t *testing.T) {
	if eventLogDest("") != "stderr" {
		t.Error("empty path label")
	}
	if eventLogDest("/var/log/x.jsonl") != "/var/log/x.jsonl" {
		t.Error("path label")
	}
}

func TestMainSubprocessHelper(t *testing.T) {
	if os.Getenv("SUPERVISOR_MAIN_TEST_CHILD") != "1" {
		return
	}
	os.Args = append([]string{"opensandbox-supervisor"}, strings.Split(os.Getenv("SUPERVISOR_MAIN_TEST_ARGS"), "\n")...)
	main()
}

func TestMain_WritesTerminationLogOnBurstAndFatalSetup(t *testing.T) {
	dir := t.TempDir()

	// Fatal setup error: missing worker command after `--`.
	setupTermLog := filepath.Join(dir, "setup-termination-log")
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"SUPERVISOR_MAIN_TEST_CHILD=1",
		"SUPERVISOR_MAIN_TEST_ARGS=--termination-log="+setupTermLog+"\n--",
	)
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("expected exit code 2, got err=%v", err)
	}
	got, readErr := os.ReadFile(setupTermLog)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(got), "supervisor: missing worker command") {
		t.Fatalf("unexpected setup termination log: %q", string(got))
	}

	// Crashloop burst via CLI flags writes termination log and failure marker and exits 1.
	burstTermLog := filepath.Join(dir, "burst-termination-log")
	burstMarker := filepath.Join(dir, "state", "egress.failed")
	script := filepath.Join(dir, "worker.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'fatal policy load failure' > "+burstTermLog+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command(os.Args[0], "-test.run=^TestMainSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"SUPERVISOR_MAIN_TEST_CHILD=1",
		"SUPERVISOR_MAIN_TEST_ARGS="+strings.Join([]string{
			"--name=egress",
			"--termination-log=" + burstTermLog,
			"--failure-marker=" + burstMarker,
			"--burst-max=2",
			"--backoff-min=10ms",
			"--backoff-max=10ms",
			"--",
			script,
		}, "\n"),
	)
	err = cmd.Run()
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("expected exit code 1, got err=%v", err)
	}
	got, readErr = os.ReadFile(burstTermLog)
	if readErr != nil {
		t.Fatal(readErr)
	}
	want := "supervisor: crashloop budget exceeded; last error: fatal policy load failure"
	if string(got) != want {
		t.Fatalf("burst termination log = %q, want %q", string(got), want)
	}
	markerGot, readErr := os.ReadFile(burstMarker)
	if readErr != nil {
		t.Fatalf("expected failure marker at %s: %v", burstMarker, readErr)
	}
	if !strings.Contains(string(markerGot), "crashloop budget exceeded") {
		t.Fatalf("unexpected failure marker content: %q", string(markerGot))
	}
}

func TestIntListFlag(t *testing.T) {
	var f intListFlag
	if err := f.Set("78, 64"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := f.Set("78"); err != nil {
		t.Fatalf("unexpected duplicate error: %v", err)
	}
	if want := []int{78, 64}; !reflect.DeepEqual([]int(f), want) {
		t.Fatalf("got %v, want %v", f, want)
	}
	for _, bad := range []string{"-1", "256", "abc"} {
		if err := f.Set(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}
