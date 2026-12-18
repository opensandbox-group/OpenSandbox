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

package shared

import (
	"context"
	"fmt"
	"net/netip"
	"os"

	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
)

// PreferSnapshotFile returns snapshot when it exists as a regular file,
// otherwise fallback.
func PreferSnapshotFile(snapshot, fallback string) string {
	if info, err := os.Stat(snapshot); err == nil && !info.IsDir() {
		return snapshot
	}
	return fallback
}

// NewForwardHostResolver returns a host resolver that never reads
// workload-writable /etc/hosts or /etc/resolv.conf and never trusts the
// workload-shared loopback UDP DNS socket. Static snapshot IPs are returned
// directly from memory; otherwise each pre-expanded candidate name is resolved
// in-process via resolveDomain and installed into the mark-scoped nft sets via
// onResolved before returning literal IPs to dial.
func NewForwardHostResolver(
	staticIPs []netip.Addr,
	queryNames []string,
	resolveDomain func(ctx context.Context, name string) ([]nftables.ResolvedIP, error),
	onResolved func(ctx context.Context, domain string, ips []nftables.ResolvedIP) error,
) func(context.Context, string) ([]netip.Addr, error) {
	if len(staticIPs) > 0 {
		pinned := append([]netip.Addr(nil), staticIPs...)
		return func(context.Context, string) ([]netip.Addr, error) {
			return pinned, nil
		}
	}
	candidates := append([]string(nil), queryNames...)
	return func(ctx context.Context, host string) ([]netip.Addr, error) {
		var lastErr error
		for _, name := range candidates {
			resolved, err := resolveDomain(ctx, name)
			if err != nil {
				lastErr = err
			}
			// Never allow a DNS answer to redirect onto the workload-shared Pod
			// loopback or unspecified address.
			filtered := make([]nftables.ResolvedIP, 0, len(resolved))
			addrs := make([]netip.Addr, 0, len(resolved))
			seen := make(map[netip.Addr]struct{}, len(resolved))
			for _, r := range resolved {
				addr := r.Addr.Unmap()
				if !addr.IsValid() || addr.IsLoopback() || addr.IsUnspecified() {
					continue
				}
				if _, ok := seen[addr]; ok {
					continue
				}
				seen[addr] = struct{}{}
				r.Addr = addr
				filtered = append(filtered, r)
				addrs = append(addrs, addr)
			}
			if len(filtered) > 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if onResolved != nil {
					if err := onResolved(ctx, name, filtered); err != nil {
						return nil, err
					}
				}
				return addrs, nil
			}
			if ctx.Err() != nil {
				break
			}
		}
		if lastErr != nil {
			return nil, fmt.Errorf("resolve %q: %w", host, lastErr)
		}
		return nil, fmt.Errorf("resolve %q: no addresses found", host)
	}
}
