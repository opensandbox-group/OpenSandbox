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

package containerlogs

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
)

func TestSourcePartialTimeoutBeforeLateSameStreamFragment(t *testing.T) {
	const (
		initial  = "2026-07-23T10:00:00Z stdout P stuck\n"
		blocking = "2026-07-23T10:00:01Z stderr F block\n"
		finish   = "2026-07-23T10:00:03Z stdout F end\n"
		more     = "2026-07-23T10:00:02Z stdout P more\n"
	)
	for _, tc := range []struct {
		name    string
		tail    string
		expired bool
		want    []string
	}{
		{"late-F", finish, true, []string{"stuck" + markerPartialTimeout, markerContinuationTimeout + "end"}},
		{"late-P-F", more + finish, true, []string{"stuck" + markerPartialTimeout, markerContinuationTimeout + "moreend"}},
		{"before-deadline", more + finish, false, []string{"stuckmoreend"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, db, path, resource := partialTimeoutSource(t)
			source.cfg.PartialTimeout = 500 * time.Millisecond
			if !tc.expired {
				source.cfg.PartialTimeout = 10 * time.Second
			}
			if err := os.WriteFile(path, []byte(initial+blocking), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			events := make(chan api.SourceEvent)
			if err := source.Start(ctx, events); err != nil {
				cancel()
				t.Fatal(err)
			}
			defer stopSource(t, source, cancel)
			ref := streamRef(resource)

			// Do not drain the unbuffered channel until the scanner has
			// consumed the stdout partial and reached the blocked stderr emit.
			var expires time.Time
			for expires.IsZero() {
				source.mu.Lock()
				rt := source.streams[ref.ID]
				source.mu.Unlock()
				if rt != nil {
					rt.mu.Lock()
					for _, p := range rt.pending {
						if p.span.StartOffset == int64(len(initial)) && p.tokenID != "" {
							for key, partial := range rt.assembler.streams {
								if key.stream == "stdout" {
									expires = partial.updatedAt.Add(source.cfg.PartialTimeout)
								}
							}
						}
					}
					rt.mu.Unlock()
				}
				if expires.IsZero() {
					select {
					case <-ctx.Done():
						t.Fatal("scanner never reached blocked stderr emit")
					case <-time.After(time.Millisecond):
					}
				}
			}
			if tc.expired {
				time.Sleep(time.Until(expires))
			} else if !time.Now().Before(expires) {
				t.Fatal("test reached the deadline before appending continuation")
			}
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(tc.tail); err != nil {
				_ = f.Close()
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			eof := int64(len(initial + blocking + tc.tail))
			var stdout []string
			stderr := 0
			for {
				select {
				case ev, ok := <-events:
					if !ok || ev.Delivery == nil {
						t.Fatalf("unexpected event: %+v", ev)
					}
					d := ev.Delivery
					switch d.Record.Attributes["stream"] {
					case "stdout":
						stdout = append(stdout, string(d.Record.Body))
					case "stderr":
						stderr++
						if string(d.Record.Body) != "block" {
							t.Fatalf("unexpected stderr: %q", d.Record.Body)
						}
					default:
						t.Fatalf("unexpected stream: %+v", d.Record.Attributes)
					}
					if err := source.Acknowledge(ctx, []api.AckResult{{Token: d.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}); err != nil {
						t.Fatal(err)
					}
					cp, found, err := db.GetFileCheckpoint(ref.ID, path)
					if err != nil {
						t.Fatal(err)
					}
					if found && cp.Offset == eof {
						if !slices.Equal(stdout, tc.want) || stderr != 1 {
							t.Fatalf("stdout=%q, want=%q; stderr=%d; checkpoint=%d/%d", stdout, tc.want, stderr, cp.Offset, eof)
						}
						return
					}
				case <-ctx.Done():
					t.Fatalf("timeout: stdout=%q; stderr=%d", stdout, stderr)
				}
			}
		})
	}
}

func TestSourcePartialTimeoutAfterBlockedExpiryDelivery(t *testing.T) {
	const (
		initial  = "2026-07-23T10:00:00Z stdout P stuck\n"
		blocking = "2026-07-23T10:00:01Z stderr F block\n"
	)
	for _, tc := range []struct {
		name        string
		stream      string
		timeout     time.Duration
		secondStall bool
	}{
		{"other-stream", "stderr", 500 * time.Millisecond, true},
		{"same-stream", "stdout", 500 * time.Millisecond, true},
		{"no-second-stall", "stderr", 500 * time.Millisecond, false},
		{"default-timeout", "stderr", 5 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, db, path, resource := partialTimeoutSource(t)
			source.cfg.PartialTimeout = tc.timeout
			if err := os.WriteFile(path, []byte(initial+blocking), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*tc.timeout+5*time.Second)
			events := make(chan api.SourceEvent)
			if err := source.Start(ctx, events); err != nil {
				cancel()
				t.Fatal(err)
			}
			defer stopSource(t, source, cancel)
			ref := streamRef(resource)

			// Wait for an assigned token, without draining the unbuffered
			// channel. This establishes that the scan has reached emit.
			waitPending := func(offset int64, condition func(*streamRuntime) bool) {
				t.Helper()
				for {
					source.mu.Lock()
					rt := source.streams[ref.ID]
					source.mu.Unlock()
					if rt != nil {
						rt.mu.Lock()
						for _, pending := range rt.pending {
							if pending.span.StartOffset == offset && pending.tokenID != "" && condition(rt) {
								rt.mu.Unlock()
								return
							}
						}
						rt.mu.Unlock()
					}
					select {
					case <-ctx.Done():
						t.Fatalf("scanner never reached blocked delivery at offset %d", offset)
					case <-time.After(time.Millisecond):
					}
				}
			}

			var expires time.Time
			waitPending(int64(len(initial)), func(rt *streamRuntime) bool {
				for key, partial := range rt.assembler.streams {
					if key.stream == "stdout" {
						expires = partial.updatedAt.Add(tc.timeout)
						return true
					}
				}
				return false
			})
			time.Sleep(time.Until(expires) + 30*time.Millisecond)
			tail := "2026-07-23T10:00:02Z " + tc.stream + " P new\n" +
				"2026-07-23T10:00:02Z " + tc.stream + " F end\n"
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(tail); err != nil {
				_ = f.Close()
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			receive := func() *api.Delivery {
				t.Helper()
				select {
				case ev, ok := <-events:
					if !ok || ev.Delivery == nil {
						t.Fatalf("unexpected event: %+v", ev)
					}
					return ev.Delivery
				case <-ctx.Done():
					t.Fatal("timed out waiting for delivery")
					return nil
				}
			}
			ack := func(d *api.Delivery) {
				t.Helper()
				if err := source.Acknowledge(ctx, []api.AckResult{{Token: d.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}); err != nil {
					t.Fatal(err)
				}
			}
			block := receive()
			if string(block.Record.Body) != "block" || block.Record.Attributes["stream"] != "stderr" {
				t.Fatalf("unexpected first delivery: %+v", block)
			}
			ack(block)
			waitPending(0, func(rt *streamRuntime) bool {
				return len(rt.assembler.streams) == 0
			})
			if tc.secondStall {
				// The old timeout is already assembled, but its emit is
				// blocked. No new partial exists during this entire wait.
				time.Sleep(tc.timeout + 30*time.Millisecond)
			}
			wantLast := "newend"
			if tc.stream == "stdout" {
				wantLast = markerContinuationTimeout + wantLast
			}
			want := []string{"stdout:stuck" + markerPartialTimeout, tc.stream + ":" + wantLast}
			eof := int64(len(initial + blocking + tail))
			var got []string
			for {
				d := receive()
				got = append(got, d.Record.Attributes["stream"]+":"+string(d.Record.Body))
				ack(d)
				cp, found, err := db.GetFileCheckpoint(ref.ID, path)
				if err != nil {
					t.Fatal(err)
				}
				if found && cp.Offset == eof {
					if !slices.Equal(got, want) {
						t.Fatalf("records=%q, want=%q; checkpoint=%d/%d", got, want, cp.Offset, eof)
					}
					return
				}
			}
		})
	}
}
