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

// Package recordcost estimates outstanding record memory for admission.
package recordcost

import (
	"unicode/utf8"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
)

// FixedBytes covers record scaffolding: delivery, queue and batch slots,
// acknowledgement, small map headers, and Source bookkeeping. Process-wide
// runtime memory and the minimum GC heap need separate container headroom.
const FixedBytes int64 = 2048

// BodyCopies reserves the payload and concurrently encoded output, then
// allows their size again for growth between collections at GOGC=100.
// This is a peak estimate, not a GC or process memory limit.
const BodyCopies int64 = 4

// Source spans, token bytes, decoded ACK spans and matching/rollback scratch
// need up to four token-sized allowances. Double that for default-GC growth.
const tokenCopies int64 = 8

// MinVMConsoleQueueBytes leaves room for the built-in token and stream
// identity in addition to fixed bookkeeping before allocating a payload.
const MinVMConsoleQueueBytes int64 = 4 << 10

// ContainerLogMaxMarkerBytes covers the worst-case continuation, truncation,
// and terminal markers added to a single container-log record body.
const ContainerLogMaxMarkerBytes int64 = 256

// RoundedAppendCap returns a conservative upper bound on the backing capacity
// Go allocates when growing a byte slice via append([]byte(nil), ...) or
// json.Marshal. Preallocated make([]byte, 0, n) slices have exact capacity n
// and do not need this rounding.
func RoundedAppendCap(length int64) int64 {
	if length <= 0 {
		return 0
	}
	if length <= 32<<10 {
		return min(int64(32<<10), length+length/4+32)
	}
	const page = int64(8 << 10)
	return ((length + page - 1) / page) * page
}

// TokenBytes charges the retained token JSON buffer and its ACK/GC workspace.
func TokenBytes(jsonLen int64) int64 {
	return tokenCopies * RoundedAppendCap(jsonLen)
}

// JSONStringContentLen returns the encoded byte length of s inside a JSON
// string literal produced by encoding/json (excluding surrounding quotes),
// without allocating.
func JSONStringContentLen(s string) int64 {
	var n int64
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b == '\\' || b == '"' || b == '\b' || b == '\f' || b == '\n' || b == '\t' || b == '\r' {
				n += 2
			} else if b < 0x20 || b == '<' || b == '>' || b == '&' {
				n += 6
			} else {
				n++
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size == 1) || r == '\u2028' || r == '\u2029' {
			n += 6
		} else {
			n += int64(size)
		}
		i += size
	}
	return n
}

// BodyBytes reserves the retained payload and encoding workspace together.
// Sinks can encode concurrently before acquiring their write lock. Holding
// this reservation through acknowledgement also covers their output buffers.
func BodyBytes(capacity int64) int64 {
	return FixedBytes + BodyCopies*capacity
}

// ContainerLogBytes reserves a single container-log record including its
// preallocated body markers, encoding workspace, and baseline single-span
// token, resource, attribute, and metadata overhead. It uses the JSON-encoded
// logRoot length for the AckToken budget and the raw length for Attributes
// and Metadata.
func ContainerLogBytes(maxLineBytes int64, logRoot, nodeName, clusterID string) int64 {
	if maxLineBytes < 0 {
		maxLineBytes = 0
	}
	const (
		maxNamespace       int64 = 63
		maxPodName         int64 = 253
		maxPodUID          int64 = 36
		maxContainer       int64 = 63
		maxSandboxID       int64 = 253
		maxLogFileName     int64 = 255
		maxLogFileNameJSON int64 = maxLogFileName * 6
	)
	rawLogDirLen := int64(len(logRoot)) + 1 + maxNamespace + 1 + maxPodName + 1 + maxPodUID + 1 + maxContainer
	rawPathLen := rawLogDirLen + 1 + maxLogFileName
	jsonPathLen := JSONStringContentLen(logRoot) + 1 + maxNamespace + 1 + maxPodName + 1 + maxPodUID + 1 + maxContainer + 1 + maxLogFileNameJSON

	bodyCost := BodyBytes(maxLineBytes + ContainerLogMaxMarkerBytes)
	tokenCost := TokenBytes(512 + jsonPathLen)
	idsCost := int64(288)
	resourceCost := maxSandboxID + maxNamespace + maxPodName + maxPodUID + maxContainer + int64(len(clusterID)) + int64(len(nodeName))
	attributesCost := int64(3*64+47) + rawPathLen
	metadataCost := int64(64+13) + rawLogDirLen
	return bodyCost + tokenCost + idsCost + resourceCost + attributesCost + metadataCost
}

// Delivery counts backing capacities, string data, and map growth. Tokens
// need room for their retained bytes, Source spans, decoded ACK spans and
// strings, and matching/rollback scratch. These allowances also cover growth
// between collections at GOGC=100; live-heap measurements alone miss it.
// The token encoding remains owned by the Source.
func Delivery(delivery *api.Delivery) int64 {
	r := delivery.Record.Resource
	t := delivery.AckToken
	size := BodyBytes(int64(cap(delivery.Record.Body))) + tokenCopies*int64(cap(t.Value))
	size += int64(len(delivery.RecordID) + len(t.ID) + len(t.Source) + len(t.StreamRef.ID) + len(t.StreamRef.Kind))
	size += int64(len(r.SandboxID) + len(r.ClusterName) + len(r.Namespace) + len(r.PodName) + len(r.PodUID) + len(r.NodeName) + len(r.Container))
	for key, value := range delivery.Record.Attributes {
		size += 64 + int64(len(key)+len(value))
	}
	for key, value := range delivery.Metadata {
		size += 64 + int64(len(key)+len(value))
	}
	return size
}
