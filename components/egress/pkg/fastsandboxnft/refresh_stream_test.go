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

package fastsandboxnft

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
)

func TestRefreshTick_ZeroLeaseFastExitSkipsConntrackRead(t *testing.T) {
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	var reads atomic.Int32
	a.conntrackOpen = func() (io.ReadCloser, error) {
		reads.Add(1)
		return io.NopCloser(strings.NewReader("")), nil
	}
	ctx := context.Background()

	// 1. Empty applier -> 0 conntrack reads.
	a.refreshTick(ctx)
	require.Zero(t, reads.Load())

	// 2. Registered subjects with static policy only (no dynamic DNS leases) -> 0 conntrack reads.
	s := subject.FromSandboxUID("sbx-static")
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"1.1.1.1"}]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("sbx-static", "10.0.0.5")))
	require.NoError(t, a.ApplyPolicy(ctx, s, pol))
	a.refreshTick(ctx)
	require.Zero(t, reads.Load())

	// 3. Subject whose dynamic lease expired and was pruned -> subsequent tick skips conntrack read.
	now := time.Unix(50_000, 0)
	a.now = func() time.Time { return now }
	dnsPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyPolicy(ctx, s, dnsPol))
	require.NoError(t, a.AddResolvedIPs(ctx, s, "example.com", []nftables.ResolvedIP{
		{Addr: netip.MustParseAddr("198.51.100.9"), TTL: time.Minute},
	}))
	now = now.Add(3 * time.Minute) // past clamped 120s TTL
	a.refreshTick(ctx)             // prunes idle expired lease
	require.Equal(t, int32(1), reads.Load())

	a.refreshTick(ctx) // states[s].dyn/prev/pending are all empty now -> fast exit
	require.Equal(t, int32(1), reads.Load(), "pruned idle subject must trigger zero-lease fast exit on next tick")
}

func TestRefreshTick_ControlOpsProceedWithoutBlockingDuringSlowConntrackScan(t *testing.T) {
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	ctx := context.Background()
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)

	s1 := subject.FromSandboxUID("sbx-1")
	require.NoError(t, a.ApplyDenyFirst(ctx, s1, testSlot("sbx-1", "10.0.0.10")))
	require.NoError(t, a.ApplyPolicy(ctx, s1, pol))
	require.NoError(t, a.AddResolvedIPs(ctx, s1, "a.example.com", []nftables.ResolvedIP{
		{Addr: netip.MustParseAddr("198.51.100.1"), TTL: time.Minute},
	}))

	scanEntered := make(chan struct{})
	releaseScan := make(chan struct{})
	pr, pw := io.Pipe()
	a.conntrackOpen = func() (io.ReadCloser, error) {
		go func() {
			_, _ = io.WriteString(pw, "ipv4 2 tcp 6 431999 ESTABLISHED src=10.0.0.10 dst=198.51.100.1 sport=40000 dport=443 src=198.51.100.1 dst=10.0.0.10 sport=443 dport=40000 [ASSURED]\n")
			close(scanEntered)
			<-releaseScan
			_ = pw.Close()
		}()
		return pr, nil
	}

	tickDone := make(chan struct{})
	go func() {
		defer close(tickDone)
		a.refreshTick(ctx)
	}()
	<-scanEntered

	// While refreshTick is blocked mid-stream inside scanConntrackStream, control operations
	// (Register/ApplyDenyFirst, ApplyPolicy, AddResolvedIPs, Remove) must complete immediately.
	ctrlDone := make(chan error, 1)
	go func() {
		s2 := subject.FromSandboxUID("sbx-2")
		if regErr := a.ApplyDenyFirst(ctx, s2, testSlot("sbx-2", "10.0.0.11")); regErr != nil {
			ctrlDone <- regErr
			return
		}
		if polErr := a.ApplyPolicy(ctx, s2, pol); polErr != nil {
			ctrlDone <- polErr
			return
		}
		if dnsErr := a.AddResolvedIPs(ctx, s2, "b.example.com", []nftables.ResolvedIP{
			{Addr: netip.MustParseAddr("198.51.100.2"), TTL: time.Minute},
		}); dnsErr != nil {
			ctrlDone <- dnsErr
			return
		}
		ctrlDone <- a.Remove(ctx, s2)
	}()

	select {
	case ctrlErr := <-ctrlDone:
		require.NoError(t, ctrlErr)
	case <-time.After(time.Second):
		t.Fatal("control-plane operations blocked on global applier lock during conntrack scan")
	}

	close(releaseScan)
	<-tickDone
}

func TestRefreshTick_SameSlotIPRebindFencesStaleConntrackObservation(t *testing.T) {
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	ctx := context.Background()
	destIP := netip.MustParseAddr("198.51.100.50")

	t.Run("different_subject_on_same_slot_ip", func(t *testing.T) {
		runner := &fakeRunner{}
		a := NewApplier(runner.Run)
		now := time.Unix(100_000, 0)
		a.now = func() time.Time { return now }

		subjA := subject.FromSandboxUID("sbx-old")
		subjB := subject.FromSandboxUID("sbx-new")
		require.NoError(t, a.ApplyDenyFirst(ctx, subjA, testSlot("sbx-old", "10.0.0.25")))
		require.NoError(t, a.ApplyPolicy(ctx, subjA, pol))
		require.NoError(t, a.AddResolvedIPs(ctx, subjA, "api.example.com", []nftables.ResolvedIP{
			{Addr: destIP, TTL: time.Minute},
		}))

		lineRead := make(chan struct{})
		releaseScan := make(chan struct{})
		pr, pw := io.Pipe()
		a.conntrackOpen = func() (io.ReadCloser, error) {
			go func() {
				// Conntrack reports Subject A's old ESTABLISHED flow on slot IP 10.0.0.25.
				_, _ = io.WriteString(pw, "ipv4 2 tcp 6 431999 ESTABLISHED src=10.0.0.25 dst=198.51.100.50 sport=50000 dport=443 src=198.51.100.50 dst=10.0.0.25 sport=443 dport=50000 [ASSURED]\n")
				// Flush a second dummy line so scanner.Scan() has already processed the first line.
				_, _ = io.WriteString(pw, "ipv4 2 udp 17 29 src=10.0.0.25 dst=10.96.0.10 sport=51000 dport=53\n")
				close(lineRead)
				<-releaseScan
				_ = pw.Close()
			}()
			return pr, nil
		}

		tickDone := make(chan struct{})
		go func() {
			defer close(tickDone)
			a.refreshTick(ctx)
		}()
		<-lineRead

		// Mid-scan: unload Subject A and bind Subject B onto the EXACT same 10.0.0.25 slot IP.
		require.NoError(t, a.Remove(ctx, subjA))
		require.NoError(t, a.ApplyDenyFirst(ctx, subjB, testSlot("sbx-new", "10.0.0.25")))
		require.NoError(t, a.ApplyPolicy(ctx, subjB, pol))
		require.NoError(t, a.AddResolvedIPs(ctx, subjB, "api.example.com", []nftables.ResolvedIP{
			{Addr: destIP, TTL: time.Minute},
		}))
		expectedExpiry := now.Add(nftables.ClampTTL(time.Minute))

		runner.mu.Lock()
		runner.scripts = nil
		runner.mu.Unlock()

		close(releaseScan)
		<-tickDone

		runner.mu.Lock()
		scripts := append([]string(nil), runner.scripts...)
		runner.mu.Unlock()

		require.Empty(t, scripts, "Subject A's in-flight conntrack observation must be fenced out and emit no refresh")
		a.mu.Lock()
		stB := a.states[subjB]
		require.NotNil(t, stB)
		assert.Equal(t, expectedExpiry, stB.dyn[destIP], "Subject B's lease must not be extended to 360s by Subject A's flow")
		assert.Empty(t, stB.prev, "Subject B must not inherit reconnect grace credit from Subject A's flow")
		a.mu.Unlock()
	})

	t.Run("same_subject_uid_fencing_rebind_on_same_slot_ip", func(t *testing.T) {
		runner := &fakeRunner{}
		a := NewApplier(runner.Run)
		now := time.Unix(200_000, 0)
		a.now = func() time.Time { return now }

		subj := subject.FromSandboxUID("sbx-rebound")
		require.NoError(t, a.ApplyDenyFirst(ctx, subj, testSlot("sbx-rebound", "10.0.0.26")))
		require.NoError(t, a.ApplyPolicy(ctx, subj, pol))
		require.NoError(t, a.AddResolvedIPs(ctx, subj, "api.example.com", []nftables.ResolvedIP{
			{Addr: destIP, TTL: time.Minute},
		}))

		lineRead := make(chan struct{})
		releaseScan := make(chan struct{})
		pr, pw := io.Pipe()
		a.conntrackOpen = func() (io.ReadCloser, error) {
			go func() {
				_, _ = io.WriteString(pw, "ipv4 2 tcp 6 431999 ESTABLISHED src=10.0.0.26 dst=198.51.100.50 sport=50000 dport=443 src=198.51.100.50 dst=10.0.0.26 sport=443 dport=50000 [ASSURED]\n")
				_, _ = io.WriteString(pw, "ipv4 2 udp 17 29 src=10.0.0.26 dst=10.96.0.10 sport=51000 dport=53\n")
				close(lineRead)
				<-releaseScan
				_ = pw.Close()
			}()
			return pr, nil
		}

		tickDone := make(chan struct{})
		go func() {
			defer close(tickDone)
			a.refreshTick(ctx)
		}()
		<-lineRead

		// Mid-scan: force-reset the same subject UID via ApplyDenyFirst (new generation) and re-grant.
		require.NoError(t, a.ApplyDenyFirst(ctx, subj, testSlot("sbx-rebound", "10.0.0.26")))
		require.NoError(t, a.ApplyPolicy(ctx, subj, pol))
		require.NoError(t, a.AddResolvedIPs(ctx, subj, "api.example.com", []nftables.ResolvedIP{
			{Addr: destIP, TTL: time.Minute},
		}))
		expectedExpiry := now.Add(nftables.ClampTTL(time.Minute))

		runner.mu.Lock()
		runner.scripts = nil
		runner.mu.Unlock()

		close(releaseScan)
		<-tickDone

		runner.mu.Lock()
		scripts := append([]string(nil), runner.scripts...)
		runner.mu.Unlock()

		require.Empty(t, scripts, "pre-rebind conntrack observation must be fenced out by generation mismatch")
		a.mu.Lock()
		assert.Equal(t, expectedExpiry, a.states[subj].dyn[destIP])
		assert.Empty(t, a.states[subj].prev)
		a.mu.Unlock()
	})
}

type cancellingLineReader struct {
	line        []byte
	totalLines  int
	cancelAfter int
	cancel      context.CancelFunc
	emitted     int
}

func (r *cancellingLineReader) Read(p []byte) (int, error) {
	if r.emitted >= r.totalLines {
		return 0, io.EOF
	}
	n := copy(p, r.line)
	r.emitted++
	if r.emitted == r.cancelAfter {
		r.cancel()
	}
	return n, nil
}

func (r *cancellingLineReader) Close() error { return nil }

func TestRefreshTick_ContextCancellationAbortsStreamMidScan(t *testing.T) {
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	setupCtx := context.Background()
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)

	s := subject.FromSandboxUID("sbx-cancel")
	require.NoError(t, a.ApplyDenyFirst(setupCtx, s, testSlot("sbx-cancel", "10.0.0.30")))
	require.NoError(t, a.ApplyPolicy(setupCtx, s, pol))
	require.NoError(t, a.AddResolvedIPs(setupCtx, s, "api.example.com", []nftables.ResolvedIP{
		{Addr: netip.MustParseAddr("198.51.100.1"), TTL: time.Minute},
	}))

	scanCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cr := &cancellingLineReader{
		line:        []byte("ipv4 2 tcp 6 431999 ESTABLISHED src=10.0.0.30 dst=198.51.100.1 sport=40000 dport=443 src=198.51.100.1 dst=10.0.0.30 sport=443 dport=40000 [ASSURED]\n"),
		totalLines:  50_000,
		cancelAfter: 50,
		cancel:      cancel,
	}
	a.conntrackOpen = func() (io.ReadCloser, error) { return cr, nil }

	runner.mu.Lock()
	runner.scripts = nil
	runner.mu.Unlock()

	a.refreshTick(scanCtx)

	require.Less(t, cr.emitted, 200, "stream scan must abort promptly after ctx cancellation instead of reading all 50,000 lines")
	runner.mu.Lock()
	assert.Empty(t, runner.scripts, "cancelled scan must not submit an nft update")
	runner.mu.Unlock()
}

func TestScanConntrackStream_HandlesLongLinesAndIPv6(t *testing.T) {
	padding := bytes.Repeat([]byte(" labels=0x00112233445566778899aabbccddeeff"), 2500) // > 100 KiB line
	var buf bytes.Buffer
	// Use non-canonical IPv6 form ("fd00:0000::10") to also exercise IPv6 fallback resolution.
	buf.WriteString("ipv6 10 tcp 6 431999 ESTABLISHED src=fd00:0000::10 dst=2001:db8::99 sport=45000 dport=443")
	buf.Write(padding)
	buf.WriteByte('\n')

	srcIdx := buildSrcLookupIndex([]refreshTarget{{subj: "s-v6", ip: netip.MustParseAddr("fd00::10"), gen: 1}})
	active := make([]map[netip.Addr]struct{}, 1)
	require.NoError(t, scanConntrackStream(context.Background(), &buf, srcIdx, active))
	require.Contains(t, active[0], netip.MustParseAddr("2001:db8::99"))
}

func TestConntrackStream_StatesMalformedLinesStartStopAndMirrorFence(t *testing.T) {
	// 1. Exercise all 7 active TCP states, dst-before-src order, IPv4 edge cases, and malformed inputs.
	raw := strings.Join([]string{
		"ipv4 2 tcp 6 100 ESTABLISHED src=10.0.0.5 dst=198.51.100.1",
		"ipv4 2 tcp 6 100 SYN_SENT src=10.0.0.5 dst=198.51.100.2",
		"ipv4 2 tcp 6 100 SYN_RECV src=10.0.0.5 dst=198.51.100.3",
		"ipv4 2 tcp 6 100 FIN_WAIT src=10.0.0.5 dst=198.51.100.4",
		"ipv4 2 tcp 6 100 CLOSE_WAIT src=10.0.0.5 dst=198.51.100.5",
		"ipv4 2 tcp 6 100 CLOSING src=10.0.0.5 dst=198.51.100.6",
		"ipv4 2 tcp 6 100 LAST_ACK dst=198.51.100.7 src=10.0.0.5",
		"ipv4 2 tcp 6 30 TIME_WAIT src=10.0.0.5 dst=198.51.100.8",
		"ipv4 2 tcp 6 10 CLOSE src=10.0.0.5 dst=198.51.100.9",
		"ipv4 2 tcp 6 100 ESTABLISHED src=010.0.0.5 dst=999.1.1.1",
		"ipv4 2 tcp 6 100 ESTABLISHED src=10.0.0.5 dst=bad-ip",
		"ipv4 2 tcp 6 100 ESTABLISHED src=10..0.5 dst=198.51.100.10",
		"short line",
		"",
	}, "\n") + "\n"

	srcIdx := buildSrcLookupIndex([]refreshTarget{{subj: "s-1", ip: netip.MustParseAddr("10.0.0.5"), gen: 1}})
	active := make([]map[netip.Addr]struct{}, 1)
	require.NoError(t, scanConntrackStream(context.Background(), strings.NewReader(raw), srcIdx, active))
	require.Len(t, active[0], 7)
	for i := 1; i <= 7; i++ {
		require.Contains(t, active[0], netip.MustParseAddr(fmt.Sprintf("198.51.100.%d", i)))
	}

	// 2. Real file path open failure clears prev; StartConnectionRefresh exits cleanly on ctx cancel;
	// mirror failure after mid-mirror rebind is fenced by generation.
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	a.conntrackPath = filepath.Join(t.TempDir(), "missing_nf_conntrack")
	ctx, cancel := context.WithCancel(context.Background())
	s := subject.FromSandboxUID("sbx-edge")
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("sbx-edge", "10.0.0.5")))
	require.NoError(t, a.ApplyPolicy(ctx, s, pol))
	require.NoError(t, a.AddResolvedIPs(ctx, s, "example.com", []nftables.ResolvedIP{
		{Addr: netip.MustParseAddr("198.51.100.1"), TTL: time.Minute},
	}))
	a.states[s].prev = map[netip.Addr]struct{}{netip.MustParseAddr("198.51.100.1"): {}}
	a.refreshTick(ctx)
	require.Empty(t, a.states[s].prev)

	// Fence markPendingRedelivery / clearPending when subject rebinds during sandboxMir.
	a.StartConnectionRefresh(ctx, func(_ context.Context, target subject.Subject, _ []nftables.ResolvedIP) error {
		_ = a.ApplyDenyFirst(context.Background(), target, testSlot("sbx-edge", "10.0.0.5"))
		return io.ErrUnexpectedEOF
	})
	conntrackFile := filepath.Join(t.TempDir(), "nf_conntrack")
	require.NoError(t, os.WriteFile(conntrackFile, []byte("ipv4 2 tcp 6 431999 ESTABLISHED src=10.0.0.5 dst=198.51.100.1\n"), 0600))
	a.conntrackPath = conntrackFile
	a.refreshTick(ctx)
	a.mu.Lock()
	_, hasStateAfterRebind := a.states[s]
	a.mu.Unlock()
	require.False(t, hasStateAfterRebind, "mirror failure from old generation must not recreate states on rebound subject")
	cancel()
}

func generateRealisticConntrackFile(tb testing.TB, lines int) string {
	tb.Helper()
	var sb strings.Builder
	sb.Grow(lines * 185)
	for i := range lines {
		switch i % 20 {
		case 0: // 5% active sandbox TCP flows across 8 sandbox slots (10.240.0.1..8)
			slot := (i % 8) + 1
			dst := (i % 16) + 1
			fmt.Fprintf(&sb,
				"ipv4     2 tcp      6 431999 ESTABLISHED src=10.240.0.%d dst=198.51.100.%d sport=%d dport=443 packets=42 bytes=8192 src=198.51.100.%d dst=10.240.0.%d sport=443 dport=%d [ASSURED] mark=2 zone=0 use=2\n",
				slot, dst, 30000+(i%20000), dst, slot, 30000+(i%20000))
		case 1, 2, 3, 4, 5, 6, 7, 8: // 40% UDP DNS / QUIC entries
			fmt.Fprintf(&sb,
				"ipv4     2 udp      17 29 src=10.240.0.%d dst=10.96.0.10 sport=%d dport=53 packets=1 bytes=68 src=10.96.0.10 dst=10.240.0.%d sport=53 dport=%d [UNREPLIED] mark=0 zone=0 use=2\n",
				(i%64)+1, 40000+(i%20000), (i%64)+1, 40000+(i%20000))
		case 9, 10, 11, 12, 13, 14: // 30% TCP TIME_WAIT / CLOSE entries
			state := "TIME_WAIT"
			if i%2 == 0 {
				state = "CLOSE"
			}
			fmt.Fprintf(&sb,
				"ipv4     2 tcp      6 30 %s src=10.240.0.%d dst=203.0.113.%d sport=%d dport=443 packets=12 bytes=1920 src=203.0.113.%d dst=10.240.0.%d sport=443 dport=%d [ASSURED] mark=2 zone=0 use=2\n",
				state, (i%8)+1, (i%64)+1, 20000+(i%20000), (i%64)+1, (i%8)+1, 20000+(i%20000))
		default: // 25% unrelated node / host / inactive-sandbox TCP ESTABLISHED flows
			fmt.Fprintf(&sb,
				"ipv4     2 tcp      6 431999 ESTABLISHED src=172.16.%d.%d dst=192.0.2.%d sport=%d dport=8443 packets=100 bytes=65536 src=192.0.2.%d dst=172.16.%d.%d sport=8443 dport=%d [ASSURED] mark=0 zone=0 use=2\n",
				(i/256)%250, (i%250)+1, (i%200)+1, 10000+(i%40000), (i%200)+1, (i/256)%250, (i%250)+1, 10000+(i%40000))
		}
	}
	p := filepath.Join(tb.TempDir(), fmt.Sprintf("nf_conntrack_%d", lines))
	require.NoError(tb, os.WriteFile(p, []byte(sb.String()), 0600))
	return p
}

func BenchmarkConntrackRefresh(b *testing.B) {
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(b, err)
	ctx := context.Background()

	for _, lines := range []int{10_000, 50_000} {
		path := generateRealisticConntrackFile(b, lines)
		b.Run(fmt.Sprintf("active_leases/lines=%d", lines), func(b *testing.B) {
			a := NewApplier(func(context.Context, string) ([]byte, error) { return nil, nil })
			a.conntrackPath = path
			for i := 1; i <= 8; i++ {
				uid := fmt.Sprintf("sbx-%d", i)
				s := subject.FromSandboxUID(uid)
				require.NoError(b, a.ApplyDenyFirst(ctx, s, testSlot(uid, fmt.Sprintf("10.240.0.%d", i))))
				require.NoError(b, a.ApplyPolicy(ctx, s, pol))
				var ips []nftables.ResolvedIP
				for d := 1; d <= 16; d++ {
					ips = append(ips, nftables.ResolvedIP{
						Addr: netip.MustParseAddr(fmt.Sprintf("198.51.100.%d", d)),
						TTL:  time.Minute,
					})
				}
				require.NoError(b, a.AddResolvedIPs(ctx, s, "api.example.com", ips))
			}

			b.ResetTimer()
			for range b.N {
				a.refreshTick(ctx)
			}
		})

		b.Run(fmt.Sprintf("zero_leases/lines=%d", lines), func(b *testing.B) {
			a := NewApplier(func(context.Context, string) ([]byte, error) { return nil, nil })
			a.conntrackPath = path
			for i := 1; i <= 8; i++ {
				uid := fmt.Sprintf("sbx-%d", i)
				s := subject.FromSandboxUID(uid)
				require.NoError(b, a.ApplyDenyFirst(ctx, s, testSlot(uid, fmt.Sprintf("10.240.0.%d", i))))
				require.NoError(b, a.ApplyPolicy(ctx, s, pol))
			}

			b.ResetTimer()
			for range b.N {
				a.refreshTick(ctx)
			}
		})
	}
}

func BenchmarkControlOpStallDuringConntrackScan(b *testing.B) {
	const scanLatency = 20 * time.Millisecond
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(b, err)
	ctx := context.Background()

	for _, op := range []string{"ApplyPolicy", "Remove"} {
		b.Run(op, func(b *testing.B) {
			a := NewApplier(func(context.Context, string) ([]byte, error) { return nil, nil })
			s := subject.FromSandboxUID("sbx-active")
			require.NoError(b, a.ApplyDenyFirst(ctx, s, testSlot("sbx-active", "10.240.0.1")))
			require.NoError(b, a.ApplyPolicy(ctx, s, pol))
			require.NoError(b, a.AddResolvedIPs(ctx, s, "api.example.com", []nftables.ResolvedIP{
				{Addr: netip.MustParseAddr("198.51.100.1"), TTL: time.Minute},
			}))

			var totalStall time.Duration
			var totalLockProbe time.Duration

			b.ResetTimer()
			for i := range b.N {
				victimUID := fmt.Sprintf("sbx-ctrl-%d", i)
				victim := subject.FromSandboxUID(victimUID)
				require.NoError(b, a.ApplyDenyFirst(ctx, victim, testSlot(victimUID, "10.240.0.99")))

				scanStarted := make(chan struct{})
				a.conntrackOpen = func() (io.ReadCloser, error) {
					pr, pw := io.Pipe()
					go func() {
						close(scanStarted)
						time.Sleep(scanLatency)
						_, _ = io.WriteString(pw, "ipv4 2 tcp 6 431999 ESTABLISHED src=10.240.0.1 dst=198.51.100.1 sport=40000 dport=443 src=198.51.100.1 dst=10.240.0.1 sport=443 dport=40000 [ASSURED]\n")
						_ = pw.Close()
					}()
					return pr, nil
				}

				var wg sync.WaitGroup
				wg.Add(3)
				go func() {
					defer wg.Done()
					a.refreshTick(ctx)
				}()
				<-scanStarted

				var lockWait, opWait time.Duration
				go func() {
					defer wg.Done()
					t0 := time.Now()
					a.mu.Lock()
					_ = len(a.subjects)
					a.mu.Unlock()
					lockWait = time.Since(t0)
				}()
				go func() {
					defer wg.Done()
					t0 := time.Now()
					if op == "ApplyPolicy" {
						_ = a.ApplyPolicy(ctx, victim, pol)
					} else {
						_ = a.Remove(ctx, victim)
					}
					opWait = time.Since(t0)
				}()
				wg.Wait()
				totalLockProbe += lockWait
				totalStall += opWait

				if op == "ApplyPolicy" {
					require.NoError(b, a.Remove(ctx, victim))
				}
			}
			b.StopTimer()

			if b.N > 0 {
				b.ReportMetric(float64(totalLockProbe.Microseconds())/float64(b.N)/1000.0, "lock_wait_ms")
				b.ReportMetric(float64(totalStall.Microseconds())/float64(b.N)/1000.0, "ctrl_stall_ms")
			}
		})
	}
}
