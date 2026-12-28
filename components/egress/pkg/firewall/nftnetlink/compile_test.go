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
	"fmt"
	"net/netip"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/mdlayher/netlink"
	"github.com/mdlayher/netlink/nltest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func decodeAttrs(t *testing.T, data []byte) map[uint16][]byte {
	t.Helper()
	ad, err := netlink.NewAttributeDecoder(data)
	require.NoError(t, err)
	out := make(map[uint16][]byte)
	for ad.Next() {
		out[ad.Type()] = append([]byte(nil), ad.Bytes()...)
	}
	require.NoError(t, ad.Err())
	return out
}

func decodeListElems(t *testing.T, data []byte) [][]byte {
	t.Helper()
	ad, err := netlink.NewAttributeDecoder(data)
	require.NoError(t, err)
	var out [][]byte
	for ad.Next() {
		assert.Equal(t, uint16(nftaListElem), ad.Type(), "list element must use NFTA_LIST_ELEM")
		out = append(out, append([]byte(nil), ad.Bytes()...))
	}
	require.NoError(t, ad.Err())
	return out
}

func TestCompileDenyFirstWithBatchedMitmWireEncoding(t *testing.T) {
	script := `
add set inet opensandbox-fast-sandbox subj_u1_allow_v4 { type ipv4_addr; flags interval; }
add set inet opensandbox-fast-sandbox subj_u1_allow_v6 { type ipv6_addr; flags interval; }
add set inet opensandbox-fast-sandbox subj_u1_deny_v4 { type ipv4_addr; flags interval; }
add set inet opensandbox-fast-sandbox subj_u1_deny_v6 { type ipv6_addr; flags interval; }
add set inet opensandbox-fast-sandbox subj_u1_dyn_v4 { type ipv4_addr; timeout 360s; }
add set inet opensandbox-fast-sandbox subj_u1_dyn_v6 { type ipv6_addr; timeout 360s; }
add chain inet opensandbox-fast-sandbox subj_u1
add chain inet opensandbox-fast-sandbox mark_u1
add chain inet opensandbox-fast-sandbox subj_u1_in
add element inet opensandbox-fast-sandbox dispatch_v4 { 172.30.0.5 : jump subj_u1 }
add element inet opensandbox-fast-sandbox marking_v4 { 172.30.0.5 : jump mark_u1 }
add element inet opensandbox-fast-sandbox mitm_input_v4 { 172.30.0.5 : jump subj_u1_in }
add element inet opensandbox-fast-sandbox mitm_gw_drop_v4 { 172.30.0.5 . 172.30.0.1 }
add rule inet opensandbox-fast-sandbox subj_u1 ip daddr @subj_u1_deny_v4 drop
add rule inet opensandbox-fast-sandbox subj_u1 ip6 daddr @subj_u1_deny_v6 drop
add rule inet opensandbox-fast-sandbox subj_u1 drop
add rule inet opensandbox-fast-sandbox subj_u1_in ct original ip daddr @subj_u1_deny_v4 drop
add rule inet opensandbox-fast-sandbox subj_u1_in ct original ip6 daddr @subj_u1_deny_v6 drop
add rule inet opensandbox-fast-sandbox subj_u1_in ct original ip daddr @subj_u1_dyn_v4 accept
add rule inet opensandbox-fast-sandbox subj_u1_in ct original ip6 daddr @subj_u1_dyn_v6 accept
add rule inet opensandbox-fast-sandbox subj_u1_in ct original ip daddr @subj_u1_allow_v4 accept
add rule inet opensandbox-fast-sandbox subj_u1_in ct original ip6 daddr @subj_u1_allow_v6 accept
add rule inet opensandbox-fast-sandbox subj_u1_in drop
add element inet opensandbox_gateway_mitm bypass_v4 { 172.30.0.5 . 172.30.0.1 }
add element inet opensandbox_gateway_mitm dnat_v4 { 172.30.0.5 : 172.30.0.1 . 18081 }
`
	batch, ok, err := CompileScript(script)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, batch.Messages, 25)
	assert.Equal(t, []string{"opensandbox-fast-sandbox", "opensandbox_gateway_mitm"}, batch.Tables)

	dynV4Msg := batch.Messages[4]
	assert.Equal(t, netlink.HeaderType((nfnlSubsysNftables<<8)|nftMsgNewSet), dynV4Msg.Header.Type)
	dynAttrs := decodeAttrs(t, dynV4Msg.Data[4:])
	assert.Equal(t, "subj_u1_dyn_v4\x00", string(dynAttrs[nftaSetName]))
	assert.Equal(t, uint32(nftSetTimeout), binary.BigEndian.Uint32(dynAttrs[nftaSetFlags]))
	assert.Equal(t, uint64(360_000), binary.BigEndian.Uint64(dynAttrs[nftaSetTimeout]))
	denyV4ID := binary.BigEndian.Uint32(decodeAttrs(t, batch.Messages[2].Data[4:])[nftaSetID])
	require.NotZero(t, denyV4ID)

	dispMsg := batch.Messages[9]
	assert.Equal(t, netlink.HeaderType((nfnlSubsysNftables<<8)|nftMsgNewSetElem), dispMsg.Header.Type)
	dispAttrs := decodeAttrs(t, dispMsg.Data[4:])
	assert.Equal(t, "dispatch_v4\x00", string(dispAttrs[nftaSetElemListSet]))
	_, hasSetID := dispAttrs[nftaSetElemListSetID]
	assert.False(t, hasSetID, "pre-existing kernel map must be looked up by name without SET_ID")
	elemList := decodeListElems(t, dispAttrs[nftaSetElemListElements])
	require.Len(t, elemList, 1)
	elem1Attrs := decodeAttrs(t, elemList[0])
	assert.Equal(t, []byte{172, 30, 0, 5}, decodeAttrs(t, elem1Attrs[nftaSetElemKey])[nftaDataValue])
	verdictWrap := decodeAttrs(t, elem1Attrs[nftaSetElemData])[nftaDataVerdict]
	verdictAttrs := decodeAttrs(t, verdictWrap)
	assert.Equal(t, uint32(nftJump), binary.BigEndian.Uint32(verdictAttrs[nftaVerdictCode]))
	assert.Equal(t, "subj_u1\x00", string(verdictAttrs[nftaVerdictChain]))

	ctRule := batch.Messages[16]
	assert.Equal(t, netlink.HeaderType((nfnlSubsysNftables<<8)|nftMsgNewRule), ctRule.Header.Type)
	assert.NotZero(t, ctRule.Header.Flags&nlmFAppend)
	ruleAttrs := decodeAttrs(t, ctRule.Data[4:])
	ad, err := netlink.NewAttributeDecoder(ruleAttrs[nftaRuleExpressions])
	require.NoError(t, err)
	var exprNames []string
	var ctData, lookupData map[uint16][]byte
	for ad.Next() {
		ea := decodeAttrs(t, ad.Bytes())
		name := string(ea[nftaExprName])
		exprNames = append(exprNames, name)
		if name == "ct\x00" {
			ctData = decodeAttrs(t, ea[nftaExprData])
		}
		if name == "lookup\x00" {
			lookupData = decodeAttrs(t, ea[nftaExprData])
		}
	}
	require.NoError(t, ad.Err())
	assert.Equal(t, []string{"ct\x00", "lookup\x00", "immediate\x00"}, exprNames)
	assert.Equal(t, uint32(20), binary.BigEndian.Uint32(ctData[nftaCtKey]), "NFT_CT_DST_IP must equal kernel enum value 20")
	assert.Equal(t, []byte{ipCtDirOriginal}, ctData[nftaCtDirection], "NFTA_CT_DIRECTION must be NLA_U8")
	assert.Equal(t, denyV4ID, binary.BigEndian.Uint32(lookupData[nftaLookupSetID]),
		"lookup against a set created in the same batch must carry its batch SET_ID")

	ctV6Rule := batch.Messages[17]
	ruleV6Attrs := decodeAttrs(t, ctV6Rule.Data[4:])
	adV6, err := netlink.NewAttributeDecoder(ruleV6Attrs[nftaRuleExpressions])
	require.NoError(t, err)
	var ctV6Data map[uint16][]byte
	for adV6.Next() {
		ea := decodeAttrs(t, adV6.Bytes())
		if string(ea[nftaExprName]) == "ct\x00" {
			ctV6Data = decodeAttrs(t, ea[nftaExprData])
		}
	}
	require.NoError(t, adV6.Err())
	assert.Equal(t, uint32(22), binary.BigEndian.Uint32(ctV6Data[nftaCtKey]), "NFT_CT_DST_IP6 must equal kernel enum value 22")
	assert.Equal(t, []byte{ipCtDirOriginal}, ctV6Data[nftaCtDirection])

	dnatMsg := batch.Messages[24]
	dnatAttrs := decodeAttrs(t, dnatMsg.Data[4:])
	assert.Equal(t, "opensandbox_gateway_mitm\x00", string(dnatAttrs[nftaSetElemListTable]))
	dnatList := decodeListElems(t, dnatAttrs[nftaSetElemListElements])
	require.Len(t, dnatList, 1)
	dnatElem := decodeAttrs(t, dnatList[0])
	assert.Equal(t, []byte{172, 30, 0, 5}, decodeAttrs(t, dnatElem[nftaSetElemKey])[nftaDataValue])
	assert.Equal(t, []byte{172, 30, 0, 1, 0x46, 0xa1, 0x00, 0x00}, decodeAttrs(t, dnatElem[nftaSetElemData])[nftaDataValue])
}

func TestCompileIntervalElementsMergingAndEdgeCases(t *testing.T) {
	t.Run("ipv4 adjacent and single IP", func(t *testing.T) {
		elems, err := encodeIntervalElements([]string{
			"10.0.0.128/25",
			"10.0.0.0/25",
			"192.0.2.1",
			"255.255.255.255",
		}, false)
		require.NoError(t, err)
		require.Len(t, elems, 5)
		assert.Equal(t, []byte{10, 0, 0, 0}, elems[0].key)
		assert.False(t, elems[0].intervalEnd)
		assert.Equal(t, []byte{10, 0, 1, 0}, elems[1].key)
		assert.True(t, elems[1].intervalEnd)
		assert.Equal(t, []byte{192, 0, 2, 1}, elems[2].key)
		assert.False(t, elems[2].intervalEnd)
		assert.Equal(t, []byte{192, 0, 2, 2}, elems[3].key)
		assert.True(t, elems[3].intervalEnd)
		assert.Equal(t, []byte{255, 255, 255, 255}, elems[4].key)
		assert.False(t, elems[4].intervalEnd)
	})

	t.Run("ipv4 catch-all 0.0.0.0/0", func(t *testing.T) {
		elems, err := encodeIntervalElements([]string{"0.0.0.0/0"}, false)
		require.NoError(t, err)
		require.Len(t, elems, 1)
		assert.Equal(t, []byte{0, 0, 0, 0}, elems[0].key)
		assert.False(t, elems[0].intervalEnd)
	})

	t.Run("ipv6 prefix and carry across 64-bit boundary", func(t *testing.T) {
		elems, err := encodeIntervalElements([]string{"2001:db8::/64", "::/0"}, true)
		require.NoError(t, err)
		require.Len(t, elems, 1, "::/0 subsumes 2001:db8::/64")
		assert.Equal(t, make([]byte, 16), elems[0].key)

		elems2, err := encodeIntervalElements([]string{"2001:db8::/64"}, true)
		require.NoError(t, err)
		require.Len(t, elems2, 2)
		wantStart := netip.MustParseAddr("2001:db8::").As16()
		wantEnd := netip.MustParseAddr("2001:db8:0:1::").As16()
		assert.Equal(t, wantStart[:], elems2[0].key)
		assert.False(t, elems2[0].intervalEnd)
		assert.Equal(t, wantEnd[:], elems2[1].key)
		assert.True(t, elems2[1].intervalEnd)
	})
}

func TestCompileApplyPolicyRemoveAndDNSFastPaths(t *testing.T) {
	t.Run("ApplyPolicy with static CIDRs and mark rules", func(t *testing.T) {
		script := `
flush chain inet opensandbox-fast-sandbox subj_u1
flush chain inet opensandbox-fast-sandbox mark_u1
flush chain inet opensandbox-fast-sandbox subj_u1_in
flush set inet opensandbox-fast-sandbox subj_u1_allow_v4
flush set inet opensandbox-fast-sandbox subj_u1_allow_v6
flush set inet opensandbox-fast-sandbox subj_u1_deny_v4
flush set inet opensandbox-fast-sandbox subj_u1_deny_v6
add element inet opensandbox-fast-sandbox subj_u1_allow_v4 { 10.99.0.2, 10.100.0.0/24 }
add rule inet opensandbox-fast-sandbox subj_u1 ip daddr @subj_u1_deny_v4 drop
add rule inet opensandbox-fast-sandbox subj_u1 ip6 daddr @subj_u1_deny_v6 drop
add rule inet opensandbox-fast-sandbox mark_u1 ip daddr @subj_u1_allow_v4 meta mark set 0x2
add rule inet opensandbox-fast-sandbox mark_u1 ip6 daddr @subj_u1_allow_v6 meta mark set 0x2
add rule inet opensandbox-fast-sandbox mark_u1 ip daddr @subj_u1_dyn_v4 meta mark set 0x2
add rule inet opensandbox-fast-sandbox mark_u1 ip6 daddr @subj_u1_dyn_v6 meta mark set 0x2
add rule inet opensandbox-fast-sandbox subj_u1_in drop
`
		batch, ok, err := CompileScript(script)
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, batch.Messages, 15)

		elemList := decodeListElems(t, decodeAttrs(t, batch.Messages[7].Data[4:])[nftaSetElemListElements])
		require.Len(t, elemList, 4)
		endElem := decodeAttrs(t, elemList[1])
		assert.Equal(t, uint32(nftSetElemIntervalEnd), binary.BigEndian.Uint32(endElem[nftaSetElemFlags]))
	})

	t.Run("AddResolvedIPs timed element renewal", func(t *testing.T) {
		script := `
add element inet opensandbox-fast-sandbox subj_u1_dyn_v4 { 192.0.2.1 }
delete element inet opensandbox-fast-sandbox subj_u1_dyn_v4 { 192.0.2.1 }
add element inet opensandbox-fast-sandbox subj_u1_dyn_v4 { 192.0.2.1 timeout 300s }
`
		batch, ok, err := CompileScript(script)
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, batch.Messages, 3)
		elems := decodeListElems(t, decodeAttrs(t, batch.Messages[2].Data[4:])[nftaSetElemListElements])
		require.Len(t, elems, 1)
		elem := decodeAttrs(t, elems[0])
		assert.Equal(t, uint64(300_000), binary.BigEndian.Uint64(elem[nftaSetElemTimeout]))
	})

	t.Run("Remove subject and MITM delete", func(t *testing.T) {
		script := `
delete element inet opensandbox-fast-sandbox dispatch_v4 { 172.30.0.5 }
delete element inet opensandbox-fast-sandbox marking_v4 { 172.30.0.5 }
delete element inet opensandbox-fast-sandbox mitm_input_v4 { 172.30.0.5 }
delete element inet opensandbox-fast-sandbox mitm_gw_drop_v4 { 172.30.0.5 . 172.30.0.1 }
flush chain inet opensandbox-fast-sandbox subj_u1
delete chain inet opensandbox-fast-sandbox subj_u1
delete set inet opensandbox-fast-sandbox subj_u1_allow_v4
delete element inet opensandbox_gateway_mitm bypass_v4 { 172.30.0.5 . 172.30.0.1 }
delete element inet opensandbox_gateway_mitm dnat_v4 { 172.30.0.5 }
`
		batch, ok, err := CompileScript(script)
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, batch.Messages, 9)
	})

	t.Run("Gateway DNS set-only fast path", func(t *testing.T) {
		script := `
flush set inet opensandbox_gateway_dns gateways_v4
flush set inet opensandbox_gateway_dns gateways_v6
add element inet opensandbox_gateway_dns gateways_v4 { 172.30.0.1, 172.30.0.2 }
`
		batch, ok, err := CompileScript(script)
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, batch.Messages, 3)
	})
}

func TestCompileFallsBackForUnsupportedStatements(t *testing.T) {
	cases := []struct {
		name   string
		script string
	}{
		{"table reset", "delete table inet opensandbox-fast-sandbox\nadd table inet opensandbox-fast-sandbox\n"},
		{"hook chain", "add chain inet opensandbox_gateway_dns gw { type nat hook prerouting priority dstnat; }\n"},
		{"drop telemetry counter", "add rule inet opensandbox-fast-sandbox subj_u1 counter name \"default_deny\" drop\n"},
		{"port-scoped rule", "add rule inet opensandbox-fast-sandbox subj_u1 tcp dport { 80, 443 } drop\n"},
		{"unknown set element", "add element inet other_table mystery_set { 10.0.0.1 }\n"},
		{"empty script", "   \n\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, ok, err := CompileScript(tc.script)
			require.NoError(t, err)
			assert.False(t, ok)
		})
	}
}

const classicDNSLeaseScript = `
add element inet opensandbox dyn_allow_v4 { 192.0.2.1 }
delete element inet opensandbox dyn_allow_v4 { 192.0.2.1 }
add element inet opensandbox dyn_allow_v4 { 192.0.2.1 timeout 90s }
add element inet opensandbox dyn_allow_v6 { 2001:db8::1 }
delete element inet opensandbox dyn_allow_v6 { 2001:db8::1 }
add element inet opensandbox dyn_allow_v6 { 2001:db8::1 timeout 120s }
`

func TestCompileClassicDNSLeases(t *testing.T) {
	batch, ok, err := CompileScript(classicDNSLeaseScript)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []string{"opensandbox"}, batch.Tables)
	require.Len(t, batch.Messages, 6)

	for i, want := range []struct {
		set  string
		addr string
		ttl  uint64
	}{
		{"dyn_allow_v4", "192.0.2.1", 90_000},
		{"dyn_allow_v6", "2001:db8::1", 120_000},
	} {
		ops := []int{nftMsgNewSetElem, nftMsgDelSetElem, nftMsgNewSetElem}
		for j, msg := range batch.Messages[i*len(ops) : (i+1)*len(ops)] {
			assert.Equal(t, netlink.HeaderType(nfnlSubsysNftables<<8|ops[j]), msg.Header.Type)
			attrs := decodeAttrs(t, msg.Data[4:])
			assert.Equal(t, "opensandbox\x00", string(attrs[nftaSetElemListTable]))
			assert.Equal(t, want.set+"\x00", string(attrs[nftaSetElemListSet]))
			assert.NotContains(t, attrs, uint16(nftaSetElemListSetID))
			elems := decodeListElems(t, attrs[nftaSetElemListElements])
			require.Len(t, elems, 1)
			elem := decodeAttrs(t, elems[0])
			assert.Equal(t, netip.MustParseAddr(want.addr).AsSlice(), decodeAttrs(t, elem[nftaSetElemKey])[nftaDataValue])
			if j == len(ops)-1 {
				timeout := elem[nftaSetElemTimeout]
				require.Len(t, timeout, 8)
				assert.Equal(t, want.ttl, binary.BigEndian.Uint64(timeout))
			} else {
				assert.NotContains(t, elem, uint16(nftaSetElemTimeout))
			}
		}
	}
}

func TestExecuteBatchOnConnFramingAndErrors(t *testing.T) {
	batch, ok, err := CompileScript(`
flush set inet opensandbox_gateway_dns gateways_v4
add element inet opensandbox_gateway_dns gateways_v4 { 172.30.0.1 }
`)
	require.NoError(t, err)
	require.True(t, ok)

	t.Run("success framing and single trailing ACK", func(t *testing.T) {
		var gotReq []netlink.Message
		conn := nltest.Dial(func(req []netlink.Message) ([]netlink.Message, error) {
			gotReq = req
			ackData := make([]byte, 20)
			return []netlink.Message{{
				Header: netlink.Header{
					Type:     netlink.Error,
					Sequence: req[len(req)-2].Header.Sequence,
				},
				Data: ackData,
			}}, nil
		})
		defer func() { _ = conn.Close() }()

		require.NoError(t, executeBatchOnConn(context.Background(), conn, batch.Messages, batch.Tables))
		require.Len(t, gotReq, 4)
		assert.Equal(t, netlink.HeaderType(nfnlMsgBatchBegin), gotReq[0].Header.Type)
		assert.Zero(t, gotReq[1].Header.Flags&netlink.Acknowledge, "only final inner message requests ACK")
		assert.NotZero(t, gotReq[2].Header.Flags&netlink.Acknowledge, "final inner message requests ACK")
		assert.Equal(t, netlink.HeaderType(nfnlMsgBatchEnd), gotReq[3].Header.Type)
	})

	t.Run("ENOENT preserves all table names and missing-table wording", func(t *testing.T) {
		conn := nltest.Dial(func(_ []netlink.Message) ([]netlink.Message, error) {
			return nil, syscall.ENOENT
		})
		defer func() { _ = conn.Close() }()

		err := executeBatchOnConn(context.Background(), conn, batch.Messages, []string{"opensandbox-fast-sandbox", "opensandbox_gateway_mitm"})
		require.Error(t, err)
		assert.ErrorIs(t, err, syscall.ENOENT)
		assert.Contains(t, err.Error(), "No such file or directory")
		assert.Contains(t, err.Error(), "opensandbox-fast-sandbox")
		assert.Contains(t, err.Error(), "opensandbox_gateway_mitm")
	})

	t.Run("canceled context short-circuits before send", func(t *testing.T) {
		called := false
		conn := nltest.Dial(func(_ []netlink.Message) ([]netlink.Message, error) {
			called = true
			return nil, nil
		})
		defer func() { _ = conn.Close() }()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := executeBatchOnConn(ctx, conn, batch.Messages, batch.Tables)
		assert.ErrorIs(t, err, context.Canceled)
		assert.False(t, called)
	})
}

func TestCompileSetElemChunkingAndBatchSizeCap(t *testing.T) {
	t.Run("medium large IPv6 interval set chunks cleanly under 16 KiB per message", func(t *testing.T) {
		const count = 450
		cidrs := make([]string, 0, count)
		for i := 0; i < count; i++ {
			// Non-adjacent /64s so each produces a [start, intervalEnd] pair.
			cidrs = append(cidrs, fmt.Sprintf("2001:db8:%x::/64", i*2))
		}
		script := fmt.Sprintf("add element inet opensandbox-fast-sandbox subj_u1_deny_v6 { %s }\n", strings.Join(cidrs, ", "))

		batch, ok, err := CompileScript(script)
		require.NoError(t, err)
		require.True(t, ok)
		require.Greater(t, len(batch.Messages), 1, "payload >16 KiB must split into multiple NFT_MSG_NEWSETELEM messages")
		assert.LessOrEqual(t, batchWireBytes(batch.Messages), maxBatchWireBytes)

		totalElems := 0
		for _, msg := range batch.Messages {
			assert.Equal(t, netlink.HeaderType((nfnlSubsysNftables<<8)|nftMsgNewSetElem), msg.Header.Type)
			attrs := decodeAttrs(t, msg.Data[4:])
			rawList := attrs[nftaSetElemListElements]
			assert.Less(t, len(rawList), 65535, "NFTA_SET_ELEM_LIST_ELEMENTS must never overflow uint16 nla_len")
			elems := decodeListElems(t, rawList)
			require.NotEmpty(t, elems)
			firstElem := decodeAttrs(t, elems[0])
			_, startsWithEnd := firstElem[nftaSetElemFlags]
			assert.False(t, startsWithEnd, "chunk boundary must not split an interval [start, end] pair")
			totalElems += len(elems)
		}
		assert.Equal(t, count*2, totalElems)
	})

	t.Run("huge IPv6 deny set >64 KiB falls back to CLI instead of overflowing uint16 or SO_SNDBUF", func(t *testing.T) {
		const count = 1026
		cidrs := make([]string, 0, count)
		for i := 0; i < count; i++ {
			cidrs = append(cidrs, fmt.Sprintf("2001:db8:%x::/64", i*2))
		}
		script := fmt.Sprintf("add element inet opensandbox-fast-sandbox subj_u1_deny_v6 { %s }\n", strings.Join(cidrs, ", "))

		_, ok, err := CompileScript(script)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("huge IPv4 gateway set >64 KiB falls back to CLI", func(t *testing.T) {
		const count = 4100
		ips := make([]string, 0, count)
		for i := 0; i < count; i++ {
			ips = append(ips, fmt.Sprintf("10.%d.%d.%d", (i>>16)&0xff, (i>>8)&0xff, i&0xff))
		}
		script := fmt.Sprintf("add element inet opensandbox_gateway_dns gateways_v4 { %s }\n", strings.Join(ips, ", "))

		_, ok, err := CompileScript(script)
		require.NoError(t, err)
		assert.False(t, ok)
	})
}

func TestPrefixToRangeIPv4MappedAndFamilyValidation(t *testing.T) {
	t.Run("ipv4-mapped ipv6 prefix rejected for ipv4 set without panic", func(t *testing.T) {
		_, _, err := prefixToRange("::ffff:10.0.0.0/104", false)
		require.Error(t, err)
	})

	t.Run("ipv4-mapped ipv6 prefix accepted for ipv6 set", func(t *testing.T) {
		start, end, err := prefixToRange("::ffff:10.0.0.0/104", true)
		require.NoError(t, err)
		assert.Equal(t, netip.MustParseAddr("::ffff:10.0.0.0").As16(), [16]byte(u128ToBytes(start, true)))
		assert.Equal(t, netip.MustParseAddr("::ffff:10.255.255.255").As16(), [16]byte(u128ToBytes(end, true)))
	})

	t.Run("zoned ipv6 address rejected", func(t *testing.T) {
		_, _, err := prefixToRange("fe80::1%eth0", true)
		require.Error(t, err)
		_, err = parseIPBytes("fe80::1%eth0", true)
		require.Error(t, err)
	})
}

func TestNewRunnerFallbackAndErrorPropagation(t *testing.T) {
	validScript := "flush set inet opensandbox_gateway_dns gateways_v4\n"

	t.Run("unsupported script falls back to CLI", func(t *testing.T) {
		cliCalls := 0
		execCalls := 0
		r := newRunnerWithExec(
			func(_ context.Context, _ string) ([]byte, error) {
				cliCalls++
				return []byte("cli-ok"), nil
			},
			func(_ context.Context, _ []netlink.Message, _ []string) error {
				execCalls++
				return nil
			},
		)
		out, err := r(context.Background(), "add table inet opensandbox_gateway_dns\n")
		require.NoError(t, err)
		assert.Equal(t, "cli-ok", string(out))
		assert.Equal(t, 1, cliCalls)
		assert.Zero(t, execCalls)
	})

	t.Run("compile error falls back to CLI", func(t *testing.T) {
		cliCalls := 0
		execCalls := 0
		r := newRunnerWithExec(
			func(_ context.Context, _ string) ([]byte, error) {
				cliCalls++
				return nil, nil
			},
			func(_ context.Context, _ []netlink.Message, _ []string) error {
				execCalls++
				return nil
			},
		)
		_, err := r(context.Background(), "add element inet opensandbox-fast-sandbox subj_u1_deny_v4 { ::ffff:10.0.0.0/104 }\n")
		require.NoError(t, err)
		assert.Equal(t, 1, cliCalls)
		assert.Zero(t, execCalls)
	})

	t.Run("unsupported platform falls back to CLI", func(t *testing.T) {
		cliCalls := 0
		r := newRunnerWithExec(
			func(_ context.Context, _ string) ([]byte, error) {
				cliCalls++
				return nil, nil
			},
			func(_ context.Context, _ []netlink.Message, _ []string) error {
				return errUnsupportedPlatform
			},
		)
		_, err := r(context.Background(), validScript)
		require.NoError(t, err)
		assert.Equal(t, 1, cliCalls)
	})

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"kernel rejection", syscall.ENOENT},
		{"ACK timeout", os.ErrDeadlineExceeded},
	} {
		t.Run(tc.name+" propagates without CLI fallback", func(t *testing.T) {
			cliCalls := 0
			r := newRunnerWithExec(
				func(_ context.Context, _ string) ([]byte, error) {
					cliCalls++
					return nil, nil
				},
				func(_ context.Context, _ []netlink.Message, tables []string) error {
					assert.Equal(t, []string{"opensandbox"}, tables)
					return formatNetlinkErr("commit batch", tc.err, tables)
				},
			)
			_, err := r(context.Background(), classicDNSLeaseScript)
			require.ErrorIs(t, err, tc.err)
			assert.Zero(t, cliCalls)
		})
	}

	t.Run("NewRunner delegates unsupported script to CLI", func(t *testing.T) {
		cliCalls := 0
		r := NewRunner(func(_ context.Context, _ string) ([]byte, error) {
			cliCalls++
			return []byte("cli-ok"), nil
		})
		out, err := r(context.Background(), "add table inet opensandbox_gateway_dns\n")
		require.NoError(t, err)
		assert.Equal(t, "cli-ok", string(out))
		assert.Equal(t, 1, cliCalls)
	})

	t.Run("direct netlink success skips CLI fallback", func(t *testing.T) {
		cliCalls := 0
		execCalls := 0
		r := newRunnerWithExec(
			func(_ context.Context, _ string) ([]byte, error) {
				cliCalls++
				return nil, nil
			},
			func(_ context.Context, msgs []netlink.Message, tables []string) error {
				execCalls++
				assert.Len(t, msgs, 1)
				assert.Equal(t, []string{"opensandbox_gateway_dns"}, tables)
				return nil
			},
		)
		_, err := r(context.Background(), validScript)
		require.NoError(t, err)
		assert.Zero(t, cliCalls)
		assert.Equal(t, 1, execCalls)
	})
}

func TestCompileQuarantinedSetElementOps(t *testing.T) {
	script := `
add element inet opensandbox-fast-sandbox quarantined_v4 { 10.0.0.5 }
delete element inet opensandbox-fast-sandbox quarantined_v4 { 10.0.0.5 }
add element inet opensandbox-fast-sandbox quarantined_v6 { fd33:1::2 }
delete element inet opensandbox-fast-sandbox quarantined_v6 { fd33:1::2 }
`
	batch, ok, err := CompileScript(script)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, batch.Messages, 4)
	assert.Equal(t, []string{"opensandbox-fast-sandbox"}, batch.Tables)

	assert.Equal(t, netlink.HeaderType((nfnlSubsysNftables<<8)|nftMsgNewSetElem), batch.Messages[0].Header.Type)
	assert.Equal(t, netlink.HeaderType((nfnlSubsysNftables<<8)|nftMsgDelSetElem), batch.Messages[1].Header.Type)
	assert.Equal(t, netlink.HeaderType((nfnlSubsysNftables<<8)|nftMsgNewSetElem), batch.Messages[2].Header.Type)
	assert.Equal(t, netlink.HeaderType((nfnlSubsysNftables<<8)|nftMsgDelSetElem), batch.Messages[3].Header.Type)

	v4Attrs := decodeAttrs(t, batch.Messages[0].Data[4:])
	assert.Equal(t, "quarantined_v4\x00", string(v4Attrs[nftaSetElemListSet]))
	_, hasSetID := v4Attrs[nftaSetElemListSetID]
	assert.False(t, hasSetID)
	v4Elems := decodeListElems(t, v4Attrs[nftaSetElemListElements])
	require.Len(t, v4Elems, 1)
	assert.Equal(t, []byte{10, 0, 0, 5}, decodeAttrs(t, decodeAttrs(t, v4Elems[0])[nftaSetElemKey])[nftaDataValue])

	v6Attrs := decodeAttrs(t, batch.Messages[3].Data[4:])
	assert.Equal(t, "quarantined_v6\x00", string(v6Attrs[nftaSetElemListSet]))
	v6Elems := decodeListElems(t, v6Attrs[nftaSetElemListElements])
	require.Len(t, v6Elems, 1)
	wantV6 := netip.MustParseAddr("fd33:1::2").As16()
	assert.Equal(t, wantV6[:], decodeAttrs(t, decodeAttrs(t, v6Elems[0])[nftaSetElemKey])[nftaDataValue])
}

func TestMergeBatchesMatchesSingleCompile(t *testing.T) {
	frag1 := `
flush chain inet opensandbox-fast-sandbox subj_a
add element inet opensandbox-fast-sandbox subj_a_allow_v4 { 10.99.0.0/24 }
add rule inet opensandbox-fast-sandbox subj_a ip daddr @subj_a_allow_v4 accept
`
	frag2 := `
flush chain inet opensandbox-fast-sandbox subj_b
add element inet opensandbox_gateway_dns gateways_v4 { 172.30.0.1 }
add rule inet opensandbox-fast-sandbox subj_b drop
`
	b1, ok, err := CompileScript(frag1)
	require.NoError(t, err)
	require.True(t, ok)
	b2, ok, err := CompileScript(frag2)
	require.NoError(t, err)
	require.True(t, ok)

	merged, ok := MergeBatches([]CompiledBatch{b1, b2})
	require.True(t, ok)

	combined, ok, err := CompileScript(frag1 + frag2)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, combined.Messages, merged.Messages)
	assert.Equal(t, combined.Tables, merged.Tables)
	assert.Equal(t, combined.InnerWireBytes(), merged.InnerWireBytes())

	// Batches containing add-set local IDs must not be blindly concatenated.
	withAddSet, ok, err := CompileScript("add set inet opensandbox-fast-sandbox subj_c_dyn_v4 { type ipv4_addr; timeout 60s; }\n")
	require.NoError(t, err)
	require.True(t, ok)
	_, ok = MergeBatches([]CompiledBatch{withAddSet, b1})
	assert.False(t, ok)

	// Empty slice rejected.
	_, ok = MergeBatches(nil)
	assert.False(t, ok)
}

func TestCompileSidecarScopedEndpointTimedSetOps(t *testing.T) {
	script := `
add element inet opensandbox upstream_proxy_v4 { 10.9.8.7 }
delete element inet opensandbox upstream_proxy_v4 { 10.9.8.7 }
add element inet opensandbox upstream_proxy_v4 { 10.9.8.7 timeout 120s }
add element inet opensandbox upstream_proxy_v6 { fd00::1 }
delete element inet opensandbox upstream_proxy_v6 { fd00::1 }
add element inet opensandbox upstream_proxy_v6 { fd00::1 timeout 120s }
add element inet opensandbox telemetry_v4 { 10.8.7.6 timeout 90s }
add element inet opensandbox telemetry_v6 { fd00::2 timeout 90s }
add element inet opensandbox blocked_webhook_v4 { 10.7.6.5 timeout 60s }
add element inet opensandbox blocked_webhook_v6 { fd00::3 timeout 60s }
`
	batch, ok, err := CompileScript(script)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, batch.Messages, 10)
	assert.Equal(t, []string{"opensandbox"}, batch.Tables)

	checkTimedElem := func(msg netlink.Message, wantSet string, wantIP []byte, wantTimeoutMs uint64) {
		t.Helper()
		assert.Equal(t, netlink.HeaderType((nfnlSubsysNftables<<8)|nftMsgNewSetElem), msg.Header.Type)
		attrs := decodeAttrs(t, msg.Data[4:])
		assert.Equal(t, wantSet+"\x00", string(attrs[nftaSetElemListSet]))
		elems := decodeListElems(t, attrs[nftaSetElemListElements])
		require.Len(t, elems, 1)
		elemAttrs := decodeAttrs(t, elems[0])
		assert.Equal(t, wantIP, decodeAttrs(t, elemAttrs[nftaSetElemKey])[nftaDataValue])
		assert.Equal(t, wantTimeoutMs, binary.BigEndian.Uint64(elemAttrs[nftaSetElemTimeout]))
	}

	checkTimedElem(batch.Messages[2], "upstream_proxy_v4", []byte{10, 9, 8, 7}, 120_000)
	v6Proxy := netip.MustParseAddr("fd00::1").As16()
	checkTimedElem(batch.Messages[5], "upstream_proxy_v6", v6Proxy[:], 120_000)
	checkTimedElem(batch.Messages[6], "telemetry_v4", []byte{10, 8, 7, 6}, 90_000)
	v6Tel := netip.MustParseAddr("fd00::2").As16()
	checkTimedElem(batch.Messages[7], "telemetry_v6", v6Tel[:], 90_000)
	checkTimedElem(batch.Messages[8], "blocked_webhook_v4", []byte{10, 7, 6, 5}, 60_000)
	v6Hook := netip.MustParseAddr("fd00::3").As16()
	checkTimedElem(batch.Messages[9], "blocked_webhook_v6", v6Hook[:], 60_000)
}
