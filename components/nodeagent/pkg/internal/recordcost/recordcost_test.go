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
	"encoding/json"
	"strings"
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

func TestRoundedAppendCapBoundsGoAppendAllocator(t *testing.T) {
	buf := make([]byte, 65537)
	for n := 0; n <= 4096; n++ {
		if got, want := int64(cap(append([]byte(nil), buf[:n]...))), RoundedAppendCap(int64(n)); got > want {
			t.Fatalf("n=%d: append cap=%d exceeds RoundedAppendCap=%d", n, got, want)
		}
	}
	for n := 4096; n <= 65536; n += 64 {
		if got, want := int64(cap(append([]byte(nil), buf[:n]...))), RoundedAppendCap(int64(n)); got > want {
			t.Fatalf("n=%d: append cap=%d exceeds RoundedAppendCap=%d", n, got, want)
		}
	}
	for _, n := range []int{32769, 40960, 65537} {
		if got, want := int64(cap(append([]byte(nil), buf[:n]...))), RoundedAppendCap(int64(n)); got > want {
			t.Fatalf("n=%d: append cap=%d exceeds RoundedAppendCap=%d", n, got, want)
		}
	}
}

func TestJSONStringContentLenMatchesJSONMarshal(t *testing.T) {
	cases := []string{
		"",
		"/var/log/pods/ns_pod_uid/sandbox/0.log",
		"/tmp/" + strings.Repeat("&", 240) + "/" + strings.Repeat("&", 240),
		"<>&\"\\\x00\x1f\b\f\n\t\r",
		"line\u2028sep\u2029中文🚀",
		string([]byte{0xff, 'a', 0xfe}),
	}
	for b := 0; b <= 0xff; b++ {
		cases = append(cases, string([]byte{byte(b)}))
	}
	for _, input := range cases {
		encoded, err := json.Marshal(input)
		if err != nil {
			t.Fatalf("json.Marshal(%q) error: %v", input, err)
		}
		want := int64(len(encoded) - 2)
		if got := JSONStringContentLen(input); got != want {
			t.Fatalf("JSONStringContentLen(%q)=%d, want %d (encoded=%s)", input, got, want, encoded)
		}
	}
	sample := "/tmp/a&b<c>d\"e\\f\u2028中文"
	if allocs := testing.AllocsPerRun(100, func() { _ = JSONStringContentLen(sample) }); allocs != 0 {
		t.Fatalf("JSONStringContentLen allocates: %g allocs/run", allocs)
	}
}

func TestContainerLogBytesIncludesSingleSpanOverhead(t *testing.T) {
	base := ContainerLogBytes(1024, "/var/log/pods", "node-1", "prod-a")
	if base <= 12288 {
		t.Fatalf("ContainerLogBytes(1024)=%d must exceed body-only 12288 budget", base)
	}
	longer := ContainerLogBytes(1024, "/var/log/pods/"+strings.Repeat("a", 400), "node-1", "prod-a")
	if longer <= base {
		t.Fatalf("ContainerLogBytes did not scale with logRoot length: base=%d longer=%d", base, longer)
	}
	plain := ContainerLogBytes(1024, "/tmp/"+strings.Repeat("a", 240)+"/"+strings.Repeat("a", 240), "node-1", "prod-a")
	escaped := ContainerLogBytes(1024, "/tmp/"+strings.Repeat("&", 240)+"/"+strings.Repeat("&", 240), "node-1", "prod-a")
	if escaped <= plain {
		t.Fatalf("ContainerLogBytes did not account for JSON escaping: plain=%d escaped=%d", plain, escaped)
	}
}
