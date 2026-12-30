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
