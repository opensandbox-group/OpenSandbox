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

package iptables

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestMeshCompatNftScriptWithMitm(t *testing.T) {
	s := meshCompatNftScript(MeshCompatConfig{
		DNSPort:      15353,
		MeshProxyUID: 1337,
		MitmPort:     18081,
		MitmUID:      10042,
		MitmDports:   "80,443,8443",
	})
	for _, want := range []string{
		"delete table inet opensandbox_mesh",
		"add chain inet opensandbox_mesh output { type nat hook output priority -101; policy accept; }",
		"add rule inet opensandbox_mesh output ip daddr 127.0.0.0/8 return",
		"add rule inet opensandbox_mesh output ip6 daddr ::1 return",
		"add rule inet opensandbox_mesh output meta mark 0x1 return",
		"add rule inet opensandbox_mesh output meta skuid 1337 return",
		"add rule inet opensandbox_mesh output meta skuid 10042 return",
		"add rule inet opensandbox_mesh output udp dport 53 redirect to :15353",
		"add rule inet opensandbox_mesh output tcp dport 53 redirect to :15353",
		"add rule inet opensandbox_mesh output tcp dport { 80, 443, 8443 } redirect to :18081",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("script missing %q:\n%s", want, s)
		}
	}
	// Every exemption must come BEFORE the first redirect, or the mesh proxy
	// (and mitmproxy) loop on their own re-originated connections.
	redir := strings.Index(s, "redirect to :")
	for _, exempt := range []string{
		"ip daddr 127.0.0.0/8 return",
		"ip6 daddr ::1 return",
		"meta mark 0x1 return",
		"meta skuid 1337 return",
		"meta skuid 10042 return",
	} {
		if i := strings.Index(s, exempt); i < 0 || i > redir {
			t.Fatalf("exemption %q must precede the redirects:\n%s", exempt, s)
		}
	}
}

func TestMeshCompatNftScriptWithoutMitm(t *testing.T) {
	s := meshCompatNftScript(MeshCompatConfig{DNSPort: 15353, MeshProxyUID: 1337})
	for _, want := range []string{
		"add chain inet opensandbox_mesh output { type nat hook output priority -101; policy accept; }",
		"add rule inet opensandbox_mesh output meta skuid 1337 return",
		"add rule inet opensandbox_mesh output udp dport 53 redirect to :15353",
		"add rule inet opensandbox_mesh output tcp dport 53 redirect to :15353",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("script missing %q:\n%s", want, s)
		}
	}
	for _, unwanted := range []string{
		"tcp dport {",
		"meta skuid 0 return",
	} {
		if strings.Contains(s, unwanted) {
			t.Fatalf("script must not contain %q without transparent mitm:\n%s", unwanted, s)
		}
	}
}

func TestSetupMeshCompatNftRetriesWithoutDeleteWhenTableIsMissing(t *testing.T) {
	var scripts []string
	r := redirectRunner{
		runNft: func(_ context.Context, script string) ([]byte, error) {
			scripts = append(scripts, script)
			if strings.Contains(script, "delete table inet opensandbox_mesh") {
				return []byte("Error: Could not process rule: No such file or directory\ndelete table inet opensandbox_mesh"), errors.New("exit status 1")
			}
			return nil, nil
		},
	}
	if err := setupMeshCompatNft(context.Background(), r, MeshCompatConfig{DNSPort: 15353, MeshProxyUID: 1337}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(scripts) != 2 {
		t.Fatalf("expected a retry without the delete line, got %d scripts", len(scripts))
	}
	if strings.Contains(scripts[1], "delete table") {
		t.Fatalf("retry still deletes:\n%s", scripts[1])
	}
}
