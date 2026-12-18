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
	"math"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

// HTTPOrigins holds positive answers delivered under one subject registration
// and one effective policy and binding revision. Revoke it on any transition.
// It is independent of the process nft address sets, whose leases can be
// refreshed by traffic and do not preserve the original DNS name.
type HTTPOrigins struct {
	*httpOriginState
	withdrawOnly bool
}

type httpOriginState struct {
	replyMu      sync.RWMutex // orders scoped reply writes and observations without blocking Revoke on I/O
	mu           sync.Mutex
	byIP         map[netip.Addr]*originLease
	blockedUntil time.Time
	now          func() time.Time
}

const maxHTTPOriginIPs = 128
const maxHTTPOriginTTL = 5 * time.Minute

type originLease struct {
	host       string    // empty while overlapping names make this address ambiguous
	expires    time.Time // retain the observed name for ambiguity checks
	grantSince time.Time // first delivered grant in this continuous association
	grantUntil time.Time // only a fully validated observation may extend a grant
}

// HTTPDestination pins the DNS association visible at transparent TCP accept.
// Keep it with that client connection and recheck it for each HTTP request.
type HTTPDestination struct {
	ip    netip.Addr
	lease *originLease
}

func NewHTTPOrigins() *HTTPOrigins {
	return &HTTPOrigins{httpOriginState: &httpOriginState{byIP: make(map[netip.Addr]*originLease), now: originClockNow}}
}

// WithdrawalsOnly observes delivered replies in the same publication order as
// the full scope. It can withdraw leases and record address sharing, but a
// positive answer needs a fresh, fully authorized observation to grant a pin.
func (o *HTTPOrigins) WithdrawalsOnly() *HTTPOrigins {
	return &HTTPOrigins{httpOriginState: o.httpOriginState, withdrawOnly: true}
}

// Revoke makes existing connections and in-flight DNS results unusable.
func (o *HTTPOrigins) Revoke() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.byIP = nil
}

// Pin takes the original destination from the transparent transport. A zero
// handle conveys no authority, including when DNS arrives after accept.
func (o *HTTPOrigins) Pin(original netip.AddrPort) HTTPDestination {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.pinLocked(original, o.now())
}

func (o *HTTPOrigins) pinLocked(original netip.AddrPort, now time.Time) HTTPDestination {
	if o.withdrawOnly || now.IsZero() || original.Port() != 80 || original.Addr().Zone() != "" {
		return HTTPDestination{}
	}
	ip := original.Addr().Unmap()
	lease := o.byIP[ip]
	if lease == nil || lease.host == "" || !now.Before(lease.grantUntil) || now.Before(o.blockedUntil) {
		return HTTPDestination{}
	}
	return HTTPDestination{ip: ip, lease: lease}
}

// Allows checks an exact, already parsed HTTP authority hostname. The caller
// must select the current registration and revision's HTTPOrigins for each
// check and separately enforce the explicit binding and network policy.
func (o *HTTPOrigins) Allows(pin HTTPDestination, host string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := o.now()
	if o.withdrawOnly || now.IsZero() || pin.lease == nil || o.byIP[pin.ip] != pin.lease || now.Before(o.blockedUntil) || !now.Before(pin.lease.grantUntil) {
		return false
	}
	return host != "" && strings.EqualFold(pin.lease.host, host) && asciiHost(host)
}

// HTTPOriginDecision distinguishes a pending publication from a settled check.
type HTTPOriginDecision uint8

const (
	HTTPOriginDenied HTTPOriginDecision = iota
	HTTPOriginAllowed
	HTTPOriginBusy
)

// CheckAt checks the association for a connection accepted by a trusted
// listener in the same Linux time namespace. A busy check can be repeated
// with the same original CLOCK_BOOTTIME timestamp.
func (o *HTTPOrigins) CheckAt(original netip.AddrPort, host string, acceptedBoot int64) HTTPOriginDecision {
	if runtime.GOOS != "linux" || acceptedBoot <= 0 || !asciiHost(host) {
		return HTTPOriginDenied
	}
	// A reply can reach the client before the writer records its withdrawal.
	if !o.replyMu.TryRLock() {
		return HTTPOriginBusy
	}
	defer o.replyMu.RUnlock()
	accepted := time.Unix(0, acceptedBoot)
	o.mu.Lock()
	defer o.mu.Unlock()
	now := o.now()
	pin := o.pinLocked(original, now)
	if pin.lease != nil && strings.EqualFold(pin.lease.host, host) &&
		!accepted.After(now) && accepted.After(pin.lease.grantSince) && accepted.After(o.blockedUntil) {
		return HTTPOriginAllowed
	}
	return HTTPOriginDenied
}

func (o *HTTPOrigins) observe(query, reply *dns.Msg, received time.Time) {
	// Sample immediately after a successful WriteMsg, before parsing or waiting
	// on the cache. A pre-write sample could qualify a socket accepted while
	// the DNS write was still blocked.
	written := o.now()
	host, addresses := forwardOrigins(query, reply)
	if host == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.byIP == nil {
		return
	}
	now := o.now()
	if received.IsZero() || written.IsZero() || now.IsZero() {
		// Without a clock we cannot bound a delivered alias or its expiry.
		o.byIP = nil
		return
	}
	// A replacement RRset withdraws omitted addresses' grants immediately while
	// retaining the lease until expires so shared-IP reuse stays fenced.
	for ip, prior := range o.byIP {
		if prior.host != host || (reply.Rcode != dns.RcodeNameError && (query.Question[0].Qtype == dns.TypeA) != ip.Is4()) {
			continue
		}
		if _, exists := addresses[ip]; !exists {
			if now.Before(prior.expires) {
				prior.grantUntil = time.Time{}
			} else {
				delete(o.byIP, ip)
			}
		}
	}
	for ip, ttl := range addresses {
		expiry := received.Add(min(ttl, maxHTTPOriginTTL))
		if !now.Before(expiry) {
			continue
		}
		prior := o.byIP[ip]
		if prior != nil && written.Before(prior.expires) {
			if prior.host != host {
				// A reused or shared address cannot identify one plaintext
				// origin. Replacing the lease permanently fences old pins.
				if prior.expires.After(expiry) {
					expiry = prior.expires
				}
				o.byIP[ip] = &originLease{expires: expiry}
				continue
			}
			prior.expires = expiry
			if o.withdrawOnly {
				if expiry.Before(prior.grantUntil) {
					prior.grantUntil = expiry
				}
				continue
			}
			if now.Before(prior.grantUntil) {
				prior.grantUntil = expiry
				continue
			}
			// A fresh grant after expiry must not revive an old connection pin.
		}
		if prior == nil && len(o.byIP) == maxHTTPOriginIPs {
			for addr, lease := range o.byIP {
				if !now.Before(lease.expires) {
					delete(o.byIP, addr)
				}
			}
			if len(o.byIP) == maxHTTPOriginIPs {
				// A dropped observation may alias a later association. Keep
				// the generation untrusted until the discarded leases expire.
				for _, previous := range o.byIP {
					if previous.expires.After(o.blockedUntil) {
						o.blockedUntil = previous.expires
					}
				}
				// Existing pins also lose continuity across overflow.
				clear(o.byIP)
			}
		}
		lease := &originLease{host: host, expires: expiry}
		if !o.withdrawOnly {
			lease.grantSince = written
			lease.grantUntil = expiry
		}
		o.byIP[ip] = lease
	}
}

func originName(domain string) string {
	host := strings.TrimSuffix(domain, ".")
	if !asciiHost(host) {
		return ""
	}
	return strings.ToLower(host)
}

func asciiHost(host string) bool {
	if len(host) == 0 || len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// forwardOrigins follows the answer to the single original A/AAAA question.
// Glue, unrelated Answer records and the destination name of a CNAME never
// independently grant authority. Every link's TTL limits the observation.
func forwardOrigins(query, reply *dns.Msg) (string, map[netip.Addr]time.Duration) {
	if query == nil || reply == nil || query.Response || !reply.Response || reply.Truncated || (reply.Rcode != dns.RcodeSuccess && reply.Rcode != dns.RcodeNameError) ||
		query.Opcode != dns.OpcodeQuery || reply.Opcode != query.Opcode || query.Id != reply.Id ||
		len(query.Question) != 1 || len(reply.Question) != 1 || len(query.Answer) != 0 || len(query.Ns) != 0 {
		return "", nil
	}
	question, answered := query.Question[0], reply.Question[0]
	host := originName(question.Name)
	if question.Qclass != dns.ClassINET || question.Qclass != answered.Qclass || question.Qtype != answered.Qtype ||
		host == "" || originName(answered.Name) != host {
		return "", nil
	}
	if reply.Rcode == dns.RcodeNameError {
		return host, nil
	}
	if question.Qtype != dns.TypeA && question.Qtype != dns.TypeAAAA {
		return "", nil
	}
	ttl := uint32(math.MaxUint32)
	name := host
	// The finite chain bound also rejects cycles without recursion.
	for range 17 {
		var alias string
		var ips []netip.Addr
		for _, rr := range reply.Answer {
			h := rr.Header()
			if h.Class != dns.ClassINET || originName(h.Name) != name {
				continue
			}
			var ip netip.Addr
			switch rec := rr.(type) {
			case *dns.CNAME:
				next := originName(rec.Target)
				if next == "" || (alias != "" && alias != next) {
					return "", nil
				}
				alias = next
			case *dns.A:
				if question.Qtype != dns.TypeA {
					continue
				}
				ip, _ = netip.AddrFromSlice(rec.A.To4())
				if !ip.Is4() {
					return "", nil
				}
			case *dns.AAAA:
				if question.Qtype != dns.TypeAAAA {
					continue
				}
				ip, _ = netip.AddrFromSlice(rec.AAAA)
				if !ip.Is6() || ip.Is4In6() {
					return "", nil
				}
			default:
				continue
			}
			ttl = min(ttl, h.Ttl)
			if ip.IsGlobalUnicast() {
				ips = append(ips, ip)
			}
		}
		if ttl == 0 {
			return host, nil
		}
		if alias != "" && len(ips) != 0 {
			return "", nil
		}
		if alias == "" {
			addresses := make(map[netip.Addr]time.Duration, len(ips))
			for _, ip := range ips {
				addresses[ip] = time.Duration(ttl) * time.Second
			}
			return host, addresses
		}
		name = alias
	}
	return "", nil
}
