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

//go:build linux

package nftables

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReadTCPConnections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tcp")
	contents := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:1234 01010101:01BB 01 00000000:00000000 00:00000000 00000000  1000 0 1\n" +
		"   1: 0100007F:1235 02020202:01BB 06 00000000:00000000 00:00000000 00000000  1000 0 2\n"
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))

	connections, err := readTCPConnections(context.Background(), path, false)
	require.NoError(t, err)
	require.Equal(t, []tcpConnection{{remote: mustAddr("1.1.1.1"), state: "ESTABLISHED"}}, connections)
}

func TestDecodeProcAddressIPv6(t *testing.T) {
	addr, port, err := decodeProcAddrPort("B80D0120000000000000000001000000:01BB", true)
	require.NoError(t, err)
	require.Equal(t, "2001:db8::1", addr.String())
	require.Equal(t, uint16(443), port)
}

func TestReadPreInboundTCPFiles(t *testing.T) {
	dir := t.TempDir()
	tcpPath := filepath.Join(dir, "tcp")
	tcp6Path := filepath.Join(dir, "tcp6")

	enc4 := func(ip string, port uint16) string {
		b := netip.MustParseAddr(ip).As4()
		return hexAddrPort([]byte{b[3], b[2], b[1], b[0]}, port)
	}
	enc6 := func(ip string, port uint16) string {
		b := netip.MustParseAddr(ip).As16()
		for i := 0; i < 16; i += 4 {
			b[i], b[i+3] = b[i+3], b[i]
			b[i+1], b[i+2] = b[i+2], b[i+1]
		}
		return hexAddrPort(b[:], port)
	}
	row := func(idx int, local, remote, state string) string {
		return "   " + string(rune('0'+idx%10)) + ": " + local + " " + remote + " " + state + " 00000000:00000000 00:00000000 00000000 1000 0 1\n"
	}

	const header = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	tcpContent := header +
		// Wildcard IPv4 listener on 44772 and exact listener on 10.0.0.2:9000, loopback-only on 8080.
		row(0, enc4("0.0.0.0", 44772), enc4("0.0.0.0", 0), "0A") +
		row(1, enc4("10.0.0.2", 9000), enc4("0.0.0.0", 0), "0A") +
		row(2, enc4("127.0.0.1", 8080), enc4("0.0.0.0", 0), "0A") +
		// Pre-existing inbound sockets across all accepted states.
		row(3, enc4("10.0.0.2", 44772), enc4("10.0.0.1", 54321), "01") + // ESTABLISHED
		row(4, enc4("10.0.0.2", 44772), enc4("10.0.0.1", 54321), "01") + // duplicate
		row(5, enc4("10.0.0.2", 44772), enc4("10.0.0.1", 54322), "03") + // SYN_RECV
		row(6, enc4("10.0.0.2", 44772), enc4("10.0.0.1", 54323), "04") + // FIN_WAIT1
		row(7, enc4("10.0.0.2", 44772), enc4("10.0.0.1", 54324), "05") + // FIN_WAIT2
		row(8, enc4("10.0.0.2", 44772), enc4("10.0.0.1", 54325), "08") + // CLOSE_WAIT
		row(9, enc4("10.0.0.2", 44772), enc4("10.0.0.1", 54326), "09") + // LAST_ACK
		row(0, enc4("10.0.0.2", 44772), enc4("10.0.0.1", 54327), "0B") + // CLOSING
		row(1, enc4("10.0.0.2", 9000), enc4("10.0.0.4", 51000), "01") + // exact IP listener match
		// Excluded sockets.
		row(2, enc4("10.0.0.3", 9000), enc4("10.0.0.4", 51001), "01") + // wrong local IP for exact listener
		row(3, enc4("10.0.0.2", 8080), enc4("198.51.100.1", 51002), "01") + // loopback-only listener must not match
		row(4, enc4("10.0.0.2", 44772), enc4("10.0.0.1", 54328), "02") + // SYN_SENT
		row(5, enc4("10.0.0.2", 44772), enc4("10.0.0.1", 54329), "06") + // TIME_WAIT
		row(6, enc4("10.0.0.2", 44772), enc4("10.0.0.1", 54330), "07") + // CLOSE
		row(7, enc4("10.0.0.2", 44772), enc4("127.0.0.1", 54331), "01") + // loopback remote
		row(8, enc4("127.0.0.1", 44772), enc4("10.0.0.1", 54332), "01") + // loopback local
		row(9, enc4("10.0.0.2", 44772), enc4("0.0.0.0", 54333), "01") + // unspecified remote
		row(0, enc4("10.0.0.2", 44772), enc4("10.0.0.1", 0), "01") + // zero remote port
		row(1, enc4("10.0.0.2", 55555), enc4("93.184.216.34", 443), "01") // outbound ephemeral port

	tcp6Content := header +
		row(0, enc6("::", 44773), enc6("::", 0), "0A") +
		// Dual-stack IPv4-mapped socket accepted on [::]:44773 -> unmapped to IPv4.
		row(1, enc6("::ffff:10.0.0.2", 44773), enc6("::ffff:10.0.0.5", 54400), "01") +
		// Native IPv6 socket accepted on [::]:44773.
		row(2, enc6("2001:db8::2", 44773), enc6("2001:db8::1", 54401), "01") +
		// Loopback IPv6 remote must be excluded.
		row(3, enc6("2001:db8::2", 44773), enc6("::1", 54402), "01") +
		// Outbound IPv6 socket must be excluded.
		row(4, enc6("2001:db8::2", 55556), enc6("2001:db8::9", 443), "01")

	require.NoError(t, os.WriteFile(tcpPath, []byte(tcpContent), 0o600))
	require.NoError(t, os.WriteFile(tcp6Path, []byte(tcp6Content), 0o600))

	got, err := readPreInboundTCPFiles(context.Background(), []procTCPFile{
		{path: tcpPath},
		{path: tcp6Path, ipv6: true},
	})
	require.NoError(t, err)
	want := []preInboundTuple{
		{remote: mustAddr("10.0.0.1"), localPort: 44772, remotePort: 54321},
		{remote: mustAddr("10.0.0.1"), localPort: 44772, remotePort: 54322},
		{remote: mustAddr("10.0.0.1"), localPort: 44772, remotePort: 54323},
		{remote: mustAddr("10.0.0.1"), localPort: 44772, remotePort: 54324},
		{remote: mustAddr("10.0.0.1"), localPort: 44772, remotePort: 54325},
		{remote: mustAddr("10.0.0.1"), localPort: 44772, remotePort: 54326},
		{remote: mustAddr("10.0.0.1"), localPort: 44772, remotePort: 54327},
		{remote: mustAddr("10.0.0.4"), localPort: 9000, remotePort: 51000},
		{remote: mustAddr("10.0.0.5"), localPort: 44773, remotePort: 54400},
		{remote: mustAddr("2001:db8::1"), localPort: 44773, remotePort: 54401},
	}
	require.Equal(t, want, got)

	// Missing /proc/net/tcp6 is tolerated.
	gotNoV6, err := readPreInboundTCPFiles(context.Background(), []procTCPFile{
		{path: tcpPath},
		{path: filepath.Join(dir, "missing-tcp6"), ipv6: true},
	})
	require.NoError(t, err)
	require.Len(t, gotNoV6, 8)
}

func hexAddrPort(ip []byte, port uint16) string {
	const digits = "0123456789ABCDEF"
	buf := make([]byte, len(ip)*2+1+4)
	for i, b := range ip {
		buf[i*2] = digits[b>>4]
		buf[i*2+1] = digits[b&0x0f]
	}
	off := len(ip) * 2
	buf[off] = ':'
	buf[off+1] = digits[(port>>12)&0x0f]
	buf[off+2] = digits[(port>>8)&0x0f]
	buf[off+3] = digits[(port>>4)&0x0f]
	buf[off+4] = digits[port&0x0f]
	return string(buf)
}

func mustAddr(value string) netip.Addr {
	return netip.MustParseAddr(value)
}

func TestDynamicElementRenewal(t *testing.T) {
	switch os.Getenv("OPENSANDBOX_NFT_TEST") {
	case "1":
		command := exec.Command("unshare", "--net", os.Args[0], "-test.run=^TestDynamicElementRenewal$", "-test.v")
		command.Env = append(os.Environ(), "OPENSANDBOX_NFT_TEST=netns")
		output, err := command.CombinedOutput()
		require.NoError(t, err, "%s", output)
		t.Logf("%s", output)
		return
	case "netns":
	default:
		t.Skip("set OPENSANDBOX_NFT_TEST=1 to run with nft and permission to create a network namespace")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	apply := func(script string) {
		output, err := defaultRunner(ctx, script)
		require.NoError(t, err, "%s", output)
	}
	apply("add table inet renewal_test\n" +
		"add set inet renewal_test dyn_allow_v4 { type ipv4_addr; timeout 360s; }\n" +
		"add set inet renewal_test dyn_allow_v6 { type ipv6_addr; timeout 360s; }\n")
	addresses := []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")}
	for _, address := range addresses {
		apply(buildResolvedIPElementsScript("renewal_test", []ResolvedIP{{Addr: address, TTL: 2 * time.Second}}))
	}
	for _, address := range addresses {
		apply(buildResolvedIPElementsScript("renewal_test", []ResolvedIP{{Addr: address, TTL: 20 * time.Second}}))
	}
	expired := netip.MustParseAddr("192.0.2.2")
	apply(buildResolvedIPElementsScript("renewal_test", []ResolvedIP{{Addr: expired, TTL: time.Second}}))
	time.Sleep(2500 * time.Millisecond)
	apply(buildResolvedIPElementsScript("renewal_test", []ResolvedIP{{Addr: expired, TTL: 20 * time.Second}}))
	_, err := defaultRunner(ctx, buildResolvedIPElementsScript("renewal_test", []ResolvedIP{{Addr: addresses[0], TTL: time.Second}})+
		"add element inet renewal_test missing_set { 192.0.2.3 }\n")
	require.Error(t, err)

	snapshot, err := exec.CommandContext(ctx, "nft", "-j", "list", "table", "inet", "renewal_test").CombinedOutput()
	require.NoError(t, err, "%s", snapshot)
	var ruleset struct {
		Nftables []struct {
			Set *struct {
				Elements []struct {
					Element struct {
						Address string `json:"val"`
						Expires int    `json:"expires"`
					} `json:"elem"`
				} `json:"elem"`
			} `json:"set"`
		} `json:"nftables"`
	}
	require.NoError(t, json.Unmarshal(snapshot, &ruleset))
	expires := make(map[string]int)
	for _, entry := range ruleset.Nftables {
		if entry.Set != nil {
			for _, element := range entry.Set.Elements {
				expires[element.Element.Address] = element.Element.Expires
			}
		}
	}
	for _, address := range append(addresses, expired) {
		require.Greater(t, expires[address.String()], 10, "renewal must extend kernel expiry for %s: %s", address, snapshot)
	}
}
