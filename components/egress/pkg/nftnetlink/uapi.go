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

// Package nftnetlink compiles fast-sandbox hot-path nft scripts into atomic
// NETLINK_NETFILTER batches to avoid `nft -f -` full-table GETSETELEM dumps.
package nftnetlink

// Linux UAPI constants defined explicitly so non-Linux builds can run nltest.
const (
	nfnlSubsysNftables = 10
	nfnlMsgBatchBegin  = 0x10
	nfnlMsgBatchEnd    = 0x11

	nlmFAppend = 0x800
	nlaFNested = 0x8000

	nfprotoInet = 1
	nfprotoIPv4 = 2
	nfprotoIPv6 = 10

	nftMsgNewChain   = 3
	nftMsgDelChain   = 5
	nftMsgNewRule    = 6
	nftMsgDelRule    = 8
	nftMsgNewSet     = 9
	nftMsgDelSet     = 11
	nftMsgNewSetElem = 12
	nftMsgDelSetElem = 14

	nftRegVerdict = 0
	nftReg1       = 1

	nftJump  uint32 = 0xfffffffd // int32(-3)
	nfDrop   uint32 = 0
	nfAccept uint32 = 1

	nftaListElem = 1

	nftaChainTable = 1
	nftaChainName  = 3

	nftaRuleTable       = 1
	nftaRuleChain       = 2
	nftaRuleExpressions = 4

	nftaSetTable    = 1
	nftaSetName     = 2
	nftaSetFlags    = 3
	nftaSetKeyType  = 4
	nftaSetKeyLen   = 5
	nftaSetID       = 10
	nftaSetTimeout  = 11
	nftaSetUserData = 13

	nftSetInterval = 0x4
	nftSetTimeout  = 0x10

	nftaSetElemListTable    = 1
	nftaSetElemListSet      = 2
	nftaSetElemListElements = 3
	nftaSetElemListSetID    = 4

	nftaSetElemKey     = 1
	nftaSetElemData    = 2
	nftaSetElemFlags   = 3
	nftaSetElemTimeout = 4

	nftSetElemIntervalEnd = 0x1

	nftaDataValue   = 1
	nftaDataVerdict = 2

	nftaVerdictCode  = 1
	nftaVerdictChain = 2

	nftaExprName = 1
	nftaExprData = 2

	nftaMetaDreg = 1
	nftaMetaKey  = 2
	nftaMetaSreg = 3

	nftMetaMark    = 3
	nftMetaNFProto = 15

	nftaPayloadDreg   = 1
	nftaPayloadBase   = 2
	nftaPayloadOffset = 3
	nftaPayloadLen    = 4

	nftPayloadNetworkHeader = 1

	nftaCmpSreg = 1
	nftaCmpOp   = 2
	nftaCmpData = 3

	nftCmpEq = 0

	nftaLookupSet   = 1
	nftaLookupSreg  = 2
	nftaLookupSetID = 4

	nftaImmediateDreg = 1
	nftaImmediateData = 2

	nftaCtDreg      = 1
	nftaCtKey       = 2
	nftaCtDirection = 3

	nftCtDstIP  = 17
	nftCtDstIP6 = 19

	ipCtDirOriginal = 0

	nftDatatypeIPv4Addr = 7
	nftDatatypeIPv6Addr = 8

	nftnlUdataSetKeyByteOrder = 0
	nftByteOrderBigEndian     = 2
)
