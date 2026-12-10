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
	"fmt"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/subject"
)

func TestFastSandboxServerGatewayDNSRedirectAppendsOnlyNewGateways(t *testing.T) {
	srv, _, _ := fastSandboxTestServer(t)
	var calls [][]netip.Addr
	srv.dnsRedirectApply = func(_ context.Context, gateways []netip.Addr, _ int) error {
		calls = append(calls, append([]netip.Addr(nil), gateways...))
		return nil
	}

	// A baseline gateway is already committed to the kernel. Each new unique
	// gateway must be appended on its own, not replayed with the whole set.
	base := netip.MustParseAddr("10.255.0.1")
	srv.gwMu.Lock()
	srv.gatewayDNSRefs[subject.FromSandboxUID("baseline")] = base
	srv.appliedGateways = map[netip.Addr]struct{}{base: {}}
	srv.gwMu.Unlock()

	const n = 64
	for i := 0; i < n; i++ {
		subj := subject.FromSandboxUID(fmt.Sprintf("dns-add-%d", i))
		gw := netip.MustParseAddr(fmt.Sprintf("10.%d.0.1", i+1))
		require.NoError(t, srv.installGatewayDNSRedirect(context.Background(), subj, gw))
	}
	require.Len(t, calls, n)
	for i, got := range calls {
		require.Len(t, got, 1, "install %d replayed %d gateways instead of only the new one", i, len(got))
	}
}
