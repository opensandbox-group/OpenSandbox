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

// Package containment owns persistent sidecar scan isolation, independently of revision fencing.
package containment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
)

const Table = constants.NftTableContainment
const Mark = constants.ContainmentMarkValue

type Runner func(context.Context, string, ...string) ([]byte, error)
type Fence struct {
	run  Runner
	text string
}

func New(ports []uint16, run Runner) (*Fence, error) {
	if len(ports) > 64 {
		return nil, errors.New("at most 64 containment ingress ports")
	}
	ports = slices.Clone(ports)
	slices.Sort(ports)
	ports = slices.Compact(ports)
	for _, p := range ports {
		if p == 0 {
			return nil, errors.New("invalid containment ingress port")
		}
	}
	if run == nil {
		run = Run
	}
	var b strings.Builder
	fmt.Fprintf(&b, "table inet %s {\ncomment \"opensandbox containment v1\"\n", Table)
	for _, hook := range []string{"input", "output", "forward"} {
		fmt.Fprintf(&b, "chain %s {\ntype filter hook %s priority -150; policy drop;\n", hook, hook)
		switch hook {
		case "input":
			b.WriteString("ip6 hoplimit 255 icmpv6 type 135 accept\nip6 hoplimit 255 icmpv6 type 136 accept\n")
			b.WriteString("iifname \"lo\" accept\nct mark 0x10 accept\nct mark 0x8 accept\n")
			for _, p := range ports {
				fmt.Fprintf(&b, "tcp dport %d ct direction original accept\n", p)
			}
		case "output":
			b.WriteString("ip6 hoplimit 255 icmpv6 type 135 accept\nip6 hoplimit 255 icmpv6 type 136 accept\n")
			b.WriteString("oifname \"lo\" accept\nmeta mark 0x10 ct mark set 0x10 accept\nmeta mark 0x8 ct mark set 0x8 accept\n")
			for _, p := range ports {
				fmt.Fprintf(&b, "meta l4proto tcp ct direction reply ct original proto-dst %d accept\n", p)
			}
		}
		b.WriteString("}\n")
	}
	b.WriteString("}\n")
	return &Fence{run: run, text: b.String()}, nil
}

func Run(ctx context.Context, script string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "nft", args...)
	cmd.Stdin = strings.NewReader(script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(string(out))
		}
		return nil, fmt.Errorf("containment nft: %w (%s)", err, detail)
	}
	return out, nil
}

// Present positively distinguishes absence from observation failure. An existing
// table must match the complete expected fence; it is never deleted during recovery.
func (f *Fence) Present(ctx context.Context) (bool, error) {
	data, err := f.run(ctx, "", "-j", "list", "tables", "inet")
	if err != nil {
		return false, err
	}
	var doc struct{ NFTables []json.RawMessage }
	if err := json.Unmarshal(data, &doc); err != nil {
		return false, err
	}
	if doc.NFTables == nil {
		return false, errors.New("invalid containment table inventory")
	}
	found := false
	for _, entry := range doc.NFTables {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(entry, &object); err != nil {
			return false, err
		}
		if table, ok := object["table"]; ok {
			var v struct{ Family, Name string }
			if err := json.Unmarshal(table, &v); err != nil {
				return false, err
			}
			if v.Family == "" || v.Name == "" {
				return false, errors.New("invalid table inventory entry")
			}
			if v.Family == "inet" && v.Name == Table {
				found = true
			}
		} else if _, ok := object["metainfo"]; !ok {
			return false, errors.New("unknown table inventory entry")
		}
	}
	if found {
		text, err := f.run(ctx, "", "-nn", "-y", "list", "table", "inet", Table)
		if err != nil {
			return false, err
		}
		if normalize(string(text)) != normalize(f.text) {
			return false, errors.New("containment readback mismatch")
		}
		return true, nil
	}
	return false, nil
}

// Ensure resolves a possibly committed transaction by readback, never by stderr.
func (f *Fence) Ensure(ctx context.Context) error {
	_, applyErr := f.run(ctx, "add table inet "+Table+"\ndelete table inet "+Table+"\n"+f.text, "-f", "-")
	present, err := f.Present(ctx)
	if err == nil && present {
		return nil
	}
	return fmt.Errorf("containment not confirmed: %w", errors.Join(applyErr, err, errors.New("expected containment table")))
}

func normalize(s string) string {
	// nft terminates statements with a newline or semicolon. Keep those
	// boundaries when comparing rules, even if their tokens are identical.
	var statements []string
	for statement := range strings.SplitSeq(strings.ReplaceAll(s, ";", "\n"), "\n") {
		fields := strings.Fields(statement)
		if len(fields) > 0 {
			statements = append(statements, normalizeStatement(fields))
		}
	}
	return strings.Join(statements, "\n")
}

func normalizeStatement(fields []string) string {
	for i, v := range fields {
		if i >= 2 && fields[i-2] == "ct" && fields[i-1] == "direction" {
			switch v {
			case "original":
				fields[i] = "0"
			case "reply":
				fields[i] = "1"
			}
		}
		if i >= 2 && fields[i-2] == "meta" && fields[i-1] == "l4proto" {
			switch v {
			case "tcp":
				fields[i] = "6"
			case "udp":
				fields[i] = "17"
			case "ipv6-icmp":
				fields[i] = "58"
			}
		}
		if strings.HasPrefix(v, "0x") {
			if n, err := strconv.ParseUint(v[2:], 16, 32); err == nil {
				fields[i] = strconv.FormatUint(n, 10)
			}
		}
	}
	return strings.Join(fields, " ")
}
