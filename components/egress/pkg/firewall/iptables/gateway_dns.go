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
	"sync"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
)

const (
	gatewayDNSNftTable = constants.NftTableGatewayDNS
	gatewayDNSV4Set    = "gateways_v4"
	gatewayDNSV6Set    = "gateways_v6"
)

// Keeps the NAT hook resident across 1->0->1 transitions to avoid synchronize_net().
type gatewayDNSController struct {
	mu        sync.Mutex
	readyPort int
}

var defaultGatewayDNS gatewayDNSController

func normalizeGatewayAddresses(gateways []netip.Addr) (v4, v6 []netip.Addr, err error) {
	unique := make(map[netip.Addr]struct{}, len(gateways))
	for _, gateway := range gateways {
		if !gateway.IsValid() {
			return nil, nil, fmt.Errorf("gateway DNS redirect: invalid gateway %s", gateway)
		}
		unique[gateway.Unmap()] = struct{}{}
	}
	for gateway := range unique {
		if gateway.Is4() {
			v4 = append(v4, gateway)
		} else {
			v6 = append(v6, gateway)
		}
	}
	sort.Slice(v4, func(i, j int) bool { return v4[i].Compare(v4[j]) < 0 })
	sort.Slice(v6, func(i, j int) bool { return v6[i].Compare(v6[j]) < 0 })
	return v4, v6, nil
}

func formatAddrList(addrs []netip.Addr) string {
	parts := make([]string, len(addrs))
	for i, a := range addrs {
		parts[i] = a.String()
	}
	return strings.Join(parts, ", ")
}

func gatewayDNSEnsureScript(port int) (string, error) {
	if port <= 0 {
		return "", fmt.Errorf("gateway DNS redirect: invalid port %d", port)
	}
	var b strings.Builder
	// Omit flush set so surviving gateway redirects stay active across egress restarts
	// until Fastlet replays SET_BINDING.
	fmt.Fprintf(&b, "add table inet %s\n", gatewayDNSNftTable)
	fmt.Fprintf(&b, "add set inet %s %s { type ipv4_addr; }\n", gatewayDNSNftTable, gatewayDNSV4Set)
	fmt.Fprintf(&b, "add set inet %s %s { type ipv6_addr; }\n", gatewayDNSNftTable, gatewayDNSV6Set)
	fmt.Fprintf(&b, "add chain inet %s gw { type nat hook prerouting priority dstnat; }\n", gatewayDNSNftTable)
	fmt.Fprintf(&b, "flush chain inet %s gw\n", gatewayDNSNftTable)
	fmt.Fprintf(&b, "add rule inet %s gw ip daddr @%s udp dport 53 redirect to :%d\n", gatewayDNSNftTable, gatewayDNSV4Set, port)
	fmt.Fprintf(&b, "add rule inet %s gw ip daddr @%s tcp dport 53 redirect to :%d\n", gatewayDNSNftTable, gatewayDNSV4Set, port)
	fmt.Fprintf(&b, "add rule inet %s gw ip6 daddr @%s udp dport 53 redirect to :%d\n", gatewayDNSNftTable, gatewayDNSV6Set, port)
	fmt.Fprintf(&b, "add rule inet %s gw ip6 daddr @%s tcp dport 53 redirect to :%d\n", gatewayDNSNftTable, gatewayDNSV6Set, port)
	return b.String(), nil
}

func gatewayDNSInitScript(v4, v6 []netip.Addr, port int) (string, error) {
	if port <= 0 {
		return "", fmt.Errorf("gateway DNS redirect: invalid port %d", port)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "add table inet %s\n", gatewayDNSNftTable)
	fmt.Fprintf(&b, "add set inet %s %s { type ipv4_addr; }\n", gatewayDNSNftTable, gatewayDNSV4Set)
	fmt.Fprintf(&b, "flush set inet %s %s\n", gatewayDNSNftTable, gatewayDNSV4Set)
	fmt.Fprintf(&b, "add set inet %s %s { type ipv6_addr; }\n", gatewayDNSNftTable, gatewayDNSV6Set)
	fmt.Fprintf(&b, "flush set inet %s %s\n", gatewayDNSNftTable, gatewayDNSV6Set)
	fmt.Fprintf(&b, "add chain inet %s gw { type nat hook prerouting priority dstnat; }\n", gatewayDNSNftTable)
	fmt.Fprintf(&b, "flush chain inet %s gw\n", gatewayDNSNftTable)
	fmt.Fprintf(&b, "add rule inet %s gw ip daddr @%s udp dport 53 redirect to :%d\n", gatewayDNSNftTable, gatewayDNSV4Set, port)
	fmt.Fprintf(&b, "add rule inet %s gw ip daddr @%s tcp dport 53 redirect to :%d\n", gatewayDNSNftTable, gatewayDNSV4Set, port)
	fmt.Fprintf(&b, "add rule inet %s gw ip6 daddr @%s udp dport 53 redirect to :%d\n", gatewayDNSNftTable, gatewayDNSV6Set, port)
	fmt.Fprintf(&b, "add rule inet %s gw ip6 daddr @%s tcp dport 53 redirect to :%d\n", gatewayDNSNftTable, gatewayDNSV6Set, port)
	writeGatewayDNSElements(&b, v4, v6)
	return b.String(), nil
}

func gatewayDNSElementsScript(v4, v6 []netip.Addr) string {
	var b strings.Builder
	fmt.Fprintf(&b, "flush set inet %s %s\n", gatewayDNSNftTable, gatewayDNSV4Set)
	fmt.Fprintf(&b, "flush set inet %s %s\n", gatewayDNSNftTable, gatewayDNSV6Set)
	writeGatewayDNSElements(&b, v4, v6)
	return b.String()
}

func writeGatewayDNSElements(b *strings.Builder, v4, v6 []netip.Addr) {
	if len(v4) > 0 {
		fmt.Fprintf(b, "add element inet %s %s { %s }\n", gatewayDNSNftTable, gatewayDNSV4Set, formatAddrList(v4))
	}
	if len(v6) > 0 {
		fmt.Fprintf(b, "add element inet %s %s { %s }\n", gatewayDNSNftTable, gatewayDNSV6Set, formatAddrList(v6))
	}
}

// EnsureGatewayDNSRedirectTable pre-installs the persistent gateway DNS table and NAT hook.
func EnsureGatewayDNSRedirectTable(ctx context.Context, port int) error {
	return defaultGatewayDNS.ensure(ctx, defaultRedirectRunner(), port)
}

// ReplaceGatewayDNSRedirects updates the gateway DNS sets (self-healing if the table is absent).
func ReplaceGatewayDNSRedirects(ctx context.Context, gateways []netip.Addr, port int) error {
	return defaultGatewayDNS.replace(ctx, defaultRedirectRunner(), gateways, port)
}

// RemoveGatewayDNSRedirects deletes the gateway DNS redirect table (idempotent when absent).
func RemoveGatewayDNSRedirects(ctx context.Context) error {
	return defaultGatewayDNS.remove(ctx, defaultRedirectRunner())
}

func (c *gatewayDNSController) ensure(ctx context.Context, r redirectRunner, port int) error {
	script, err := gatewayDNSEnsureScript(port)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out, err := r.runNft(ctx, script)
	if err != nil {
		c.readyPort = 0
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("gateway DNS redirect init: %w (output: %s)", ctxErr, strings.TrimSpace(string(out)))
		}
		return fmt.Errorf("gateway DNS redirect init: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}
	c.readyPort = port
	log.Infof("gateway DNS redirect table ensured (-> :%d)", port)
	return nil
}

func (c *gatewayDNSController) replace(ctx context.Context, r redirectRunner, gateways []netip.Addr, port int) error {
	if port <= 0 {
		return fmt.Errorf("gateway DNS redirect: invalid port %d", port)
	}
	v4, v6, err := normalizeGatewayAddresses(gateways)
	if err != nil {
		return err
	}
	uniqueGatewayCount := len(v4) + len(v6)

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.readyPort == port {
		elemScript := gatewayDNSElementsScript(v4, v6)
		out, err := r.runNft(ctx, elemScript)
		if err == nil {
			log.Infof("gateway DNS redirects replaced (%d unique gateway(s) -> :%d)", uniqueGatewayCount, port)
			return nil
		}
		c.readyPort = 0
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("gateway DNS redirect replace: %w (output: %s)", ctxErr, strings.TrimSpace(string(out)))
		}
		if !isNftMissingObjectError(out, err) {
			return fmt.Errorf("gateway DNS redirect replace: %w (output: %s)", err, strings.TrimSpace(string(out)))
		}
	}

	initScript, err := gatewayDNSInitScript(v4, v6, port)
	if err != nil {
		return err
	}
	out, err := r.runNft(ctx, initScript)
	if err != nil {
		c.readyPort = 0
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("gateway DNS redirect replace: %w (output: %s)", ctxErr, strings.TrimSpace(string(out)))
		}
		return fmt.Errorf("gateway DNS redirect replace: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}
	c.readyPort = port
	log.Infof("gateway DNS redirects replaced (%d unique gateway(s) -> :%d)", uniqueGatewayCount, port)
	return nil
}

func (c *gatewayDNSController) remove(ctx context.Context, r redirectRunner) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readyPort = 0
	script := fmt.Sprintf("delete table inet %s\n", gatewayDNSNftTable)
	out, err := r.runNft(ctx, script)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("gateway DNS redirect remove: %w (output: %s)", ctxErr, strings.TrimSpace(string(out)))
		}
		if isNftMissingTableErrorFor(out, err, gatewayDNSNftTable) {
			return nil
		}
		return fmt.Errorf("gateway DNS redirect remove: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func isNftMissingObjectError(output []byte, err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error() + " " + string(output))
	return strings.Contains(msg, "no such file") || strings.Contains(msg, "does not exist")
}
