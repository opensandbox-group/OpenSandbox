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

//go:build !linux

package nftables

import (
	"context"
	"net/netip"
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

func listTCPConnections(context.Context) ([]tcpConnection, error) {
	return nil, nil
}

func listPreInboundTCP(context.Context) ([]preInboundTuple, error) {
	return nil, nil
}
