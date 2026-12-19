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

package recordcost

import (
	"testing"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
)

func TestDeliveryChargesBackingStorageAndWorkspace(t *testing.T) {
	delivery := &api.Delivery{Record: api.Record{Body: make([]byte, 1, 1<<20)}, AckToken: api.AckToken{Value: make([]byte, 1, 1024)}}
	if got, want := Delivery(delivery), FixedBytes+4*(1<<20)+8*1024; got != want {
		t.Fatalf("cost=%d, want retained storage, encoding/ACK workspace and default-GC growth %d", got, want)
	}
	beforeMaps := Delivery(delivery)
	delivery.Record.Attributes = map[string]string{"stream": "stdout"}
	delivery.Metadata = api.StreamMetadata{"log-directory": "/var/log/pods/ns_pod_uid/sandbox"}
	if got, want := Delivery(delivery)-beforeMaps, int64(2*64+len("stream")+len("stdout")+len("log-directory")+len("/var/log/pods/ns_pod_uid/sandbox")); got != want {
		t.Fatalf("map/string cost=%d, want %d", got, want)
	}
	if got := testing.AllocsPerRun(100, func() { Delivery(delivery) }); got != 0 {
		t.Fatalf("estimator allocates: %g allocations per call", got)
	}
}
