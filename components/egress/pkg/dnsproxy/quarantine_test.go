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

package dnsproxy

import (
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
	"net"
	"net/netip"
	"testing"
)

func TestQuarantineRefusesBeforeInfraResolution(t *testing.T) {
	p := &Proxy{}
	p.SetQuarantined(true)
	for _, name := range []string{"collector.example.", "sandbox.host.local.", "ordinary.example."} {
		q := new(dns.Msg)
		q.SetQuestion(name, dns.TypeA)
		w := &fakeRespWriter{}
		p.serveDNS(w, q)
		require.Len(t, w.msgs, 1)
		require.Equal(t, dns.RcodeRefused, w.msgs[0].Rcode)
	}
}

func TestSubjectQuarantineRefusesBeforeInfraResolution(t *testing.T) {
	p := &Proxy{}
	p.SetInfraDomain("collector.example", func(string, []nftables.ResolvedIP) { t.Fatal("quarantined query resolved") })
	p.SetQueryQuarantineSelector(func(netip.Addr) bool { return true })
	for _, name := range []string{"collector.example.", "ordinary.example."} {
		q := new(dns.Msg)
		q.SetQuestion(name, dns.TypeA)
		w := &fakeRespWriter{remote: &net.UDPAddr{IP: net.ParseIP("198.18.1.2"), Port: 53000}}
		p.serveDNS(w, q)
		require.Len(t, w.msgs, 1)
		require.Equal(t, dns.RcodeRefused, w.msgs[0].Rcode)
	}
}
