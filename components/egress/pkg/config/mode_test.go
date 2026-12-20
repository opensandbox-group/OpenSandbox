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

package config

import (
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/stretchr/testify/require"
)

func TestParseEgressProfile(t *testing.T) {
	for _, raw := range []string{"", "   ", "sidecar", " sidecar "} {
		got, err := ParseEgressProfile(raw)
		require.NoError(t, err)
		require.Equal(t, constants.ProfileSidecar, got)
	}
	got, err := ParseEgressProfile(" fast-sandbox ")
	require.NoError(t, err)
	require.Equal(t, constants.ProfileFastSandbox, got)

	for _, invalid := range []string{"fast_sandbox", "fastsandbox", "gateway", "unknown"} {
		_, err := ParseEgressProfile(invalid)
		require.Errorf(t, err, "profile %q must be rejected", invalid)
	}
}

func TestParseEgressMode(t *testing.T) {
	s, err := ParseEgressMode("")
	require.NoError(t, err)
	require.Equal(t, constants.PolicyDnsOnly, s)

	s, err = ParseEgressMode("dns")
	require.NoError(t, err)
	require.Equal(t, constants.PolicyDnsOnly, s)

	s, err = ParseEgressMode("dns+nft")
	require.NoError(t, err)
	require.Equal(t, constants.PolicyDnsNft, s)

	s, err = ParseEgressMode("nft+dns")
	require.NoError(t, err)
	require.Equal(t, constants.PolicyDnsNft, s)

	_, err = ParseEgressMode("nft")
	require.Error(t, err)

	_, err = ParseEgressMode("dns+unknown")
	require.Error(t, err)

	_, err = ParseEgressMode("dns+mitm")
	require.Error(t, err)
}

func TestModeUsesNft(t *testing.T) {
	require.False(t, ModeUsesNft(""))
	require.False(t, ModeUsesNft(constants.PolicyDnsOnly))
	require.True(t, ModeUsesNft(constants.PolicyDnsNft))
	require.True(t, ModeUsesNft("  DNS+nft  "))
}

func TestIsForwardMode(t *testing.T) {
	require.True(t, IsForwardMode("forward"))
	require.True(t, IsForwardMode("  FORWARD "))
	require.False(t, IsForwardMode(""))
	require.False(t, IsForwardMode(constants.PolicyDnsNft))
	require.False(t, IsForwardMode("dns+forward"))

	_, err := ParseEgressMode("forward")
	require.Error(t, err)
}

func TestContainsForwardToken(t *testing.T) {
	require.True(t, ContainsForwardToken("forward"))
	require.True(t, ContainsForwardToken("forward+nft"))
	require.True(t, ContainsForwardToken("dns+forward"))
	require.True(t, ContainsForwardToken("  DNS + FORWARD  "))
	require.True(t, ContainsForwardToken("forward+"))
	require.True(t, ContainsForwardToken("+forward"))
	require.False(t, ContainsForwardToken(""))
	require.False(t, ContainsForwardToken(constants.PolicyDnsOnly))
	require.False(t, ContainsForwardToken(constants.PolicyDnsNft))
	require.False(t, ContainsForwardToken("forwarded"))
}
