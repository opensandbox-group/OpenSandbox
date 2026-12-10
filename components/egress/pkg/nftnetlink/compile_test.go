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
	"net/netip"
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
	elem1 := decodeAttrs(t, dispAttrs[nftaSetElemListElements])[1]
	elem1Attrs := decodeAttrs(t, elem1)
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
	dnatElem := decodeAttrs(t, decodeAttrs(t, dnatAttrs[nftaSetElemListElements])[1])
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

		elemList := decodeAttrs(t, batch.Messages[7].Data[4:])[nftaSetElemListElements]
		endElem := decodeAttrs(t, decodeAttrs(t, elemList)[2])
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
		elem := decodeAttrs(t, decodeAttrs(t, decodeAttrs(t, batch.Messages[2].Data[4:])[nftaSetElemListElements])[1])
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

	t.Run("ENOENT preserves table name and missing-table wording", func(t *testing.T) {
		conn := nltest.Dial(func(_ []netlink.Message) ([]netlink.Message, error) {
			return nil, syscall.ENOENT
		})
		defer func() { _ = conn.Close() }()

		err := executeBatchOnConn(context.Background(), conn, batch.Messages, batch.Tables)
		require.Error(t, err)
		assert.ErrorIs(t, err, syscall.ENOENT)
		assert.Contains(t, err.Error(), "No such file or directory")
		assert.Contains(t, err.Error(), "opensandbox_gateway_dns")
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
