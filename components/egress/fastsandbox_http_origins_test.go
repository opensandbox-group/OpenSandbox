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
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
)

func TestFastSandboxHTTPOriginsFollowInstalledSubject(t *testing.T) {
	s, reg, _ := fastSandboxTestServer(t)
	subj := subject.FromSandboxUID(testUID)
	ip := netip.MustParseAddr(testIP)
	s.startSubjectDrainWithTLSAdmission(true)
	t.Cleanup(func() { s.subjectDrain.cancel(); <-s.subjectDrain.done })
	h := readinessReceiver(t, s)
	require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
	waitReadiness(t, s, testUID, testFenceR, testFenceA)
	scope := func() *dnsproxy.HTTPOrigins { return s.httpOriginsForDNS(subj, ip, reg.EffectivePolicy(subj)) }
	require.Nil(t, scope(), "empty Vault needs no DNS evidence")
	httpVault := func(body string) string { return strings.Replace(body, `"hosts":`, `"schemes":["http"],"hosts":`, 1) }
	require.Equal(t, 201, doVault(t, s, http.MethodPost, testUID, httpVault(vaultCredential()), "").Code)
	checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
	first := scope()
	require.NotNil(t, first)
	require.Nil(t, s.httpOriginsForDNS(subj, netip.MustParseAddr("192.0.2.97"), reg.EffectivePolicy(subj)))
	s.policyCommitMu.Lock()
	duringMutation := scope()
	s.policyCommitMu.Unlock()
	require.NotNil(t, duringMutation)
	require.NotSame(t, first, duringMutation)
	s.policyCommitMu.RLock()
	concurrentRead := scope()
	s.policyCommitMu.RUnlock()
	require.Same(t, first, concurrentRead)
	// Kernel/registry overlay publication advances separately from the user
	// policy epoch. A DNS selector carrying the previous policy stays stale.
	previousPolicy := reg.EffectivePolicy(subj)
	require.NoError(t, s.applyAlwaysOverlay(nil, nil))
	require.Nil(t, s.httpOriginsForDNS(subj, ip, previousPolicy))
	overlay := scope()
	require.NotNil(t, overlay)
	require.NotSame(t, first, overlay)
	require.Equal(t, 200, doVault(t, s, http.MethodPut, testUID, httpVault(vaultPut("1")), "").Code)
	updated := scope()
	require.NotNil(t, updated)
	require.NotSame(t, overlay, updated)

	// Replay of the child starts a new authority even for the same fence,
	// Vault revision and source address.
	s.mu.Lock()
	client := s.subjectDrain.current.client
	s.mu.Unlock()
	s.detachSubjectClient(client)
	require.Nil(t, scope())
	h = readinessReceiver(t, s)
	checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
	var replacement *dnsproxy.HTTPOrigins
	require.Eventually(t, func() bool { replacement = scope(); return replacement != nil }, 2*time.Second, 5*time.Millisecond)
	require.NotSame(t, updated, replacement)
	require.Equal(t, 200, doAction(t, s, removeBody(t, testUID, testFenceR, testFenceA)).Code)
	require.Nil(t, scope())
	// A reused subject, source address and fence still have a new
	// registration. A restored HTTP binding starts with a fresh scope.
	require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
	waitReadiness(t, s, testUID, testFenceR, testFenceA)
	require.Nil(t, scope())
	require.Equal(t, 201, doVault(t, s, http.MethodPost, testUID, httpVault(vaultCredential()), "").Code)
	restored := scope()
	require.NotNil(t, restored)
	require.NotSame(t, replacement, restored)
}
