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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/events"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandboxnft"
	"github.com/alibaba/opensandbox/egress/pkg/mitmproxy"
	"github.com/alibaba/opensandbox/egress/pkg/revision"
	"github.com/alibaba/opensandbox/egress/pkg/scandetection"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/stretchr/testify/require"
)

type subjectScanNft struct {
	*fakeNft
	quarantineErr error
	calls         int
}

func (f *subjectScanNft) Quarantine(context.Context, subject.Subject) error {
	f.calls++
	return f.quarantineErr
}
func subjectScanHarness(t *testing.T, mode string) (*fastSandboxPolicyServer, *subjectScanRuntime, *subjectScanNft, map[string]*fakeVaultFile) {
	t.Helper()
	s, _, n := fastSandboxTestServer(t)
	nft := &subjectScanNft{fakeNft: n}
	s.nft = nft
	files := map[string]*fakeVaultFile{}
	store := &subjectQuarantineStore{dir: t.TempDir(), file: func(path string) (vaultFileStore, error) {
		if files[path] == nil {
			files[path] = newFakeVaultFile(path)
		}
		return files[path], nil
	}}
	q := newSubjectScan(scanConfiguration{mode: mode, detector: scandetection.DefaultConfig()}, store, nil)
	s.scan = q
	return s, q, nft, files
}
func scanBind(t *testing.T, s *fastSandboxPolicyServer, uid, ip, runtime string) {
	t.Helper()
	input := `{"defaultAction":"allow","egress":[]}`
	body := bindBody(t, uid, ip, runtime, testFenceA, 1, &input)
	if netip.MustParseAddr(ip).Is6() {
		body = strings.ReplaceAll(body, testGW, "fd33:1::1")
	}
	rec := doAction(t, s, body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = doAction(t, s, hookBody(t, uid, runtime, testFenceA, constants.HookDataPlaneReady))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
func scanPacket(ip string) droptelemetry.Packet {
	return droptelemetry.Packet{SampledAt: time.Now(), Hook: 2, HookKnown: true, SrcIP: netip.MustParseAddr(ip), DstIP: netip.MustParseAddr("169.254.169.254"), DstPort: 443, Proto: "tcp", Reason: droptelemetry.DenySet}
}
func feedScan(q *subjectScanRuntime, s *fastSandboxPolicyServer, ip string) {
	for i := 0; i < 5; i++ {
		q.observe(s, scanPacket(ip))
	}
}
func TestSubjectScanEligibilityAndIdentity(t *testing.T) {
	s, q, _, _ := subjectScanHarness(t, "detect")
	scanBind(t, s, "a", testIP, testFenceR)
	sub := subject.FromSandboxUID("a")
	b := q.bindings[sub]
	for _, change := range []func(*droptelemetry.Packet){
		func(p *droptelemetry.Packet) { p.SampledAt = time.Time{} },
		func(p *droptelemetry.Packet) { p.SampledAt = b.since },
		func(p *droptelemetry.Packet) { p.SampledAt = b.since.Add(-time.Second) },
		func(p *droptelemetry.Packet) { p.SampledAt = time.Now().Add(time.Hour) },
		func(p *droptelemetry.Packet) { p.SrcIP = netip.MustParseAddr("10.0.0.99") },
		func(p *droptelemetry.Packet) { p.Reason = droptelemetry.SubjectInputDeny },
		func(p *droptelemetry.Packet) { p.Reason = droptelemetry.GatewayMITMDirect },
		func(p *droptelemetry.Packet) { p.Reason = "unknown" },
		func(p *droptelemetry.Packet) { p.HookKnown = false },
		func(p *droptelemetry.Packet) { p.Hook = 1; p.Reason = droptelemetry.PortDeny },
	} {
		for i := 0; i < 8; i++ {
			p := scanPacket(testIP)
			change(&p)
			q.observe(s, p)
		}
	}
	require.Nil(t, b.detector)
	require.Len(t, q.bindings, 1)
	// Deny-first packets cannot seed the detector, including delayed delivery.
	input := `{"defaultAction":"allow"}`
	require.Equal(t, 200, doAction(t, s, bindBody(t, "b", "10.0.0.6", testFenceR, testFenceA, 1, &input)).Code)
	feedScan(q, s, "10.0.0.6")
	require.Nil(t, q.bindings[subject.FromSandboxUID("b")].detector)
	for i := 0; i < 5; i++ {
		p := scanPacket(testIP)
		p.Proto = "udp"
		q.observe(s, p)
	}
	require.NotNil(t, b.pending)
	require.Nil(t, q.bindings[subject.FromSandboxUID("b")].pending)
}
func TestSubjectScanReactivationCutoff(t *testing.T) {
	s, q, _, _ := subjectScanHarness(t, "quarantine")
	scanBind(t, s, "a", testIP, testFenceR)
	first := q.bindings["s-a"].since
	set := func(gen uint64, input *string) {
		t.Helper()
		rec := doAction(t, s, bindBody(t, "a", testIP, testFenceR, testFenceA, gen, input))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	input := `{"defaultAction":"deny"}`
	set(2, &input)
	require.Equal(t, first, q.bindings["s-a"].since)
	set(3, nil)
	require.Equal(t, subject.StateDenying, mustState(s.reg.Get("s-a")))
	delayed := scanPacket(testIP)
	set(4, &input)
	require.Equal(t, http.StatusOK, doAction(t, s, hookBody(t, "a", testFenceR, testFenceA, constants.HookDataPlaneReady)).Code)
	require.Equal(t, subject.StateActive, mustState(s.reg.Get("s-a")))
	b := q.bindings["s-a"]
	for i := 0; i < 5; i++ {
		q.observe(s, delayed)
	}
	require.Nil(t, b.pending)
	require.Nil(t, b.detector)
	require.True(t, b.since.After(first))
	feedScan(q, s, testIP)
	require.NotNil(t, b.pending)
}

func TestSubjectScanEnforceRetryRebindAndTakeover(t *testing.T) {
	s, q, n, files := subjectScanHarness(t, "quarantine")
	scanBind(t, s, "a", testIP, testFenceR)
	scanBind(t, s, "b", "10.0.0.6", testFenceR)
	sub := subject.FromSandboxUID("a")
	feedScan(q, s, testIP)
	b := q.bindings[sub]
	require.NotNil(t, b.pending)
	path, _ := q.store.path(sub)
	file, _ := q.store.file(path)
	files[path].saveErr = errors.New("disk")
	require.Error(t, q.enforce(context.Background(), s, sub, b))
	require.True(t, q.isIsolated(sub))
	require.False(t, q.isIsolated("s-b"))
	require.Zero(t, n.calls)
	files[path].saveErr = nil
	n.quarantineErr = errors.New("nft")
	require.Error(t, q.enforce(context.Background(), s, sub, b))
	require.False(t, b.notified)
	n.quarantineErr = nil
	require.NoError(t, q.enforce(context.Background(), s, sub, b))
	require.True(t, b.notified)
	snap, err := file.Snapshot()
	require.NoError(t, err)
	require.True(t, snap.Exists())
	var record subjectQuarantineRecord
	require.NoError(t, json.Unmarshal(snap.Data(), &record))
	require.Equal(t, b.ip, record.Address)
	ev := <-q.notices
	require.Equal(t, "s-a", ev.SubjectID)
	require.Equal(t, "sb", ev.SandboxID)
	raw, err := json.Marshal(ev)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"subjectId":"s-a"`)
	require.Contains(t, string(raw), `"sandboxId":"sb"`)
	// Rebinding does not unquarantine the same sandbox identity.
	input := `{"defaultAction":"allow"}`
	rec := doAction(t, s, bindBody(t, "a", "10.0.0.9", "runtime-2", testFenceA, 2, &input))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.True(t, q.isIsolated(sub))
	require.Nil(t, q.bindings[sub].detector)
	q.observe(s, scanPacket("10.0.0.9"))
	require.Nil(t, q.bindings[sub].detector)
	// A delayed result from the prior binding cannot run against its successor.
	before := n.calls
	require.NoError(t, q.enforce(context.Background(), s, sub, b))
	require.Equal(t, before, n.calls)
	files[path].deleteErr = errors.New("unlink")
	rec = doAction(t, s, removeBody(t, "a", "runtime-2", testFenceA))
	require.Equal(t, 500, rec.Code)
	require.True(t, q.isIsolated(sub))
	files[path].deleteErr = nil
	rec = doAction(t, s, removeBody(t, "a", "runtime-2", testFenceA))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.False(t, q.isIsolated(sub))
	scanBind(t, s, "next", "10.0.0.9", "runtime-3")
	require.False(t, q.isIsolated("s-next"))
	require.Contains(t, q.bindings, subject.Subject("s-b"))
}
func TestSubjectScanDetectDoesNotPersistOrEnforce(t *testing.T) {
	s, q, n, files := subjectScanHarness(t, "detect")
	bindNamedAndReady(t, s, "a", "public-name", testIP, testFenceR, testFenceA, 1)
	feedScan(q, s, testIP)
	require.NoError(t, q.enforce(context.Background(), s, "s-a", q.bindings["s-a"]))
	require.Zero(t, n.calls)
	require.Empty(t, files)
	require.False(t, q.isIsolated("s-a"))
	ev := <-q.notices
	require.Equal(t, "egress.scan_detected", ev.Event)
	require.Equal(t, "public-name", ev.SandboxID)
	require.Equal(t, "s-a", ev.SubjectID)
	raw, _ := json.Marshal(events.ScanEvent{Event: "sidecar"})
	require.NotContains(t, string(raw), "subjectId")
}
func TestSubjectScanConfiguration(t *testing.T) {
	for _, mode := range []string{"off", "detect", "quarantine"} {
		env := map[string]string{constants.EnvScanDetection: mode, droptelemetry.EnvMode: "sample", constants.EnvEgressPolicyDir: "/policy"}
		c, err := scanConfigForStartup(constants.ProfileFastSandbox, "", scanLookup(env))
		require.NoError(t, err)
		require.Equal(t, mode, c.mode)
		require.Empty(t, c.ingress)
	}
	_, err := scanConfigForStartup(constants.ProfileFastSandbox, "", scanLookup(map[string]string{constants.EnvScanDetection: "quarantine", droptelemetry.EnvMode: "sample"}))
	require.Error(t, err)
	_, err = scanConfigForStartup(constants.ProfileFastSandbox, "", scanLookup(map[string]string{constants.EnvScanDetection: "detect"}))
	require.Error(t, err)
	require.Nil(t, newSubjectScan(scanConfiguration{mode: "off"}, nil, nil))
}

func TestSubjectScanConfigurationJSON(t *testing.T) {
	env := map[string]string{
		constants.EnvScanConfig:                             `{"mode":"quarantine","webhook":"https://alerts.example/hook","canary_ports":[1234]}`,
		constants.EnvEgressPolicyDir:                        "/policy",
		droptelemetry.EnvMode:                               "sample",
		constants.EnvScanDetection:                          "off",
		"OPENSANDBOX_EGRESS_QUARANTINE_ALLOW_INGRESS_PORTS": "9090",
		"OPENSANDBOX_EGRESS_QUARANTINE_WEBHOOK":             "file:///bad",
	}
	load := func() (scanConfiguration, error) {
		return scanConfigForStartup(constants.ProfileFastSandbox, "", scanLookup(env))
	}
	c, err := load()
	require.NoError(t, err)
	require.Equal(t, "quarantine", c.mode)
	require.Equal(t, "https://alerts.example/hook", c.webhook)
	require.Equal(t, []uint16{1234}, c.detector.CanaryPorts)
	require.Empty(t, c.ingress)

	delete(env, "OPENSANDBOX_EGRESS_QUARANTINE_ALLOW_INGRESS_PORTS")
	delete(env, "OPENSANDBOX_EGRESS_QUARANTINE_WEBHOOK")
	env[constants.EnvScanConfig] = `{"mode":"quarantine","allow_ingress_ports":[9090]}`
	_, err = load()
	require.ErrorContains(t, err, "no ingress exceptions")
	env[constants.EnvScanConfig] = `{"mode":"detect","webhook":"file:///bad"}`
	_, err = load()
	require.Error(t, err)
	delete(env, constants.EnvEgressPolicyDir)
	env[constants.EnvScanConfig] = `{"mode":"quarantine"}`
	_, err = load()
	require.ErrorContains(t, err, "POLICY_DIR")
	delete(env, droptelemetry.EnvMode)
	env[constants.EnvScanDetection] = "quarantine"
	env[constants.EnvScanConfig] = `{"mode":"off"}`
	c, err = load()
	require.NoError(t, err)
	require.Equal(t, "off", c.mode)
}

func TestSubjectScanRegisteredTakeover(t *testing.T) {
	s, q, _, files := subjectScanHarness(t, "quarantine")
	scanBind(t, s, "a", testIP, testFenceR)
	feedScan(q, s, testIP)
	require.NoError(t, q.enforce(context.Background(), s, "s-a", q.bindings["s-a"]))
	require.NoError(t, s.prepareSubjectScanBinding("s-next", netip.MustParseAddr(testIP)))
	require.True(t, q.isIsolated("s-a"), "only the registry takeover may retire a registered owner")
	path, err := q.store.path("s-a")
	require.NoError(t, err)
	files[path].deleteErr = errors.New("unlink")
	input := `{"defaultAction":"allow"}`
	rec := doAction(t, s, bindBody(t, "next", testIP, "runtime-2", testFenceA, 1, &input))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.True(t, q.isIsolated("s-a"))
	owner, ok := s.reg.Resolve(subject.SubjectKey{SourceIP: netip.MustParseAddr(testIP)})
	require.True(t, ok)
	require.Equal(t, subject.Subject("s-a"), owner)
	files[path].deleteErr = nil
	scanBind(t, s, "next", testIP, "runtime-2")
	require.False(t, q.isIsolated("s-a"))
	require.False(t, q.isIsolated("s-next"))
	require.NotContains(t, q.bindings, subject.Subject("s-a"))
}

func TestSubjectScanPersistedSlotReuseBeforeReplay(t *testing.T) {
	s, q, _, files := subjectScanHarness(t, "quarantine")
	q.isolated["s-stale"] = netip.MustParseAddr(testIP)
	require.NoError(t, q.store.save("s-stale", netip.MustParseAddr(testIP)))
	path, _ := q.store.path("s-stale")
	var scripts []string
	failClear := false
	const drop = "element inet opensandbox-fast-sandbox quarantined_v4 { "
	nft := fastsandboxnft.NewApplier(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		if failClear && strings.Contains(script, "delete "+drop) {
			return nil, errors.New("clear failed")
		}
		return nil, nil
	}, fastsandboxnft.Options{SubjectQuarantine: true, Quarantined: q.restoredSlots(), QuarantineStatus: q.persisted})
	s.nft = nft
	require.NoError(t, nft.ApplyReset(t.Context()))
	require.Contains(t, scripts[len(scripts)-1], "add "+drop+testIP+" }")
	scripts = nil
	files[path].saveErr = errors.New("disk")
	require.Error(t, s.prepareSubjectScanBinding("s-next", netip.MustParseAddr(testIP)))
	require.Empty(t, scripts)
	files[path].saveErr = nil
	failClear = true
	require.Error(t, s.prepareSubjectScanBinding("s-next", netip.MustParseAddr(testIP)))
	require.Equal(t, netip.MustParseAddr(testIP), q.isolated["s-stale"])
	failClear = false
	scanBind(t, s, "next", testIP, testFenceR)
	require.True(t, q.isIsolated("s-stale"))
	require.False(t, q.isIsolated("s-next"))
	require.Empty(t, q.restoredSlots())
	require.Contains(t, strings.Join(scripts, "\n"), "delete "+drop+testIP+" }")
	require.NotContains(t, strings.Join(scripts, "\n"), "add "+drop+testIP+" }")
	scripts = nil
	scanBind(t, s, "stale", "10.0.0.9", "runtime-2")
	require.Contains(t, scripts[0], "add "+drop+"10.0.0.9 }")
	require.Equal(t, netip.MustParseAddr("10.0.0.9"), q.isolated["s-stale"])
	require.NoError(t, nft.ApplyReset(t.Context()))
	require.NotContains(t, scripts[len(scripts)-1], "add "+drop+testIP+" }")
	require.Contains(t, scripts[len(scripts)-1], "add "+drop+"10.0.0.9 }")
}
func TestSubjectScanCapacityAndSingleHostRetries(t *testing.T) {
	s, q, _, _ := subjectScanHarness(t, "detect")
	scanBind(t, s, "a", testIP, testFenceR)
	for i := 0; i < 100; i++ {
		p := scanPacket(testIP)
		p.DstIP = netip.MustParseAddr("192.0.2.1")
		p.DstPort = 22
		q.observe(s, p)
	}
	require.Nil(t, q.bindings["s-a"].pending)
	for i := 0; i < fastSandboxRevisionMaxSubjects; i++ {
		q.registered(subject.Subject("s-"+strings.Repeat("a", 1)+time.Unix(int64(i), 0).String()), subject.Fencing{}, netip.Addr{})
	}
	require.Len(t, q.bindings, fastSandboxRevisionMaxSubjects)
}

func TestSubjectScanSuspendReceiptReplayAndRebind(t *testing.T) {
	s, q, n, _ := subjectScanHarness(t, "quarantine")
	scanBind(t, s, "a", testIP, testFenceR)
	scanBind(t, s, "b", "10.0.0.6", testFenceR)
	o := subjectTestOwner(t)
	launch, configs := subjectAddonLauncher(t, o)
	m := &mitmTransparent{subjectOwner: o, restartCh: make(chan exitEvent, 64), shutdownCh: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deps := mitmLaunchDependencies{launch: launch, listen: func(context.Context, string, time.Duration) error { return nil }, retry: func(context.Context, <-chan struct{}, time.Duration) bool { t.Fatal("unexpected retry"); return false }}
	require.NoError(t, m.startInitial(ctx, deps, func() error { return nil }))
	o.attach(s, m.running)
	defer m.shutdown(time.Second)
	first := (*configs)[0].SubjectRevisionIPC
	target := lifecycleTarget(t, "a", testFenceR, testFenceA)
	waitSubjectKnown(t, first, target, true)
	waitSubjectKnown(t, first, lifecycleTarget(t, "b", testFenceR, testFenceA), true)
	// Keep the local binding but remove its receiver before the scan. Recovery
	// must register the slot again and obtain a real Suspend acknowledgement.
	s.mu.Lock()
	client := s.subjectDrain.current.client
	s.mu.Unlock()
	_, err := client.Unload(ctx, target)
	require.NoError(t, err)
	waitSubjectKnown(t, first, target, false)
	feedScan(q, s, testIP)
	b := q.bindings["s-a"]
	require.Error(t, q.enforce(ctx, s, "s-a", b)) // queues suspension, cannot publish early
	require.False(t, b.notified)
	require.Eventually(t, func() bool { return s.subjectScanSuspendConfirmed("s-a", b.fence) }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, q.enforce(ctx, s, "s-a", b))
	require.True(t, b.notified)
	waitSubjectKnown(t, first, target, true)
	require.Greater(t, n.calls, 0)
	require.True(t, q.isIsolated("s-a"))
	require.False(t, q.isIsolated("s-b"))
	s.mu.Lock()
	require.False(t, s.subjectVaultAuthoritativeLocked("s-a"))
	require.True(t, s.subjectVaultAuthoritativeLocked("s-b"))
	s.mu.Unlock()
	// Child publication rebuilds Register -> Suspend, and drops old ACK authority.
	next, err := o.launch(ctx, mitmproxy.Config{}, launch)
	require.NoError(t, err)
	o.published(next)
	require.Eventually(t, func() bool { return s.subjectScanSuspendConfirmed("s-a", b.fence) }, 5*time.Second, 10*time.Millisecond)
	o.stop(next)
	require.NoError(t, o.close(next))
}

func TestSubjectScanReplayMarksRegisterAndSuspend(t *testing.T) {
	s, q, _, _ := subjectScanHarness(t, "quarantine")
	scanBind(t, s, "a", testIP, testFenceR)
	sub := subject.FromSandboxUID("a")
	q.isolated[sub] = netip.MustParseAddr(testIP)
	d := &fastSandboxSubjectDrain{
		fences:               map[subject.Subject]subject.Fencing{sub: q.bindings[sub].fence},
		registrations:        make(map[subject.Subject]uint64),
		authorityGenerations: make(map[subject.Subject]uint64),
	}
	s.subjectDrain = d
	s.publishSubjectProcess(nil, mitmproxy.SubjectRevisionIPCConfig{}, 1)
	defer d.current.cancel()
	require.Equal(t, 2, d.queue.fifo.Len())
	register := d.queue.remove(d.queue.fifo.Front())
	suspend := d.queue.remove(d.queue.fifo.Front())
	require.False(t, register.suspend)
	require.True(t, suspend.scanSuspend)
	require.True(t, register.replay && suspend.replay)
	require.Equal(t, register.registration, suspend.registration)
}

func TestSubjectScanSuspendReceiptRecovery(t *testing.T) {
	for _, outcome := range []string{"subject_unknown", "subject_generation_mismatch"} {
		t.Run(outcome, func(t *testing.T) {
			s, q, _, _ := subjectScanHarness(t, "quarantine")
			scanBind(t, s, "a", testIP, testFenceR)
			sub := subject.FromSandboxUID("a")
			b := q.bindings[sub]
			epoch := &fastSandboxSubjectEpoch{}
			d := &fastSandboxSubjectDrain{current: epoch, fences: map[subject.Subject]subject.Fencing{sub: b.fence},
				registrations: map[subject.Subject]uint64{sub: 1}, authorityGenerations: make(map[subject.Subject]uint64), degraded: make(map[string]bool)}
			waiter := make(chan struct{})
			d.ackWaiters = map[subject.Subject]chan struct{}{sub: waiter}
			d.acked = map[subject.Subject]fastSandboxSubjectACK{sub: {}, "s-neighbor": {}}
			d.httpOrigins.Store(sub, dnsproxy.NewHTTPOrigins())
			d.httpOrigins.Store(subject.Subject("s-neighbor"), dnsproxy.NewHTTPOrigins())
			s.subjectDrain = d
			feedScan(q, s, testIP)
			ctx := context.Background()
			require.Error(t, q.enforce(ctx, s, sub, b))
			require.NotContains(t, d.acked, sub)
			require.Nil(t, d.originsForSubject(sub))
			require.Contains(t, d.acked, subject.Subject("s-neighbor"))
			require.NotNil(t, d.originsForSubject("s-neighbor"))
			select {
			case <-waiter:
			default:
				t.Fatal("quarantine did not wake ACK waiters")
			}
			suspend := d.queue.remove(d.queue.fifo.Front())
			rejected := revision.LifecycleReceipt{LifecycleSequence: 2, Result: revision.LifecycleResult{Outcome: outcome}}
			d.recordResultLocked(ctx, s, epoch, suspend, rejected, revision.ErrTransportRejected)
			require.Error(t, q.enforce(ctx, s, sub, b))
			require.True(t, q.isIsolated(sub))
			require.Empty(t, q.notices)

			if outcome == "subject_generation_mismatch" {
				require.Contains(t, s.subjectLifecycleDegraded(), outcome)
				require.Zero(t, d.queue.fifo.Len())
				return
			}
			require.Equal(t, 2, d.queue.fifo.Len())
			register := d.queue.remove(d.queue.fifo.Front())
			require.False(t, register.suspend || register.unload)
			require.Nil(t, register.snapshot)
			require.Equal(t, suspend.target, register.target)
			require.Equal(t, []netip.Addr{b.ip}, register.sourceAddresses)
			retry := d.queue.remove(d.queue.fifo.Front())
			require.True(t, retry.suspend)
			require.Equal(t, register.target, retry.target)
			confirmed := revision.LifecycleReceipt{LifecycleSequence: 4, Result: revision.LifecycleResult{Outcome: "suspended"}}
			d.recordResultLocked(ctx, s, &fastSandboxSubjectEpoch{}, retry, confirmed, nil)
			ordinary := retry
			ordinary.scanSuspend = false
			d.recordResultLocked(ctx, s, epoch, ordinary, confirmed, nil)
			stale := retry
			stale.registration--
			d.recordResultLocked(ctx, s, epoch, stale, confirmed, nil)
			require.Error(t, q.enforce(ctx, s, sub, b))
			require.Empty(t, q.notices)
			d.recordResultLocked(ctx, s, epoch, retry, confirmed, nil)
			require.NoError(t, q.enforce(ctx, s, sub, b))
			require.NoError(t, q.enforce(ctx, s, sub, b))
			require.Len(t, q.notices, 1)
			require.Equal(t, "egress.quarantined", (<-q.notices).Event)
		})
	}
}

func TestSubjectScanDirectGatewayInputIdentity(t *testing.T) {
	for _, ip := range []string{"10.0.0.5", "fd33:1::2"} {
		s, q, _, _ := subjectScanHarness(t, "detect")
		scanBind(t, s, "a", ip, testFenceR)
		q.inputPort = 18000
		q.cfg.detector.PortFanout = 1
		for _, change := range []func(*droptelemetry.Packet){
			func(p *droptelemetry.Packet) { p.Reason = droptelemetry.SubjectInputDeny },
			func(p *droptelemetry.Packet) { p.Reason = droptelemetry.PortDeny },
			func(p *droptelemetry.Packet) { p.DstIP = netip.MustParseAddr("192.0.2.1") },
			func(p *droptelemetry.Packet) { p.DstPort = 18001 },
			func(p *droptelemetry.Packet) { p.Proto = "udp" },
			func(p *droptelemetry.Packet) { p.HookKnown = false },
		} {
			p := scanPacket(ip)
			p.Hook = 1
			p.Reason = droptelemetry.GatewayMITMDirect
			p.DstIP = q.bindings["s-a"].gateway
			p.DstPort = 18000
			change(&p)
			q.observe(s, p)
		}
		require.Nil(t, q.bindings["s-a"].detector)
		p := scanPacket(ip)
		p.Hook = 1
		p.Reason = droptelemetry.GatewayMITMDirect
		p.DstIP = q.bindings["s-a"].gateway
		p.DstPort = 18000
		q.observe(s, p)
		require.NotNil(t, q.bindings["s-a"].pending)
		require.Equal(t, []netip.AddrPort{netip.AddrPortFrom(p.DstIP, p.DstPort)}, q.bindings["s-a"].pending.Evidence)
	}
}

func TestSubjectScanSlowNotificationDoesNotBlockNeighborEnforcement(t *testing.T) {
	s, q, _, _ := subjectScanHarness(t, "quarantine")
	scanBind(t, s, "a", testIP, testFenceR)
	scanBind(t, s, "b", "10.0.0.6", testFenceR)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	var once sync.Once
	q.send = func(ctx context.Context, _ events.ScanEvent) { once.Do(func() { close(entered) }); <-ctx.Done() }
	done := make(chan struct{})
	go func() { q.run(ctx, s); close(done) }()
	feedScan(q, s, testIP)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first notice did not reach worker")
	}
	feedScan(q, s, "10.0.0.6")
	require.Eventually(t, func() bool { q.mu.Lock(); defer q.mu.Unlock(); return q.bindings["s-b"].notified }, time.Second, time.Millisecond)
	require.True(t, q.isIsolated("s-b"))
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scan worker did not stop")
	}
}

func TestSubjectScanMarkerDeleteFailureKeepsKernelIsolation(t *testing.T) {
	s, q, _, files := subjectScanHarness(t, "quarantine")
	var scripts []string
	nft := fastsandboxnft.NewApplier(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	}, fastsandboxnft.Options{SubjectQuarantine: true, QuarantineStatus: q.persisted})
	s.nft = nft
	scanBind(t, s, "a", testIP, testFenceR)
	feedScan(q, s, testIP)
	require.NoError(t, q.enforce(context.Background(), s, "s-a", q.bindings["s-a"]))
	path, _ := q.store.path("s-a")
	files[path].deleteErr = errors.New("marker unlink rejected")
	before := len(scripts)
	rec := doAction(t, s, removeBody(t, "a", testFenceR, testFenceA))
	require.Equal(t, 500, rec.Code)
	require.True(t, q.isIsolated("s-a"))
	require.NotContains(t, strings.Join(scripts[before:], "\n"), "delete element inet opensandbox-fast-sandbox quarantined")
	require.NoError(t, nft.ApplyReset(context.Background()))
	require.Contains(t, scripts[len(scripts)-1], "quarantined_v4 { 10.0.0.5 }")
	files[path].deleteErr = nil
	rec = doAction(t, s, removeBody(t, "a", testFenceR, testFenceA))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Contains(t, scripts[len(scripts)-1], "delete element inet opensandbox-fast-sandbox quarantined_v4")
}
