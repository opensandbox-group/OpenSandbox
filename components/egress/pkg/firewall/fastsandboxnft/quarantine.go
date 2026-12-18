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

package fastsandboxnft

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
)

func quarantineSet(ip netip.Addr) string {
	if ip.Is4() {
		return "quarantined_v4"
	}
	return "quarantined_v6"
}
func writeQuarantineElement(b *strings.Builder, verb string, ip netip.Addr) {
	fmt.Fprintf(b, "%s element inet %s %s { %s }\n", verb, TableName, quarantineSet(ip), ip)
}

// Restored slots can have an owner before its binding is replayed.
func (a *Applier) checkQuarantineOwner(s subject.Subject, ip netip.Addr) error {
	if err := validateQuarantineAddress(ip); err != nil {
		return err
	}
	for owner, held := range a.quarantined {
		if held == ip && owner != s {
			return fmt.Errorf("slot %s is quarantined for subject %s", ip, owner)
		}
	}
	return nil
}

func validateQuarantineAddress(ip netip.Addr) error {
	if !ip.IsValid() || ip.Zone() != "" {
		return fmt.Errorf("invalid quarantine slot address %q", ip)
	}
	return nil
}

func (a *Applier) writeQuarantineHeader(b *strings.Builder, omit *subject.Subject) error {
	for _, fam := range []string{"4", "6"} {
		fmt.Fprintf(b, "add set inet %s quarantined_v%s { type ipv%s_addr; }\n", TableName, fam, fam)
	}
	for _, hook := range []string{"input", "forward", "output"} {
		chain := "quarantine_" + map[string]string{"input": "in", "forward": "fwd", "output": "out"}[hook]
		fmt.Fprintf(b, "add chain inet %s %s { type filter hook %s priority -150; policy accept; }\n", TableName, chain, hook)
		for _, fam := range []string{"4", "6"} {
			proto := "ip"
			if fam == "6" {
				proto = "ip6"
			}
			for _, direction := range []string{"saddr", "daddr"} {
				fmt.Fprintf(b, "add rule inet %s %s %s %s @quarantined_v%s counter drop comment \"subject quarantine\"\n", TableName, chain, proto, direction, fam)
			}
		}
	}
	subjects := make([]subject.Subject, 0, len(a.quarantined))
	for s := range a.quarantined {
		subjects = append(subjects, s)
	}
	sort.Slice(subjects, func(i, j int) bool { return subjects[i] < subjects[j] })
	owners := make(map[netip.Addr]subject.Subject, len(subjects))
	for _, s := range subjects {
		ip := a.quarantined[s]
		if err := validateQuarantineAddress(ip); err != nil {
			return err
		}
		if owner, exists := owners[ip]; exists {
			return fmt.Errorf("quarantine slot %s has multiple owners: %s and %s", ip, owner, s)
		}
		owners[ip] = s
		if omit == nil || s != *omit {
			writeQuarantineElement(b, "add", ip)
		}
	}
	return nil
}

// Quarantine commits source/destination isolation and lease revocation together.
// The caller persists intent first and serializes this with lifecycle changes.
func (a *Applier) Quarantine(ctx context.Context, s subject.Subject) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.opts.SubjectQuarantine {
		return fmt.Errorf("subject quarantine disabled")
	}
	inst, ok := a.subjects[s]
	if !ok {
		return ErrUnknownSubject
	}
	if err := a.checkQuarantineOwner(s, inst.att.IP); err != nil {
		return err
	}
	var b strings.Builder
	writeQuarantineElement(&b, "add", inst.att.IP)
	for _, fam := range []string{"v4", "v6"} {
		fmt.Fprintf(&b, "flush set inet %s %s\n", TableName, dynSetName(s, fam))
	}
	if _, err := a.run(ctx, b.String()); err != nil {
		telemetry.RecordNftablesUpdateFailed(telemetry.NftOpQuarantine)
		return err
	}
	a.quarantined[s] = inst.att.IP
	delete(a.states, s)
	telemetry.RecordNftablesUpdate()
	return nil
}

// ClearQuarantine completes terminal retirement after durable marker deletion.
func (a *Applier) ClearQuarantine(ctx context.Context, s subject.Subject) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	ip, ok := a.quarantined[s]
	if !ok {
		return nil
	}
	if err := validateQuarantineAddress(ip); err != nil {
		return err
	}
	var b strings.Builder
	writeQuarantineElement(&b, "delete", ip)
	if _, err := a.run(ctx, b.String()); err != nil {
		return err
	}
	delete(a.quarantined, s)
	return nil
}
