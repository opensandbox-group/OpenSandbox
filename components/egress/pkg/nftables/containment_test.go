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
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestContainmentControlRepliesBeforeTeardown(t *testing.T) {
	ports := []uint16{19090, 18080, 18080}
	var rendered string
	manager := NewManagerWithRunnerAndOptions(func(_ context.Context, s string) ([]byte, error) { rendered = s; return nil, nil }, Options{ControlTraffic: true, ContainmentIngressPorts: ports})
	ports[0] = 12345
	allow, err := policy.ParsePolicy(`{"defaultAction":"allow"}`)
	require.NoError(t, err)
	require.NoError(t, manager.ApplyStatic(context.Background(), allow))
	_, err = manager.ApplyStaticComputingEstablishedDrops(context.Background(), allow, policy.DefaultDenyPolicy())
	require.NoError(t, err)
	for _, port := range []string{"18080", "19090"} {
		rule := "meta l4proto tcp ct direction reply ct original proto-dst " + port + " accept"
		require.Equal(t, 1, strings.Count(rendered, rule))
		require.Less(t, ruleIndex(t, rendered, chainName, rule), ruleIndex(t, rendered, chainName, "ct state established,related jump "+withdrawalChain))
	}
	require.NotContains(t, rendered, "proto-dst 12345")
	require.NotContains(t, rendered, "tcp sport")
	require.NoError(t, manager.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))
	require.Contains(t, rendered, "ct original proto-dst 19090 accept")
	for _, options := range []Options{{}, {ContainmentIngressPorts: []uint16{18080}}, {ControlTraffic: true}} {
		text, _, err := buildRuleset(policy.DefaultDenyPolicy(), options, EstablishedDrops{CatchAll: true})
		require.NoError(t, err)
		require.NotContains(t, text, "ct original proto-dst")
	}
	for _, ports := range [][]uint16{{0}, make([]uint16, 65)} {
		_, _, err := buildRuleset(policy.DefaultDenyPolicy(), Options{ControlTraffic: true, ContainmentIngressPorts: ports}, EstablishedDrops{})
		require.Error(t, err)
	}
}
