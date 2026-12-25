//go:build subjectbench

// Copyright 2026 The OpenSandbox Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

package fastsandbox

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/mitmproxy"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/revision"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

// Opt in with -tags subjectbench. IPC uses the real Python owner/receiver and
// real production drain; it excludes nft, live TLS traffic and disk persistence.
func subjectBenchSizes() []int {
	sizes := []int{1, 256, 1024, 2048, 4096}
	if value := os.Getenv("SUBJECT_BENCH_SIZES"); value != "" {
		sizes = nil
		for _, part := range strings.Split(value, ",") {
			n, err := strconv.Atoi(part)
			if err != nil || n < 1 || n > 4096 {
				panic("invalid SUBJECT_BENCH_SIZES")
			}
			sizes = append(sizes, n)
		}
	}
	return sizes
}

func subjectBenchTarget(i int) revision.SubjectTarget {
	return revision.SubjectTarget{SubjectKey: fmt.Sprintf("s-bench-%05d", i), SubjectGeneration: fmt.Sprintf("generation-%05d", i)}
}

func subjectBenchDrain() *fastSandboxSubjectDrain {
	return &fastSandboxSubjectDrain{
		wake: make(chan struct{}, 1), done: make(chan struct{}), deadline: 5 * time.Second,
		fences: make(map[subject.Subject]subject.Fencing), snapshots: make(map[subject.Subject]*fastSandboxSubjectSnapshot),
		registrations: make(map[subject.Subject]uint64), authorityGenerations: make(map[subject.Subject]uint64),
		acked: make(map[subject.Subject]fastSandboxSubjectACK), ackWaiters: make(map[subject.Subject]chan struct{}),
		degraded: make(map[string]bool), snapshotFailures: make(map[subject.Subject]bool),
	}
}

func subjectBenchSnapshot(tb testing.TB, bindings int, version int64) *fastSandboxSubjectSnapshot {
	tb.Helper()
	snapshot := credentialvault.ActiveSnapshot{Revision: version, Redactions: []string{"fixture-value"}}
	for i := 0; i < bindings; i++ {
		snapshot.Bindings = append(snapshot.Bindings, credentialvault.ActiveBinding{
			Name:    fmt.Sprintf("binding-%04d", i),
			Match:   credentialvault.Match{Schemes: []string{"https"}, Hosts: []string{"api.example.com"}, Methods: []string{"GET"}, Paths: []string{fmt.Sprintf("/api/%d/*", i)}},
			Headers: []credentialvault.InjectionHeader{{Name: "X-Benchmark", Value: "fixture-value"}},
		})
	}
	payload, err := credentialvault.MarshalDecisionSnapshot(snapshot, 0)
	if err != nil {
		tb.Fatal(err)
	}
	return &fastSandboxSubjectSnapshot{payload: payload, digest: sha256.Sum256(payload), vaultRevision: version}
}

func subjectBenchIntent(d *fastSandboxSubjectDrain, i int, snapshot *fastSandboxSubjectSnapshot) fastSandboxSubjectIntent {
	target := subjectBenchTarget(i)
	subj := subject.Subject(target.SubjectKey)
	return fastSandboxSubjectIntent{subj: subj, target: target, fence: d.fences[subj], snapshot: snapshot, registration: d.registrations[subj], epoch: d.current}
}

func subjectBenchServer(n int) *fastSandboxPolicyServer {
	s := newFastSandboxPolicyServer(context.Background(), subject.NewRegistry(nil, nil), nil)
	s.subjectDrain = subjectBenchDrain()
	for i := 0; i < n; i++ {
		subj := subject.Subject(subjectBenchTarget(i).SubjectKey)
		fence := subject.Fencing{RuntimeInstanceID: "runtime", AttachmentID: "attachment"}
		s.subjectDrain.fences[subj] = fence
		s.subjectDrain.registrations[subj] = uint64(i + 1)
	}
	return s
}

func BenchmarkSubjectRecordSnapshot(b *testing.B) {
	for _, n := range subjectBenchSizes() {
		for _, bindings := range []int{1, 16, 256} {
			b.Run(fmt.Sprintf("N=%d/B=%d", n, bindings), func(b *testing.B) {
				s := subjectBenchServer(n)
				d := s.subjectDrain
				snap := subjectBenchSnapshot(b, bindings, 1)
				for i := 0; i < n; i++ {
					d.queue.push(subjectBenchIntent(d, i, snap))
				}
				subj := subject.Subject(subjectBenchTarget(n - 1).SubjectKey)
				store := credentialvault.NewSubjectStore()
				req := credentialvault.CreateRequest{Credentials: []credentialvault.Credential{{Name: "fixture", Source: json.RawMessage(`{"type":"inline","value":"fixture-value"}`)}}}
				for i := 0; i < bindings; i++ {
					req.Bindings = append(req.Bindings, credentialvault.Binding{Name: fmt.Sprintf("binding-%04d", i), Match: credentialvault.Match{Schemes: []string{"https"}, Hosts: []string{"api.example.com"}, Methods: []string{"GET"}, Paths: []string{fmt.Sprintf("/api/%d/*", i)}}, Auth: credentialvault.Auth{Type: "apiKey", Name: "X-Benchmark", Credential: "fixture"}})
				}
				pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"api.example.com"}]}`)
				if err != nil {
					b.Fatal(err)
				}
				if err := store.Reload(1, req, pol); err != nil {
					b.Fatal(err)
				}
				s.vaults[subj] = vaultEntry{store: store, fence: d.fences[subj]}
				b.ReportAllocs()
				var hold time.Duration
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					s.mu.Lock()
					start := time.Now()
					s.recordSubjectSnapshotLocked(subj, d.fences[subj])
					hold += time.Since(start)
					s.mu.Unlock()
				}
				b.StopTimer()
				if d.queue.fifo.Len() != n || d.snapshots[subj] == nil {
					b.Fatal("snapshot was not enqueued/coalesced")
				}
				b.ReportMetric(float64(hold.Nanoseconds())/float64(b.N), "lock-ns/op")
				b.ReportMetric(float64(len(d.snapshots[subj].payload)), "payload-B")
			})
		}
	}
}

func BenchmarkSubjectEnqueue(b *testing.B) {
	for _, n := range subjectBenchSizes() {
		for _, mode := range []string{"append", "coalesce-tail"} {
			b.Run(fmt.Sprintf("N=%d/%s", n, mode), func(b *testing.B) {
				d := subjectBenchDrain()
				snap := subjectBenchSnapshot(b, 1, 1)
				for i := 0; i < n; i++ {
					d.queue.push(subjectBenchIntent(d, i, snap))
				}
				next := subjectBenchIntent(d, n, snap)
				if mode == "coalesce-tail" {
					next = *d.queue.fifo.Back().Value.(*fastSandboxSubjectIntent)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					d.enqueueInstallLocked(next)
					if mode == "append" {
						d.queue.remove(d.queue.fifo.Back())
					}
				}
				b.StopTimer()
				if d.queue.fifo.Len() != n {
					b.Fatal("queue shape changed")
				}
			})
		}
	}
}

type subjectBenchChild struct {
	input  io.WriteCloser
	output *json.Decoder
}

func (c *subjectBenchChild) exchange(tb testing.TB, value any) map[string]any {
	tb.Helper()
	c.send(tb, value)
	return c.receive(tb)
}

func (c *subjectBenchChild) send(tb testing.TB, value any) {
	tb.Helper()
	if err := json.NewEncoder(c.input).Encode(value); err != nil {
		tb.Fatal(err)
	}
}

func (c *subjectBenchChild) receive(tb testing.TB) map[string]any {
	tb.Helper()
	done := make(chan struct{})
	var result map[string]any
	var err error
	go func() { err = c.output.Decode(&result); close(done) }()
	select {
	case <-done:
	case <-time.After(12 * time.Second):
		tb.Fatal("benchmark child control timed out")
	}
	if err != nil {
		tb.Fatal(err)
	}
	if result["error"] != nil {
		tb.Fatal("benchmark child failed")
	}
	return result
}
func subjectBenchLaunch(tb testing.TB, n int) (*subjectBenchChild, mitmproxy.SubjectRevisionIPCConfig) {
	tb.Helper()
	token, err := revision.NewSessionToken()
	if err != nil {
		tb.Fatal(err)
	}
	// TempDir includes the sub-benchmark name, which can exceed the Unix
	// socket path limit under the default macOS temporary directory.
	dir, err := os.MkdirTemp("", "fsb-")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			tb.Error(err)
		}
	})
	h := mitmproxy.SubjectRevisionIPCConfig{SocketPath: filepath.Join(dir, "subject.sock"), SessionToken: token, ControlGeneration: "subject-benchmark", MaxSnapshotBytes: 262144, TLSAdmission: true}
	cmd := exec.Command("python3", "../../tests/bench_subject_revision.py", "--ipc")
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		tb.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		tb.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		_ = input.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				tb.Errorf("child exit: %v", err)
			}
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			tb.Error("child shutdown timed out")
		}
		_ = output.Close()
	})
	c := &subjectBenchChild{input: input, output: json.NewDecoder(output)}
	if c.exchange(tb, map[string]any{"socket": h.SocketPath, "token": token, "subjects": n})["ready"] != true {
		tb.Fatal("receiver not ready")
	}
	return c, h
}

func subjectBenchWait(tb testing.TB, ch <-chan struct{}) {
	tb.Helper()
	select {
	case <-ch:
	case <-time.After(120 * time.Second):
		tb.Fatal("worker ACK timed out")
	}
}

// Rejection and retirement also wake ACK waiters. Verify the installed
// snapshot outside the timed interval before reporting any measurements.
func subjectBenchRequireACK(tb testing.TB, s *fastSandboxPolicyServer, i int, snap *fastSandboxSubjectSnapshot) {
	tb.Helper()
	subj := subject.Subject(subjectBenchTarget(i).SubjectKey)
	s.mu.RLock()
	ack, ok := s.subjectDrain.acked[subj]
	failed := s.subjectDrain.installFailed[subj]
	s.mu.RUnlock()
	if failed || !ok || ack.snapshotSeq != snap.seq || ack.digest != snap.digest || ack.identity.VaultRevision != snap.vaultRevision {
		tb.Fatalf("subject %d did not acknowledge snapshot %d (vault revision %d)", i, snap.seq, snap.vaultRevision)
	}
}

func subjectBenchWatcher(s *fastSandboxPolicyServer, i int) <-chan struct{} {
	subj := subject.Subject(subjectBenchTarget(i).SubjectKey)
	ch := make(chan struct{})
	s.subjectDrain.ackWaiters[subj] = ch
	return ch
}
func subjectBenchWorker(tb testing.TB, n int, bindings int) (*fastSandboxPolicyServer, *subjectBenchChild) {
	tb.Helper()
	child, h := subjectBenchLaunch(tb, n)
	s := subjectBenchServer(n)
	d := s.subjectDrain
	ctx, cancel := context.WithCancel(context.Background())
	tb.Cleanup(func() { cancel(); <-d.done })
	client, err := revision.NewSubjectLifecycleClient(h.SocketPath, h.SessionToken, h.ControlGeneration)
	if err != nil {
		tb.Fatal(err)
	}
	d.current = &fastSandboxSubjectEpoch{client: client, handoff: h, ctx: ctx, cancel: cancel}
	for i := 0; i < n; i++ {
		intent := subjectBenchIntent(d, i, nil)
		intent.sourceAddresses = []netip.Addr{netip.MustParseAddr(fmt.Sprintf("10.20.%d.%d", i/256, i%256))}
		d.queue.push(intent)
	}
	// Last registration and installation ACK form a setup barrier for the
	// real drain's private installer map. No test-only ACK is fabricated.
	snap := subjectBenchSnapshot(tb, bindings, 1)
	d.enqueueInstallLocked(subjectBenchIntent(d, n-1, snap))
	ch := subjectBenchWatcher(s, n-1)
	go d.run(ctx, s)
	subjectBenchWait(tb, ch)
	subjectBenchRequireACK(tb, s, n-1, snap)
	return s, child
}
func subjectBenchCPU() int64 {
	var u syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &u)
	return u.Utime.Nano() + u.Stime.Nano()
}

func BenchmarkSubjectWorkerIPC(b *testing.B) {
	for _, n := range subjectBenchSizes() {
		for _, bindings := range []int{1, 16, 256} {
			b.Run(fmt.Sprintf("N=%d/B=%d", n, bindings), func(b *testing.B) {
				s, child := subjectBenchWorker(b, n, bindings)
				d := s.subjectDrain
				template := subjectBenchSnapshot(b, bindings, 1)
				var wall time.Duration
				var cpu, pythonCPU float64
				var mem runtime.MemStats
				b.ResetTimer()
				b.StopTimer()
				for round := 0; round < b.N; round++ {
					// Keep the payload fixed but distinguish this round from setup and prior ACKs.
					snap := *template
					snap.seq = uint64(round) + 1
					before := child.exchange(b, map[string]any{"command": "metrics"})
					s.mu.Lock()
					waiters := make([]<-chan struct{}, n)
					for i := 0; i < n; i++ {
						waiters[i] = subjectBenchWatcher(s, i)
						d.enqueueInstallLocked(subjectBenchIntent(d, i, &snap))
					}
					startCPU := subjectBenchCPU()
					start := time.Now()
					b.StartTimer()
					s.mu.Unlock()
					d.signal()
					for _, ch := range waiters {
						subjectBenchWait(b, ch)
					}
					b.StopTimer()
					wall += time.Since(start)
					cpu += float64(subjectBenchCPU() - startCPU)
					after := child.exchange(b, map[string]any{"command": "metrics"})
					pythonCPU += after["cpu_ns"].(float64) - before["cpu_ns"].(float64)
					if round == b.N-1 {
						runtime.ReadMemStats(&mem)
					}
					for i := range n {
						subjectBenchRequireACK(b, s, i, &snap)
					}
					b.ReportMetric(after["maxrss_kib"].(float64), "python-maxrss-KiB")
				}
				b.ReportMetric(float64(n*b.N)/wall.Seconds(), "installs/s")
				b.ReportMetric(float64(wall.Nanoseconds())/float64(n*b.N), "install-ns/op")
				b.ReportMetric(cpu/float64(n*b.N), "go-cpu-ns/install")
				b.ReportMetric(pythonCPU/float64(n*b.N), "python-cpu-ns/install")
				b.ReportMetric(float64(mem.HeapAlloc), "go-heap-B")
			})
		}
	}
}

func BenchmarkSubjectReconcileBlocking(b *testing.B) {
	for _, requested := range subjectBenchSizes() {
		for _, bindings := range []int{1, 16, 256} {
			b.Run(fmt.Sprintf("N=%d/B=%d", requested, bindings), func(b *testing.B) {
				n := max(2, requested)
				s, child := subjectBenchWorker(b, n, bindings)
				d := s.subjectDrain
				ackLatencies := make([]time.Duration, 0, b.N)
				var wait time.Duration
				b.ResetTimer()
				b.StopTimer()
				for round := 0; round < b.N; round++ {
					snap := subjectBenchSnapshot(b, bindings, int64(round+2))
					snap.seq = uint64(round) + 1
					child.exchange(b, map[string]any{"command": "arm"})
					s.mu.Lock()
					a, bch := subjectBenchWatcher(s, 0), subjectBenchWatcher(s, 1)
					d.enqueueInstallLocked(subjectBenchIntent(d, 0, snap))
					enqueuedAt := d.enqueueInstallLocked(subjectBenchIntent(d, 1, snap)).enqueuedAt
					s.mu.Unlock()
					d.signal()
					if child.exchange(b, map[string]any{"command": "await-block"})["blocked"] != true {
						b.Fatal("reconciliation did not block")
					}
					start := time.Now()
					b.StartTimer()
					timer := time.NewTimer(250 * time.Millisecond)
					select {
					case <-bch:
						timer.Stop()
						b.Fatal("other subject escaped serial reconciliation")
					case <-timer.C:
					}
					child.send(b, map[string]any{"command": "release"})
					subjectBenchWait(b, bch)
					ackedAt := time.Now()
					b.StopTimer()
					child.receive(b) // the control reply is independent of B's ACK
					subjectBenchWait(b, a)
					subjectBenchRequireACK(b, s, 0, snap)
					subjectBenchRequireACK(b, s, 1, snap)
					ackLatencies = append(ackLatencies, ackedAt.Sub(enqueuedAt))
					wait += ackedAt.Sub(start)
					metrics := child.exchange(b, map[string]any{"command": "metrics"})
					if metrics["drops"].(float64) != float64(round+1) || metrics["blocks"].(float64) != float64(round+1) {
						b.Fatal("fault did not execute exactly once")
					}
				}
				slices.Sort(ackLatencies)
				samples := len(ackLatencies)
				b.ReportMetric(float64(ackLatencies[(samples-1)/2].Nanoseconds()), "b-ack-p50-ns")
				b.ReportMetric(float64(ackLatencies[samples-1-samples/100].Nanoseconds()), "b-ack-p99-ns")
				b.ReportMetric(float64(samples), "b-ack-samples")
				b.ReportMetric(float64(wait.Nanoseconds())/float64(b.N), "other-wait-ns/op")
				b.ReportMetric(float64(n), "effective-subjects")
			})
		}
	}
}

func TestSubjectBaselineQueueShape(t *testing.T) {
	for _, n := range subjectBenchSizes() {
		d := subjectBenchDrain()
		snap := subjectBenchSnapshot(t, 1, 1)
		for i := 0; i < n; i++ {
			d.queue.push(subjectBenchIntent(d, i, snap))
		}
		next := *d.queue.fifo.Back().Value.(*fastSandboxSubjectIntent)
		next.snapshot = subjectBenchSnapshot(t, 16, 2)
		d.enqueueInstallLocked(next)
		if d.queue.fifo.Len() != n || d.queue.fifo.Back().Value.(*fastSandboxSubjectIntent).snapshot != next.snapshot {
			t.Fatal("coalescing lost FIFO position or snapshot")
		}
		for i, intent := range d.queue.contents() {
			if intent.target != subjectBenchTarget(i) {
				t.Fatal("coalescing changed another subject")
			}
		}
	}
}

// Measure Go bookkeeping for one install/release pair with n existing subjects.
// The applier counts full replacements but does not run nft.
func BenchmarkSubjectGatewayDNSChurn(b *testing.B) {
	for _, n := range subjectBenchSizes() {
		for _, layout := range []string{"shared", "dedicated"} {
			b.Run(fmt.Sprintf("N=%d/%s", n, layout), func(b *testing.B) {
				ctx := b.Context()
				s := newFastSandboxPolicyServer(ctx, nil, nil)
				// The applier runs synchronously under gwMu on this benchmark goroutine.
				calls := 0
				s.dnsRedirectApply = func(context.Context, []netip.Addr, int) error {
					calls++
					return nil
				}
				gateway := netip.MustParseAddr("10.0.0.1")
				// Direct seeding is safe only before the first reconcile builds the counts.
				for i := range n {
					s.gatewayDNSRefs[subject.Subject(subjectBenchTarget(i).SubjectKey)] = gateway
					if layout == "dedicated" {
						gateway = gateway.Next()
					}
				}
				// Reconcile the seeded bindings once before timing warm updates.
				const transient subject.Subject = "transient"
				if err := s.releaseGatewayDNSRedirect(ctx, transient); err != nil {
					b.Fatal(err)
				}
				calls = 0
				b.ReportAllocs()
				for b.Loop() {
					if err := s.installGatewayDNSRedirect(ctx, transient, gateway); err != nil {
						b.Fatal(err)
					}
					if err := s.releaseGatewayDNSRedirect(ctx, transient); err != nil {
						b.Fatal(err)
					}
				}
				want := 0
				if layout == "dedicated" {
					want = 2 * b.N
				}
				if calls != want || len(s.gatewayDNSRefs) != n {
					b.Fatalf("got %d replacements and %d owners, want %d and %d", calls, len(s.gatewayDNSRefs), want, n)
				}
			})
		}
	}
}
