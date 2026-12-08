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

package nftables

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddResolvedDomain_Coalesces100ConcurrentCallsAndWaitsForCommit(t *testing.T) {
	const totalCallers = 100
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)

	var dynamicRuns atomic.Int32
	var committedBatches atomic.Int32
	firstEntered := make(chan struct{})
	markFirst := sync.OnceFunc(func() { close(firstEntered) })

	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		if strings.HasPrefix(script, "add element") {
			dynamicRuns.Add(1)
			markFirst()
			time.Sleep(5 * time.Millisecond)
			committedBatches.Add(1)
		}
		return nil, nil
	})
	ctx := context.Background()
	require.NoError(t, m.ApplyStatic(ctx, pol))

	// Launch Caller 0 first so Batch 1 enters the 5ms simulated nft runner, then
	// release Callers 1..99 concurrently while Batch 1 is in flight.
	var wg sync.WaitGroup
	wg.Add(totalCallers)
	errs := make([]error, totalCallers)
	batchesAtReturn := make([]int32, totalCallers)

	go func() {
		defer wg.Done()
		ip := netip.AddrFrom4([4]byte{10, 40, 0, 1})
		errs[0] = m.AddResolvedDomain(ctx, "d-0.example.com", []ResolvedIP{{Addr: ip, TTL: time.Minute}})
		batchesAtReturn[0] = committedBatches.Load()
	}()
	<-firstEntered

	startRest := make(chan struct{})
	for i := 1; i < totalCallers; i++ {
		go func(idx int) {
			defer wg.Done()
			<-startRest
			ip := netip.AddrFrom4([4]byte{10, 40, 0, byte(idx + 1)})
			errs[idx] = m.AddResolvedDomain(ctx, fmt.Sprintf("d-%d.example.com", idx), []ResolvedIP{{Addr: ip, TTL: time.Minute}})
			batchesAtReturn[idx] = committedBatches.Load()
		}(i)
	}
	close(startRest)
	wg.Wait()

	for i := range totalCallers {
		require.NoError(t, errs[i], "caller %d", i)
		require.GreaterOrEqual(t, batchesAtReturn[i], int32(1), "caller %d returned before any nft commit finished", i)
		if i > 0 {
			require.Equal(t, int32(2), batchesAtReturn[i], "coalesced caller %d must wait until Batch 2 commits", i)
		}
	}
	require.LessOrEqual(t, dynamicRuns.Load(), int32(2), "100 concurrent calls must coalesce into <= 2 nft executions")
	require.Len(t, m.SnapshotResolvedDomains(), totalCallers)
}

func TestAddResolvedDomain_HappyEyeballsSameDomainPreservesBothFamilies(t *testing.T) {
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"dual.example.com"}]}`)
	require.NoError(t, err)

	batch1Entered := make(chan struct{})
	releaseBatch1 := make(chan struct{})
	var dynamicScripts []string
	var scriptMu sync.Mutex

	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		if strings.HasPrefix(script, "add element") {
			scriptMu.Lock()
			idx := len(dynamicScripts)
			dynamicScripts = append(dynamicScripts, script)
			scriptMu.Unlock()
			if idx == 0 {
				close(batch1Entered)
				<-releaseBatch1
			}
		}
		return nil, nil
	})
	ctx := context.Background()
	require.NoError(t, m.ApplyStatic(ctx, pol))

	v4 := netip.MustParseAddr("192.0.2.10")
	v6 := netip.MustParseAddr("2001:db8::10")
	v6b := netip.MustParseAddr("2001:db8::11")

	doneBlocker := make(chan error, 1)
	go func() {
		doneBlocker <- m.AddResolvedIPs(ctx, []ResolvedIP{{Addr: netip.MustParseAddr("198.51.100.1"), TTL: time.Minute}})
	}()
	<-batch1Entered

	// Enqueue concurrent A and AAAA answers for the same domain into Batch 2.
	doneA := make(chan error, 1)
	doneAAAA := make(chan error, 1)
	go func() {
		doneA <- m.AddResolvedDomain(ctx, "dual.example.com", []ResolvedIP{{Addr: v4, TTL: time.Minute}})
	}()
	go func() {
		doneAAAA <- m.AddResolvedDomain(ctx, "dual.example.com", []ResolvedIP{{Addr: v6, TTL: time.Minute}, {Addr: v6b, TTL: time.Minute}})
	}()
	require.Eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.pendingGrants) == 2
	}, time.Second, time.Millisecond)

	close(releaseBatch1)
	require.NoError(t, <-doneBlocker)
	require.NoError(t, <-doneA)
	require.NoError(t, <-doneAAAA)

	snap := m.SnapshotResolvedDomains()
	require.ElementsMatch(t, []netip.Addr{v4, v6, v6b}, snap["dual.example.com"])
	require.Len(t, dynamicScripts, 2)
}

func TestAddResolvedDomain_SkipsCoveredKernelLeasePreservingDomainTrackingAndLimits(t *testing.T) {
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)

	var dynamicRuns atomic.Int32
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		if strings.HasPrefix(script, "add element") {
			dynamicRuns.Add(1)
		}
		return nil, nil
	})
	ctx := context.Background()
	now := time.Unix(10_000, 0)
	m.tracker.now = func() time.Time { return now }
	require.NoError(t, m.ApplyStatic(ctx, pol))

	cdnIP := netip.MustParseAddr("198.51.100.42")
	// 1. Seed CDN IP with a 300s TTL (clamped to 360s -> expires at 10_360).
	require.NoError(t, m.AddResolvedDomain(ctx, "long.example.com", []ResolvedIP{{Addr: cdnIP, TTL: 300 * time.Second}}))
	require.Equal(t, int32(1), dynamicRuns.Load())

	// 2. Equal TTL at same timestamp -> 0 extra nft executions.
	require.NoError(t, m.AddResolvedDomain(ctx, "equal.example.com", []ResolvedIP{{Addr: cdnIP, TTL: 300 * time.Second}}))
	require.Equal(t, int32(1), dynamicRuns.Load())

	// 3. Sub-second advance + shorter TTL (1s -> clamped 61s) -> 0 extra nft executions.
	now = now.Add(250 * time.Millisecond)
	require.NoError(t, m.AddResolvedDomain(ctx, "short.example.com", []ResolvedIP{{Addr: cdnIP, TTL: time.Second}}))
	require.Equal(t, int32(1), dynamicRuns.Load())

	// 4. Direct AddResolvedIPs for covered IP -> 0 extra nft executions, still records directIPs.
	require.NoError(t, m.AddResolvedIPs(ctx, []ResolvedIP{{Addr: cdnIP, TTL: time.Minute}}))
	require.Equal(t, int32(1), dynamicRuns.Load())
	require.Contains(t, m.tracker.directIPs, cdnIP)

	// 5. Fill remaining domain slots with covered CDN IP -> still 0 extra nft executions,
	// and the 129th live domain is rejected by the tracking limit.
	for i := 0; i < maxResolvedDomains-3; i++ {
		require.NoError(t, m.AddResolvedDomain(ctx, fmt.Sprintf("fill-%d.example.com", i), []ResolvedIP{{Addr: cdnIP, TTL: 240 * time.Second}}))
	}
	require.Equal(t, int32(1), dynamicRuns.Load())
	require.Error(t, m.AddResolvedDomain(ctx, "overflow.example.com", []ResolvedIP{{Addr: cdnIP, TTL: time.Minute}}),
		"covered kernel lease skip must still enforce maxResolvedDomains")

	// 6. Advance past short.example.com's 61s source lease while long.example.com remains live:
	// short.example.com must release its domain slot despite the shared IP still being live.
	now = now.Add(62 * time.Second)
	require.NoError(t, m.AddResolvedDomain(ctx, "replacement.example.com", []ResolvedIP{{Addr: cdnIP, TTL: time.Minute}}))
	require.Equal(t, int32(1), dynamicRuns.Load(), "replacement using still-covered CDN IP skips nft")
	require.NotContains(t, m.domains, "short.example.com")
}

func TestAddResolvedDomain_BatchFailurePropagatesAndInvalidatesUncertainCache(t *testing.T) {
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)

	batch1Entered := make(chan struct{})
	releaseBatch1 := make(chan struct{})
	var failBatch2 atomic.Bool
	var dynamicRuns atomic.Int32
	nftErr := errors.New("nft apply failed: exit status 1")

	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		if strings.HasPrefix(script, "add element") {
			call := dynamicRuns.Add(1)
			if call == 1 {
				close(batch1Entered)
				<-releaseBatch1
				return nil, nil
			}
			if failBatch2.Load() {
				return nil, nftErr
			}
		}
		return nil, nil
	})
	ctx := context.Background()
	now := time.Unix(20_000, 0)
	m.tracker.now = func() time.Time { return now }
	require.NoError(t, m.ApplyStatic(ctx, pol))

	sharedAddr := netip.MustParseAddr("192.0.2.55")
	done1 := make(chan error, 1)
	go func() {
		done1 <- m.AddResolvedDomain(ctx, "seed.example.com", []ResolvedIP{{Addr: sharedAddr, TTL: time.Minute}})
	}()
	<-batch1Entered

	// Queue 5 co-waiters into Batch 2 extending sharedAddr to 5m; inject failure on Batch 2.
	failBatch2.Store(true)
	const waiters = 5
	errs := make(chan error, waiters)
	for i := range waiters {
		go func(idx int) {
			errs <- m.AddResolvedDomain(ctx, fmt.Sprintf("fail-%d.example.com", idx), []ResolvedIP{
				{Addr: sharedAddr, TTL: 5 * time.Minute},
				{Addr: netip.AddrFrom4([4]byte{192, 0, 2, byte(100 + idx)}), TTL: time.Minute},
			})
		}(i)
	}
	require.Eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.pendingGrants) == waiters
	}, time.Second, time.Millisecond)

	close(releaseBatch1)
	require.NoError(t, <-done1)
	for range waiters {
		require.ErrorIs(t, <-errs, nftErr)
	}

	// None of the failed co-waiters may pollute m.domains, and sharedAddr's committedExpiry
	// must be invalidated because Batch 2 failed with ApplyUnknown.
	require.Equal(t, map[string][]netip.Addr{"seed.example.com": {sharedAddr}}, m.SnapshotResolvedDomains())
	m.mu.Lock()
	_, stillCached := m.committedExpiry[sharedAddr]
	m.mu.Unlock()
	require.False(t, stillCached, "ApplyUnknown failure must invalidate committedExpiry for touched IPs")

	// A subsequent retry with a 60s TTL MUST execute nft rather than trusting stale committedExpiry.
	failBatch2.Store(false)
	beforeRetry := dynamicRuns.Load()
	require.NoError(t, m.AddResolvedDomain(ctx, "retry.example.com", []ResolvedIP{{Addr: sharedAddr, TTL: time.Minute}}))
	require.Equal(t, beforeRetry+1, dynamicRuns.Load())
}

func TestAddResolvedDomain_ConcurrentApplyStaticEpochFenceBlocksRevokedQueuedDomain(t *testing.T) {
	wide, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	tight, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"keep.example.com"}]}`)
	require.NoError(t, err)

	batch1Entered := make(chan struct{})
	releaseBatch1 := make(chan struct{})
	var scriptsMu sync.Mutex
	var scripts []string

	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scriptsMu.Lock()
		scripts = append(scripts, script)
		isFirstDynamic := len(scripts) == 2 && strings.HasPrefix(script, "add element")
		scriptsMu.Unlock()
		if isFirstDynamic {
			close(batch1Entered)
			<-releaseBatch1
		}
		return nil, nil
	})
	ctx := context.Background()
	require.NoError(t, m.ApplyStatic(ctx, wide))

	// 1. Start Batch 1 under wide policy and hold it in m.run.
	batch1Done := make(chan error, 1)
	go func() {
		batch1Done <- m.AddResolvedDomain(ctx, "initial.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.1"), TTL: time.Minute}})
	}()
	<-batch1Entered

	// 2. Queue two DNS grants into Batch 2 (one soon-to-be-revoked, one kept).
	revokedIP := netip.MustParseAddr("198.51.100.66")
	keptIP := netip.MustParseAddr("198.51.100.77")
	revokedDone := make(chan error, 1)
	keptDone := make(chan error, 1)
	go func() {
		revokedDone <- m.AddResolvedDomain(ctx, "revoked.example.com", []ResolvedIP{{Addr: revokedIP, TTL: time.Minute}})
	}()
	go func() {
		keptDone <- m.AddResolvedDomain(ctx, "keep.example.com", []ResolvedIP{{Addr: keptIP, TTL: time.Minute}})
	}()
	require.Eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.pendingGrants) == 2
	}, time.Second, time.Millisecond)

	// 3. Concurrently launch ApplyStatic(tight) revoking revoked.example.com while Batch 1 is still running.
	applyDone := make(chan error, 1)
	go func() {
		applyDone <- m.ApplyStatic(ctx, tight)
	}()
	require.Eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.exclusiveWaiters == 1
	}, time.Second, time.Millisecond)

	// 4. Release Batch 1: ApplyStatic(tight) takes priority ahead of Batch 2, increments
	// policyEpoch, and Batch 2 fences out revoked.example.com while committing keep.example.com.
	close(releaseBatch1)
	require.NoError(t, <-batch1Done)
	require.NoError(t, <-applyDone)
	require.ErrorContains(t, <-revokedDone, "no longer allowed")
	require.NoError(t, <-keptDone)

	scriptsMu.Lock()
	defer scriptsMu.Unlock()
	// Verify script ordering: [0]=wide static, [1]=batch1, [2]=tight static, [3]=batch2 (keptIP only).
	require.Len(t, scripts, 4)
	require.Contains(t, scripts[2], "delete table inet opensandbox")
	require.Contains(t, scripts[3], keptIP.String())
	require.NotContains(t, scripts[3], revokedIP.String(), "revoked domain IP must never be granted after policy replacement")
	assert.Equal(t, map[string][]netip.Addr{"keep.example.com": {keptIP}}, m.SnapshotResolvedDomains())
}

func TestAddResolvedDomain_CallerContextTimeoutDoesNotCorruptCoWaiters(t *testing.T) {
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)

	batch1Entered := make(chan struct{})
	releaseBatch1 := make(chan struct{})
	batch2Entered := make(chan struct{})
	releaseBatch2 := make(chan struct{})
	var dynamicCall atomic.Int32

	m := NewManagerWithRunner(func(runCtx context.Context, script string) ([]byte, error) {
		if strings.HasPrefix(script, "add element") {
			switch dynamicCall.Add(1) {
			case 1:
				close(batch1Entered)
				<-releaseBatch1
			case 2:
				close(batch2Entered)
				select {
				case <-releaseBatch2:
				case <-runCtx.Done():
					return nil, runCtx.Err()
				}
			}
		}
		return nil, nil
	})
	ctx := context.Background()
	require.NoError(t, m.ApplyStatic(ctx, pol))

	done1 := make(chan error, 1)
	go func() {
		done1 <- m.AddResolvedDomain(ctx, "seed.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.1"), TTL: time.Minute}})
	}()
	<-batch1Entered

	// Case A: Queued caller cancels while still in pendingGrants (before Batch 2 starts).
	queuedShortCtx, cancelQueued := context.WithTimeout(ctx, 5*time.Millisecond)
	defer cancelQueued()
	errQueued := m.AddResolvedDomain(queuedShortCtx, "queued-timeout.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.2"), TTL: time.Minute}})
	require.ErrorIs(t, errQueued, context.DeadlineExceeded)

	// Case B: Co-waiter cancels mid-flight during Batch 2 while healthy co-waiter has 5s budget.
	activeShortCtx, cancelActive := context.WithCancel(ctx)
	healthyCtx, cancelHealthy := context.WithTimeout(ctx, 5*time.Second)
	defer cancelHealthy()

	activeShortDone := make(chan error, 1)
	healthyDone := make(chan error, 1)
	go func() {
		activeShortDone <- m.AddResolvedDomain(activeShortCtx, "active-timeout.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.3"), TTL: time.Minute}})
	}()
	go func() {
		healthyDone <- m.AddResolvedDomain(healthyCtx, "healthy.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.4"), TTL: time.Minute}})
	}()
	require.Eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.pendingGrants) == 3 // 1 canceled + 2 live
	}, time.Second, time.Millisecond)

	close(releaseBatch1)
	require.NoError(t, <-done1)
	<-batch2Entered

	// Cancel one active co-waiter while Batch 2 is blocked inside m.run: it must return
	// immediately without aborting Batch 2's batchCtx for the healthy co-waiter.
	cancelActive()
	select {
	case activeErr := <-activeShortDone:
		require.ErrorIs(t, activeErr, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancelled co-waiter did not return promptly")
	}

	close(releaseBatch2)
	require.NoError(t, <-healthyDone)

	snap := m.SnapshotResolvedDomains()
	require.Contains(t, snap, "seed.example.com")
	require.Contains(t, snap, "healthy.example.com")
	require.NotContains(t, snap, "queued-timeout.example.com")
	require.NotContains(t, snap, "active-timeout.example.com")

	// The canceled co-waiter's permit was installed: teardown must still see it.
	m.mu.Lock()
	history, _ := m.snapshotResolvedDomainsLocked(time.Now())
	m.mu.Unlock()
	require.Contains(t, history, "active-timeout.example.com")
}

func TestGrantBatch_StaleAdmittedRequestFailsInsteadOfSilentNil(t *testing.T) {
	m := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	now := m.tracker.now()
	live := netip.MustParseAddr("192.0.2.10")
	stale := netip.MustParseAddr("192.0.2.11")
	mk := func(addr netip.Addr, exp time.Time) *grantReq {
		return &grantReq{ctx: context.Background(), done: make(chan struct{}), deadlines: map[netip.Addr]time.Time{addr: exp}}
	}
	liveReq, staleReq := mk(live, now.Add(time.Minute)), mk(stale, now.Add(-time.Second))
	script, confirmed := buildGrantBatchScript(map[netip.Addr]time.Time{live: liveReq.deadlines[live], stale: staleReq.deadlines[stale]}, now)
	require.NotEmpty(t, script)
	require.Contains(t, confirmed, live)
	require.NotContains(t, confirmed, stale)

	// A shares X with B (live X, stale Y): A must not silently succeed.
	x := netip.MustParseAddr("192.0.2.12")
	reqA := mk(x, now.Add(-time.Second))
	reqB := &grantReq{ctx: context.Background(), done: make(chan struct{}), deadlines: map[netip.Addr]time.Time{x: now.Add(time.Minute), stale: now.Add(-time.Second)}}
	m.mu.Lock()
	m.pendingGrants = []*grantReq{reqA, reqB}
	m.grantRunning = true
	m.grantDone = make(chan struct{})
	m.mu.Unlock()
	m.runGrantWorker(m.grantDone)
	require.ErrorIs(t, reqA.err, errStaleGrant)
	require.ErrorIs(t, reqB.err, errStaleGrant)

	// End-to-end: a queued grant whose deadline already passed must error.
	m.mu.Lock()
	m.pendingGrants = []*grantReq{staleReq}
	m.grantRunning = true
	m.grantDone = make(chan struct{})
	done := m.grantDone
	m.mu.Unlock()
	m.runGrantWorker(done)
	require.ErrorIs(t, staleReq.err, errStaleGrant)
}

func TestSetCommittedExpiryLocked_PruneWatermarkAmortizes(t *testing.T) {
	m := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	exp := m.tracker.now().Add(time.Hour)
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := 0; i < 300; i++ {
		m.setCommittedExpiryLocked(netip.AddrFrom4([4]byte{10, 1, byte(i >> 8), byte(i)}), exp)
	}
	require.Len(t, m.committedExpiry, 300)
	require.GreaterOrEqual(t, m.committedPruneAt, 512)
}

func TestAddResolvedDomain_ConcurrentCapacityReservationNeverExceedsMaxDomains(t *testing.T) {
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)

	batch1Entered := make(chan struct{})
	releaseBatch1 := make(chan struct{})
	var first sync.Once
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		if strings.HasPrefix(script, "add element") {
			first.Do(func() {
				close(batch1Entered)
				<-releaseBatch1
			})
		}
		return nil, nil
	})
	ctx := context.Background()
	require.NoError(t, m.ApplyStatic(ctx, pol))

	const contenders = maxResolvedDomains + 40
	results := make(chan error, contenders)
	go func() {
		results <- m.AddResolvedDomain(ctx, "d-0.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("10.50.0.1"), TTL: time.Minute}})
	}()
	<-batch1Entered

	var wg sync.WaitGroup
	for i := 1; i < contenders; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ip := netip.AddrFrom4([4]byte{10, 50, byte(idx / 250), byte((idx % 250) + 2)})
			results <- m.AddResolvedDomain(ctx, fmt.Sprintf("d-%d.example.com", idx), []ResolvedIP{{Addr: ip, TTL: time.Minute}})
		}(i)
	}
	// Wait until all excess contenders have either queued up to maxResolvedDomains or been rejected.
	require.Eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.activeGrants)+len(m.pendingGrants)+len(results) == contenders
	}, time.Second, time.Millisecond)

	close(releaseBatch1)
	wg.Wait()
	close(results)

	var okCount, errCount int
	for r := range results {
		if r == nil {
			okCount++
		} else {
			errCount++
		}
	}
	require.Equal(t, maxResolvedDomains, okCount)
	require.Equal(t, contenders-maxResolvedDomains, errCount)
	require.Len(t, m.SnapshotResolvedDomains(), maxResolvedDomains)
}

func TestAddResolvedDomain_BatchEdgeCasesCoveredSkipAllCancelAndQuiescePending(t *testing.T) {
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	allowAll, err := policy.ParsePolicy(`{"defaultAction":"allow"}`)
	require.NoError(t, err)

	// 1. Batch 2 completely covered by Batch 1's longer TTL -> only 1 nft execution total.
	t.Run("batch2_covered_by_batch1", func(t *testing.T) {
		b1Entered := make(chan struct{})
		releaseB1 := make(chan struct{})
		var dynamicRuns atomic.Int32
		m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
			if strings.HasPrefix(script, "add element") {
				if dynamicRuns.Add(1) == 1 {
					close(b1Entered)
					<-releaseB1
				}
			}
			return nil, nil
		})
		ctx := context.Background()
		now := time.Unix(30_000, 0)
		m.tracker.now = func() time.Time { return now }
		require.NoError(t, m.ApplyStatic(ctx, pol))

		cdn := netip.MustParseAddr("198.51.100.200")
		d1 := make(chan error, 1)
		go func() {
			d1 <- m.AddResolvedDomain(ctx, "long.example.com", []ResolvedIP{{Addr: cdn, TTL: 5 * time.Minute}})
		}()
		<-b1Entered

		d2 := make(chan error, 1)
		go func() {
			d2 <- m.AddResolvedDomain(ctx, "short.example.com", []ResolvedIP{{Addr: cdn, TTL: time.Minute}})
		}()
		require.Eventually(t, func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return len(m.pendingGrants) == 1
		}, time.Second, time.Millisecond)

		close(releaseB1)
		require.NoError(t, <-d1)
		require.NoError(t, <-d2)
		require.Equal(t, int32(1), dynamicRuns.Load(), "Batch 2 must skip nft once Batch 1 covers its lease")
		require.Len(t, m.SnapshotResolvedDomains(), 2)
	})

	// 2. All co-waiters in an active batch cancel -> batchCtx cancels immediately.
	t.Run("all_cowaiters_cancel_aborts_batch_ctx", func(t *testing.T) {
		b1Entered, releaseB1 := make(chan struct{}), make(chan struct{})
		b2Entered, b2Aborted := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		m := NewManagerWithRunner(func(runCtx context.Context, script string) ([]byte, error) {
			if strings.HasPrefix(script, "add element") {
				switch calls.Add(1) {
				case 1:
					close(b1Entered)
					<-releaseB1
				case 2:
					close(b2Entered)
					<-runCtx.Done()
					close(b2Aborted)
					return nil, runCtx.Err()
				}
			}
			return nil, nil
		})
		ctx := context.Background()
		require.NoError(t, m.ApplyStatic(ctx, pol))

		d1 := make(chan error, 1)
		go func() {
			d1 <- m.AddResolvedDomain(ctx, "seed.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.1"), TTL: time.Minute}})
		}()
		<-b1Entered

		ctxA, cancelA := context.WithCancel(ctx)
		ctxB, cancelB := context.WithCancel(ctx)
		errA, errB := make(chan error, 1), make(chan error, 1)
		go func() {
			errA <- m.AddResolvedDomain(ctxA, "a.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.2"), TTL: time.Minute}})
		}()
		go func() {
			errB <- m.AddResolvedDomain(ctxB, "b.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.3"), TTL: time.Minute}})
		}()
		require.Eventually(t, func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return len(m.pendingGrants) == 2
		}, time.Second, time.Millisecond)

		close(releaseB1)
		require.NoError(t, <-d1)
		<-b2Entered
		cancelA()
		cancelB()
		require.ErrorIs(t, <-errA, context.Canceled)
		require.ErrorIs(t, <-errB, context.Canceled)
		<-b2Aborted
	})

	// 3. Quiesce fails pending unsubmitted grants + per-domain concurrent address overflow + epoch switch to allowAll.
	t.Run("quiesce_pending_and_addr_overflow_and_allow_all_revalidation", func(t *testing.T) {
		b1Entered, releaseB1 := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
			if strings.HasPrefix(script, "add element") && calls.Add(1) == 1 {
				close(b1Entered)
				<-releaseB1
			}
			return nil, nil
		})
		ctx := context.Background()
		require.NoError(t, m.ApplyStatic(ctx, pol))

		// Concurrent per-domain address overflow while Batch 1 is held.
		firstBatch := make([]ResolvedIP, maxDomainAddresses)
		for i := range firstBatch {
			firstBatch[i] = ResolvedIP{Addr: netip.AddrFrom4([4]byte{10, 88, 0, byte(i + 1)}), TTL: time.Minute}
		}
		d1 := make(chan error, 1)
		go func() { d1 <- m.AddResolvedDomain(ctx, "many.example.com", firstBatch) }()
		<-b1Entered

		require.ErrorContains(t, m.AddResolvedDomain(ctx, "many.example.com", []ResolvedIP{
			{Addr: netip.MustParseAddr("10.88.1.1"), TTL: time.Minute},
		}), "no expired DNS address slot")

		// Queue a pending grant, switch policy to DefaultAction=allow, then release.
		dQueued := make(chan error, 1)
		go func() {
			dQueued <- m.AddResolvedDomain(ctx, "switch.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("10.88.2.1"), TTL: time.Minute}})
		}()
		applyDone := make(chan error, 1)
		go func() {
			applyDone <- m.ApplyStatic(ctx, allowAll)
		}()
		require.Eventually(t, func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return len(m.pendingGrants) == 1 && m.exclusiveWaiters == 1
		}, time.Second, time.Millisecond)

		close(releaseB1)
		require.NoError(t, <-d1)
		require.NoError(t, <-applyDone)
		require.NoError(t, <-dQueued)
		require.Empty(t, m.SnapshotResolvedDomains(), "revalidation under default-allow skips domain budget")
	})
}

func TestAddResolvedDomain_DefaultAllowQueuedGrantRevalidatesOnPolicyTighten(t *testing.T) {
	allowDefault, err := policy.ParsePolicy(`{"defaultAction":"allow"}`)
	require.NoError(t, err)
	tightDeny, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"allowed.example.com"},{"action":"allow","target":"*.cap.example.com"}]}`)
	require.NoError(t, err)

	t.Run("revoked_rejected_and_allowed_switches_to_tracked_domain", func(t *testing.T) {
		batch1Entered := make(chan struct{})
		releaseBatch1 := make(chan struct{})
		var scriptsMu sync.Mutex
		var scripts []string

		m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
			scriptsMu.Lock()
			scripts = append(scripts, script)
			isFirstDynamic := len(scripts) == 2 && strings.HasPrefix(script, "add element")
			scriptsMu.Unlock()
			if isFirstDynamic {
				close(batch1Entered)
				<-releaseBatch1
			}
			return nil, nil
		})
		ctx := context.Background()
		require.NoError(t, m.ApplyStatic(ctx, allowDefault))

		batch1Done := make(chan error, 1)
		go func() {
			batch1Done <- m.AddResolvedDomain(ctx, "seed.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.10"), TTL: time.Minute}})
		}()
		<-batch1Entered

		revokedIP := netip.MustParseAddr("198.51.100.81")
		allowedIP := netip.MustParseAddr("198.51.100.82")
		revokedDone := make(chan error, 1)
		allowedDone := make(chan error, 1)
		go func() {
			revokedDone <- m.AddResolvedDomain(ctx, "revoked.example.com", []ResolvedIP{{Addr: revokedIP, TTL: time.Minute}})
		}()
		go func() {
			allowedDone <- m.AddResolvedDomain(ctx, "allowed.example.com", []ResolvedIP{{Addr: allowedIP, TTL: time.Minute}})
		}()
		require.Eventually(t, func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return len(m.pendingGrants) == 2
		}, time.Second, time.Millisecond)

		applyDone := make(chan error, 1)
		go func() {
			applyDone <- m.ApplyStatic(ctx, tightDeny)
		}()
		require.Eventually(t, func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.exclusiveWaiters == 1
		}, time.Second, time.Millisecond)

		close(releaseBatch1)
		require.NoError(t, <-batch1Done)
		require.NoError(t, <-applyDone)
		require.ErrorContains(t, <-revokedDone, "no longer allowed")
		require.NoError(t, <-allowedDone)

		scriptsMu.Lock()
		require.Len(t, scripts, 4)
		require.NotContains(t, scripts[3], revokedIP.String(), "revoked default-allow domain IP must not be installed in nftables")
		require.Contains(t, scripts[3], allowedIP.String())
		scriptsMu.Unlock()

		require.Equal(t, map[string][]netip.Addr{"allowed.example.com": {allowedIP}}, m.SnapshotResolvedDomains())
		m.mu.Lock()
		_, revokedTracked := m.tracker.dynamicIPs[revokedIP]
		_, revokedDirect := m.tracker.directIPs[revokedIP]
		_, allowedDirect := m.tracker.directIPs[allowedIP]
		m.mu.Unlock()
		require.False(t, revokedTracked, "revoked domain IP must not enter dynamicIPs")
		require.False(t, revokedDirect, "revoked domain IP must not enter directIPs")
		require.False(t, allowedDirect, "domain grant promoted to default-deny must not be marked direct")
	})

	t.Run("enforces_domain_capacity_when_tightened_to_default_deny", func(t *testing.T) {
		batch1Entered := make(chan struct{})
		releaseBatch1 := make(chan struct{})
		var scriptsMu sync.Mutex
		var scripts []string
		var first sync.Once

		m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
			scriptsMu.Lock()
			scripts = append(scripts, script)
			scriptsMu.Unlock()
			if strings.HasPrefix(script, "add element") {
				first.Do(func() {
					close(batch1Entered)
					<-releaseBatch1
				})
			}
			return nil, nil
		})
		ctx := context.Background()
		require.NoError(t, m.ApplyStatic(ctx, allowDefault))

		batch1Done := make(chan error, 1)
		go func() {
			batch1Done <- m.AddResolvedDomain(ctx, "seed.example.com", []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.1"), TTL: time.Minute}})
		}()
		<-batch1Entered

		const totalQueued = maxResolvedDomains + 1
		doneChs := make([]chan error, totalQueued)
		overflowIP := netip.MustParseAddr("198.51.100.254")
		for i := range totalQueued {
			ch := make(chan error, 1)
			doneChs[i] = ch
			domain := fmt.Sprintf("d-%d.cap.example.com", i)
			ip := netip.AddrFrom4([4]byte{10, 60, byte(i / 250), byte((i % 250) + 1)})
			if i == totalQueued-1 {
				ip = overflowIP
			}
			go func(d string, addr netip.Addr) {
				ch <- m.AddResolvedDomain(ctx, d, []ResolvedIP{{Addr: addr, TTL: time.Minute}})
			}(domain, ip)
			require.Eventually(t, func() bool {
				m.mu.Lock()
				defer m.mu.Unlock()
				return len(m.pendingGrants) == i+1
			}, time.Second, time.Millisecond)
		}

		applyDone := make(chan error, 1)
		go func() {
			applyDone <- m.ApplyStatic(ctx, tightDeny)
		}()
		require.Eventually(t, func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.exclusiveWaiters == 1
		}, time.Second, time.Millisecond)

		close(releaseBatch1)
		require.NoError(t, <-batch1Done)
		require.NoError(t, <-applyDone)

		for i := range maxResolvedDomains {
			require.NoError(t, <-doneChs[i], "caller %d", i)
		}
		require.ErrorContains(t, <-doneChs[maxResolvedDomains], "no expired DNS domain slot")
		require.Len(t, m.SnapshotResolvedDomains(), maxResolvedDomains)

		scriptsMu.Lock()
		lastScript := scripts[len(scripts)-1]
		scriptsMu.Unlock()
		require.NotContains(t, lastScript, overflowIP.String(), "over-capacity domain IP must not be installed in nftables")
	})
}

func TestAddResolvedDomain_SameBatchVictimRefreshRejectsOverCapacityNewDomain(t *testing.T) {
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)

	for _, coveredVictimIP := range []bool{false, true} {
		name := "uncovered_victim_ip"
		if coveredVictimIP {
			name = "covered_victim_ip"
		}
		t.Run(name, func(t *testing.T) {
			var blockNextDynamic atomic.Bool
			batch1Entered := make(chan struct{})
			releaseBatch1 := make(chan struct{})
			var dynamicScriptsMu sync.Mutex
			var dynamicScripts []string

			m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
				if strings.HasPrefix(script, "add element") {
					if blockNextDynamic.CompareAndSwap(true, false) {
						close(batch1Entered)
						<-releaseBatch1
					} else {
						dynamicScriptsMu.Lock()
						dynamicScripts = append(dynamicScripts, script)
						dynamicScriptsMu.Unlock()
					}
				}
				return nil, nil
			})
			ctx := context.Background()
			now := time.Unix(50_000, 0)
			var nowMu sync.Mutex
			m.tracker.now = func() time.Time {
				nowMu.Lock()
				defer nowMu.Unlock()
				return now
			}
			require.NoError(t, m.ApplyStatic(ctx, pol))

			// Fill m.domains to maxResolvedDomains: d0 gets short TTL (1s -> 61s), d1..d127 get long TTL (300s -> 360s).
			sharedCoveredAddr := netip.MustParseAddr("198.51.100.10")
			require.NoError(t, m.AddResolvedDomain(ctx, "d0.example.com", []ResolvedIP{{Addr: sharedCoveredAddr, TTL: time.Second}}))
			for i := 1; i < maxResolvedDomains; i++ {
				addr := sharedCoveredAddr
				if !coveredVictimIP {
					addr = netip.AddrFrom4([4]byte{10, 70, byte(i / 250), byte((i % 250) + 1)})
				}
				require.NoError(t, m.AddResolvedDomain(ctx, fmt.Sprintf("d%d.example.com", i), []ResolvedIP{{Addr: addr, TTL: 5 * time.Minute}}))
			}
			require.Len(t, m.SnapshotResolvedDomains(), maxResolvedDomains)

			// Advance past d0's 61s lease so d0 is the single expired domain while d1..d127 remain live.
			nowMu.Lock()
			now = now.Add(62 * time.Second)
			nowMu.Unlock()

			dynamicScriptsMu.Lock()
			dynamicScripts = nil
			dynamicScriptsMu.Unlock()

			// Block Batch 1 on an unrelated plain IP grant.
			blockNextDynamic.Store(true)
			blockerDone := make(chan error, 1)
			go func() {
				blockerDone <- m.AddResolvedIPs(ctx, []ResolvedIP{{Addr: netip.MustParseAddr("203.0.113.1"), TTL: time.Minute}})
			}()
			<-batch1Entered

			// Enqueue new-domain first (tentatively eyeing d0's expired slot), then d0 itself into Batch 2.
			newDomainIP := netip.MustParseAddr("203.0.113.99")
			victimRefreshIP := netip.MustParseAddr("203.0.113.50")
			if coveredVictimIP {
				victimRefreshIP = sharedCoveredAddr
			}
			newDone := make(chan error, 1)
			go func() {
				newDone <- m.AddResolvedDomain(ctx, "new-domain.example.com", []ResolvedIP{{Addr: newDomainIP, TTL: time.Minute}})
			}()
			require.Eventually(t, func() bool {
				m.mu.Lock()
				defer m.mu.Unlock()
				return len(m.pendingGrants) == 1
			}, time.Second, time.Millisecond)

			d0Done := make(chan error, 1)
			go func() {
				d0Done <- m.AddResolvedDomain(ctx, "d0.example.com", []ResolvedIP{{Addr: victimRefreshIP, TTL: 2 * time.Minute}})
			}()
			require.Eventually(t, func() bool {
				m.mu.Lock()
				defer m.mu.Unlock()
				return len(m.pendingGrants) == 2
			}, time.Second, time.Millisecond)

			close(releaseBatch1)
			require.NoError(t, <-blockerDone)
			require.NoError(t, <-d0Done, "existing domain d0 refresh in Batch 2 must succeed")
			require.ErrorContains(t, <-newDone, "no expired DNS domain slot", "new-domain must fail pre-commit capacity check")

			m.mu.Lock()
			totalDomains := len(m.domains)
			_, hasNew := m.domains["new-domain.example.com"]
			_, hasD0 := m.domains["d0.example.com"]
			_, hasNewDynamicIP := m.tracker.dynamicIPs[newDomainIP]
			m.mu.Unlock()

			require.Equal(t, maxResolvedDomains, totalDomains, "m.domains must never exceed maxResolvedDomains")
			require.True(t, hasD0)
			require.False(t, hasNew)
			require.False(t, hasNewDynamicIP, "rejected new-domain IP must not be recorded in dynamicIPs")

			dynamicScriptsMu.Lock()
			for _, s := range dynamicScripts {
				require.NotContains(t, s, newDomainIP.String(), "nft must never install rejected over-capacity domain IP")
			}
			dynamicScriptsMu.Unlock()
		})
	}
}

func BenchmarkAddResolvedDomainConcurrent(b *testing.B) {
	const (
		nftExecLatency = 3 * time.Millisecond
		domainPool     = 64
	)

	domains := make([]string, domainPool)
	distinctIPs := make([][]ResolvedIP, domainPool)
	for i := range domainPool {
		domains[i] = fmt.Sprintf("svc-%d.example.com", i)
		distinctIPs[i] = []ResolvedIP{{
			Addr: netip.AddrFrom4([4]byte{10, 20, 0, byte(i + 1)}),
			TTL:  time.Minute,
		}}
	}
	sharedCDNAddr := netip.MustParseAddr("198.51.100.1")
	sharedShortIP := []ResolvedIP{{Addr: sharedCDNAddr, TTL: time.Minute}}
	sharedLongIP := []ResolvedIP{{Addr: sharedCDNAddr, TTL: 5 * time.Minute}}

	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(b, err)

	for _, mode := range []string{"distinct_ips", "shared_cdn_ip"} {
		for _, concurrency := range []int{10, 50, 200} {
			b.Run(fmt.Sprintf("%s/c=%d", mode, concurrency), func(b *testing.B) {
				var nftCalls atomic.Int64
				var clockOffsetNs atomic.Int64
				base := time.Unix(1_700_000_000, 0)

				m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
					if script != "" && script[0] == 'a' {
						nftCalls.Add(1)
						time.Sleep(nftExecLatency)
					}
					return nil, nil
				})
				m.tracker.now = func() time.Time {
					return base.Add(time.Duration(clockOffsetNs.Load()))
				}
				ctx := context.Background()
				require.NoError(b, m.ApplyStatic(ctx, pol))

				if mode == "shared_cdn_ip" {
					require.NoError(b, m.AddResolvedDomain(ctx, "cdn-origin.example.com", sharedLongIP))
				}
				nftCalls.Store(0)

				latencies := make([]time.Duration, b.N)
				var nextIdx atomic.Int64
				start := make(chan struct{})
				var wg sync.WaitGroup
				workers := min(concurrency, max(b.N, 1))
				wg.Add(workers)
				for range workers {
					go func() {
						defer wg.Done()
						<-start
						for {
							idx := int(nextIdx.Add(1) - 1)
							if idx >= b.N {
								return
							}
							slot := idx % domainPool
							var ips []ResolvedIP
							if mode == "distinct_ips" {
								clockOffsetNs.Add(int64(time.Millisecond))
								ips = distinctIPs[slot]
							} else {
								if idx > 0 && idx%100_000 == 0 {
									clockOffsetNs.Add(int64(time.Second))
									_ = m.AddResolvedDomain(ctx, "cdn-origin.example.com", sharedLongIP)
								}
								ips = sharedShortIP
							}
							t0 := time.Now()
							if callErr := m.AddResolvedDomain(ctx, domains[slot], ips); callErr != nil {
								b.Errorf("AddResolvedDomain failed: %v", callErr)
								return
							}
							latencies[idx] = time.Since(t0)
						}
					}()
				}

				b.ResetTimer()
				wallStart := time.Now()
				close(start)
				wg.Wait()
				wallElapsed := time.Since(wallStart)
				b.StopTimer()

				if b.N > 0 {
					slices.Sort(latencies)
					p50 := latencies[(len(latencies)-1)*50/100]
					p99 := latencies[(len(latencies)-1)*99/100]
					calls := nftCalls.Load()
					b.ReportMetric(float64(b.N)/wallElapsed.Seconds(), "ops/s")
					b.ReportMetric(float64(calls), "nft_calls")
					b.ReportMetric(float64(calls)/float64(b.N), "nft/op")
					b.ReportMetric(float64(p50.Microseconds())/1000.0, "p50_ms")
					b.ReportMetric(float64(p99.Microseconds())/1000.0, "p99_ms")
				}
			})
		}
	}
}

func TestRecordCanceledPermits_ReclaimsExpiredSlotsAndDomains(t *testing.T) {
	m := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	now := m.tracker.now()
	old, fresh := now.Add(-time.Hour), now.Add(time.Minute)
	cancel := func(domain string, addr netip.Addr) {
		req := &grantReq{trackDomain: true, domain: domain, deadlines: map[netip.Addr]time.Time{addr: fresh}}
		m.recordCanceledPermitsLocked(req, map[netip.Addr]time.Time{addr: fresh}, now)
	}
	full := &resolvedDomain{addresses: map[netip.Addr]domainLease{}}
	for i := range maxDomainAddresses {
		full.addresses[netip.AddrFrom4([4]byte{10, 1, 0, byte(i + 1)})] = domainLease{dnsUntil: old}
	}
	m.domains["full.example.com"] = full
	for i := range maxResolvedDomains - 1 {
		m.domains[fmt.Sprintf("d%d.example.com", i)] = &resolvedDomain{addresses: map[netip.Addr]domainLease{
			netip.AddrFrom4([4]byte{10, 2, 0, byte(i + 1)}): {dnsUntil: fresh},
		}}
	}
	slotAddr, newAddr := netip.MustParseAddr("203.0.113.1"), netip.MustParseAddr("203.0.113.2")
	cancel("full.example.com", slotAddr)
	require.Contains(t, full.addresses, slotAddr, "expired slot must be reclaimed at 64 addresses")
	require.Len(t, full.addresses, maxDomainAddresses)
	full.addresses = map[netip.Addr]domainLease{slotAddr: {dnsUntil: old}}
	cancel("new.example.com", newAddr)
	require.Len(t, m.domains, maxResolvedDomains, "canceled grants must not grow m.domains")
	history, _ := m.snapshotResolvedDomainsLocked(now)
	require.Contains(t, history["new.example.com"], newAddr)
	require.NotContains(t, m.domains, "full.example.com")
}
