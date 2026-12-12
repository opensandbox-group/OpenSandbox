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
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/nftnetlink"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/alibaba/opensandbox/egress/pkg/telemetry"
	"github.com/stretchr/testify/require"
)

func TestApplierApplyPolicyMicroBatching(t *testing.T) {
	const followers = 8
	var (
		mu             sync.Mutex
		policyScripts  []string
		firstInFlight  = make(chan struct{})
		releaseFirst   = make(chan struct{})
		firstTriggered bool
	)

	a := NewApplier(func(_ context.Context, script string) ([]byte, error) {
		if strings.Contains(script, "flush chain") {
			mu.Lock()
			policyScripts = append(policyScripts, script)
			isFirst := !firstTriggered
			if isFirst {
				firstTriggered = true
			}
			mu.Unlock()
			if isFirst {
				close(firstInFlight)
				<-releaseFirst
			}
		}
		return nil, nil
	}, Options{MitmRedirectPort: 18081})

	ctx := context.Background()
	subjs := make([]subject.Subject, followers+1)
	for i := range subjs {
		subjs[i] = subject.FromSandboxUID(fmt.Sprintf("batch-%d", i))
		require.NoError(t, a.ApplyDenyFirst(ctx, subjs[i], testSlot(fmt.Sprintf("batch-%d", i), fmt.Sprintf("172.30.1.%d", i+2))))
	}

	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"10.99.0.0/24"},{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)

	var wg sync.WaitGroup
	errs := make([]error, len(subjs))

	// Launch leader and wait until it is inside a.run holding a.mu.
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs[0] = a.ApplyPolicy(ctx, subjs[0], pol)
	}()
	select {
	case <-firstInFlight:
	case <-time.After(5 * time.Second):
		t.Fatal("first ApplyPolicy did not reach runner")
	}

	// Queue all followers while the leader commit is in flight.
	for i := 1; i < len(subjs); i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = a.ApplyPolicy(ctx, subjs[idx], pol)
		}(i)
	}
	require.Eventually(t, func() bool {
		a.policyBatchMu.Lock()
		defer a.policyBatchMu.Unlock()
		return len(a.policyBatchQueue) == followers
	}, 5*time.Second, time.Millisecond)

	close(releaseFirst)
	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, "subject %d ApplyPolicy failed", i)
	}

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, policyScripts, 2, "expected 1 leader commit + 1 coalesced batch for all %d followers", followers)

	// The coalesced multi-subject script must stay within the direct-netlink budget.
	batch, ok, compileErr := nftnetlink.CompileScript(policyScripts[1])
	require.NoError(t, compileErr)
	require.True(t, ok, "coalesced multi-subject batch must compile to direct netlink")
	require.NotEmpty(t, batch.Messages)

	wantRules := int64(len(subjs)) * telemetry.NftRuleCountFromPolicy(pol)
	a.mu.Lock()
	require.Equal(t, wantRules, a.ruleCount)
	a.mu.Unlock()
}

func TestApplierApplyPolicyMicroBatchRespectsWireByteBudget(t *testing.T) {
	const followers = 6
	var (
		mu             sync.Mutex
		policyScripts  []string
		firstInFlight  = make(chan struct{})
		releaseFirst   = make(chan struct{})
		firstTriggered bool
	)
	a := NewApplier(func(_ context.Context, script string) ([]byte, error) {
		if strings.Contains(script, "flush chain") {
			mu.Lock()
			policyScripts = append(policyScripts, script)
			isFirst := !firstTriggered
			if isFirst {
				firstTriggered = true
			}
			mu.Unlock()
			if isFirst {
				close(firstInFlight)
				<-releaseFirst
			}
		}
		return nil, nil
	}, Options{MitmRedirectPort: 18081})

	ctx := context.Background()
	subjs := make([]subject.Subject, followers+1)
	for i := range subjs {
		subjs[i] = subject.FromSandboxUID(fmt.Sprintf("budget-%d", i))
		require.NoError(t, a.ApplyDenyFirst(ctx, subjs[i], testSlot(fmt.Sprintf("budget-%d", i), fmt.Sprintf("172.30.2.%d", i+2))))
	}
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"10.99.0.0/24"}]}`)
	require.NoError(t, err)

	var frag strings.Builder
	require.NoError(t, writeSubjectPolicySwapFragment(&frag, subjs[1], pol, 18081))
	oneBytes, ok := nftnetlink.EstimateInnerWireBytes(frag.String())
	require.True(t, ok)
	// Allow at most 2 subjects per batch by wire-byte budget.
	a.maxPolicyBytes = nftnetlink.BatchEnvelopeWireBytes + oneBytes*2 + 64

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		require.NoError(t, a.ApplyPolicy(ctx, subjs[0], pol))
	}()
	<-firstInFlight

	for i := 1; i < len(subjs); i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			require.NoError(t, a.ApplyPolicy(ctx, subjs[idx], pol))
		}(i)
	}
	require.Eventually(t, func() bool {
		a.policyBatchMu.Lock()
		defer a.policyBatchMu.Unlock()
		return len(a.policyBatchQueue) == followers
	}, 5*time.Second, time.Millisecond)

	close(releaseFirst)
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	// 1 leader + 3 batches of 2 followers = 4 policy commits.
	require.Len(t, policyScripts, 4)
	for i, s := range policyScripts {
		_, compiled, err := nftnetlink.CompileScript(s)
		require.NoError(t, err)
		require.True(t, compiled, "script %d must stay within netlink budget", i)
	}
}

func TestApplierApplyPolicyMicroBatchFallbackOnError(t *testing.T) {
	var (
		mu             sync.Mutex
		firstInFlight  = make(chan struct{})
		releaseFirst   = make(chan struct{})
		firstTriggered bool
		badChain       = subjectChain(subject.FromSandboxUID("bad-subj"))
		boom           = errors.New("simulated kernel ENOENT")
	)

	a := NewApplier(func(_ context.Context, script string) ([]byte, error) {
		if strings.Contains(script, "flush chain") {
			mu.Lock()
			isFirst := !firstTriggered
			if isFirst {
				firstTriggered = true
			}
			mu.Unlock()
			if isFirst {
				close(firstInFlight)
				<-releaseFirst
				return nil, nil
			}
			if strings.Contains(script, badChain) {
				return nil, boom
			}
		}
		return nil, nil
	}, Options{MitmRedirectPort: 18081})

	ctx := context.Background()
	leader := subject.FromSandboxUID("leader")
	good1 := subject.FromSandboxUID("good-1")
	bad := subject.FromSandboxUID("bad-subj")
	good2 := subject.FromSandboxUID("good-2")
	for i, s := range []subject.Subject{leader, good1, bad, good2} {
		require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot(string(s), fmt.Sprintf("172.30.3.%d", i+2))))
	}

	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"10.88.0.0/24"}]}`)
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		require.NoError(t, a.ApplyPolicy(ctx, leader, pol))
	}()
	<-firstInFlight

	results := make([]error, 3)
	batchSubjs := []subject.Subject{good1, bad, good2}
	for i, s := range batchSubjs {
		wg.Add(1)
		go func(idx int, subj subject.Subject) {
			defer wg.Done()
			results[idx] = a.ApplyPolicy(ctx, subj, pol)
		}(i, s)
	}
	require.Eventually(t, func() bool {
		a.policyBatchMu.Lock()
		defer a.policyBatchMu.Unlock()
		return len(a.policyBatchQueue) == 3
	}, 5*time.Second, time.Millisecond)

	close(releaseFirst)
	wg.Wait()

	require.NoError(t, results[0], "good-1 must succeed via per-subject fallback")
	require.ErrorIs(t, results[1], boom, "bad-subj must receive its error")
	require.NoError(t, results[2], "good-2 must succeed via per-subject fallback")

	a.mu.Lock()
	require.NotNil(t, a.subjects[good1].pol)
	require.Nil(t, a.subjects[bad].pol, "failed subject must stay deny-first in memory")
	require.NotNil(t, a.subjects[good2].pol)
	require.Equal(t, 3*telemetry.NftRuleCountFromPolicy(pol), a.ruleCount)
	a.mu.Unlock()
}

func TestApplierApplyPolicyMicroBatchPreservesSameSubjectOrder(t *testing.T) {
	var (
		mu             sync.Mutex
		policyScripts  []string
		firstInFlight  = make(chan struct{})
		releaseFirst   = make(chan struct{})
		firstTriggered bool
	)
	a := NewApplier(func(_ context.Context, script string) ([]byte, error) {
		if strings.Contains(script, "flush chain") {
			mu.Lock()
			policyScripts = append(policyScripts, script)
			isFirst := !firstTriggered
			if isFirst {
				firstTriggered = true
			}
			mu.Unlock()
			if isFirst {
				close(firstInFlight)
				<-releaseFirst
			}
		}
		return nil, nil
	}, Options{MitmRedirectPort: 18081})

	ctx := context.Background()
	s0 := subject.FromSandboxUID("ord-0")
	s1 := subject.FromSandboxUID("ord-1")
	require.NoError(t, a.ApplyDenyFirst(ctx, s0, testSlot("ord-0", "172.30.4.2")))
	require.NoError(t, a.ApplyDenyFirst(ctx, s1, testSlot("ord-1", "172.30.4.3")))

	pol1, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"10.1.0.1"}]}`)
	require.NoError(t, err)
	pol2, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"10.2.0.2"}]}`)
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		require.NoError(t, a.ApplyPolicy(ctx, s0, pol1))
	}()
	<-firstInFlight

	// Queue two updates for the same subject s1 in deterministic order.
	done1 := make(chan error, 1)
	done2 := make(chan error, 1)
	go func() { done1 <- a.ApplyPolicy(ctx, s1, pol1) }()
	require.Eventually(t, func() bool {
		a.policyBatchMu.Lock()
		defer a.policyBatchMu.Unlock()
		return len(a.policyBatchQueue) == 1
	}, 5*time.Second, time.Millisecond)
	go func() { done2 <- a.ApplyPolicy(ctx, s1, pol2) }()
	require.Eventually(t, func() bool {
		a.policyBatchMu.Lock()
		defer a.policyBatchMu.Unlock()
		return len(a.policyBatchQueue) == 2
	}, 5*time.Second, time.Millisecond)

	close(releaseFirst)
	wg.Wait()
	require.NoError(t, <-done1)
	require.NoError(t, <-done2)

	mu.Lock()
	require.Len(t, policyScripts, 3, "same-subject updates must split into separate FIFO commits")
	mu.Unlock()

	a.mu.Lock()
	require.Equal(t, pol2, a.subjects[s1].pol, "second update for same subject must win last")
	a.mu.Unlock()
}
