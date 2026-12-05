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

package vmconsole

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/config"
	"github.com/alibaba/opensandbox/nodeagent/pkg/pipeline"
	"github.com/alibaba/opensandbox/nodeagent/pkg/registry"
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
)

func fixture(t *testing.T) (*source, *streamRuntime, string) {
	t.Helper()
	root := t.TempDir()
	db, err := state.Open(t.TempDir(), "test", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	private, err := db.SourceState(api.SourceNameVMConsole)
	if err != nil {
		t.Fatal(err)
	}
	s := &source{cfg: config.Config{VMConsoleRoot: root, PerSandboxQueueBytes: 1 << 20, NodeName: "node-a", ClusterID: "test"}, state: private, streams: make(map[string]*streamRuntime), wake: make(chan struct{}, 1)}
	st := &streamRuntime{stream: stream{UID: "12345678-1234-1234-1234-123456789012", Sequence: 1, Started: time.Now().UTC().Truncate(time.Second), Resource: api.Resource{SandboxID: "sandbox-a", ClusterName: "test", Namespace: "ns", NodeName: "node-a"}}}
	s.streams[st.UID] = st
	filename := filepath.Join(root, "sandboxes", st.UID, "firecracker.log")
	st.Path = filename
	if err := os.MkdirAll(filepath.Dir(filename), 0750); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, current := range s.streams {
			if current.file != nil {
				_ = current.file.Close()
			}
		}
	})
	return s, st, filename
}

func acknowledge(t *testing.T, s *source, e *api.SourceEvent) {
	t.Helper()
	if e == nil || e.Delivery == nil {
		t.Fatal("expected a delivery")
	}
	if err := s.Acknowledge(context.Background(), []api.AckResult{{Token: e.Delivery.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}); err != nil {
		t.Fatal(err)
	}
}

func TestConsoleResumeAndDriverGC(t *testing.T) {
	requireFileIdentity(t)
	s, st, filename := fixture(t)
	if err := os.WriteFile(filename, []byte("hello\r\n\x00guest"), 0640); err != nil {
		t.Fatal(err)
	}
	e, err := s.read(st, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(e.Delivery.Record.Body) != "hello\r\n\x00guest" || st.Offset != 0 {
		t.Fatal("console bytes or unacknowledged offset changed")
	}
	acknowledge(t, s, e)
	_ = st.file.Close()
	st.file = nil
	var restored stream
	if err := s.state.View(func(r state.SourceStateReader) error {
		value, _, err := r.Get([]byte(st.UID))
		if err != nil {
			return err
		}
		return json.Unmarshal(value, &restored)
	}); err != nil {
		t.Fatal(err)
	}
	st.stream = restored
	f, err := os.OpenFile(filename, os.O_APPEND|os.O_WRONLY, 0640)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("tail")
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	e, err = s.read(st, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(e.Delivery.Record.Body) != "tail" {
		t.Fatal("restart replayed acknowledged bytes")
	}
	acknowledge(t, s, e)
	// GC removes the pathname while the collector still owns an open descriptor.
	if err := os.Remove(filename); err != nil {
		t.Skipf("host does not support unlinking open files: %v", err)
	}
	e, err = s.read(st, true)
	if err != nil {
		t.Fatal(err)
	}
	if e == nil || e.End == nil || e.End.Outcome.HadSourceGaps {
		t.Fatal("readable tail should finalize without a source gap")
	}
	if err := s.AcknowledgeEnd(context.Background(), e.End.EndToken); err != nil {
		t.Fatal(err)
	}
}

func TestConsoleMissingFileAndFinalizationRecovery(t *testing.T) {
	requireFileIdentity(t)
	s, st, _ := fixture(t)
	e, err := s.read(st, true)
	if err != nil {
		t.Fatal(err)
	}
	if e == nil || !e.End.Outcome.HadSourceGaps {
		t.Fatal("missing console must report a source gap")
	}
	st.ending = false
	again, err := s.read(st, true)
	if err != nil {
		t.Fatal(err)
	}
	if !again.End.EndToken.Equal(e.End.EndToken) || !again.End.Outcome.Equal(e.End.Outcome) {
		t.Fatal("recovered finalization changed")
	}
	if err := s.AcknowledgeEnd(context.Background(), e.End.EndToken); err != nil {
		t.Fatal(err)
	}
}

func TestConsoleReplacementAfterRestart(t *testing.T) {
	requireFileIdentity(t)
	s, st, filename := fixture(t)
	if err := os.WriteFile(filename, []byte("same-prefix"), 0640); err != nil {
		t.Fatal(err)
	}
	e, err := s.read(st, false)
	if err != nil {
		t.Fatal(err)
	}
	acknowledge(t, s, e)
	_ = st.file.Close()
	st.file = nil
	// Keep the old inode allocated so replacement cannot reuse it.
	if err := os.Rename(filename, filename+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte("same-prefix-new-instance"), 0640); err != nil {
		t.Fatal(err)
	}
	e, err = s.read(st, false)
	if err != nil {
		t.Fatal(err)
	}
	if e == nil || string(e.Delivery.Record.Body) != "same-prefix-new-instance" || !st.Outcome.HadSourceGaps {
		t.Fatal("replaced file incorrectly reused the previous offset")
	}
}

func requireFileIdentity(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("file identity requires Linux or Darwin")
	}
}

func TestRestartWithPendingConsoleSwitch(t *testing.T) {
	requireFileIdentity(t)
	for _, old := range []string{"survives", "removed", "replaced"} {
		t.Run(old, func(t *testing.T) {
			s, st, filename := fixture(t)
			payload := bytes.Repeat([]byte("a"), 150000)
			if err := os.WriteFile(filename, payload, 0640); err != nil {
				t.Fatal(err)
			}
			first, err := s.read(st, false)
			if err != nil {
				t.Fatal(err)
			}
			acknowledge(t, s, first)
			next := filepath.Join(s.cfg.VMConsoleRoot, "jails", "firecracker", st.UID[:32], "root", "firecracker.log")
			if err := os.MkdirAll(filepath.Dir(next), 0750); err != nil {
				t.Fatal(err)
			}
			writeMetadata(t, next, st, 2)
			if err := os.WriteFile(next, []byte("new"), 0640); err != nil {
				t.Fatal(err)
			}
			st.NextPath = next
			if err := s.save(&st.stream); err != nil {
				t.Fatal(err)
			}
			_ = st.file.Close()
			st.file = nil
			if old != "survives" {
				if err := os.Rename(filename, filename+".retired"); err != nil {
					t.Fatal(err)
				}
				if old == "replaced" {
					if err := os.WriteFile(filename, []byte("wrong inode"), 0640); err != nil {
						t.Fatal(err)
					}
				}
			}
			restored := &source{cfg: s.cfg, state: s.state, streams: make(map[string]*streamRuntime), done: make(chan struct{}), wake: make(chan struct{}, 1)}
			out := make(chan api.SourceEvent, 4)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(func() {
				cancel()
				if err := restored.Stop(context.Background()); err != nil {
					t.Error(err)
				}
			})
			if err := restored.Start(ctx, out); err != nil {
				t.Fatal(err)
			}
			var got []byte
			want := []byte("new")
			if old == "survives" {
				want = append(append([]byte(nil), payload[len(first.Delivery.Record.Body):]...), want...)
			}
			for len(got) < len(want) {
				select {
				case event := <-out:
					if event.Delivery == nil || event.Delivery.StreamRef != first.Delivery.StreamRef {
						t.Fatal("stream changed during recovery")
					}
					got = append(got, event.Delivery.Record.Body...)
					acknowledge(t, restored, &event)
				case <-time.After(5 * time.Second):
					t.Fatal("recovery stalled")
				}
			}
			if !bytes.Equal(got, want) {
				t.Fatal("old tail was skipped or replacement was read out of order")
			}
		})
	}
}

func writeMetadata(t *testing.T, filename string, st *streamRuntime, attempt int64) {
	t.Helper()
	data, err := json.Marshal(vmMetadata{Version: 1, UID: st.UID, Namespace: st.Resource.Namespace, Name: st.Resource.SandboxID, PlacementAttempt: attempt})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(filename), "fast-sandbox.json"), data, 0640); err != nil {
		t.Fatal(err)
	}
}

func TestMetadataDiscoveryRetriesAndSelectsNewest(t *testing.T) {
	s, st, direct := fixture(t)
	jail := filepath.Join(s.cfg.VMConsoleRoot, "jails", "firecracker", st.UID[:32], "root", "firecracker.log")
	if err := os.MkdirAll(filepath.Dir(jail), 0750); err != nil {
		t.Fatal(err)
	}
	for _, filename := range []string{direct, jail} {
		meta := filepath.Join(filepath.Dir(filename), "fast-sandbox.json")
		for _, data := range []string{"", `{`, `{"version":2,"uid":"` + st.UID + `","namespace":"ns","name":"sandbox-a"}`} {
			if err := os.WriteFile(meta, []byte(data), 0640); err != nil {
				t.Fatal(err)
			}
			found, err := s.discover()
			if err != nil || len(found) != 0 {
				t.Fatalf("invalid publication discovered: %v, %v", found, err)
			}
		}
		if err := os.Remove(meta); err != nil {
			t.Fatal(err)
		}
	}
	writeMetadata(t, direct, st, 1)
	writeMetadata(t, jail, st, 2)
	found, err := s.discover()
	if err != nil || len(found) != 1 || found[st.UID].path != jail {
		t.Fatalf("newest local directory not selected: %v, %v", found, err)
	}
	if err := os.Remove(filepath.Join(filepath.Dir(jail), "fast-sandbox.json")); err != nil {
		t.Fatal(err)
	}
	found, err = s.discover()
	if err != nil || found[st.UID].path != direct {
		t.Fatal("metadata disappearance was fatal or blocked retry")
	}
}

func TestLocalDiscoveryResumeGraceAndGC(t *testing.T) {
	requireFileIdentity(t)
	s, original, filename := fixture(t)
	delete(s.streams, original.UID)
	out := make(chan api.SourceEvent, 16)
	s.out = out
	writeMetadata(t, filename, original, 3)
	if err := os.WriteFile(filename, []byte("first"), 0640); err != nil {
		t.Fatal(err)
	}
	if err := s.scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := <-out
	if first.Delivery == nil || first.Delivery.Record.Resource.PodUID != "" {
		t.Fatal("local discovery fabricated Pod identity")
	}
	acknowledge(t, s, &first)
	st := s.streams[original.UID]
	if err := os.RemoveAll(filepath.Dir(filename)); err != nil {
		t.Fatal(err)
	}
	if err := s.scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st.Finalizing || st.MissingSince.IsZero() {
		t.Fatal("missing directory finalized without grace")
	}
	// Recreate at a different supported layout inside grace; drain the old fd first.
	jail := filepath.Join(s.cfg.VMConsoleRoot, "jails", "firecracker", st.UID[:32], "root", "firecracker.log")
	if err := os.MkdirAll(filepath.Dir(jail), 0750); err != nil {
		t.Fatal(err)
	}
	writeMetadata(t, jail, st, 4)
	if err := os.WriteFile(jail, []byte("resumed"), 0640); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.scan(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	resumed := <-out
	if resumed.Delivery == nil || string(resumed.Delivery.Record.Body) != "resumed" || resumed.Delivery.StreamRef != first.Delivery.StreamRef || len(s.streams) != 1 || !st.MissingSince.IsZero() {
		t.Fatal("returning directory split or failed to resume stream")
	}
	acknowledge(t, s, &resumed)
	if err := os.RemoveAll(filepath.Dir(jail)); err != nil {
		t.Fatal(err)
	}
	if err := s.scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	st.MissingSince = time.Now().Add(-disappearanceGrace - time.Second)
	if err := s.save(&st.stream); err != nil {
		t.Fatal(err)
	}
	if err := s.scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	end := <-out
	if end.End == nil {
		t.Fatal("missing directory never finalized")
	}
	if err := s.AcknowledgeEnd(context.Background(), end.End.EndToken); err != nil {
		t.Fatal(err)
	}
	st.EndedAt = time.Now().Add(-25 * time.Hour)
	if err := s.save(&st.stream); err != nil {
		t.Fatal(err)
	}
	if err := s.scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(s.streams) != 0 {
		t.Fatal("ended state not reclaimed")
	}
	if err := s.state.View(func(r state.SourceStateReader) error {
		_, exists, err := r.Get([]byte(st.UID))
		if exists {
			t.Error("ended checkpoint retained")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPendingMetadataKeepsReadableConsole(t *testing.T) {
	requireFileIdentity(t)
	s, st, filename := fixture(t)
	if err := os.WriteFile(filename, []byte("old"), 0640); err != nil {
		t.Fatal(err)
	}
	first, err := s.read(st, false)
	if err != nil {
		t.Fatal(err)
	}
	acknowledge(t, s, first)
	next := filepath.Join(s.cfg.VMConsoleRoot, "jails", "firecracker", st.UID[:32], "root", "firecracker.log")
	if err := os.MkdirAll(filepath.Dir(next), 0750); err != nil {
		t.Fatal(err)
	}
	writeMetadata(t, next, st, 2)
	st.MissingSince = time.Now().Add(-disappearanceGrace - time.Second)
	out := make(chan api.SourceEvent, 2)
	s.out = out
	if err := s.scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st.Finalizing || !st.MissingSince.IsZero() || len(out) != 0 {
		t.Fatal("pending console hid the readable old input")
	}
	// Also recover when the next file vanished after its path was selected.
	_ = st.file.Close()
	st.file, st.NextPath = nil, next
	if err := os.WriteFile(filename, []byte("oldtail"), 0640); err != nil {
		t.Fatal(err)
	}
	tail, err := s.read(st, false)
	if err != nil || tail == nil || tail.Delivery == nil || string(tail.Delivery.Record.Body) != "tail" {
		t.Fatalf("old input was not reopened: %v", err)
	}
	acknowledge(t, s, tail)
	if err := os.WriteFile(next, []byte("new"), 0640); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.scan(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	current := <-out
	if current.Delivery == nil || string(current.Delivery.Record.Body) != "new" || current.Delivery.StreamRef != first.Delivery.StreamRef {
		t.Fatal("new input did not continue the same stream")
	}
}

func TestReplacementDrainsBeforeSwitch(t *testing.T) {
	requireFileIdentity(t)
	for _, tc := range []struct {
		name  string
		ended bool
	}{{"running", false}, {"terminal", true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, filename := fixture(t)
			payload := bytes.Repeat([]byte("a"), 70000)
			if err := os.WriteFile(filename, payload, 0640); err != nil {
				t.Fatal(err)
			}
			first, err := s.read(st, tc.ended)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filename, filename+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filename, []byte("replacement"), 0640); err != nil {
				t.Fatal(err)
			}
			acknowledge(t, s, first)
			drained := append([]byte(nil), first.Delivery.Record.Body...)
			for len(drained) < len(payload) {
				tail, err := s.read(st, tc.ended)
				if err != nil {
					t.Fatal(err)
				}
				if tail == nil || tail.Delivery == nil || len(tail.Delivery.Record.Body) == 0 {
					t.Fatalf("replacement discarded readable old tail after %d/%d bytes", len(drained), len(payload))
				}
				drained = append(drained, tail.Delivery.Record.Body...)
				acknowledge(t, s, tail)
			}
			if !bytes.Equal(drained, payload) {
				t.Fatal("replacement corrupted readable old tail")
			}
			if _, err := s.read(st, tc.ended); err != nil {
				t.Fatal(err)
			}
			current, err := s.read(st, tc.ended)
			if err != nil {
				t.Fatal(err)
			}
			if current == nil || string(current.Delivery.Record.Body) != "replacement" || !st.Outcome.HadSourceGaps {
				t.Fatal("replacement not collected with gap")
			}
		})
	}
}

type countingState struct {
	registry.SourceState
	writes int
}

type gatedState struct {
	registry.SourceState
	failure error
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (g *gatedState) Update(fn func(state.SourceStateWriter) error) error {
	if g.failure != nil {
		return g.failure
	}
	if g.armed.CompareAndSwap(true, false) {
		close(g.entered)
		<-g.release
	}
	return g.SourceState.Update(fn)
}

func TestBlockedStreamSaveDoesNotBlockOtherStreamAck(t *testing.T) {
	s, first, _ := fixture(t)
	second := &streamRuntime{stream: first.stream}
	second.UID = "second-uid"
	tok := token{UID: second.UID, Sequence: second.Sequence, Offset: 5}
	value, err := json.Marshal(tok)
	if err != nil {
		t.Fatal(err)
	}
	second.pending = tokenID(tok)
	s.streams[second.UID] = second
	gated := &gatedState{SourceState: s.state, entered: make(chan struct{}), release: make(chan struct{})}
	s.state = gated
	gated.armed.Store(true)
	readDone := make(chan error, 1)
	go func() { _, err := s.read(first, true); readDone <- err }()
	defer func() {
		close(gated.release)
		select {
		case err := <-readDone:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("blocked scan did not finish")
		}
	}()
	select {
	case <-gated.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("scan did not reach checkpoint save")
	}
	acked := make(chan error, 1)
	go func() {
		acked <- s.Acknowledge(context.Background(), []api.AckResult{{Token: api.AckToken{Source: api.SourceNameVMConsole, ID: tokenID(tok), StreamRef: streamRef(tok.UID), Value: value}, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}})
	}()
	select {
	case err := <-acked:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("unrelated ACK waited for another stream's I/O")
	}
	if second.Offset != 5 || second.pending != "" {
		t.Fatal("ACK failed to commit progress")
	}
}

func TestRunFailureClosesOutputAndStops(t *testing.T) {
	s, st, filename := fixture(t)
	s.done = make(chan struct{})
	failures := make(chan error, 1)
	s.onError = func(err error) { failures <- err }
	writeMetadata(t, filename, st, 1)
	delete(s.streams, st.UID)
	s.state = &gatedState{SourceState: s.state, failure: errors.New("checkpoint save failed")}
	out := make(chan api.SourceEvent, 1)
	if err := s.Start(context.Background(), out); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer stopCancel()
		if err := s.Stop(stopCtx); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-failures:
	case <-ctx.Done():
		t.Fatal("checkpoint error was not reported")
	}
	select {
	case _, open := <-out:
		if open {
			t.Fatal("failed source emitted data")
		}
	case <-ctx.Done():
		t.Fatal("failed source left output open")
	}
}

func TestStartRejectsInvalidCheckpoint(t *testing.T) {
	for _, invalid := range []string{"json", "escaped-path"} {
		t.Run(invalid, func(t *testing.T) {
			s, st, _ := fixture(t)
			payload := []byte("invalid json")
			if invalid == "escaped-path" {
				st.Path = filepath.Join(s.cfg.VMConsoleRoot, "..", "outside", "firecracker.log")
				var err error
				payload, err = json.Marshal(st.stream)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := s.state.Update(func(w state.SourceStateWriter) error { return w.Put([]byte(st.UID), payload) }); err != nil {
				t.Fatal(err)
			}
			if err := s.Start(context.Background(), make(chan api.SourceEvent, 1)); err == nil {
				t.Fatal("invalid checkpoint accepted")
			}
		})
	}
}

func (c *countingState) Update(fn func(state.SourceStateWriter) error) error {
	c.writes++
	return c.SourceState.Update(fn)
}

func TestIdleConsoleDoesNotWriteCheckpoint(t *testing.T) {
	requireFileIdentity(t)
	s, st, filename := fixture(t)
	counter := &countingState{SourceState: s.state}
	s.state = counter
	if err := os.WriteFile(filename, []byte("data"), 0640); err != nil {
		t.Fatal(err)
	}
	event, err := s.read(st, false)
	if err != nil {
		t.Fatal(err)
	}
	acknowledge(t, s, event)
	writes := counter.writes
	for range 3 {
		event, err := s.read(st, false)
		if err != nil || event != nil {
			t.Fatalf("unexpected idle result: %v", err)
		}
	}
	if counter.writes != writes {
		t.Fatal("idle poll wrote checkpoint")
	}
}

func TestAcknowledgementValidationAndDropReason(t *testing.T) {
	for _, tc := range []struct {
		name        string
		disposition api.AckDisposition
		guarantee   api.DeliveryGuarantee
		rejected    bool
	}{
		{"invalid disposition", "invalid", api.GuaranteeDurable, true},
		{"invalid guarantee", api.AckDelivered, "invalid", true},
		{"empty drop reason", api.AckIntentionalDrop, api.GuaranteeBestEffort, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, _ := fixture(t)
			counter := &countingState{SourceState: s.state}
			s.state = counter
			tok := token{UID: st.UID, Sequence: st.Sequence, Offset: 5}
			value, err := json.Marshal(tok)
			if err != nil {
				t.Fatal(err)
			}
			st.pending = tokenID(tok)
			result := api.AckResult{Token: api.AckToken{Source: api.SourceNameVMConsole, ID: tokenID(tok), StreamRef: streamRef(tok.UID), Value: value}, Disposition: tc.disposition, Guarantee: tc.guarantee}
			err = s.Acknowledge(context.Background(), []api.AckResult{result})
			if tc.rejected {
				if err == nil || api.IsRetryableError(err) {
					t.Fatalf("expected permanent error, got %v", err)
				}
				if st.Offset != 0 || st.pending != tokenID(tok) || counter.writes != 0 {
					t.Fatal("invalid ACK changed progress")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var saved stream
			if err := s.state.View(func(r state.SourceStateReader) error {
				data, _, err := r.Get([]byte(st.UID))
				if err != nil {
					return err
				}
				return json.Unmarshal(data, &saved)
			}); err != nil {
				t.Fatal(err)
			}
			if saved.Offset != 5 || !saved.Outcome.HadDrops || len(saved.Outcome.LossReasons) != 1 || saved.Outcome.LossReasons[0] != "pipeline-policy-drop" {
				t.Fatalf("unexpected checkpoint: %+v", saved)
			}
		})
	}
}

func TestRepeatedEndAcknowledgementKeepsRetentionBoundary(t *testing.T) {
	s, st, _ := fixture(t)
	counter := &countingState{SourceState: s.state}
	s.state = counter
	st.Finalizing = true
	event := s.endEvent(st)
	if err := s.AcknowledgeEnd(context.Background(), event.End.EndToken); err != nil {
		t.Fatal(err)
	}
	endedAt := st.EndedAt
	writes := counter.writes
	if endedAt.IsZero() || !st.Ended {
		t.Fatal("first end ACK did not finish stream")
	}
	if err := s.AcknowledgeEnd(context.Background(), event.End.EndToken); err != nil {
		t.Fatal(err)
	}
	if !st.EndedAt.Equal(endedAt) || counter.writes != writes {
		t.Fatal("repeated end ACK changed retention boundary or wrote state")
	}
	invalid := event.End.EndToken
	invalid.ID = "invalid"
	if err := s.AcknowledgeEnd(context.Background(), invalid); err == nil {
		t.Fatal("ended stream accepted invalid token")
	}
}

func TestPipelinedChunksCommitContiguousPrefixOnOutOfOrderDropAck(t *testing.T) {
	requireFileIdentity(t)
	s, st, filename := fixture(t)
	payload := bytes.Repeat([]byte("z"), 200<<10)
	if err := os.WriteFile(filename, payload, 0o640); err != nil {
		t.Fatal(err)
	}
	var events []*api.SourceEvent
	for range 3 {
		ev, err := s.read(st, false)
		if err != nil || ev == nil || ev.Delivery == nil {
			t.Fatalf("read pipelined chunk err=%v ev=%+v", err, ev)
		}
		events = append(events, ev)
	}
	if st.Offset != 0 {
		t.Fatalf("unacknowledged pipelined read advanced checkpoint offset=%d", st.Offset)
	}
	// Acknowledge chunk 1 (middle chunk) as an intentional drop BEFORE chunk 0!
	// Checkpoint Offset must stay at 0 so crash recovery does not skip chunk 0.
	if err := s.Acknowledge(context.Background(), []api.AckResult{{
		Token:       events[1].Delivery.AckToken,
		Disposition: api.AckIntentionalDrop,
		Reason:      "pipeline-rate-limit",
		Guarantee:   api.GuaranteeDurable,
	}}); err != nil {
		t.Fatal(err)
	}
	if st.Offset != 0 || st.Outcome.HadDrops {
		t.Fatalf("out-of-order ACK crossed unacknowledged prefix: offset=%d outcome=%+v", st.Offset, st.Outcome)
	}

	// Now acknowledge chunk 0: both chunk 0 and chunk 1 commit atomically!
	acknowledge(t, s, events[0])
	wantAfterTwo := int64(len(events[0].Delivery.Record.Body) + len(events[1].Delivery.Record.Body))
	if st.Offset != wantAfterTwo || !st.Outcome.HadDrops || !slices.Contains(st.Outcome.LossReasons, "pipeline-rate-limit") {
		t.Fatalf("contiguous prefix did not commit chunk0+chunk1: offset=%d want=%d outcome=%+v", st.Offset, wantAfterTwo, st.Outcome)
	}

	// Idempotent duplicate ACK of already-committed chunk 0 must succeed without error.
	acknowledge(t, s, events[0])

	// Acknowledge chunk 2.
	acknowledge(t, s, events[2])
	wantAfterThree := wantAfterTwo + int64(len(events[2].Delivery.Record.Body))
	if st.Offset != wantAfterThree {
		t.Fatalf("offset=%d, want %d", st.Offset, wantAfterThree)
	}
}

func Test100IdleVMsAndActive4MiBDoesNotStormDiscovery(t *testing.T) {
	requireFileIdentity(t)
	root := t.TempDir()
	db, err := state.Open(t.TempDir(), "test", 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	private, err := db.SourceState(api.SourceNameVMConsole)
	if err != nil {
		t.Fatal(err)
	}

	const idleVMs = 100
	for i := range idleVMs {
		uid := fmt.Sprintf("idle-vm-%04d", i)
		logPath := filepath.Join(root, "sandboxes", uid, "firecracker.log")
		if err := os.MkdirAll(filepath.Dir(logPath), 0o750); err != nil {
			t.Fatal(err)
		}
		writeMetadata(t, logPath, &streamRuntime{stream: stream{UID: uid, Resource: api.Resource{SandboxID: uid, Namespace: "ns"}}}, 1)
		if err := os.WriteFile(logPath, nil, 0o640); err != nil {
			t.Fatal(err)
		}
	}

	activeUID := "active-vm-4mib"
	activeLog := filepath.Join(root, "sandboxes", activeUID, "firecracker.log")
	if err := os.MkdirAll(filepath.Dir(activeLog), 0o750); err != nil {
		t.Fatal(err)
	}
	writeMetadata(t, activeLog, &streamRuntime{stream: stream{UID: activeUID, Resource: api.Resource{SandboxID: activeUID, Namespace: "ns"}}}, 1)
	const activeBytes = 4 << 20 // 4 MiB = 64 chunks of 64 KiB
	wantActive := make([]byte, activeBytes)
	for i := range wantActive {
		wantActive[i] = byte('a' + (i % 26))
	}
	if err := os.WriteFile(activeLog, wantActive, 0o640); err != nil {
		t.Fatal(err)
	}

	s := &source{
		cfg:     config.Config{VMConsoleRoot: root, PerSandboxQueueBytes: 2 << 20, NodeName: "node-a", ClusterID: "test"},
		state:   private,
		streams: make(map[string]*streamRuntime),
		dirty:   make(map[string]struct{}),
		done:    make(chan struct{}),
		wake:    make(chan struct{}, 1),
	}
	out := make(chan api.SourceEvent, 32)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		if err := s.Stop(stopCtx); err != nil {
			t.Errorf("Stop() error=%v", err)
		}
	}()

	started := time.Now()
	if err := s.Start(ctx, out); err != nil {
		t.Fatal(err)
	}

	gotActive := make([]byte, 0, activeBytes)
	idleDeliveries := 0
	targetRef := streamRef(activeUID)
	var batch []api.AckResult
	flushBatch := func() {
		if len(batch) == 0 {
			return
		}
		if err := s.Acknowledge(context.Background(), batch); err != nil {
			t.Fatal(err)
		}
		batch = batch[:0]
	}
	for len(gotActive) < activeBytes {
		select {
		case ev := <-out:
			if ev.Delivery == nil {
				t.Fatalf("unexpected non-delivery event: %+v", ev)
			}
			if ev.Delivery.StreamRef == targetRef {
				gotActive = append(gotActive, ev.Delivery.Record.Body...)
			} else {
				idleDeliveries++
			}
			batch = append(batch, api.AckResult{Token: ev.Delivery.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable})
			// Drain any immediately pipelined deliveries into the same batch ACK, matching Pipeline worker batching.
			for len(batch) < maxInFlightChunks {
				select {
				case nextEv := <-out:
					if nextEv.Delivery == nil {
						t.Fatalf("unexpected non-delivery event: %+v", nextEv)
					}
					if nextEv.Delivery.StreamRef == targetRef {
						gotActive = append(gotActive, nextEv.Delivery.Record.Body...)
					} else {
						idleDeliveries++
					}
					batch = append(batch, api.AckResult{Token: nextEv.Delivery.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable})
				default:
					goto readyToFlush
				}
			}
		readyToFlush:
			flushBatch()
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out draining 4 MiB: gotActive=%d idleDeliveries=%d", len(gotActive), idleDeliveries)
		}
	}
	elapsed := time.Since(started)
	opens := s.metadataOpens.Load()
	mbPerSec := (float64(activeBytes) / (1 << 20)) / elapsed.Seconds()
	t.Logf("100 idle VMs + 1 active 4 MiB VM: elapsed=%v (%.1f MiB/s), fast-sandbox.json opens=%d (old behavior: >=6,464 opens)", elapsed, mbPerSec, opens)

	if !bytes.Equal(gotActive, wantActive) {
		t.Fatal("4 MiB active VM payload corrupted or reordered")
	}
	// Before fix, 64 active chunks + 100 idle chunks triggered >= 64 * 101 = 6,464+ metadata opens.
	// With dirty-only wake draining, metadata opens happen only once per 1s discovery tick (~101 opens).
	maxExpectedOpens := int64((idleVMs + 1) * (int(elapsed/time.Second) + 2))
	if opens > maxExpectedOpens {
		t.Fatalf("discovery storm regression: fast-sandbox.json opens=%d, want <= %d", opens, maxExpectedOpens)
	}
}

func BenchmarkVMConsole100IdlePlusActive4MiB(b *testing.B) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		b.Skip("file identity requires Linux or Darwin")
	}
	const idleVMs = 100
	const activeBytes = 4 << 20
	payload := bytes.Repeat([]byte("x"), activeBytes)
	b.SetBytes(activeBytes)
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		b.StopTimer()
		root := b.TempDir()
		db, err := state.Open(b.TempDir(), "bench", 16<<20)
		if err != nil {
			b.Fatal(err)
		}
		private, err := db.SourceState(api.SourceNameVMConsole)
		if err != nil {
			_ = db.Close()
			b.Fatal(err)
		}
		for i := range idleVMs {
			uid := fmt.Sprintf("idle-vm-%04d", i)
			logPath := filepath.Join(root, "sandboxes", uid, "firecracker.log")
			if err := os.MkdirAll(filepath.Dir(logPath), 0o750); err != nil {
				b.Fatal(err)
			}
			meta, _ := json.Marshal(vmMetadata{Version: 1, UID: uid, Namespace: "ns", Name: uid, PlacementAttempt: 1})
			if err := os.WriteFile(filepath.Join(filepath.Dir(logPath), "fast-sandbox.json"), meta, 0o640); err != nil {
				b.Fatal(err)
			}
			if err := os.WriteFile(logPath, nil, 0o640); err != nil {
				b.Fatal(err)
			}
		}
		activeUID := "active-vm-4mib"
		activeLog := filepath.Join(root, "sandboxes", activeUID, "firecracker.log")
		if err := os.MkdirAll(filepath.Dir(activeLog), 0o750); err != nil {
			b.Fatal(err)
		}
		meta, _ := json.Marshal(vmMetadata{Version: 1, UID: activeUID, Namespace: "ns", Name: activeUID, PlacementAttempt: 1})
		if err := os.WriteFile(filepath.Join(filepath.Dir(activeLog), "fast-sandbox.json"), meta, 0o640); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(activeLog, nil, 0o640); err != nil {
			b.Fatal(err)
		}
		s := &source{
			cfg:     config.Config{VMConsoleRoot: root, PerSandboxQueueBytes: 2 << 20, NodeName: "node-a", ClusterID: "bench"},
			state:   private,
			streams: make(map[string]*streamRuntime),
			dirty:   make(map[string]struct{}),
			done:    make(chan struct{}),
			wake:    make(chan struct{}, 1),
		}
		out := make(chan api.SourceEvent, 32)
		s.out = out
		if err := s.scan(context.Background()); err != nil {
			b.Fatal(err)
		}
		s.metadataOpens.Store(0)
		if err := os.WriteFile(activeLog, payload, 0o640); err != nil {
			b.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		b.StartTimer()
		if err := s.Start(ctx, out); err != nil {
			b.Fatal(err)
		}
		received := 0
		var batch []api.AckResult
		for received < activeBytes {
			ev := <-out
			received += len(ev.Delivery.Record.Body)
			batch = append(batch, api.AckResult{Token: ev.Delivery.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable})
			for len(batch) < maxInFlightChunks && received < activeBytes {
				select {
				case nextEv := <-out:
					received += len(nextEv.Delivery.Record.Body)
					batch = append(batch, api.AckResult{Token: nextEv.Delivery.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable})
				default:
					goto ackBatch
				}
			}
		ackBatch:
			if err := s.Acknowledge(context.Background(), batch); err != nil {
				b.Fatal(err)
			}
			batch = batch[:0]
		}
		b.ReportMetric(float64(s.metadataOpens.Load()), "metadata_opens/op")
		b.StopTimer()
		cancel()
		_ = s.Stop(context.Background())
		_ = db.Close()
	}
}

type pipelineCaptureSink struct {
	mu      sync.Mutex
	payload []byte
	batches int
	done    chan struct{}
	target  int
}

func (s *pipelineCaptureSink) Capabilities() api.Capabilities {
	return api.Capabilities{RecordKinds: []api.RecordKind{api.RecordKindVMConsole}}
}

func (s *pipelineCaptureSink) Guarantee() api.DeliveryGuarantee {
	return api.GuaranteeDurable
}

func (s *pipelineCaptureSink) Consume(_ context.Context, batch api.Batch) error {
	s.mu.Lock()
	for _, item := range batch.Items {
		s.payload = append(s.payload, item.Record.Body...)
	}
	s.batches++
	reached := len(s.payload) >= s.target
	s.mu.Unlock()
	if reached {
		select {
		case <-s.done:
		default:
			close(s.done)
		}
	}
	return nil
}

func (s *pipelineCaptureSink) Finalize(context.Context, api.FinalizeRequest) error { return nil }
func (s *pipelineCaptureSink) Close(context.Context) error                         { return nil }

func TestVMConsoleInFlightWindowTriggersPipelineBatchFlushWithoutTimerWait(t *testing.T) {
	requireFileIdentity(t)
	root := t.TempDir()
	db, err := state.Open(t.TempDir(), "vmconsole-pipeline", 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	private, err := db.SourceState(api.SourceNameVMConsole)
	if err != nil {
		t.Fatal(err)
	}

	const totalBytes = 4 << 20 // 4 MiB = 512 chunks of 8 KiB = 2 full 256-item batches
	want := make([]byte, totalBytes)
	for i := range want {
		want[i] = byte('a' + (i % 26))
	}
	uid := "vm-throughput-4mib"
	logPath := filepath.Join(root, "sandboxes", uid, "firecracker.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o750); err != nil {
		t.Fatal(err)
	}
	writeMetadata(t, logPath, &streamRuntime{stream: stream{UID: uid, Resource: api.Resource{SandboxID: "sb-4mib", Namespace: "ns"}}}, 1)
	if err := os.WriteFile(logPath, want, 0o640); err != nil {
		t.Fatal(err)
	}

	src := &source{
		cfg:     config.Config{VMConsoleRoot: root, PerSandboxQueueBytes: 4 << 20, NodeName: "node-a", ClusterID: "test"},
		state:   private,
		streams: make(map[string]*streamRuntime),
		dirty:   make(map[string]struct{}),
		done:    make(chan struct{}),
		wake:    make(chan struct{}, 1),
	}
	sink := &pipelineCaptureSink{
		payload: make([]byte, 0, totalBytes),
		done:    make(chan struct{}),
		target:  totalBytes,
	}
	log := logger.MustNew(logger.Config{Level: "error"})
	pipe, err := pipeline.New(pipeline.Config{
		BatchMaxItems:        config.InternalBatchMaxItems,
		FlushInterval:        config.InternalBatchFlushInterval,
		SinkTimeout:          5 * time.Second,
		RetryMaxInterval:     time.Second,
		MemoryBudgetBytes:    16 << 20,
		PerSandboxQueueBytes: 4 << 20,
		DropPolicy:           "block",
	}, src, sink, db, "vmconsole-pipeline", log, func(err error) {
		t.Errorf("unexpected pipeline error: %v", err)
	})
	if err != nil {
		t.Fatal(err)
	}

	events := make(chan api.SourceEvent, 32)
	runCtx, cancel := context.WithCancel(context.Background())
	pipeDone := make(chan error, 1)
	started := time.Now()
	if err := src.Start(runCtx, events); err != nil {
		t.Fatal(err)
	}
	go func() {
		pipeDone <- pipe.Run(runCtx, events)
	}()
	defer func() {
		cancel()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		_ = src.Stop(stopCtx)
		<-pipeDone
		_ = pipe.Close(stopCtx)
	}()

	select {
	case <-sink.done:
	case <-time.After(2 * time.Second):
		sink.mu.Lock()
		gotLen := len(sink.payload)
		sink.mu.Unlock()
		t.Fatalf("timed out waiting for 4 MiB pipeline flush: got %d/%d bytes", gotLen, totalBytes)
	}

	// Wait for the final batch ACK to advance st.Offset in vmconsole to 4 MiB.
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		st := src.lookup(uid)
		if st != nil {
			st.mu.Lock()
			ackedOffset := st.Offset
			st.mu.Unlock()
			if ackedOffset == totalBytes {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for 4 MiB ACK to commit in vmconsole")
		}
		time.Sleep(time.Millisecond)
	}
	elapsed := time.Since(started)
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("4 MiB VM console stream took %v (>= 500ms); item-count batch flush did not bypass 1s FlushInterval", elapsed)
	}

	sink.mu.Lock()
	gotPayload := slices.Clone(sink.payload)
	batches := sink.batches
	sink.mu.Unlock()
	if !bytes.Equal(gotPayload, want) {
		t.Fatal("4 MiB VM console payload corrupted through pipeline")
	}
	if batches < 2 {
		t.Fatalf("expected >= 2 full 256-item batches for 4 MiB, got %d", batches)
	}
}
