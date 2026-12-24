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
	"bufio"
	"cmp"
	"context"
	"encoding/hex"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
)

type tcpConnection struct {
	remote netip.Addr
	state  string
}

type preInboundTuple struct {
	remote     netip.Addr
	localPort  uint16
	remotePort uint16
}

type procTCPFile struct {
	path string
	ipv6 bool
}

var defaultProcTCPFiles = []procTCPFile{
	{path: "/proc/net/tcp"},
	{path: "/proc/net/tcp6", ipv6: true},
}

var tcpStates = map[string]string{
	"01": "ESTABLISHED",
	"02": "SYN_SENT",
	"03": "SYN_RECV",
	"04": "FIN_WAIT1",
	"05": "FIN_WAIT2",
	"08": "CLOSE_WAIT",
	"09": "LAST_ACK",
	"0B": "CLOSING",
}

func listTCPConnections(ctx context.Context) ([]tcpConnection, error) {
	var connections []tcpConnection
	for _, file := range []struct {
		path string
		ipv6 bool
	}{
		{path: "/proc/net/tcp"},
		{path: "/proc/net/tcp6", ipv6: true},
	} {
		parsed, err := readTCPConnections(ctx, file.path, file.ipv6)
		if err != nil {
			if file.ipv6 && os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		connections = append(connections, parsed...)
	}
	return connections, nil
}

func readTCPConnections(ctx context.Context, path string, ipv6 bool) ([]tcpConnection, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var connections []tcpConnection
	scanner := bufio.NewScanner(file)
	if scanner.Scan() { // header
	}
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 {
			continue
		}
		state, ok := tcpStates[strings.ToUpper(fields[3])]
		if !ok {
			continue
		}
		remote, err := decodeProcAddress(fields[2], ipv6)
		if err != nil || remote.IsUnspecified() {
			continue
		}
		connections = append(connections, tcpConnection{remote: remote, state: state})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return connections, nil
}

func listPreInboundTCP(ctx context.Context) ([]preInboundTuple, error) {
	return readPreInboundTCPFiles(ctx, defaultProcTCPFiles)
}

func readPreInboundTCPFiles(ctx context.Context, files []procTCPFile) ([]preInboundTuple, error) {
	type sockRow struct{ local, remote netip.AddrPort }
	var rows []sockRow
	listenAny := map[uint16]bool{}
	listenExact := map[netip.AddrPort]bool{}

	// Scan both tables before filtering so dual-stack IPv4-mapped sockets in
	// /proc/net/tcp6 match listeners in either table.
	for _, f := range files {
		file, err := os.Open(f.path)
		if err != nil {
			if f.ipv6 && os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		err = scanPreInboundFile(ctx, file, f.ipv6, func(local, remote netip.AddrPort, state string) {
			if state == "0A" {
				if local.Port() == 0 || local.Addr().IsLoopback() {
					return
				}
				if local.Addr().IsUnspecified() {
					listenAny[local.Port()] = true
				} else {
					listenExact[local] = true
				}
				return
			}
			if local.Port() == 0 || remote.Port() == 0 || local.Addr().IsUnspecified() || local.Addr().IsLoopback() || remote.Addr().IsUnspecified() || remote.Addr().IsLoopback() {
				return
			}
			rows = append(rows, sockRow{local, remote})
		})
		if err != nil {
			return nil, err
		}
	}

	var out []preInboundTuple
	for _, r := range rows {
		if listenAny[r.local.Port()] || listenExact[r.local] {
			out = append(out, preInboundTuple{remote: r.remote.Addr(), localPort: r.local.Port(), remotePort: r.remote.Port()})
		}
	}
	slices.SortFunc(out, func(a, b preInboundTuple) int {
		return cmp.Or(a.remote.Compare(b.remote), cmp.Compare(a.localPort, b.localPort), cmp.Compare(a.remotePort, b.remotePort))
	})
	return slices.Compact(out), nil
}

func scanPreInboundFile(ctx context.Context, file *os.File, ipv6 bool, visit func(local, remote netip.AddrPort, state string)) error {
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Scan() // header
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 {
			continue
		}
		state := strings.ToUpper(fields[3])
		if state != "0A" {
			if _, ok := tcpStates[state]; !ok || state == "02" {
				continue
			}
		}
		localAddr, localPort, err := decodeProcAddrPort(fields[1], ipv6)
		if err != nil {
			continue
		}
		remoteAddr, remotePort, err := decodeProcAddrPort(fields[2], ipv6)
		if err != nil {
			continue
		}
		visit(netip.AddrPortFrom(localAddr, localPort), netip.AddrPortFrom(remoteAddr, remotePort), state)
	}
	return scanner.Err()
}

func decodeProcAddress(value string, ipv6 bool) (netip.Addr, error) {
	addr, _, err := decodeProcAddrPort(value, ipv6)
	return addr, err
}

func decodeProcAddrPort(value string, ipv6 bool) (netip.Addr, uint16, error) {
	hexIP, hexPort, ok := strings.Cut(value, ":")
	if !ok {
		return netip.Addr{}, 0, fmt.Errorf("invalid proc address %q", value)
	}
	bytes, err := hex.DecodeString(hexIP)
	if err != nil {
		return netip.Addr{}, 0, err
	}
	if ipv6 {
		if len(bytes) != 16 {
			return netip.Addr{}, 0, fmt.Errorf("invalid IPv6 address %q", hexIP)
		}
		for i := 0; i < len(bytes); i += 4 {
			reverseBytes(bytes[i : i+4])
		}
	} else {
		if len(bytes) != 4 {
			return netip.Addr{}, 0, fmt.Errorf("invalid IPv4 address %q", hexIP)
		}
		reverseBytes(bytes)
	}
	addr, ok := netip.AddrFromSlice(bytes)
	if !ok {
		return netip.Addr{}, 0, fmt.Errorf("invalid IP address %q", hexIP)
	}
	port, err := strconv.ParseUint(hexPort, 16, 16)
	if err != nil {
		return netip.Addr{}, 0, fmt.Errorf("invalid proc port %q: %w", hexPort, err)
	}
	return addr.Unmap(), uint16(port), nil
}

func reverseBytes(bytes []byte) {
	for i, j := 0, len(bytes)-1; i < j; i, j = i+1, j-1 {
		bytes[i], bytes[j] = bytes[j], bytes[i]
	}
}
