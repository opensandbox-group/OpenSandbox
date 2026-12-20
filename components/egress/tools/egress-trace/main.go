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

// egress-trace: read-only view of how the egress sidecar admits outbound
// traffic. Watches the policy API, nftables sets/leases, and /proc sockets
// inside the egress container. Shipped in the image on PATH:
//
//	docker exec -it <egress-container> egress-trace [flags]
//	docker exec -it <egress-container> egress-trace probe <domain>
package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	dnsProxyAddr  = constants.DefaultDNSProxyListenAddr
	nftTableName  = constants.NftTableSidecar
	authHeader    = constants.EgressAuthTokenHeader
	tokenEnv      = constants.EnvEgressToken
	httpAddrEnv   = constants.EnvEgressHTTPAddr
	probeTimeout  = 3 * time.Second
	policyTimeout = 2 * time.Second
)

const (
	cReset  = "\033[0m"
	cBold   = "\033[1m"
	cDim    = "\033[2m"
	cRed    = "\033[31m"
	cGreen  = "\033[32m"
	cYellow = "\033[33m"
	cCyan   = "\033[36m"
)

var useColor = true

func paint(code, s string) string {
	if !useColor || s == "" {
		return s
	}
	return code + s + cReset
}

func stdoutIsTTY() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func stampDim() string {
	return paint(cDim, stamp())
}

func main() {
	addr := flag.String("addr", defaultAddr(), "policy API base URL")
	nftBin := flag.String("nft", "nft", "nft binary")
	interval := flag.Duration("interval", time.Second, "poll interval")
	proc := flag.String("proc", "/proc", "proc mount path")
	noColor := flag.Bool("no-color", false, "disable colored output")
	flag.Parse()
	useColor = !*noColor && stdoutIsTTY()

	if flag.NArg() >= 1 && flag.Arg(0) == "probe" {
		if flag.NArg() != 2 {
			fmt.Fprintln(os.Stderr, "usage: egress-trace probe <domain>")
			os.Exit(2)
		}
		os.Exit(runProbe(*addr, flag.Arg(1)))
	}

	runTrace(*addr, *nftBin, *interval, *proc)
}

func defaultAddr() string {
	if v := strings.TrimSpace(os.Getenv(httpAddrEnv)); v != "" {
		if !strings.Contains(v, "://") {
			v = "http://" + v
		}
		return strings.TrimSuffix(v, "/")
	}
	return "http://127.0.0.1:18080"
}

type EgressRule struct {
	Action string `json:"action"`
	Target string `json:"target"`
	// Ports limits the rule to these TCP destination ports. With an empty
	// Target the rule covers every destination.
	Ports []int `json:"ports,omitempty"`
}

// matchesIP reports whether the rule's IP or CIDR target covers ip. A rule
// with ports and no target covers every address.
func (r EgressRule) matchesIP(ip netip.Addr) bool {
	target := strings.TrimSpace(r.Target)
	if target == "" {
		return len(r.Ports) > 0
	}
	unmapped := ip.Unmap()
	if a, err := netip.ParseAddr(target); err == nil && a.Zone() == "" {
		return a.Unmap() == unmapped
	}
	if pfx, err := netip.ParsePrefix(target); err == nil && pfx.Addr().Zone() == "" {
		masked := pfx.Masked()
		if masked.Addr().Is4In6() {
			masked = netip.PrefixFrom(masked.Addr().Unmap(), masked.Bits()-96)
		}
		return masked.Contains(unmapped) || pfx.Contains(ip)
	}
	return false
}

// describe names the rule for output, including its ports.
func (r EgressRule) describe() string {
	if len(r.Ports) == 0 {
		return r.Target
	}
	target := r.Target
	if target == "" {
		target = "any"
	}
	return fmt.Sprintf("%s ports %v", target, r.Ports)
}

type NetworkPolicy struct {
	DefaultAction string       `json:"defaultAction"`
	Egress        []EgressRule `json:"egress"`
}

type PolicyStatus struct {
	Status          string         `json:"status"`
	Mode            string         `json:"mode"`
	EnforcementMode string         `json:"enforcementMode"`
	Policy          *NetworkPolicy `json:"policy"`
}

func fetchPolicy(addr string) (*PolicyStatus, error) {
	ctx, cancel := context.WithTimeout(context.Background(), policyTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr+"/policy", nil)
	if err != nil {
		return nil, err
	}
	if tok := os.Getenv(tokenEnv); tok != "" {
		req.Header.Set(authHeader, tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var st PolicyStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return nil, err
	}
	return &st, nil
}

func (p *NetworkPolicy) summary() string {
	if p == nil {
		return "unknown"
	}
	return fmt.Sprintf("default=%s rules=%d", p.DefaultAction, len(p.Egress))
}

func (p *NetworkPolicy) fingerprint() string {
	if p == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "default=%s;", p.DefaultAction)
	for _, r := range p.Egress {
		fmt.Fprintf(&b, "%s:%s;", r.Action, r.Target)
	}
	return b.String()
}

// matchIP returns "" when no static IP/CIDR rule matches (any allow must then
// be DNS-learned). It checks rules in the order the nft chain does:
// port-scoped denies, the deny sets, port-scoped allows, then the allow sets,
// so a deny wins whatever the rule order. Port 0 stands for a set element,
// which only plain (portless) rules produce.
func (p *NetworkPolicy) matchIP(ip netip.Addr, port int) (string, string) {
	for _, step := range []struct {
		action     string
		portScoped bool
	}{{"deny", true}, {"deny", false}, {"allow", true}, {"allow", false}} {
		if target := p.matchRule(ip, port, step.action, step.portScoped); target != "" {
			return step.action, target
		}
	}
	return "", ""
}

// matchSetElement names the static rule behind an nft set element. Elements
// of the static allow and deny sets come from plain rules of that action. Any
// other element, such as a DNS-learned dyn_allow lease, is matched like a new
// connection, so a static deny that shadows it is reported.
func (p *NetworkPolicy) matchSetElement(set string, ip netip.Addr) (string, string) {
	for _, action := range []string{"allow", "deny"} {
		if strings.HasPrefix(set, action+"_") {
			if target := p.matchRule(ip, 0, action, false); target != "" {
				return action, target
			}
			return "", ""
		}
	}
	return p.matchIP(ip, 0)
}

// matchRule describes the first rule with the given action and port scoping
// that covers ip and port, or returns "".
func (p *NetworkPolicy) matchRule(ip netip.Addr, port int, action string, portScoped bool) string {
	if p == nil || !ip.IsValid() {
		return ""
	}
	for _, r := range p.Egress {
		if orDeny(r.Action) != action || (len(r.Ports) > 0) != portScoped {
			continue
		}
		if portScoped && !slices.Contains(r.Ports, port) {
			continue
		}
		if r.matchesIP(ip) {
			return r.describe()
		}
	}
	return ""
}

// matchDomain mirrors the sidecar's first-match semantics, falling back to
// defaultAction. Valid IP and CIDR rules are skipped here (they are enforced
// by matchIP and the nft sets), while the query and domain patterns are
// normalized like the evaluator's (lowercase, drop one trailing root dot,
// Unicode labels to A-labels).
func (p *NetworkPolicy) matchDomain(domain string) (string, string) {
	if p == nil {
		return "deny", "policy API unavailable"
	}
	domain = policy.NormalizeDomainQuery(domain)
	for _, r := range p.Egress {
		target := strings.TrimSpace(r.Target)
		if target == "" {
			continue
		}
		if a, err := netip.ParseAddr(target); err == nil && a.Zone() == "" {
			continue
		}
		if _, err := netip.ParsePrefix(target); err == nil {
			continue
		}
		pattern := policy.CanonicalTargetKey(target)
		if pattern == "" {
			continue
		}
		if pattern == domain {
			return orDeny(r.Action), pattern
		}
		if strings.HasPrefix(pattern, "*.") {
			suffix := pattern[1:]
			if strings.HasSuffix(domain, suffix) && domain != pattern[2:] {
				return orDeny(r.Action), pattern
			}
		}
	}
	return orDeny(p.DefaultAction), "defaultAction"
}

func mustAddr(s string) netip.Addr {
	a, _ := netip.ParseAddr(s)
	return a
}

// flowPort parses a flow's destination port, or returns 0 if it is not one.
func flowPort(raw string) int {
	port, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}
	return port
}

func orDeny(a string) string {
	if strings.TrimSpace(a) == "" {
		return "deny"
	}
	return a
}

type nftDoc struct {
	Nftables []map[string]json.RawMessage `json:"nftables"`
}

type nftSet struct {
	Name  string            `json:"name"`
	Table string            `json:"table"`
	Elem  []json.RawMessage `json:"elem"`
}

// intervalFromAny decodes nft interval values: {"prefix":{"addr","len"}} or
// {"range":[from,to]}. Returns "" for anything else.
func intervalFromAny(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	if p, ok := m["prefix"].(map[string]any); ok {
		addr, _ := p["addr"].(string)
		length, _ := p["len"].(float64)
		pfx, err := netip.ParsePrefix(addr + "/" + strconv.Itoa(int(length)))
		if err == nil {
			return pfx.String()
		}
		return ""
	}
	if rg, ok := m["range"].([]any); ok && len(rg) == 2 {
		from, _ := rg[0].(string)
		to, _ := rg[1].(string)
		if from != "" && to != "" {
			return from + "-" + to
		}
	}
	return ""
}

type leaseKey struct {
	Set string
	IP  string
}

type leaseChange struct {
	Set     string
	IP      string
	Expires float64
}

type nftWatcher struct {
	bin  string
	sets map[leaseKey]float64
}

func newNftWatcher(bin string) *nftWatcher {
	return &nftWatcher{bin: bin, sets: map[leaseKey]float64{}}
}

func (w *nftWatcher) poll() (added, removed []leaseChange, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), policyTimeout)
	defer cancel()
	out, err := execCommand(ctx, w.bin, "-j", "list", "ruleset")
	if err != nil {
		return nil, nil, err
	}
	var doc nftDoc
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, nil, err
	}
	next := map[leaseKey]float64{}
	addEntry := func(setName, val string, expires float64) {
		if addr, err := netip.ParseAddr(val); err == nil {
			next[leaseKey{setName, addr.String()}] = expires
			return
		}
		// Interval sets render static CIDR (prefix) and range elements here.
		if _, err := netip.ParsePrefix(val); err == nil || strings.Contains(val, "-") {
			next[leaseKey{setName, val}] = expires
		}
	}
	for _, obj := range doc.Nftables {
		var s nftSet
		if json.Unmarshal(obj["set"], &s) != nil || s.Table != nftTableName {
			continue
		}
		for _, raw := range s.Elem {
			var plain string
			if json.Unmarshal(raw, &plain) == nil {
				addEntry(s.Name, plain, 0)
				continue
			}
			// Timeout elements are wrapped in {"elem": ...}; bare interval
			// elements ({"prefix":...}/{"range":[...]}) are not.
			var obj map[string]any
			if json.Unmarshal(raw, &obj) != nil {
				continue
			}
			if inner, ok := obj["elem"].(map[string]any); ok {
				expires, _ := inner["expires"].(float64)
				if expires == 0 {
					expires, _ = inner["timeout"].(float64)
				}
				switch v := inner["val"].(type) {
				case string:
					addEntry(s.Name, v, expires)
				default:
					if cidr := intervalFromAny(v); cidr != "" {
						addEntry(s.Name, cidr, expires)
					}
				}
				continue
			}
			if cidr := intervalFromAny(obj); cidr != "" {
				addEntry(s.Name, cidr, 0)
			}
		}
	}
	for k, expires := range next {
		if _, ok := w.sets[k]; !ok {
			added = append(added, leaseChange{k.Set, k.IP, expires})
		}
	}
	for k := range w.sets {
		if _, ok := next[k]; !ok {
			removed = append(removed, leaseChange{k.Set, k.IP, 0})
		}
	}
	sortChanges(added)
	sortChanges(removed)
	w.sets = next
	return added, removed, nil
}

func sortChanges(changes []leaseChange) {
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].Set != changes[j].Set {
			return changes[i].Set < changes[j].Set
		}
		return changes[i].IP < changes[j].IP
	})
}

func (w *nftWatcher) hasIP(ip string) (bool, float64) {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false, 0
	}
	for k, expires := range w.sets {
		if strings.HasPrefix(k.Set, "dyn_allow") && k.IP == addr.String() {
			return true, expires
		}
	}
	return false, 0
}

func execCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(string(out))
		}
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, detail)
	}
	return out, nil
}

type flowKey struct {
	IP   string
	Port string
}

type flowWatcher struct {
	proc          string
	listenerPorts map[string]struct{}
	flows         map[flowKey]string
}

func newFlowWatcher(proc string, extraListenerPorts ...string) *flowWatcher {
	ports := map[string]struct{}{
		"15353": {},
		"18080": {},
		"18081": {},
	}
	if mp := strings.TrimSpace(os.Getenv(constants.EnvMitmproxyPort)); mp != "" {
		ports[mp] = struct{}{}
	}
	for _, p := range extraListenerPorts {
		if p != "" {
			ports[p] = struct{}{}
		}
	}
	return &flowWatcher{proc: proc, listenerPorts: ports, flows: map[flowKey]string{}}
}

func (w *flowWatcher) poll() (established, closed []flowKey, err error) {
	current := map[flowKey]string{}
	for _, name := range []string{"net/tcp", "net/tcp6"} {
		data, err := os.ReadFile(w.proc + "/" + name)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, nil, err
		}
		for _, line := range strings.Split(string(data), "\n")[1:] {
			fields := strings.Fields(line)
			if len(fields) < 4 {
				continue
			}
			_, lport, ok := parseProcAddr(fields[1])
			if !ok || w.isListenerPort(lport) {
				continue
			}
			ip, port, ok := parseProcAddr(fields[2])
			if !ok || isLoopback(ip) {
				continue
			}
			st := fields[3]
			if st == "01" {
				current[flowKey{ip, port}] = st
			}
		}
	}
	for k := range current {
		if _, seen := w.flows[k]; !seen {
			established = append(established, k)
		}
	}
	for k := range w.flows {
		if _, ok := current[k]; !ok {
			closed = append(closed, k)
		}
	}
	w.flows = current
	return established, closed, nil
}

// parseProcAddr decodes "A1B2C3D4:01BB"; the kernel prints little-endian
// 32-bit words, so bytes reverse within each 4-byte group.
func parseProcAddr(field string) (ip, port string, ok bool) {
	host, portHex, found := strings.Cut(field, ":")
	if !found || (len(host) != 8 && len(host) != 32) {
		return "", "", false
	}
	raw, err := hex.DecodeString(host)
	if err != nil {
		return "", "", false
	}
	for group := 0; group < len(raw); group += 4 {
		raw[group], raw[group+3] = raw[group+3], raw[group]
		raw[group+1], raw[group+2] = raw[group+2], raw[group+1]
	}
	parsed := net.IP(raw)
	if len(host) == 8 {
		if v4 := parsed.To4(); v4 != nil {
			parsed = v4
		}
	}
	p, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return "", "", false
	}
	return parsed.String(), strconv.Itoa(int(p)), true
}

func isLoopback(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	return err != nil || addr.IsLoopback() || addr.IsUnspecified()
}

// isListenerPort drops inbound legs: accepted sockets on the sidecar's own
// listeners have the listener port as the LOCAL port.
func (w *flowWatcher) isListenerPort(port string) bool {
	if w != nil && w.listenerPorts != nil {
		_, ok := w.listenerPorts[port]
		return ok
	}
	return port == "18080" || port == "18081" || port == "15353"
}

func addrPortFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Port()
}

func runTrace(addr, nftBin string, interval time.Duration, proc string) {
	if interval <= 0 {
		interval = time.Second
	}
	bar := paint(cDim, "─────────────────────────────────────────────────────────────")
	fmt.Println(bar)
	fmt.Printf(" %s %s\n", paint(cBold, "egress-trace"),
		paint(cDim, "read-only watch of this egress namespace (Ctrl-C to stop)"))
	fmt.Printf(" %s %s\n", paint(cDim, fmt.Sprintf("%-10s", "policy")), addr+"/policy")
	fmt.Printf(" %s %s %s\n", paint(cDim, fmt.Sprintf("%-10s", "nft table")), nftTableName,
		paint(cDim, "(static sets + DNS-learned leases)"))
	fmt.Printf(" %s %s\n", paint(cDim, fmt.Sprintf("%-10s", "sockets")), proc+"/net/tcp{,6}")
	fmt.Printf(" %s %s\n", paint(cDim, fmt.Sprintf("%-10s", "note")),
		paint(cDim, "L7 request contents are never logged (by design)"))
	fmt.Println(bar)

	var pol *NetworkPolicy
	var lastSummary string

	nftw := newNftWatcher(nftBin)
	floww := newFlowWatcher(proc, addrPortFromURL(addr))

	// First snapshot is the baseline: existing sets are state, not events.
	if _, _, err := nftw.poll(); err != nil {
		warnf("nft: %v", err)
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	tick := 0
	for {
		if st, err := fetchPolicy(addr); err != nil {
			if tick%10 == 0 {
				warnf("policy API: %v", err)
			}
		} else {
			pol = st.Policy
			sum := st.Mode + "|" + pol.fingerprint()
			if sum != lastSummary {
				fmt.Printf("%s %s %s %s\n", stampDim(), paint(cBold, "POLICY"),
					paint(cBold, "mode="+st.Mode),
					paint(cDim, pol.summary()))
				if pol != nil {
					for _, r := range pol.Egress {
						color := cGreen
						if orDeny(r.Action) == "deny" {
							color = cRed
						}
						fmt.Printf("         %s %s\n", paint(color, fmt.Sprintf("%-5s", orDeny(r.Action))),
							paint(cBold, r.Target))
					}
				}
				lastSummary = sum
			}
		}

		if added, removed, err := nftw.poll(); err != nil {
			if tick%10 == 0 {
				warnf("nft: %v", err)
			}
		} else {
			for _, lc := range added {
				src, srcColor := "dns-learned", cCyan
				if action, target := pol.matchSetElement(lc.Set, mustAddr(lc.IP)); action != "" {
					src = fmt.Sprintf("static rule %s %s", action, target)
					if action == "deny" {
						srcColor = cRed
					} else {
						srcColor = cGreen
					}
				} else if strings.Contains(lc.IP, "/") || strings.Contains(lc.IP, "-") {
					if strings.Contains(lc.Set, "deny") {
						src, srcColor = "static CIDR deny", cRed
					} else {
						src, srcColor = "static CIDR rule", cGreen
					}
				}
				ttl := ""
				if lc.Expires > 0 {
					ttl = fmt.Sprintf(" ttl %ds", int(lc.Expires))
				}
				fmt.Printf("%s %s %s %s %s%s\n",
					stampDim(),
					paint(cBold+cGreen, "LEASE+"),
					paint(cBold, fmt.Sprintf("%-15s", lc.IP)),
					paint(cDim, "set="+lc.Set),
					paint(srcColor, src),
					paint(cYellow, ttl))
			}
			for _, lc := range removed {
				fmt.Printf("%s %s %s %s\n",
					stampDim(),
					paint(cDim, "LEASE-"),
					paint(cDim, fmt.Sprintf("%-15s", lc.IP)),
					paint(cDim, "set="+lc.Set))
			}
		}

		if established, closed, err := floww.poll(); err != nil {
			if tick%10 == 0 {
				warnf("proc: %v", err)
			}
		} else {
			for _, f := range established {
				note, noteColor := "", cDim
				if ok, expires := nftw.hasIP(f.IP); ok {
					note, noteColor = fmt.Sprintf("admitted via lease (ttl %ds)", int(expires)), cGreen
				} else if action, target := pol.matchIP(mustAddr(f.IP), flowPort(f.Port)); action == "allow" {
					note, noteColor = "static allow "+target, cGreen
				} else if action == "deny" {
					note, noteColor = "UNEXPECTED: static deny target connected", cRed+cBold
				} else if pol != nil && orDeny(pol.DefaultAction) == "allow" {
					note, noteColor = "default allow", cGreen
				}
				fmt.Printf("%s %s %s %s %s\n",
					stampDim(),
					paint(cBold+cCyan, "FLOW  "),
					paint(cBold, net.JoinHostPort(f.IP, f.Port)),
					paint(cGreen, "ESTABLISHED"),
					paint(noteColor, note))
			}
			for _, f := range closed {
				fmt.Printf("%s %s %s %s\n",
					stampDim(),
					paint(cDim, "FLOW  "),
					paint(cDim, net.JoinHostPort(f.IP, f.Port)),
					paint(cDim, "closed"))
			}
		}

		select {
		case <-stop:
			return
		case <-ticker.C:
			tick++
		}
	}
}

func stamp() string {
	return time.Now().Format("15:04:05.000")
}

func warnf(format string, args ...any) {
	fmt.Printf("%s %s "+format+"\n", append([]any{stampDim(), paint(cYellow, "WARN ")}, args...)...)
}

func runProbe(addr, domain string) int {
	st, err := fetchPolicy(addr)
	pol := (*NetworkPolicy)(nil)
	if err != nil {
		fmt.Printf("policy API unavailable (%v); verdict unknown\n", err)
	} else {
		pol = st.Policy
	}
	action, matched := pol.matchDomain(domain)
	verdictColor := cRed
	if action == "allow" {
		verdictColor = cGreen
	}
	fmt.Printf("policy verdict : %s (matched: %s)\n",
		paint(cBold+verdictColor, strings.ToUpper(action)),
		paint(cBold, matched))

	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, dnsProxyAddr)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	addrs, err := r.LookupHost(ctx, domain)
	switch {
	case err == nil:
		fmt.Printf("dns resolution : %s\n", strings.Join(addrs, ", "))
		if st != nil && st.EnforcementMode == "dns" {
			fmt.Println("outcome        : " + paint(cGreen, "resolved and allowed; DNS-only enforcement — admission is decided by name, there is no packet layer"))
		} else {
			fmt.Println("outcome        : " + paint(cGreen, "resolved; expect an nft lease for these IPs and an admitted dial"))
		}
	case isNXDOMAIN(err):
		fmt.Println("dns resolution : NXDOMAIN")
		if action == "deny" {
			fmt.Println("outcome        : " + paint(cRed, "denied by policy at the DNS layer (no network attempt will happen)"))
		} else {
			fmt.Println("outcome        : " + paint(cYellow, "not resolved — either the name does not exist upstream, or a platform overlay (deny.always) denies it; GET /policy does not include overlays"))
		}
	default:
		fmt.Printf("dns resolution : error (%v)\n", err)
		fmt.Println("outcome        : " + paint(cRed, "resolver/upstream failure — distinct from a policy denial"))
	}
	return 0
}

func isNXDOMAIN(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}
