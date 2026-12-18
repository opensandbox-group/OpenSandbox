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

import "github.com/alibaba/opensandbox/nodeagent/pkg/api"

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

// BodyBytes reserves the retained payload and encoding workspace together.
// Sinks can encode concurrently before acquiring their write lock. Holding
// this reservation through acknowledgement also covers their output buffers.
func BodyBytes(capacity int64) int64 {
	return FixedBytes + BodyCopies*capacity
}

// ContainerLogBytes reserves body storage for truncation/continuation markers
// and append growth. Tokens and metadata still need their admission charge.
func ContainerLogBytes(maxLineBytes int64) int64 {
	return BodyBytes(2 * (maxLineBytes + 256))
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
