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

import "golang.org/x/sys/unix"

// Compile-time check that every UAPI constant in uapi.go matches Linux x/sys/unix.
const (
	_ uint = nfnlSubsysNftables - unix.NFNL_SUBSYS_NFTABLES
	_ uint = unix.NFNL_SUBSYS_NFTABLES - nfnlSubsysNftables
	_ uint = nfnlMsgBatchBegin - unix.NFNL_MSG_BATCH_BEGIN
	_ uint = unix.NFNL_MSG_BATCH_BEGIN - nfnlMsgBatchBegin
	_ uint = nfnlMsgBatchEnd - unix.NFNL_MSG_BATCH_END
	_ uint = unix.NFNL_MSG_BATCH_END - nfnlMsgBatchEnd
	_ uint = nlmFAppend - unix.NLM_F_APPEND
	_ uint = unix.NLM_F_APPEND - nlmFAppend
	_ uint = nlaFNested - unix.NLA_F_NESTED
	_ uint = unix.NLA_F_NESTED - nlaFNested

	_ uint = nfprotoInet - unix.NFPROTO_INET
	_ uint = unix.NFPROTO_INET - nfprotoInet
	_ uint = nfprotoIPv4 - unix.NFPROTO_IPV4
	_ uint = unix.NFPROTO_IPV4 - nfprotoIPv4
	_ uint = nfprotoIPv6 - unix.NFPROTO_IPV6
	_ uint = unix.NFPROTO_IPV6 - nfprotoIPv6

	_ uint = nftMsgNewChain - unix.NFT_MSG_NEWCHAIN
	_ uint = unix.NFT_MSG_NEWCHAIN - nftMsgNewChain
	_ uint = nftMsgDelChain - unix.NFT_MSG_DELCHAIN
	_ uint = unix.NFT_MSG_DELCHAIN - nftMsgDelChain
	_ uint = nftMsgNewRule - unix.NFT_MSG_NEWRULE
	_ uint = unix.NFT_MSG_NEWRULE - nftMsgNewRule
	_ uint = nftMsgDelRule - unix.NFT_MSG_DELRULE
	_ uint = unix.NFT_MSG_DELRULE - nftMsgDelRule
	_ uint = nftMsgNewSet - unix.NFT_MSG_NEWSET
	_ uint = unix.NFT_MSG_NEWSET - nftMsgNewSet
	_ uint = nftMsgDelSet - unix.NFT_MSG_DELSET
	_ uint = unix.NFT_MSG_DELSET - nftMsgDelSet
	_ uint = nftMsgNewSetElem - unix.NFT_MSG_NEWSETELEM
	_ uint = unix.NFT_MSG_NEWSETELEM - nftMsgNewSetElem
	_ uint = nftMsgDelSetElem - unix.NFT_MSG_DELSETELEM
	_ uint = unix.NFT_MSG_DELSETELEM - nftMsgDelSetElem

	_ uint = nftRegVerdict - unix.NFT_REG_VERDICT
	_ uint = unix.NFT_REG_VERDICT - nftRegVerdict
	_ uint = nftReg1 - unix.NFT_REG_1
	_ uint = unix.NFT_REG_1 - nftReg1
	_ uint = uint(uint64(nftJump) - uint64(uint32(1<<32+unix.NFT_JUMP)))
	_ uint = uint(uint64(uint32(1<<32+unix.NFT_JUMP)) - uint64(nftJump))

	_ uint = nftaListElem - unix.NFTA_LIST_ELEM
	_ uint = unix.NFTA_LIST_ELEM - nftaListElem
	_ uint = nftaChainTable - unix.NFTA_CHAIN_TABLE
	_ uint = unix.NFTA_CHAIN_TABLE - nftaChainTable
	_ uint = nftaChainName - unix.NFTA_CHAIN_NAME
	_ uint = unix.NFTA_CHAIN_NAME - nftaChainName
	_ uint = nftaRuleTable - unix.NFTA_RULE_TABLE
	_ uint = unix.NFTA_RULE_TABLE - nftaRuleTable
	_ uint = nftaRuleChain - unix.NFTA_RULE_CHAIN
	_ uint = unix.NFTA_RULE_CHAIN - nftaRuleChain
	_ uint = nftaRuleExpressions - unix.NFTA_RULE_EXPRESSIONS
	_ uint = unix.NFTA_RULE_EXPRESSIONS - nftaRuleExpressions

	_ uint = nftaSetTable - unix.NFTA_SET_TABLE
	_ uint = unix.NFTA_SET_TABLE - nftaSetTable
	_ uint = nftaSetName - unix.NFTA_SET_NAME
	_ uint = unix.NFTA_SET_NAME - nftaSetName
	_ uint = nftaSetFlags - unix.NFTA_SET_FLAGS
	_ uint = unix.NFTA_SET_FLAGS - nftaSetFlags
	_ uint = nftaSetKeyType - unix.NFTA_SET_KEY_TYPE
	_ uint = unix.NFTA_SET_KEY_TYPE - nftaSetKeyType
	_ uint = nftaSetKeyLen - unix.NFTA_SET_KEY_LEN
	_ uint = unix.NFTA_SET_KEY_LEN - nftaSetKeyLen
	_ uint = nftaSetID - unix.NFTA_SET_ID
	_ uint = unix.NFTA_SET_ID - nftaSetID
	_ uint = nftaSetTimeout - unix.NFTA_SET_TIMEOUT
	_ uint = unix.NFTA_SET_TIMEOUT - nftaSetTimeout
	_ uint = nftaSetUserData - unix.NFTA_SET_USERDATA
	_ uint = unix.NFTA_SET_USERDATA - nftaSetUserData
	_ uint = nftSetInterval - unix.NFT_SET_INTERVAL
	_ uint = unix.NFT_SET_INTERVAL - nftSetInterval
	_ uint = nftSetTimeout - unix.NFT_SET_TIMEOUT
	_ uint = unix.NFT_SET_TIMEOUT - nftSetTimeout

	_ uint = nftaSetElemListTable - unix.NFTA_SET_ELEM_LIST_TABLE
	_ uint = unix.NFTA_SET_ELEM_LIST_TABLE - nftaSetElemListTable
	_ uint = nftaSetElemListSet - unix.NFTA_SET_ELEM_LIST_SET
	_ uint = unix.NFTA_SET_ELEM_LIST_SET - nftaSetElemListSet
	_ uint = nftaSetElemListElements - unix.NFTA_SET_ELEM_LIST_ELEMENTS
	_ uint = unix.NFTA_SET_ELEM_LIST_ELEMENTS - nftaSetElemListElements
	_ uint = nftaSetElemListSetID - unix.NFTA_SET_ELEM_LIST_SET_ID
	_ uint = unix.NFTA_SET_ELEM_LIST_SET_ID - nftaSetElemListSetID
	_ uint = nftaSetElemKey - unix.NFTA_SET_ELEM_KEY
	_ uint = unix.NFTA_SET_ELEM_KEY - nftaSetElemKey
	_ uint = nftaSetElemData - unix.NFTA_SET_ELEM_DATA
	_ uint = unix.NFTA_SET_ELEM_DATA - nftaSetElemData
	_ uint = nftaSetElemFlags - unix.NFTA_SET_ELEM_FLAGS
	_ uint = unix.NFTA_SET_ELEM_FLAGS - nftaSetElemFlags
	_ uint = nftaSetElemTimeout - unix.NFTA_SET_ELEM_TIMEOUT
	_ uint = unix.NFTA_SET_ELEM_TIMEOUT - nftaSetElemTimeout
	_ uint = nftSetElemIntervalEnd - unix.NFT_SET_ELEM_INTERVAL_END
	_ uint = unix.NFT_SET_ELEM_INTERVAL_END - nftSetElemIntervalEnd

	_ uint = nftaDataValue - unix.NFTA_DATA_VALUE
	_ uint = unix.NFTA_DATA_VALUE - nftaDataValue
	_ uint = nftaDataVerdict - unix.NFTA_DATA_VERDICT
	_ uint = unix.NFTA_DATA_VERDICT - nftaDataVerdict
	_ uint = nftaVerdictCode - unix.NFTA_VERDICT_CODE
	_ uint = unix.NFTA_VERDICT_CODE - nftaVerdictCode
	_ uint = nftaVerdictChain - unix.NFTA_VERDICT_CHAIN
	_ uint = unix.NFTA_VERDICT_CHAIN - nftaVerdictChain
	_ uint = nftaExprName - unix.NFTA_EXPR_NAME
	_ uint = unix.NFTA_EXPR_NAME - nftaExprName
	_ uint = nftaExprData - unix.NFTA_EXPR_DATA
	_ uint = unix.NFTA_EXPR_DATA - nftaExprData

	_ uint = nftaMetaDreg - unix.NFTA_META_DREG
	_ uint = unix.NFTA_META_DREG - nftaMetaDreg
	_ uint = nftaMetaKey - unix.NFTA_META_KEY
	_ uint = unix.NFTA_META_KEY - nftaMetaKey
	_ uint = nftaMetaSreg - unix.NFTA_META_SREG
	_ uint = unix.NFTA_META_SREG - nftaMetaSreg
	_ uint = nftMetaMark - unix.NFT_META_MARK
	_ uint = unix.NFT_META_MARK - nftMetaMark
	_ uint = nftMetaNFProto - unix.NFT_META_NFPROTO
	_ uint = unix.NFT_META_NFPROTO - nftMetaNFProto

	_ uint = nftaPayloadDreg - unix.NFTA_PAYLOAD_DREG
	_ uint = unix.NFTA_PAYLOAD_DREG - nftaPayloadDreg
	_ uint = nftaPayloadBase - unix.NFTA_PAYLOAD_BASE
	_ uint = unix.NFTA_PAYLOAD_BASE - nftaPayloadBase
	_ uint = nftaPayloadOffset - unix.NFTA_PAYLOAD_OFFSET
	_ uint = unix.NFTA_PAYLOAD_OFFSET - nftaPayloadOffset
	_ uint = nftaPayloadLen - unix.NFTA_PAYLOAD_LEN
	_ uint = unix.NFTA_PAYLOAD_LEN - nftaPayloadLen
	_ uint = nftPayloadNetworkHeader - unix.NFT_PAYLOAD_NETWORK_HEADER
	_ uint = unix.NFT_PAYLOAD_NETWORK_HEADER - nftPayloadNetworkHeader

	_ uint = nftaCmpSreg - unix.NFTA_CMP_SREG
	_ uint = unix.NFTA_CMP_SREG - nftaCmpSreg
	_ uint = nftaCmpOp - unix.NFTA_CMP_OP
	_ uint = unix.NFTA_CMP_OP - nftaCmpOp
	_ uint = nftaCmpData - unix.NFTA_CMP_DATA
	_ uint = unix.NFTA_CMP_DATA - nftaCmpData
	_ uint = nftCmpEq - unix.NFT_CMP_EQ
	_ uint = unix.NFT_CMP_EQ - nftCmpEq

	_ uint = nftaLookupSet - unix.NFTA_LOOKUP_SET
	_ uint = unix.NFTA_LOOKUP_SET - nftaLookupSet
	_ uint = nftaLookupSreg - unix.NFTA_LOOKUP_SREG
	_ uint = unix.NFTA_LOOKUP_SREG - nftaLookupSreg
	_ uint = nftaLookupSetID - unix.NFTA_LOOKUP_SET_ID
	_ uint = unix.NFTA_LOOKUP_SET_ID - nftaLookupSetID

	_ uint = nftaImmediateDreg - unix.NFTA_IMMEDIATE_DREG
	_ uint = unix.NFTA_IMMEDIATE_DREG - nftaImmediateDreg
	_ uint = nftaImmediateData - unix.NFTA_IMMEDIATE_DATA
	_ uint = unix.NFTA_IMMEDIATE_DATA - nftaImmediateData

	_ uint = nftaCtDreg - unix.NFTA_CT_DREG
	_ uint = unix.NFTA_CT_DREG - nftaCtDreg
	_ uint = nftaCtKey - unix.NFTA_CT_KEY
	_ uint = unix.NFTA_CT_KEY - nftaCtKey
	_ uint = nftaCtDirection - unix.NFTA_CT_DIRECTION
	_ uint = unix.NFTA_CT_DIRECTION - nftaCtDirection
	_ uint = nftCtDstIP - unix.NFT_CT_DST_IP
	_ uint = unix.NFT_CT_DST_IP - nftCtDstIP
	_ uint = nftCtDstIP6 - unix.NFT_CT_DST_IP6
	_ uint = unix.NFT_CT_DST_IP6 - nftCtDstIP6
)
