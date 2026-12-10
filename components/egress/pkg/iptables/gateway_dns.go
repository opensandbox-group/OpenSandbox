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

// Redirect gateway DNS to the shared listener, preserving source IP for per-subject policy dispatch.
package iptables

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/log"
)

const gatewayDNSNftTable = "opensandbox_gateway_dns"

// normalizeGatewayDNSAddrs deduplicates, normalizes and sorts gateways so
// mapped IPv4 values cannot create a second spelling of the same address and
// generated scripts stay deterministic.
func normalizeGatewayDNSAddrs(gateways []netip.Addr) ([]netip.Addr, error) {
	unique := make(map[netip.Addr]struct{}, len(gateways))
	for _, gateway := range gateways {
		if !gateway.IsValid() {
			return nil, fmt.Errorf("gateway DNS redirect: invalid gateway %s", gateway)
		}
		unique[gateway.Unmap()] = struct{}{}
	}
	normalized := make([]netip.Addr, 0, len(unique))
	for gateway := range unique {
		normalized = append(normalized, gateway)
	}
	sort.Slice(normalized, func(i, j int) bool { return normalized[i].Compare(normalized[j]) < 0 })
	return normalized, nil
}

func writeGatewayDNSRedirectRules(b *strings.Builder, normalized []netip.Addr, port int) {
	for _, gateway := range normalized {
		family, addr := "ip6", gateway.String()
		if gateway.Is4() {
			family = "ip"
		}
		fmt.Fprintf(b, "add rule inet %s gw %s daddr %s udp dport 53 redirect to :%d\n", gatewayDNSNftTable, family, addr, port)
		fmt.Fprintf(b, "add rule inet %s gw %s daddr %s tcp dport 53 redirect to :%d\n", gatewayDNSNftTable, family, addr, port)
	}
}

// gatewayDNSRedirectScript builds one transactional replacement of the
// shared table. Empty gateways means remove the table.
func gatewayDNSRedirectScript(gateways []netip.Addr, port int) (string, int, error) {
	if port <= 0 {
		return "", 0, fmt.Errorf("gateway DNS redirect: invalid port %d", port)
	}
	normalized, err := normalizeGatewayDNSAddrs(gateways)
	if err != nil {
		return "", 0, err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "delete table inet %s\n", gatewayDNSNftTable)
	if len(normalized) == 0 {
		return b.String(), len(normalized), nil
	}
	fmt.Fprintf(&b, "add table inet %s\n", gatewayDNSNftTable)
	fmt.Fprintf(&b, "add chain inet %s gw { type nat hook prerouting priority dstnat; }\n", gatewayDNSNftTable)
	writeGatewayDNSRedirectRules(&b, normalized, port)
	return b.String(), len(normalized), nil
}

// gatewayDNSAppendScript builds an O(1) update that adds new gateways to an
// already-installed table without deleting or replaying the existing rules.
// The caller only passes gateways that are not yet in the kernel set.
func gatewayDNSAppendScript(gateways []netip.Addr, port int) (string, int, error) {
	if port <= 0 {
		return "", 0, fmt.Errorf("gateway DNS redirect: invalid port %d", port)
	}
	normalized, err := normalizeGatewayDNSAddrs(gateways)
	if err != nil {
		return "", 0, err
	}
	if len(normalized) == 0 {
		return "", 0, nil
	}
	var b strings.Builder
	writeGatewayDNSRedirectRules(&b, normalized, port)
	return b.String(), len(normalized), nil
}

// ReplaceGatewayDNSRedirects atomically replaces the shared prerouting
// redirect table with exactly the supplied gateway set. Callers own the
// subject-to-gateway map and must retain it for a retry when this returns an
// error; an ambiguous command result does not prove the old table is live.
func ReplaceGatewayDNSRedirects(ctx context.Context, gateways []netip.Addr, port int) error {
	return replaceGatewayDNSRedirects(ctx, defaultRedirectRunner(), gateways, port)
}

func replaceGatewayDNSRedirects(ctx context.Context, r redirectRunner, gateways []netip.Addr, port int) error {
	script, uniqueGatewayCount, err := gatewayDNSRedirectScript(gateways, port)
	if err != nil {
		return err
	}
	out, err := r.runNft(ctx, script)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("gateway DNS redirect replace: %w (output: %s)", ctxErr, strings.TrimSpace(string(out)))
		}
		if !isNftMissingTableErrorFor(out, err, gatewayDNSNftTable) {
			return fmt.Errorf("gateway DNS redirect replace: %w (output: %s)", err, strings.TrimSpace(string(out)))
		}
		if len(gateways) == 0 {
			return nil
		}
		retryScript := removeNftDeleteTableLineFor(script, gatewayDNSNftTable)
		retryOut, retryErr := r.runNft(ctx, retryScript)
		if retryErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return fmt.Errorf("gateway DNS redirect replace retry: %w (output: %s)", ctxErr, strings.TrimSpace(string(retryOut)))
			}
			return fmt.Errorf("gateway DNS redirect replace retry: %w (output: %s)", retryErr, strings.TrimSpace(string(retryOut)))
		}
	}
	log.Infof("gateway DNS redirects replaced (%d unique gateway(s) -> :%d)", uniqueGatewayCount, port)
	return nil
}

// AppendGatewayDNSRedirects adds gateways to an already-installed shared
// prerouting table in one atomic transaction. It never deletes the table or
// replays existing rules, so adding one gateway stays independent of the
// number already installed. The table/chain must already exist; callers fall
// back to ReplaceGatewayDNSRedirects when this fails so an externally removed
// table self-heals.
func AppendGatewayDNSRedirects(ctx context.Context, gateways []netip.Addr, port int) error {
	return appendGatewayDNSRedirects(ctx, defaultRedirectRunner(), gateways, port)
}

func appendGatewayDNSRedirects(ctx context.Context, r redirectRunner, gateways []netip.Addr, port int) error {
	script, gatewayCount, err := gatewayDNSAppendScript(gateways, port)
	if err != nil {
		return err
	}
	if gatewayCount == 0 {
		return nil
	}
	out, err := r.runNft(ctx, script)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("gateway DNS redirect append: %w (output: %s)", ctxErr, strings.TrimSpace(string(out)))
		}
		return fmt.Errorf("gateway DNS redirect append: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}
	log.Infof("gateway DNS redirects appended (%d gateway(s) -> :%d)", gatewayCount, port)
	return nil
}
