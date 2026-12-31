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

package shared

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
)

func writeResolv(t *testing.T, content string) string {
	t.Helper()
	resolv := filepath.Join(t.TempDir(), "resolv.conf")
	require.NoError(t, os.WriteFile(resolv, []byte(content), 0644))
	return resolv
}

func TestNameserverResolvers_EmptyResolv(t *testing.T) {
	require.Empty(t, nameserverResolvers(writeResolv(t, "# empty\n")))
}

func TestNameserverResolvers_ValidNameservers(t *testing.T) {
	got := nameserverResolvers(writeResolv(t, "nameserver 192.168.65.7\nnameserver 2001:db8::1\n"))
	require.Equal(t, []netip.AddrPort{
		netip.MustParseAddrPort("192.168.65.7:53"),
		netip.MustParseAddrPort("[2001:db8::1]:53"),
	}, got)
}

func TestNameserverResolvers_FiltersInvalid(t *testing.T) {
	got := nameserverResolvers(writeResolv(t, "nameserver 0.0.0.0\nnameserver 192.168.1.1\nnameserver 127.0.0.11\n"))
	require.Equal(t, []netip.AddrPort{netip.MustParseAddrPort("192.168.1.1:53")}, got)
}

func TestNameserverResolvers_Cap(t *testing.T) {
	var lines []string
	for i := 1; i <= 11; i++ {
		lines = append(lines, fmt.Sprintf("nameserver 10.0.0.%d", i))
	}
	got := nameserverResolvers(writeResolv(t, strings.Join(lines, "\n")+"\n"))
	require.Len(t, got, 10)
	require.Equal(t, netip.MustParseAddrPort("10.0.0.1:53"), got[0], "expected first nameserver to be 10.0.0.1")
	require.Equal(t, netip.MustParseAddrPort("10.0.0.10:53"), got[9], "expected tenth nameserver to be 10.0.0.10")
}

func TestAllowResolvers_KeepsConfiguredUpstreamPort(t *testing.T) {
	t.Setenv(constants.EnvDNSUpstream, "192.0.2.53,192.0.2.54:5353")
	got := AllowResolvers()
	require.Contains(t, got, netip.MustParseAddrPort("192.0.2.53:53"))
	require.Contains(t, got, netip.MustParseAddrPort("192.0.2.54:5353"))
	require.NotContains(t, got, netip.MustParseAddrPort("192.0.2.54:53"))
}

func TestIsValidNameserverIP(t *testing.T) {
	tests := []struct {
		ip   string
		want bool
	}{
		{"0.0.0.0", false},
		{"::", false},
		{"127.0.0.1", false},
		{"127.0.0.11", false},
		{"::1", false},
		{"192.168.65.7", true},
		{"10.0.0.1", true},
		{"8.8.8.8", true},
	}
	for _, tt := range tests {
		ip := netip.MustParseAddr(tt.ip)
		got := isValidNameserverIP(ip)
		if got != tt.want {
			t.Errorf("isValidNameserverIP(%s) = %v, want %v", tt.ip, got, tt.want)
		}
	}
}
