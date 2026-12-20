//go:build linux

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

package credentialvault

import (
	"net"

	"golang.org/x/sys/unix"
)

type activeSocketPeer struct {
	pid   int
	uid   uint32
	gid   uint32
	known bool
}

func readActiveSocketPeer(conn net.Conn) activeSocketPeer {
	socket, ok := conn.(*net.UnixConn)
	if !ok {
		return activeSocketPeer{}
	}
	raw, err := socket.SyscallConn()
	if err != nil {
		return activeSocketPeer{}
	}
	var peer activeSocketPeer
	if err := raw.Control(func(fd uintptr) {
		creds, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err == nil {
			peer = activeSocketPeer{
				pid:   int(creds.Pid),
				uid:   creds.Uid,
				gid:   creds.Gid,
				known: true,
			}
		}
	}); err != nil {
		return activeSocketPeer{}
	}
	return peer
}
