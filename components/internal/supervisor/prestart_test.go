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
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type cancelOnFirstEvent struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancelOnFirstEvent) Write(p []byte) (int, error) {
	if w.Len() == 0 {
		w.cancel()
	}
	return w.Buffer.Write(p)
}

func TestRun_ShutdownDuringPreStart(t *testing.T) {
	for _, hook := range []string{"/bin/true", "/bin/false"} {
		t.Run(filepath.Base(hook), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			// Cancel as the hook result is logged, before Run can launch or retry.
			log := &cancelOnFirstEvent{cancel: cancel}
			marker := filepath.Join(t.TempDir(), "failed")
			err := Run(ctx, Spec{
				Cmd:           "/bin/true",
				PreStart:      []Hook{{Argv: []string{hook}}},
				BurstMax:      1,
				EventLog:      log,
				FailureMarker: marker,
			})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("want context.Canceled, got %v", err)
			}
			events := parseEvents(t, &log.Buffer)
			if len(events) != 2 || events[0].Event != EventPreStart || events[1].Event != EventShutdown {
				t.Errorf("want only prestart and shutdown events, got %s", log.String())
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("unexpected failure marker on shutdown: stat error = %v", err)
			}
		})
	}
}

func writeNoopHook(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRun_ShutdownDuringPreStartSkipsRemainingHooks(t *testing.T) {
	dir := t.TempDir()
	firstHook := writeNoopHook(t, dir, "first.sh")
	secondHook := writeNoopHook(t, dir, "second.sh")

	t.Run("prestart", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		log := &cancelOnFirstEvent{cancel: cancel}
		err := Run(ctx, Spec{
			Cmd: "/bin/true",
			PreStart: []Hook{
				{Argv: []string{firstHook}},
				{Argv: []string{secondHook}},
			},
			EventLog: log,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
		events := parseEvents(t, &log.Buffer)
		if len(events) != 2 || events[0].Event != EventPreStart || events[0].Hook != firstHook || events[1].Event != EventShutdown {
			t.Errorf("want only first prestart and shutdown events, got %s", log.String())
		}
		if len(events) > 0 && (events[0].ExitCode == nil || *events[0].ExitCode != 0) {
			t.Errorf("expected first prestart hook to exit 0, got %+v", events[0])
		}
	})

	t.Run("postexit still runs all hooks", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// Cancel on the worker's exit event so PostExit runs while ctx is already canceled.
		log := &cancelOnEvent{cancel: cancel, target: EventExit}
		err := Run(ctx, Spec{
			Cmd: "/bin/true",
			PostExit: []Hook{
				{Argv: []string{firstHook}},
				{Argv: []string{secondHook}},
			},
			PostExitTimeout: 5 * time.Second,
			EventLog:        log,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
		events := parseEvents(t, &log.Buffer)
		postExits := filterEvents(events, EventPostExit)
		if len(postExits) != 2 || postExits[0].Hook != firstHook || postExits[1].Hook != secondHook {
			t.Fatalf("expected both post-exit hooks to run to completion, got %+v (%s)", postExits, log.String())
		}
	})
}

type cancelOnEvent struct {
	bytes.Buffer
	cancel    context.CancelFunc
	target    string
	cancelled bool
}

func (w *cancelOnEvent) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	if !w.cancelled && bytes.Contains(p, []byte(`"event":"`+w.target+`"`)) {
		w.cancelled = true
		w.cancel()
	}
	return n, err
}
