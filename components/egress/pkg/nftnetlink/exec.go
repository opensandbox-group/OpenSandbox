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

package nftnetlink

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"time"

	"github.com/mdlayher/netlink"
)

var errUnsupportedPlatform = errors.New("nftnetlink: direct netlink is only supported on Linux")

func nfgenHeader(family uint8, resID uint16) []byte {
	b := make([]byte, 4)
	b[0] = family
	b[1] = 0 // NFNETLINK_V0
	binary.BigEndian.PutUint16(b[2:4], resID)
	return b
}

func wrapBatch(inner []netlink.Message) []netlink.Message {
	msgs := make([]netlink.Message, 0, len(inner)+2)
	msgs = append(msgs, netlink.Message{
		Header: netlink.Header{
			Type:  netlink.HeaderType(nfnlMsgBatchBegin),
			Flags: netlink.Request,
		},
		Data: nfgenHeader(0, nfnlSubsysNftables),
	})
	msgs = append(msgs, inner...)
	// ACK only on the last inner message: errors always emit NLMSG_ERROR without
	// NLM_F_ACK and abort suppresses success ACKs, so one Receive() never hangs.
	if len(inner) > 0 {
		msgs[len(inner)].Header.Flags |= netlink.Acknowledge
	}
	msgs = append(msgs, netlink.Message{
		Header: netlink.Header{
			Type:  netlink.HeaderType(nfnlMsgBatchEnd),
			Flags: netlink.Request,
		},
		Data: nfgenHeader(0, nfnlSubsysNftables),
	})
	return msgs
}

func executeBatchOnConn(ctx context.Context, conn *netlink.Conn, inner []netlink.Message, tables []string) error {
	if len(inner) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopCancel()

	batch := wrapBatch(inner)
	if _, err := conn.SendMessages(batch); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return formatNetlinkErr("send batch", err, tables)
	}
	if _, err := conn.Receive(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return formatNetlinkErr("commit batch", err, tables)
	}
	return nil
}

func formatNetlinkErr(op string, err error, tables []string) error {
	if errors.Is(err, syscall.ENOENT) {
		// Match CLI missing-table wording for callers' self-heal checks.
		if len(tables) > 0 {
			return fmt.Errorf("nft netlink %s (tables %s): No such file or directory: %w", op, strings.Join(tables, ", "), err)
		}
		return fmt.Errorf("nft netlink %s: No such file or directory: %w", op, err)
	}
	return fmt.Errorf("nft netlink %s: %w", op, err)
}
