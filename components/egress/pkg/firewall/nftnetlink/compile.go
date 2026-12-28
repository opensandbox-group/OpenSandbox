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
	"encoding/binary"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/mdlayher/netlink"
)

const (
	// Keep each NFTA_SET_ELEM_LIST_ELEMENTS payload well under the uint16
	// netlink attribute length limit (65,535 bytes).
	maxSetElemListBytes = 16 * 1024
	// Fall back to nft CLI when a single sendmsg() batch would approach default SO_SNDBUF.
	maxBatchWireBytes = 64 * 1024
	// MaxBatchWireBytes exposes the netlink single-batch wire budget so callers
	// coalescing multiple subject scripts can bound batches without triggering CLI fallback.
	MaxBatchWireBytes = maxBatchWireBytes
	// BatchEnvelopeWireBytes is the fixed NFNL_MSG_BATCH_BEGIN + END overhead.
	BatchEnvelopeWireBytes = 2 * (16 + 4)
)

type CompiledBatch struct {
	Messages     []netlink.Message
	Tables       []string
	hasBatchSets bool
}

// InnerWireBytes returns the exact netlink wire byte size of b's inner
// messages, excluding the shared NFNL_MSG_BATCH_BEGIN/END envelope.
func (b CompiledBatch) InnerWireBytes() int {
	if len(b.Messages) == 0 {
		return 0
	}
	return batchWireBytes(b.Messages) - BatchEnvelopeWireBytes
}

type setKey struct {
	table string
	name  string
}

type setMeta struct {
	id           uint32 // non-zero only when created earlier in this batch
	isV6         bool
	interval     bool
	hasTimeout   bool
	vmap         bool
	concatIPPair bool
	dnatMap      bool
}

type compiler struct {
	nextSetID uint32
	batchSets map[setKey]setMeta
	msgs      []netlink.Message
	tables    []string
	tableSeen map[string]struct{}
}

// CompileScript compiles the supported hot-path script subset into netlink
// messages; returns ok=false when any statement requires CLI fallback.
func CompileScript(script string) (CompiledBatch, bool, error) {
	c := &compiler{
		batchSets: make(map[setKey]setMeta),
		tableSeen: make(map[string]struct{}),
	}
	for _, rawLine := range strings.Split(script, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			return CompiledBatch{}, false, nil
		}
		ok, err := c.compileLine(line)
		if err != nil {
			return CompiledBatch{}, false, err
		}
		if !ok {
			return CompiledBatch{}, false, nil
		}
	}
	if len(c.msgs) == 0 || batchWireBytes(c.msgs) > maxBatchWireBytes {
		return CompiledBatch{}, false, nil
	}
	return CompiledBatch{
		Messages:     c.msgs,
		Tables:       c.tables,
		hasBatchSets: len(c.batchSets) > 0,
	}, true, nil
}

func batchWireBytes(msgs []netlink.Message) int {
	total := BatchEnvelopeWireBytes
	for _, m := range msgs {
		total += 16 + ((len(m.Data) + 3) &^ 3)
	}
	return total
}

// EstimateInnerWireBytes returns the exact netlink wire byte size of a compiled
// script's inner messages (excluding the shared BEGIN/END envelope) and whether
// the script compiles cleanly to direct netlink.
func EstimateInnerWireBytes(script string) (int, bool) {
	batch, ok, err := CompileScript(script)
	if err != nil || !ok {
		return 0, false
	}
	return batch.InnerWireBytes(), true
}

// MergeBatches concatenates pre-compiled direct-netlink fragments into a
// single NFNL_MSG_BATCH transaction without re-parsing script text. It returns
// ok=false if any fragment allocated batch-local set IDs or if the combined
// wire payload exceeds MaxBatchWireBytes.
func MergeBatches(batches []CompiledBatch) (CompiledBatch, bool) {
	if len(batches) == 0 {
		return CompiledBatch{}, false
	}
	if len(batches) == 1 {
		b := batches[0]
		if len(b.Messages) == 0 || batchWireBytes(b.Messages) > maxBatchWireBytes {
			return CompiledBatch{}, false
		}
		return b, true
	}
	totalMsgs := 0
	totalBytes := BatchEnvelopeWireBytes
	for _, b := range batches {
		if len(b.Messages) == 0 || b.hasBatchSets {
			return CompiledBatch{}, false
		}
		totalMsgs += len(b.Messages)
		totalBytes += b.InnerWireBytes()
		if totalBytes > maxBatchWireBytes {
			return CompiledBatch{}, false
		}
	}
	msgs := make([]netlink.Message, 0, totalMsgs)
	var tables []string
	var seen map[string]struct{}
	for _, b := range batches {
		msgs = append(msgs, b.Messages...)
		for _, tbl := range b.Tables {
			if len(tables) == 0 {
				tables = append(tables, tbl)
				continue
			}
			if len(tables) == 1 && seen == nil {
				if tables[0] == tbl {
					continue
				}
				seen = map[string]struct{}{tables[0]: {}, tbl: {}}
				tables = append(tables, tbl)
				continue
			}
			if _, dup := seen[tbl]; !dup {
				seen[tbl] = struct{}{}
				tables = append(tables, tbl)
			}
		}
	}
	return CompiledBatch{Messages: msgs, Tables: tables}, true
}

func (c *compiler) recordTable(table string) {
	if _, ok := c.tableSeen[table]; ok {
		return
	}
	c.tableSeen[table] = struct{}{}
	c.tables = append(c.tables, table)
}

func (c *compiler) lookupSetMeta(table, name string) (setMeta, bool) {
	if m, ok := c.batchSets[setKey{table: table, name: name}]; ok {
		return m, true
	}
	return knownSetMeta(table, name)
}

func knownSetMeta(table, name string) (setMeta, bool) {
	switch table {
	case constants.NftTableSidecar:
		switch name {
		case constants.NftSetDynamicAllowV4,
			constants.NftSetUpstreamProxyV4,
			constants.NftSetTelemetryV4,
			constants.NftSetBlockedWebhookV4:
			return setMeta{hasTimeout: true}, true
		case constants.NftSetDynamicAllowV6,
			constants.NftSetUpstreamProxyV6,
			constants.NftSetTelemetryV6,
			constants.NftSetBlockedWebhookV6:
			return setMeta{isV6: true, hasTimeout: true}, true
		}
	case "opensandbox-fast-sandbox":
		switch name {
		case "dispatch_v4", "marking_v4", "mitm_input_v4":
			return setMeta{isV6: false, vmap: true}, true
		case "dispatch_v6", "marking_v6", "mitm_input_v6":
			return setMeta{isV6: true, vmap: true}, true
		case "mitm_gw_drop_v4":
			return setMeta{isV6: false, concatIPPair: true}, true
		case "mitm_gw_drop_v6":
			return setMeta{isV6: true, concatIPPair: true}, true
		case "doh_block_v4":
			return setMeta{isV6: false, interval: true}, true
		case "doh_block_v6":
			return setMeta{isV6: true, interval: true}, true
		case "upstream_proxy_v4":
			return setMeta{isV6: false, hasTimeout: true}, true
		case "upstream_proxy_v6":
			return setMeta{isV6: true, hasTimeout: true}, true
		case "quarantined_v4":
			return setMeta{isV6: false}, true
		case "quarantined_v6":
			return setMeta{isV6: true}, true
		}
		if strings.HasPrefix(name, "subj_") {
			switch {
			case strings.HasSuffix(name, "_allow_v4"), strings.HasSuffix(name, "_deny_v4"):
				return setMeta{isV6: false, interval: true}, true
			case strings.HasSuffix(name, "_allow_v6"), strings.HasSuffix(name, "_deny_v6"):
				return setMeta{isV6: true, interval: true}, true
			case strings.HasSuffix(name, "_dyn_v4"):
				return setMeta{isV6: false, hasTimeout: true}, true
			case strings.HasSuffix(name, "_dyn_v6"):
				return setMeta{isV6: true, hasTimeout: true}, true
			}
		}
	case "opensandbox_gateway_mitm":
		switch name {
		case "bypass_v4":
			return setMeta{isV6: false, concatIPPair: true}, true
		case "bypass_v6":
			return setMeta{isV6: true, concatIPPair: true}, true
		case "dnat_v4":
			return setMeta{isV6: false, dnatMap: true}, true
		case "dnat_v6":
			return setMeta{isV6: true, dnatMap: true}, true
		}
	case "opensandbox_gateway_dns":
		switch name {
		case "gateways_v4":
			return setMeta{isV6: false}, true
		case "gateways_v6":
			return setMeta{isV6: true}, true
		}
	}
	return setMeta{}, false
}

func (c *compiler) compileLine(line string) (bool, error) {
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[2] != "inet" {
		return false, nil
	}
	verb, obj, table, target := fields[0], fields[1], fields[3], fields[4]
	c.recordTable(table)

	switch {
	case verb == "add" && obj == "set":
		return c.compileAddSet(table, target, line)
	case verb == "delete" && obj == "set" && len(fields) == 5:
		return c.compileDelSet(table, target)
	case verb == "flush" && (obj == "set" || obj == "map") && len(fields) == 5:
		return c.compileFlushSet(table, target)
	case verb == "add" && obj == "chain":
		if len(fields) != 5 {
			return false, nil
		}
		return c.compileAddChain(table, target)
	case verb == "flush" && obj == "chain" && len(fields) == 5:
		return c.compileFlushChain(table, target)
	case verb == "delete" && obj == "chain" && len(fields) == 5:
		return c.compileDelChain(table, target)
	case (verb == "add" || verb == "delete") && obj == "element":
		return c.compileElementOp(verb == "add", table, target, line)
	case verb == "add" && obj == "rule":
		return c.compileAddRule(table, target, fields[5:])
	default:
		return false, nil
	}
}

func extractBraced(line string) (string, bool) {
	open := strings.IndexByte(line, '{')
	closeIdx := strings.LastIndexByte(line, '}')
	if open < 0 || closeIdx <= open || strings.TrimSpace(line[closeIdx+1:]) != "" {
		return "", false
	}
	return strings.TrimSpace(line[open+1 : closeIdx]), true
}

func (c *compiler) compileAddSet(table, name, line string) (bool, error) {
	body, ok := extractBraced(line)
	if !ok {
		return false, nil
	}
	var (
		isV6       bool
		haveType   bool
		interval   bool
		hasTimeout bool
		timeout    time.Duration
	)
	for _, part := range strings.Split(body, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		pf := strings.Fields(part)
		switch {
		case len(pf) == 2 && pf[0] == "type" && pf[1] == "ipv4_addr":
			isV6 = false
			haveType = true
		case len(pf) == 2 && pf[0] == "type" && pf[1] == "ipv6_addr":
			isV6 = true
			haveType = true
		case len(pf) == 2 && pf[0] == "flags" && pf[1] == "interval":
			interval = true
		case len(pf) == 2 && pf[0] == "flags" && pf[1] == "timeout":
			hasTimeout = true
		case len(pf) == 2 && pf[0] == "timeout" && strings.HasSuffix(pf[1], "s"):
			secs, err := strconv.Atoi(strings.TrimSuffix(pf[1], "s"))
			if err != nil || secs <= 0 {
				return false, fmt.Errorf("invalid set timeout %q", pf[1])
			}
			hasTimeout = true
			timeout = time.Duration(secs) * time.Second
		default:
			return false, nil
		}
	}
	if !haveType {
		return false, nil
	}

	c.nextSetID++
	setID := c.nextSetID
	c.batchSets[setKey{table: table, name: name}] = setMeta{
		id:         setID,
		isV6:       isV6,
		interval:   interval,
		hasTimeout: hasTimeout,
	}

	var flags uint32
	if interval {
		flags |= nftSetInterval
	}
	if hasTimeout {
		flags |= nftSetTimeout
	}
	keyType := uint32(nftDatatypeIPv4Addr)
	keyLen := uint32(4)
	if isV6 {
		keyType = nftDatatypeIPv6Addr
		keyLen = 16
	}

	attrs := []netlink.Attribute{
		{Type: nftaSetTable, Data: cstring(table)},
		{Type: nftaSetName, Data: cstring(name)},
		{Type: nftaSetFlags, Data: putUint32BE(flags)},
		{Type: nftaSetKeyType, Data: putUint32BE(keyType)},
		{Type: nftaSetKeyLen, Data: putUint32BE(keyLen)},
		{Type: nftaSetID, Data: putUint32BE(setID)},
	}
	if hasTimeout && timeout > 0 {
		attrs = append(attrs, netlink.Attribute{
			Type: nftaSetTimeout,
			Data: putUint64BE(uint64(timeout.Milliseconds())),
		})
	}
	udata := make([]byte, 0, 6)
	udata = append(udata, nftnlUdataSetKeyByteOrder, 4)
	udata = binary.NativeEndian.AppendUint32(udata, nftByteOrderBigEndian)
	attrs = append(attrs, netlink.Attribute{Type: nftaSetUserData, Data: udata})

	payload, err := netlink.MarshalAttributes(attrs)
	if err != nil {
		return false, err
	}
	c.msgs = append(c.msgs, netlink.Message{
		Header: netlink.Header{
			Type:  netlink.HeaderType((nfnlSubsysNftables << 8) | nftMsgNewSet),
			Flags: netlink.Request | netlink.Create,
		},
		Data: append(nfgenHeader(nfprotoInet, 0), payload...),
	})
	return true, nil
}

func (c *compiler) compileDelSet(table, name string) (bool, error) {
	payload, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: nftaSetTable, Data: cstring(table)},
		{Type: nftaSetName, Data: cstring(name)},
	})
	if err != nil {
		return false, err
	}
	c.msgs = append(c.msgs, netlink.Message{
		Header: netlink.Header{
			Type:  netlink.HeaderType((nfnlSubsysNftables << 8) | nftMsgDelSet),
			Flags: netlink.Request,
		},
		Data: append(nfgenHeader(nfprotoInet, 0), payload...),
	})
	return true, nil
}

func (c *compiler) compileFlushSet(table, name string) (bool, error) {
	payload, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: nftaSetElemListTable, Data: cstring(table)},
		{Type: nftaSetElemListSet, Data: cstring(name)},
	})
	if err != nil {
		return false, err
	}
	c.msgs = append(c.msgs, netlink.Message{
		Header: netlink.Header{
			Type:  netlink.HeaderType((nfnlSubsysNftables << 8) | nftMsgDelSetElem),
			Flags: netlink.Request,
		},
		Data: append(nfgenHeader(nfprotoInet, 0), payload...),
	})
	return true, nil
}

func (c *compiler) compileAddChain(table, name string) (bool, error) {
	payload, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: nftaChainTable, Data: cstring(table)},
		{Type: nftaChainName, Data: cstring(name)},
	})
	if err != nil {
		return false, err
	}
	c.msgs = append(c.msgs, netlink.Message{
		Header: netlink.Header{
			Type:  netlink.HeaderType((nfnlSubsysNftables << 8) | nftMsgNewChain),
			Flags: netlink.Request | netlink.Create,
		},
		Data: append(nfgenHeader(nfprotoInet, 0), payload...),
	})
	return true, nil
}

func (c *compiler) compileFlushChain(table, name string) (bool, error) {
	payload, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: nftaRuleTable, Data: cstring(table)},
		{Type: nftaRuleChain, Data: cstring(name)},
	})
	if err != nil {
		return false, err
	}
	c.msgs = append(c.msgs, netlink.Message{
		Header: netlink.Header{
			Type:  netlink.HeaderType((nfnlSubsysNftables << 8) | nftMsgDelRule),
			Flags: netlink.Request,
		},
		Data: append(nfgenHeader(nfprotoInet, 0), payload...),
	})
	return true, nil
}

func (c *compiler) compileDelChain(table, name string) (bool, error) {
	payload, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: nftaChainTable, Data: cstring(table)},
		{Type: nftaChainName, Data: cstring(name)},
	})
	if err != nil {
		return false, err
	}
	c.msgs = append(c.msgs, netlink.Message{
		Header: netlink.Header{
			Type:  netlink.HeaderType((nfnlSubsysNftables << 8) | nftMsgDelChain),
			Flags: netlink.Request,
		},
		Data: append(nfgenHeader(nfprotoInet, 0), payload...),
	})
	return true, nil
}

type rawElem struct {
	key         []byte
	val         []byte
	verdictJump string
	intervalEnd bool
	timeout     time.Duration
}

func (c *compiler) compileElementOp(isAdd bool, table, name, line string) (bool, error) {
	meta, known := c.lookupSetMeta(table, name)
	if !known {
		return false, nil
	}
	body, ok := extractBraced(line)
	if !ok || body == "" {
		return false, nil
	}
	if !isAdd && meta.interval {
		return false, nil
	}

	rawItems := strings.Split(body, ",")
	var elems []rawElem
	if meta.interval {
		var err error
		elems, err = encodeIntervalElements(rawItems, meta.isV6)
		if err != nil {
			return false, err
		}
	} else {
		elems = make([]rawElem, 0, len(rawItems))
		for _, item := range rawItems {
			el, ok, err := parseDiscreteElement(strings.TrimSpace(item), meta, isAdd)
			if err != nil {
				return false, err
			}
			if !ok {
				return false, nil
			}
			elems = append(elems, el)
		}
	}
	if len(elems) == 0 {
		return false, nil
	}

	msgType := uint16(nftMsgDelSetElem)
	flags := netlink.Request
	if isAdd {
		msgType = nftMsgNewSetElem
		flags |= netlink.Create
	}

	flushChunk := func(elemAttrs []netlink.Attribute) error {
		encodedList, err := netlink.MarshalAttributes(elemAttrs)
		if err != nil {
			return err
		}
		attrs := []netlink.Attribute{
			{Type: nftaSetElemListTable, Data: cstring(table)},
			{Type: nftaSetElemListSet, Data: cstring(name)},
			{Type: nftaSetElemListElements | nlaFNested, Data: encodedList},
		}
		if meta.id != 0 {
			attrs = append(attrs, netlink.Attribute{Type: nftaSetElemListSetID, Data: putUint32BE(meta.id)})
		}
		payload, err := netlink.MarshalAttributes(attrs)
		if err != nil {
			return err
		}
		c.msgs = append(c.msgs, netlink.Message{
			Header: netlink.Header{
				Type:  netlink.HeaderType((nfnlSubsysNftables << 8) | msgType),
				Flags: flags,
			},
			Data: append(nfgenHeader(nfprotoInet, 0), payload...),
		})
		return nil
	}

	var chunk []netlink.Attribute
	chunkBytes := 0
	for _, el := range elems {
		encoded, err := marshalSetElem(el)
		if err != nil {
			return false, err
		}
		attrLen := 4 + ((len(encoded) + 3) &^ 3)
		// Keep [start, intervalEnd] pairs together in the same message.
		if len(chunk) > 0 && !el.intervalEnd && chunkBytes+attrLen > maxSetElemListBytes {
			if err := flushChunk(chunk); err != nil {
				return false, err
			}
			chunk = chunk[:0]
			chunkBytes = 0
		}
		chunk = append(chunk, netlink.Attribute{
			Type: nftaListElem | nlaFNested,
			Data: encoded,
		})
		chunkBytes += attrLen
	}
	if len(chunk) > 0 {
		if err := flushChunk(chunk); err != nil {
			return false, err
		}
	}
	return true, nil
}

func marshalSetElem(el rawElem) ([]byte, error) {
	attrs := make([]netlink.Attribute, 0, 4)
	if el.intervalEnd {
		attrs = append(attrs, netlink.Attribute{
			Type: nftaSetElemFlags,
			Data: putUint32BE(nftSetElemIntervalEnd),
		})
	}
	keyData, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: nftaDataValue, Data: el.key},
	})
	if err != nil {
		return nil, err
	}
	attrs = append(attrs, netlink.Attribute{Type: nftaSetElemKey | nlaFNested, Data: keyData})

	if el.timeout > 0 {
		attrs = append(attrs, netlink.Attribute{
			Type: nftaSetElemTimeout,
			Data: putUint64BE(uint64(el.timeout.Milliseconds())),
		})
	}
	switch {
	case el.verdictJump != "":
		verdictAttrs, err := netlink.MarshalAttributes([]netlink.Attribute{
			{Type: nftaVerdictCode, Data: putUint32BE(nftJump)},
			{Type: nftaVerdictChain, Data: cstring(el.verdictJump)},
		})
		if err != nil {
			return nil, err
		}
		dataWrap, err := netlink.MarshalAttributes([]netlink.Attribute{
			{Type: nftaDataVerdict | nlaFNested, Data: verdictAttrs},
		})
		if err != nil {
			return nil, err
		}
		attrs = append(attrs, netlink.Attribute{Type: nftaSetElemData | nlaFNested, Data: dataWrap})
	case len(el.val) > 0:
		valData, err := netlink.MarshalAttributes([]netlink.Attribute{
			{Type: nftaDataValue, Data: el.val},
		})
		if err != nil {
			return nil, err
		}
		attrs = append(attrs, netlink.Attribute{Type: nftaSetElemData | nlaFNested, Data: valData})
	}
	return netlink.MarshalAttributes(attrs)
}

func parseDiscreteElement(item string, meta setMeta, isAdd bool) (rawElem, bool, error) {
	if item == "" {
		return rawElem{}, false, nil
	}
	switch {
	case meta.vmap:
		if isAdd {
			parts := strings.Fields(item)
			if len(parts) != 4 || parts[1] != ":" || parts[2] != "jump" {
				return rawElem{}, false, nil
			}
			key, err := parseIPBytes(parts[0], meta.isV6)
			if err != nil {
				return rawElem{}, false, err
			}
			return rawElem{key: key, verdictJump: parts[3]}, true, nil
		}
		key, err := parseIPBytes(item, meta.isV6)
		if err != nil {
			return rawElem{}, false, err
		}
		return rawElem{key: key}, true, nil

	case meta.dnatMap:
		if isAdd {
			parts := strings.Fields(item)
			if len(parts) != 5 || parts[1] != ":" || parts[3] != "." {
				return rawElem{}, false, nil
			}
			key, err := parseIPBytes(parts[0], meta.isV6)
			if err != nil {
				return rawElem{}, false, err
			}
			gw, err := parseIPBytes(parts[2], meta.isV6)
			if err != nil {
				return rawElem{}, false, err
			}
			port, err := strconv.ParseUint(parts[4], 10, 16)
			if err != nil || port == 0 {
				return rawElem{}, false, fmt.Errorf("invalid dnat port %q", parts[4])
			}
			// Concat values pad each field to a 4-byte nft register (u16 port + 2 zero bytes).
			val := make([]byte, len(gw)+4)
			copy(val, gw)
			binary.BigEndian.PutUint16(val[len(gw):len(gw)+2], uint16(port))
			return rawElem{key: key, val: val}, true, nil
		}
		key, err := parseIPBytes(item, meta.isV6)
		if err != nil {
			return rawElem{}, false, err
		}
		return rawElem{key: key}, true, nil

	case meta.concatIPPair:
		parts := strings.Fields(item)
		if len(parts) != 3 || parts[1] != "." {
			return rawElem{}, false, nil
		}
		a, err := parseIPBytes(parts[0], meta.isV6)
		if err != nil {
			return rawElem{}, false, err
		}
		b, err := parseIPBytes(parts[2], meta.isV6)
		if err != nil {
			return rawElem{}, false, err
		}
		key := make([]byte, 0, len(a)+len(b))
		key = append(key, a...)
		key = append(key, b...)
		return rawElem{key: key}, true, nil

	default:
		parts := strings.Fields(item)
		if len(parts) == 1 {
			key, err := parseIPBytes(parts[0], meta.isV6)
			if err != nil {
				return rawElem{}, false, err
			}
			return rawElem{key: key}, true, nil
		}
		if isAdd && meta.hasTimeout && len(parts) == 3 && parts[1] == "timeout" && strings.HasSuffix(parts[2], "s") {
			key, err := parseIPBytes(parts[0], meta.isV6)
			if err != nil {
				return rawElem{}, false, err
			}
			secs, err := strconv.Atoi(strings.TrimSuffix(parts[2], "s"))
			if err != nil || secs <= 0 {
				return rawElem{}, false, fmt.Errorf("invalid element timeout %q", parts[2])
			}
			return rawElem{key: key, timeout: time.Duration(secs) * time.Second}, true, nil
		}
		return rawElem{}, false, nil
	}
}

func parseIPBytes(raw string, wantV6 bool) ([]byte, error) {
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return nil, err
	}
	if addr.Zone() != "" {
		return nil, fmt.Errorf("unexpected zone in address %q", raw)
	}
	if wantV6 {
		if !addr.Is6() {
			return nil, fmt.Errorf("expected IPv6 address, got %q", raw)
		}
		a16 := addr.As16()
		return a16[:], nil
	}
	if !addr.Is4() {
		return nil, fmt.Errorf("expected IPv4 address, got %q", raw)
	}
	a4 := addr.As4()
	return a4[:], nil
}

type u128 struct {
	hi uint64
	lo uint64
}

func (a u128) cmp(b u128) int {
	if a.hi < b.hi {
		return -1
	}
	if a.hi > b.hi {
		return 1
	}
	if a.lo < b.lo {
		return -1
	}
	if a.lo > b.lo {
		return 1
	}
	return 0
}

func (a u128) addOne() u128 {
	lo := a.lo + 1
	hi := a.hi
	if lo == 0 {
		hi++
	}
	return u128{hi: hi, lo: lo}
}

func addrToU128(addr netip.Addr, isV6 bool) u128 {
	if isV6 {
		b := addr.As16()
		return u128{
			hi: binary.BigEndian.Uint64(b[0:8]),
			lo: binary.BigEndian.Uint64(b[8:16]),
		}
	}
	b := addr.As4()
	return u128{lo: uint64(binary.BigEndian.Uint32(b[:]))}
}

func u128ToBytes(v u128, isV6 bool) []byte {
	if isV6 {
		b := make([]byte, 16)
		binary.BigEndian.PutUint64(b[0:8], v.hi)
		binary.BigEndian.PutUint64(b[8:16], v.lo)
		return b
	}
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(v.lo))
	return b
}

func prefixToRange(raw string, isV6 bool) (start, end u128, err error) {
	var p netip.Prefix
	if strings.ContainsRune(raw, '/') {
		p, err = netip.ParsePrefix(raw)
		if err != nil {
			return u128{}, u128{}, err
		}
		if !p.IsValid() || p.Addr().Is6() != isV6 {
			return u128{}, u128{}, fmt.Errorf("prefix %q family mismatch", raw)
		}
		p = p.Masked()
	} else {
		addr, parseErr := netip.ParseAddr(raw)
		if parseErr != nil {
			return u128{}, u128{}, parseErr
		}
		if addr.Zone() != "" || addr.Is6() != isV6 {
			return u128{}, u128{}, fmt.Errorf("address %q family mismatch", raw)
		}
		bits := 32
		if isV6 {
			bits = 128
		}
		p = netip.PrefixFrom(addr, bits)
	}

	start = addrToU128(p.Addr(), isV6)
	if !isV6 {
		hostBits := uint(32 - p.Bits())
		var mask uint64
		if hostBits == 32 {
			mask = 0xffffffff
		} else if hostBits > 0 {
			mask = (uint64(1) << hostBits) - 1
		}
		end = u128{lo: start.lo | mask}
		return start, end, nil
	}
	hostBits := uint(128 - p.Bits())
	switch {
	case hostBits == 0:
		end = start
	case hostBits < 64:
		mask := (uint64(1) << hostBits) - 1
		end = u128{hi: start.hi, lo: start.lo | mask}
	case hostBits == 64:
		end = u128{hi: start.hi, lo: ^uint64(0)}
	case hostBits < 128:
		hiMask := (uint64(1) << (hostBits - 64)) - 1
		end = u128{hi: start.hi | hiMask, lo: ^uint64(0)}
	default:
		end = u128{hi: ^uint64(0), lo: ^uint64(0)}
	}
	return start, end, nil
}

func encodeIntervalElements(items []string, isV6 bool) ([]rawElem, error) {
	type ipRange struct {
		start u128
		end   u128
	}
	ranges := make([]ipRange, 0, len(items))
	for _, raw := range items {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		s, e, err := prefixToRange(raw, isV6)
		if err != nil {
			return nil, err
		}
		ranges = append(ranges, ipRange{start: s, end: e})
	}
	if len(ranges) == 0 {
		return nil, nil
	}
	sort.Slice(ranges, func(i, j int) bool {
		if d := ranges[i].start.cmp(ranges[j].start); d != 0 {
			return d < 0
		}
		return ranges[i].end.cmp(ranges[j].end) > 0
	})

	maxVal := u128{lo: 0xffffffff}
	if isV6 {
		maxVal = u128{hi: ^uint64(0), lo: ^uint64(0)}
	}

	merged := make([]ipRange, 0, len(ranges))
	cur := ranges[0]
	for _, r := range ranges[1:] {
		// Merge adjacent intervals so nft_rbtree does not collide on end+1 == next.start.
		if cur.end.cmp(maxVal) == 0 || r.start.cmp(cur.end.addOne()) <= 0 {
			if r.end.cmp(cur.end) > 0 {
				cur.end = r.end
			}
			continue
		}
		merged = append(merged, cur)
		cur = r
	}
	merged = append(merged, cur)

	out := make([]rawElem, 0, len(merged)*2)
	for _, r := range merged {
		out = append(out, rawElem{key: u128ToBytes(r.start, isV6)})
		if r.end.cmp(maxVal) < 0 {
			out = append(out, rawElem{
				key:         u128ToBytes(r.end.addOne(), isV6),
				intervalEnd: true,
			})
		}
	}
	return out, nil
}

func (c *compiler) compileAddRule(table, chain string, tokens []string) (bool, error) {
	exprs, ok, err := c.compileRuleExprs(table, tokens)
	if err != nil || !ok {
		return ok, err
	}
	exprAttrs := make([]netlink.Attribute, len(exprs))
	for i, e := range exprs {
		exprAttrs[i] = netlink.Attribute{
			Type: nftaListElem | nlaFNested,
			Data: e,
		}
	}
	encodedExprs, err := netlink.MarshalAttributes(exprAttrs)
	if err != nil {
		return false, err
	}
	payload, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: nftaRuleTable, Data: cstring(table)},
		{Type: nftaRuleChain, Data: cstring(chain)},
		{Type: nftaRuleExpressions | nlaFNested, Data: encodedExprs},
	})
	if err != nil {
		return false, err
	}
	c.msgs = append(c.msgs, netlink.Message{
		Header: netlink.Header{
			Type:  netlink.HeaderType((nfnlSubsysNftables << 8) | nftMsgNewRule),
			Flags: netlink.Request | netlink.Create | nlmFAppend,
		},
		Data: append(nfgenHeader(nfprotoInet, 0), payload...),
	})
	return true, nil
}

func (c *compiler) compileRuleExprs(table string, tokens []string) ([][]byte, bool, error) {
	switch {
	case len(tokens) == 1 && (tokens[0] == "drop" || tokens[0] == "accept"):
		v, err := exprVerdict(tokens[0])
		return [][]byte{v}, true, err

	case len(tokens) == 4 && tokens[0] == "meta" && tokens[1] == "mark" && tokens[2] == "set":
		mark, ok := parseHexMark(tokens[3])
		if !ok {
			return nil, false, nil
		}
		exprs, err := exprSetMark(mark)
		return exprs, true, err

	case len(tokens) >= 4 && (tokens[0] == "ip" || tokens[0] == "ip6") && tokens[1] == "daddr" && strings.HasPrefix(tokens[2], "@"):
		isV6 := tokens[0] == "ip6"
		setName := strings.TrimPrefix(tokens[2], "@")
		actionExprs, ok, err := compileActionTokens(tokens[3:])
		if err != nil || !ok {
			return nil, ok, err
		}
		matchExprs, err := c.exprMatchDaddrSet(table, setName, isV6)
		if err != nil {
			return nil, false, err
		}
		return append(matchExprs, actionExprs...), true, nil

	case len(tokens) == 6 && tokens[0] == "ct" && tokens[1] == "original" &&
		(tokens[2] == "ip" || tokens[2] == "ip6") && tokens[3] == "daddr" &&
		strings.HasPrefix(tokens[4], "@") && (tokens[5] == "drop" || tokens[5] == "accept"):
		isV6 := tokens[2] == "ip6"
		setName := strings.TrimPrefix(tokens[4], "@")
		ctExpr, err := exprCtOriginalDstIP(isV6)
		if err != nil {
			return nil, false, err
		}
		lookupExpr, err := c.exprLookup(table, setName)
		if err != nil {
			return nil, false, err
		}
		vExpr, err := exprVerdict(tokens[5])
		if err != nil {
			return nil, false, err
		}
		return [][]byte{ctExpr, lookupExpr, vExpr}, true, nil

	default:
		return nil, false, nil
	}
}

func compileActionTokens(tokens []string) ([][]byte, bool, error) {
	if len(tokens) == 1 && (tokens[0] == "drop" || tokens[0] == "accept") {
		v, err := exprVerdict(tokens[0])
		return [][]byte{v}, true, err
	}
	if len(tokens) == 4 && tokens[0] == "meta" && tokens[1] == "mark" && tokens[2] == "set" {
		mark, ok := parseHexMark(tokens[3])
		if !ok {
			return nil, false, nil
		}
		exprs, err := exprSetMark(mark)
		return exprs, true, err
	}
	return nil, false, nil
}

func parseHexMark(s string) (uint32, bool) {
	v, err := strconv.ParseUint(s, 0, 32)
	if err != nil {
		return 0, false
	}
	return uint32(v), true
}

func (c *compiler) exprMatchDaddrSet(table, setName string, isV6 bool) ([][]byte, error) {
	nfproto := byte(nfprotoIPv4)
	offset := uint32(16)
	length := uint32(4)
	if isV6 {
		nfproto = nfprotoIPv6
		offset = 24
		length = 16
	}
	metaExpr, err := marshalExpr("meta", []netlink.Attribute{
		{Type: nftaMetaKey, Data: putUint32BE(nftMetaNFProto)},
		{Type: nftaMetaDreg, Data: putUint32BE(nftReg1)},
	})
	if err != nil {
		return nil, err
	}
	cmpData, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: nftaDataValue, Data: []byte{nfproto}},
	})
	if err != nil {
		return nil, err
	}
	cmpExpr, err := marshalExpr("cmp", []netlink.Attribute{
		{Type: nftaCmpSreg, Data: putUint32BE(nftReg1)},
		{Type: nftaCmpOp, Data: putUint32BE(nftCmpEq)},
		{Type: nftaCmpData | nlaFNested, Data: cmpData},
	})
	if err != nil {
		return nil, err
	}
	payloadExpr, err := marshalExpr("payload", []netlink.Attribute{
		{Type: nftaPayloadDreg, Data: putUint32BE(nftReg1)},
		{Type: nftaPayloadBase, Data: putUint32BE(nftPayloadNetworkHeader)},
		{Type: nftaPayloadOffset, Data: putUint32BE(offset)},
		{Type: nftaPayloadLen, Data: putUint32BE(length)},
	})
	if err != nil {
		return nil, err
	}
	lookupExpr, err := c.exprLookup(table, setName)
	if err != nil {
		return nil, err
	}
	return [][]byte{metaExpr, cmpExpr, payloadExpr, lookupExpr}, nil
}

func exprCtOriginalDstIP(isV6 bool) ([]byte, error) {
	key := uint32(nftCtDstIP)
	if isV6 {
		key = nftCtDstIP6
	}
	return marshalExpr("ct", []netlink.Attribute{
		{Type: nftaCtDreg, Data: putUint32BE(nftReg1)},
		{Type: nftaCtKey, Data: putUint32BE(key)},
		{Type: nftaCtDirection, Data: []byte{ipCtDirOriginal}}, // NLA_U8 in nft_ct_policy
	})
}

func (c *compiler) exprLookup(table, setName string) ([]byte, error) {
	attrs := []netlink.Attribute{
		{Type: nftaLookupSreg, Data: putUint32BE(nftReg1)},
		{Type: nftaLookupSet, Data: cstring(setName)},
	}
	if m, ok := c.batchSets[setKey{table: table, name: setName}]; ok && m.id != 0 {
		attrs = append(attrs, netlink.Attribute{Type: nftaLookupSetID, Data: putUint32BE(m.id)})
	}
	return marshalExpr("lookup", attrs)
}

func exprSetMark(mark uint32) ([][]byte, error) {
	markBytes := binary.NativeEndian.AppendUint32(nil, mark)
	immData, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: nftaDataValue, Data: markBytes},
	})
	if err != nil {
		return nil, err
	}
	immExpr, err := marshalExpr("immediate", []netlink.Attribute{
		{Type: nftaImmediateDreg, Data: putUint32BE(nftReg1)},
		{Type: nftaImmediateData | nlaFNested, Data: immData},
	})
	if err != nil {
		return nil, err
	}
	metaExpr, err := marshalExpr("meta", []netlink.Attribute{
		{Type: nftaMetaKey, Data: putUint32BE(nftMetaMark)},
		{Type: nftaMetaSreg, Data: putUint32BE(nftReg1)},
	})
	if err != nil {
		return nil, err
	}
	return [][]byte{immExpr, metaExpr}, nil
}

func exprVerdict(action string) ([]byte, error) {
	code := uint32(nfDrop)
	if action == "accept" {
		code = nfAccept
	}
	verdictAttrs, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: nftaVerdictCode, Data: putUint32BE(code)},
	})
	if err != nil {
		return nil, err
	}
	immData, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: nftaDataVerdict | nlaFNested, Data: verdictAttrs},
	})
	if err != nil {
		return nil, err
	}
	return marshalExpr("immediate", []netlink.Attribute{
		{Type: nftaImmediateDreg, Data: putUint32BE(nftRegVerdict)},
		{Type: nftaImmediateData | nlaFNested, Data: immData},
	})
}

func marshalExpr(name string, dataAttrs []netlink.Attribute) ([]byte, error) {
	data, err := netlink.MarshalAttributes(dataAttrs)
	if err != nil {
		return nil, err
	}
	return netlink.MarshalAttributes([]netlink.Attribute{
		{Type: nftaExprName, Data: cstring(name)},
		{Type: nftaExprData | nlaFNested, Data: data},
	})
}

func cstring(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

func putUint32BE(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}

func putUint64BE(v uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, v)
	return b
}
