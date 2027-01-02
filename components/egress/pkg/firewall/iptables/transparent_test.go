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

	"github.com/alibaba/opensandbox/egress/pkg/constants"
)

func TestTransparentNftScriptCoversBothFamilies(t *testing.T) {
	s := transparentNftScript(18081, 10042, "80,443,8443")
	for _, want := range []string{
		"delete table ip opensandbox_mitm_redirect",
		"delete table ip6 opensandbox_mitm_redirect",
		"add chain ip opensandbox_mitm_redirect output { type nat hook output priority -100; policy accept; }",
		"add chain ip6 opensandbox_mitm_redirect output { type nat hook output priority -100; policy accept; }",
		"add rule ip opensandbox_mitm_redirect output ip daddr 127.0.0.0/8 tcp dport { 80, 443, 8443 } return",
		"add rule ip6 opensandbox_mitm_redirect output ip6 daddr ::1 tcp dport { 80, 443, 8443 } return",
		"add rule ip opensandbox_mitm_redirect output meta skuid 10042 tcp dport { 80, 443, 8443 } return",
		"add rule ip6 opensandbox_mitm_redirect output meta skuid 10042 tcp dport { 80, 443, 8443 } return",
		"add rule ip opensandbox_mitm_redirect output tcp dport { 80, 443, 8443 } redirect to :18081",
		"add rule ip6 opensandbox_mitm_redirect output tcp dport { 80, 443, 8443 } redirect to :18081",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("script missing %q:\n%s", want, s)
		}
	}
	// The skip-uid rule must come BEFORE the redirect in each family, or mitmproxy loops on itself.
	for _, fam := range []string{"ip ", "ip6 "} {
		skip := strings.Index(s, "add rule "+fam+"opensandbox_mitm_redirect output meta skuid")
		redir := strings.Index(s, "add rule "+fam+"opensandbox_mitm_redirect output tcp dport")
		if skip < 0 || redir < 0 || skip > redir {
			t.Fatalf("%sskip-uid rule must precede the redirect", fam)
		}
	}
}

func TestSetupTransparentNftRetriesWithoutDeleteWhenTableIsMissing(t *testing.T) {
	var scripts []string
	r := redirectRunner{
		runNft: func(_ context.Context, script string) ([]byte, error) {
			scripts = append(scripts, script)
			if strings.Contains(script, "delete table ip opensandbox_mitm_redirect") {
				return []byte("Error: Could not process rule: No such file or directory\ndelete table ip opensandbox_mitm_redirect"), errors.New("exit status 1")
			}
			return nil, nil
		},
	}
	if err := setupTransparentNft(context.Background(), r, 18081, 10042, "80,443"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(scripts) != 2 {
		t.Fatalf("expected a retry without the delete lines, got %d scripts", len(scripts))
	}
	if strings.Contains(scripts[1], "delete table") {
		t.Fatalf("retry still deletes:\n%s", scripts[1])
	}
}

func TestRedirectBackendFromEnv(t *testing.T) {
	t.Setenv(RedirectBackendEnv, "")
	if redirectBackend() != backendAuto {
		t.Fatal("empty → auto")
	}
	t.Setenv(RedirectBackendEnv, "NFT")
	if redirectBackend() != backendNft {
		t.Fatal("NFT → nft")
	}
	t.Setenv(RedirectBackendEnv, "iptables")
	if redirectBackend() != backendIptables {
		t.Fatal("iptables → iptables")
	}
	t.Setenv(RedirectBackendEnv, "bogus")
	if redirectBackend() != backendAuto {
		t.Fatal("unknown → auto")
	}
}

func TestIsIptablesXtExtensionError(t *testing.T) {
	yes := []string{
		"iptables transparent: exit status 4 (output: Warning: Extension owner revision 0 not supported, missing kernel module?\niptables v1.8.11 (nf_tables):  RULE_APPEND failed (No such file or directory): rule in chain OUTPUT\n)",
		"ip6tables: No chain/target/match by that name.",
		"Warning: XT target REDIRECT not found",
	}
	for _, m := range yes {
		if !isIptablesXtExtensionError(errors.New(m)) {
			t.Fatalf("expected an xt-extension error for %q", m)
		}
	}
	for _, m := range []string{"", "iptables: permission denied", "exit status 1"} {
		if isIptablesXtExtensionError(errors.New(m)) {
			t.Fatalf("false positive for %q", m)
		}
	}
	if isIptablesXtExtensionError(nil) {
		t.Fatal("nil is not an error")
	}
}

func joinRule(args []string) string {
	return strings.Join(args, " ")
}

func TestTransparentHTTPRulesCoversBothFamilies(t *testing.T) {
	t.Setenv(constants.EnvBlockedWebhook, "https://hooks.example.test/blocked")
	rules := transparentHTTPRules(18081, 10042, "80,443", "-A")

	var v4, v6 []string
	for _, r := range rules {
		switch r[0] {
		case "iptables":
			v4 = append(v4, joinRule(r))
		case "ip6tables":
			v6 = append(v6, joinRule(r))
		default:
			t.Fatalf("unexpected binary %q in rule %v", r[0], r)
		}
	}
	if len(v4) == 0 || len(v6) == 0 {
		t.Fatalf("expected both iptables and ip6tables rules, got v4=%d v6=%d", len(v4), len(v6))
	}
	wantV4Loop := "iptables -t nat -A OUTPUT -p tcp -d 127.0.0.0/8 -m multiport --dports 80,443 -j RETURN"
	wantV4Redir := "iptables -t nat -A OUTPUT -p tcp -m owner ! --uid-owner 10042 -m multiport --dports 80,443 -j REDIRECT --to-ports 18081"
	wantV6Loop := "ip6tables -t nat -A OUTPUT -p tcp -d ::1/128 -m multiport --dports 80,443 -j RETURN"
	wantV6Redir := "ip6tables -t nat -A OUTPUT -p tcp -m owner ! --uid-owner 10042 -m multiport --dports 80,443 -j REDIRECT --to-ports 18081"

	if v4[0] != wantV4Loop || v4[len(v4)-1] != wantV4Redir {
		t.Fatalf("unexpected v4 rules order:\n%s", strings.Join(v4, "\n"))
	}
	if v6[0] != wantV6Loop || v6[len(v6)-1] != wantV6Redir {
		t.Fatalf("unexpected v6 rules order:\n%s", strings.Join(v6, "\n"))
	}
	if !strings.Contains(strings.Join(v6, "\n"), "ip6tables -t nat -A OUTPUT -p tcp -m mark --mark 0x20 -j RETURN") {
		t.Fatalf("expected ip6tables blocked-webhook mark RETURN rule:\n%s", strings.Join(v6, "\n"))
	}

	v4Only := transparentHTTPRulesWithIPv6(18081, 10042, "80,443", "-A", false)
	for _, r := range v4Only {
		if r[0] == "ip6tables" {
			t.Fatalf("unexpected ip6tables rule when includeIPv6=false: %v", r)
		}
	}
}

func TestSetupTransparentHTTPAppliesIPv4AndIPv6Rules(t *testing.T) {
	t.Setenv(RedirectBackendEnv, "auto")
	var appended []string
	var nftDeleted []string
	r := redirectRunner{
		runCommand: func(_ context.Context, args []string) ([]byte, error) {
			if len(args) > 3 && args[3] == "-A" {
				appended = append(appended, joinRule(args))
			}
			return nil, nil
		},
		runNft: func(_ context.Context, script string) ([]byte, error) {
			nftDeleted = append(nftDeleted, script)
			return nil, nil
		},
		hasIPv6: func() bool { return true },
	}

	if err := r.setupTransparentHTTP(context.Background(), 18081, 10042, "80,443"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	joined := strings.Join(appended, "\n")
	for _, want := range []string{
		"iptables -t nat -A OUTPUT -p tcp -d 127.0.0.0/8 -m multiport --dports 80,443 -j RETURN",
		"iptables -t nat -A OUTPUT -p tcp -m owner ! --uid-owner 10042 -m multiport --dports 80,443 -j REDIRECT --to-ports 18081",
		"ip6tables -t nat -A OUTPUT -p tcp -d ::1/128 -m multiport --dports 80,443 -j RETURN",
		"ip6tables -t nat -A OUTPUT -p tcp -m owner ! --uid-owner 10042 -m multiport --dports 80,443 -j REDIRECT --to-ports 18081",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing appended rule %q:\n%s", want, joined)
		}
	}
	if len(nftDeleted) != 2 {
		t.Fatalf("expected 2 stale nft table deletes (ip + ip6), got %d", len(nftDeleted))
	}
}

func TestSetupTransparentHTTPFallsBackToNftOnIp6tablesXtExtensionError(t *testing.T) {
	t.Setenv(RedirectBackendEnv, "auto")
	var commands []string
	var nftScripts []string
	r := redirectRunner{
		runCommand: func(_ context.Context, args []string) ([]byte, error) {
			commands = append(commands, joinRule(args))
			if args[0] == "ip6tables" && args[3] == "-A" && strings.Contains(joinRule(args), "--uid-owner") {
				return []byte("ip6tables: No chain/target/match by that name."), errors.New("exit status 1")
			}
			return nil, nil
		},
		runNft: func(_ context.Context, script string) ([]byte, error) {
			nftScripts = append(nftScripts, script)
			return nil, nil
		},
		hasIPv6: func() bool { return true },
	}

	if err := r.setupTransparentHTTP(context.Background(), 18081, 10042, "80,443"); err != nil {
		t.Fatalf("expected fallback to nft to succeed, got: %v", err)
	}
	// Rollback must delete the previously appended IPv4 REDIRECT and IPv6 loopback RETURN rules.
	var postFailureDeletes []string
	sawFail := false
	for _, cmd := range commands {
		if strings.HasPrefix(cmd, "ip6tables -t nat -A ") && strings.Contains(cmd, "--uid-owner") {
			sawFail = true
			continue
		}
		if sawFail {
			postFailureDeletes = append(postFailureDeletes, cmd)
		}
	}
	joinedDeletes := strings.Join(postFailureDeletes, "\n")
	for _, want := range []string{
		"ip6tables -t nat -D OUTPUT -p tcp -d ::1/128 -m multiport --dports 80,443 -j RETURN",
		"iptables -t nat -D OUTPUT -p tcp -m owner ! --uid-owner 10042 -m multiport --dports 80,443 -j REDIRECT --to-ports 18081",
		"iptables -t nat -D OUTPUT -p tcp -d 127.0.0.0/8 -m multiport --dports 80,443 -j RETURN",
	} {
		if !strings.Contains(joinedDeletes, want) {
			t.Fatalf("missing rollback delete %q:\n%s", want, joinedDeletes)
		}
	}
	lastNft := nftScripts[len(nftScripts)-1]
	if !strings.Contains(lastNft, "add table ip6 opensandbox_mitm_redirect") {
		t.Fatalf("expected nft fallback script to cover ip6:\n%s", lastNft)
	}
}

func TestSetupTransparentHTTPRollsBackOnNonFallbackError(t *testing.T) {
	t.Setenv(RedirectBackendEnv, "auto")
	var commands []string
	var nftSetupCalled bool
	r := redirectRunner{
		runCommand: func(_ context.Context, args []string) ([]byte, error) {
			commands = append(commands, joinRule(args))
			if args[0] == "ip6tables" && args[3] == "-A" {
				return []byte("ip6tables: permission denied"), errors.New("exit status 4")
			}
			return nil, nil
		},
		runNft: func(_ context.Context, script string) ([]byte, error) {
			if strings.Contains(script, "add table ") {
				nftSetupCalled = true
			}
			return nil, nil
		},
		hasIPv6: func() bool { return true },
	}

	err := r.setupTransparentHTTP(context.Background(), 18081, 10042, "80,443")
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected permission denied error, got: %v", err)
	}
	if nftSetupCalled {
		t.Fatal("should not fall back to nft on non-xt-extension error")
	}
	lastCmd := commands[len(commands)-1]
	wantLastRollback := "iptables -t nat -D OUTPUT -p tcp -d 127.0.0.0/8 -m multiport --dports 80,443 -j RETURN"
	if lastCmd != wantLastRollback {
		t.Fatalf("expected rollback of IPv4 rules in reverse order ending with %q, got %q", wantLastRollback, lastCmd)
	}
}

func TestSetupTransparentHTTPSkipsIPv6WhenLoopbackUnavailable(t *testing.T) {
	t.Setenv(RedirectBackendEnv, "auto")
	var commands []string
	r := redirectRunner{
		runCommand: func(_ context.Context, args []string) ([]byte, error) {
			commands = append(commands, joinRule(args))
			return nil, nil
		},
		runNft:  func(_ context.Context, _ string) ([]byte, error) { return nil, nil },
		hasIPv6: func() bool { return false },
	}

	if err := r.setupTransparentHTTP(context.Background(), 18081, 10042, "80,443"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, cmd := range commands {
		if strings.HasPrefix(cmd, "ip6tables ") {
			t.Fatalf("unexpected ip6tables call when IPv6 loopback is unavailable: %s", cmd)
		}
	}
}

func TestRemoveTransparentHTTPRemovesBothFamiliesInReverseOrder(t *testing.T) {
	var deletes []string
	r := redirectRunner{
		runCommand: func(_ context.Context, args []string) ([]byte, error) {
			deletes = append(deletes, joinRule(args))
			return nil, nil
		},
		runNft:  func(_ context.Context, _ string) ([]byte, error) { return nil, nil },
		hasIPv6: func() bool { return true },
	}

	r.removeTransparentHTTP(context.Background(), 18081, 10042, "80,443")
	if len(deletes) < 4 {
		t.Fatalf("expected IPv4 and IPv6 delete commands, got %v", deletes)
	}
	if !strings.HasPrefix(deletes[0], "ip6tables -t nat -D OUTPUT -p tcp -m owner ! --uid-owner 10042") {
		t.Fatalf("expected ip6tables REDIRECT removed first, got %q", deletes[0])
	}
	if !strings.HasPrefix(deletes[len(deletes)-1], "iptables -t nat -D OUTPUT -p tcp -d 127.0.0.0/8") {
		t.Fatalf("expected iptables loopback RETURN removed last, got %q", deletes[len(deletes)-1])
	}
}

func TestSetupTransparentHTTPAbortsNftFallbackWhenRollbackFails(t *testing.T) {
	t.Setenv(RedirectBackendEnv, "auto")
	var nftSetupCalled bool
	sawAppendFail := false
	r := redirectRunner{
		runCommand: func(_ context.Context, args []string) ([]byte, error) {
			cmd := joinRule(args)
			if args[0] == "ip6tables" && args[3] == "-A" && strings.Contains(cmd, "--uid-owner") {
				sawAppendFail = true
				return []byte("ip6tables: No chain/target/match by that name."), errors.New("exit status 1")
			}
			if sawAppendFail && args[0] == "iptables" && args[3] == "-D" && strings.Contains(cmd, "-j REDIRECT") {
				return []byte("iptables: Resource temporarily unavailable"), errors.New("exit status 4")
			}
			return nil, nil
		},
		runNft: func(_ context.Context, script string) ([]byte, error) {
			if strings.Contains(script, "add table ") {
				nftSetupCalled = true
			}
			return nil, nil
		},
		hasIPv6: func() bool { return true },
	}

	err := r.setupTransparentHTTP(context.Background(), 18081, 10042, "80,443")
	if err == nil || !strings.Contains(err.Error(), "rollback failed before nft fallback") {
		t.Fatalf("expected rollback failure error before nft fallback, got: %v", err)
	}
	if nftSetupCalled {
		t.Fatal("must not install nft fallback when IPv4 REDIRECT rollback failed")
	}
}
