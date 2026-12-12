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

//go:build linux || darwin

package vmconsole

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/config"
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
	"golang.org/x/sys/unix"
)

func TestFIFOAndSymlinkDoNotHangOrKillHealthyNeighborVM(t *testing.T) {
	root := t.TempDir()
	db, err := state.Open(t.TempDir(), "test", 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	private, err := db.SourceState(api.SourceNameVMConsole)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Metadata FIFO with zero writers: blocking os.Open would hang forever.
	metaFIFODir := filepath.Join(root, "sandboxes", "fifo-metadata-uid")
	if err := os.MkdirAll(metaFIFODir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(metaFIFODir, "fast-sandbox.json"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Valid metadata, but firecracker.log is an unwriter'd FIFO.
	consoleFIFOUID := "fifo-console-uid"
	consoleFIFOLog := filepath.Join(root, "sandboxes", consoleFIFOUID, "firecracker.log")
	if err := os.MkdirAll(filepath.Dir(consoleFIFOLog), 0o750); err != nil {
		t.Fatal(err)
	}
	writeMetadata(t, consoleFIFOLog, &streamRuntime{stream: stream{UID: consoleFIFOUID, Resource: api.Resource{SandboxID: "sb-fifo", Namespace: "ns"}}}, 1)
	if err := unix.Mkfifo(consoleFIFOLog, 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Valid metadata, but firecracker.log is a symlink pointing outside the sandbox directory.
	symlinkUID := "symlink-console-uid"
	symlinkLog := filepath.Join(root, "sandboxes", symlinkUID, "firecracker.log")
	if err := os.MkdirAll(filepath.Dir(symlinkLog), 0o750); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("host-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeMetadata(t, symlinkLog, &streamRuntime{stream: stream{UID: symlinkUID, Resource: api.Resource{SandboxID: "sb-symlink", Namespace: "ns"}}}, 1)
	if err := os.Symlink(outsideFile, symlinkLog); err != nil {
		t.Fatal(err)
	}

	// 4. Healthy neighbor VM that must stream and finalize without gaps.
	healthyUID := "healthy-neighbor-uid"
	healthyLog := filepath.Join(root, "sandboxes", healthyUID, "firecracker.log")
	if err := os.MkdirAll(filepath.Dir(healthyLog), 0o750); err != nil {
		t.Fatal(err)
	}
	writeMetadata(t, healthyLog, &streamRuntime{stream: stream{UID: healthyUID, Resource: api.Resource{SandboxID: "sb-healthy", Namespace: "ns"}}}, 1)
	if err := os.WriteFile(healthyLog, []byte("neighbor-boot-ok\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	var runErr atomic.Value
	s := &source{
		cfg:     config.Config{VMConsoleRoot: root, PerSandboxQueueBytes: 1 << 20, NodeName: "node-a", ClusterID: "test"},
		state:   private,
		onError: func(err error) { runErr.Store(err) },
		streams: make(map[string]*streamRuntime),
		dirty:   make(map[string]struct{}),
		done:    make(chan struct{}),
		wake:    make(chan struct{}, 1),
	}
	out := make(chan api.SourceEvent, 16)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		if err := s.Stop(stopCtx); err != nil {
			t.Errorf("Stop() error=%v", err)
		}
	}()
	if err := s.Start(ctx, out); err != nil {
		t.Fatal(err)
	}

	select {
	case ev, ok := <-out:
		if !ok {
			t.Fatalf("source closed output unexpectedly: %v", runErr.Load())
		}
		if ev.Delivery == nil || ev.Delivery.StreamRef != streamRef(healthyUID) || string(ev.Delivery.Record.Body) != "neighbor-boot-ok\n" {
			t.Fatalf("unexpected delivery: %+v", ev)
		}
		acknowledge(t, s, &ev)
	case <-time.After(3 * time.Second):
		t.Fatal("FIFO blocked vm-console scan or killed healthy neighbor VM")
	}

	// Keep the same collector running (retaining healthy's open fd across driver GC),
	// remove all sandbox directories, wait for MissingSince, and fast-forward past disappearanceGrace.
	for _, dir := range []string{filepath.Dir(consoleFIFOLog), filepath.Dir(symlinkLog), filepath.Dir(healthyLog)} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		allMissing := true
		for _, uid := range []string{consoleFIFOUID, symlinkUID, healthyUID} {
			st := s.lookup(uid)
			if st == nil {
				allMissing = false
				break
			}
			st.mu.Lock()
			zero := st.MissingSince.IsZero()
			st.mu.Unlock()
			if zero {
				allMissing = false
			}
		}
		if allMissing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("streams did not record MissingSince")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, uid := range []string{consoleFIFOUID, symlinkUID, healthyUID} {
		st := s.lookup(uid)
		st.mu.Lock()
		st.MissingSince = time.Now().UTC().Add(-disappearanceGrace - time.Second)
		saveErr := s.save(&st.stream)
		st.mu.Unlock()
		if saveErr != nil {
			t.Fatal(saveErr)
		}
	}

	ends := make(map[string]*api.StreamEnd)
	for len(ends) < 3 {
		select {
		case ev := <-out:
			if ev.End == nil {
				t.Fatalf("expected StreamEnd, got %+v", ev)
			}
			ends[ev.End.StreamRef.ID] = ev.End
			if err := s.AcknowledgeEnd(context.Background(), ev.End.EndToken); err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for ends, got %d", len(ends))
		}
	}

	healthyEnd := ends[streamRef(healthyUID).ID]
	if healthyEnd == nil || healthyEnd.Outcome.HadSourceGaps || healthyEnd.Outcome.HadDrops {
		t.Fatalf("healthy VM finalized with unexpected loss: %+v", healthyEnd)
	}
	for _, badUID := range []string{consoleFIFOUID, symlinkUID} {
		badEnd := ends[streamRef(badUID).ID]
		if badEnd == nil || !badEnd.Outcome.HadSourceGaps || !slices.Contains(badEnd.Outcome.LossReasons, "vm-console-nonregular-file") {
			t.Fatalf("bad VM %s end outcome=%+v, want vm-console-nonregular-file gap", badUID, badEnd)
		}
	}
	if failed := runErr.Load(); failed != nil {
		t.Fatalf("unexpected source error: %v", failed)
	}
}
