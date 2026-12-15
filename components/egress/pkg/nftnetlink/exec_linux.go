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

package nftnetlink

import (
	"context"
	"fmt"
	"time"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

// netlinkConnPool caches healthy NETLINK_NETFILTER sockets to avoid per-commit
// socket creation/teardown overhead on high-rate policy update bursts.
var netlinkConnPool = make(chan *netlink.Conn, 4)

func acquireNetlinkConn() (*netlink.Conn, error) {
	select {
	case conn := <-netlinkConnPool:
		return conn, nil
	default:
	}
	conn, err := netlink.Dial(unix.NETLINK_NETFILTER, nil)
	if err != nil {
		return nil, fmt.Errorf("nft netlink dial: %w", err)
	}
	return conn, nil
}

func releaseNetlinkConn(conn *netlink.Conn, healthy bool) {
	if !healthy || conn.SetDeadline(time.Time{}) != nil {
		_ = conn.Close()
		return
	}
	select {
	case netlinkConnPool <- conn:
	default:
		_ = conn.Close()
	}
}

func execBatch(ctx context.Context, inner []netlink.Message, tables []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := acquireNetlinkConn()
	if err != nil {
		return err
	}
	err = executeBatchOnConn(ctx, conn, inner, tables)
	releaseNetlinkConn(conn, err == nil && ctx.Err() == nil)
	return err
}
