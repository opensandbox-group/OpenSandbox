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

// Package forwarder implements the OSEP-0030 forward-mode relay: every
// redirected sandbox TCP connection is tunneled byte-for-byte to the
// configured gateway via HTTP CONNECT to its original IP:port. There is no
// local TLS interception and no direct-dial fallback: any tunnel failure
// resets the sandbox connection.
package forwarder

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
)

// Identity headers sent on every CONNECT (closed set of platform-truth fields).
const (
	HeaderSandboxID        = constants.HeaderSandboxID
	HeaderSandboxNamespace = constants.HeaderSandboxNamespace
	HeaderTenantName       = constants.HeaderTenantName
)

const (
	defaultDialTimeout      = 10 * time.Second
	defaultHandshakeTimeout = 10 * time.Second
	gatewayFallbackDelay    = 250 * time.Millisecond
	maxConnectResponseBytes = 64 * 1024
)

var connectReaderPool = sync.Pool{
	New: func() any { return bufio.NewReaderSize(nil, 4096) },
}

type headerCapReader struct {
	r         io.Reader
	remaining int64
	capped    bool
}

func (h *headerCapReader) Read(p []byte) (int, error) {
	if !h.capped {
		return h.r.Read(p)
	}
	if h.remaining <= 0 {
		return 0, errors.New("CONNECT response header exceeds 64 KiB limit")
	}
	if int64(len(p)) > h.remaining {
		p = p[:h.remaining]
	}
	n, err := h.r.Read(p)
	h.remaining -= int64(n)
	return n, err
}

// Identity is the server-assigned sandbox identity asserted on the tunnel.
// SandboxID is required; Namespace and TenantName are sent only when set.
type Identity struct {
	SandboxID  string
	Namespace  string
	TenantName string
}

// Config describes the gateway hop.
type Config struct {
	Scheme        string // "http" or "https"
	Host          string // gateway hostname or literal IP
	Port          int
	Authorization string // complete Proxy-Authorization value; never logged
	RootCAs       *x509.CertPool
	Identity      Identity
	// Mark is set as SO_MARK on every gateway socket (Linux only).
	Mark int
	// ResolveHost, when set, resolves Host into literal IPs instead of letting
	// net.Dialer read the Pod's workload-writable /etc/hosts and /etc/resolv.conf.
	ResolveHost func(ctx context.Context, host string) ([]netip.Addr, error)
}

// Forwarder relays accepted connections to the gateway.
type Forwarder struct {
	cfg              Config
	gatewayAddr      string
	dialTimeout      time.Duration
	handshakeTimeout time.Duration
	// Seams for tests; production uses the Linux socket options.
	originalDst func(net.Conn) (netip.AddrPort, error)
	dialGateway func(ctx context.Context) (net.Conn, error)
	resolveHost func(ctx context.Context, host string) ([]netip.Addr, error)
}

// New validates cfg and returns a Forwarder.
func New(cfg Config) (*Forwarder, error) {
	if cfg.Scheme != "http" && cfg.Scheme != "https" {
		return nil, fmt.Errorf("unsupported gateway scheme %q", cfg.Scheme)
	}
	if cfg.Host == "" || cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("invalid gateway address")
	}
	if strings.TrimSpace(cfg.Authorization) == "" {
		return nil, fmt.Errorf("gateway authorization is required")
	}
	if strings.ContainsAny(cfg.Authorization, "\r\n\x00") {
		return nil, fmt.Errorf("gateway authorization contains control characters")
	}
	if cfg.Identity.SandboxID == "" {
		return nil, fmt.Errorf("sandbox id is required")
	}
	for name, v := range map[string]string{
		HeaderSandboxID:        cfg.Identity.SandboxID,
		HeaderSandboxNamespace: cfg.Identity.Namespace,
		HeaderTenantName:       cfg.Identity.TenantName,
	} {
		if err := ValidateIdentityValue(v); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	f := &Forwarder{
		cfg:              cfg,
		gatewayAddr:      net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		dialTimeout:      defaultDialTimeout,
		handshakeTimeout: defaultHandshakeTimeout,
		originalDst:      originalDst,
		resolveHost:      cfg.ResolveHost,
	}
	f.dialGateway = f.dialGatewayConn
	return f, nil
}

// SetResolveHost configures the host resolver used before dialing the gateway.
// Must be called before Serve or ProbeGateway.
func (f *Forwarder) SetResolveHost(fn func(ctx context.Context, host string) ([]netip.Addr, error)) {
	f.resolveHost = fn
}

// ValidateIdentityValue accepts empty or printable ASCII without whitespace
// (0x21-0x7E), so identity can never inject or split CONNECT headers.
func ValidateIdentityValue(v string) error {
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return errors.New("must be printable ASCII without whitespace or control characters")
		}
	}
	return nil
}

// Serve accepts connections from ln until it is closed.
func (f *Forwarder) Serve(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			// Transient failures (e.g. EMFILE) must not stop the relay for
			// the sandbox's lifetime; back off and keep accepting.
			log.Warnf("[forward] accept failed: %v", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go f.handle(conn)
	}
}

func (f *Forwarder) handle(client net.Conn) {
	dst, err := f.originalDst(client)
	if err != nil {
		log.Warnf("[forward] original destination unavailable (remote=%s): %v", client.RemoteAddr(), err)
		reset(client)
		return
	}
	dst = netip.AddrPortFrom(dst.Addr().Unmap(), dst.Port())
	addr := dst.Addr()
	if !dst.IsValid() || dst.Port() == 0 || addr.IsLoopback() || addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() || addr.IsMulticast() ||
		addr == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		// Loopback, link-local, multicast, and broadcast are never redirected;
		// a direct dial to the forwarder port must not be relayed as egress.
		log.Warnf("[forward] refusing non-routable destination %s", dst)
		reset(client)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), f.dialTimeout+f.handshakeTimeout)
	upstream, upstreamReader, err := f.openTunnel(ctx, dst)
	cancel()
	if err != nil {
		log.Warnf("[forward] tunnel to %s via gateway failed: %v", dst, err)
		reset(client)
		return
	}
	log.Debugf("[forward] tunnel established to %s", dst)
	relay(client, upstream, upstreamReader)
}

// openTunnel dials the gateway and completes the CONNECT handshake. The
// returned reader must be used for upstream reads: it may already hold bytes
// the origin sent right after the 2xx response.
func (f *Forwarder) openTunnel(ctx context.Context, dst netip.AddrPort) (net.Conn, io.Reader, error) {
	upstream, err := f.dialGateway(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("dial gateway: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = upstream.SetDeadline(deadline)
	}
	if _, err := upstream.Write(f.connectRequest(dst)); err != nil {
		_ = upstream.Close()
		return nil, nil, fmt.Errorf("write CONNECT: %w", err)
	}
	capped := &headerCapReader{r: upstream, remaining: maxConnectResponseBytes, capped: true}
	br := connectReaderPool.Get().(*bufio.Reader)
	br.Reset(capped)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		br.Reset(nil)
		connectReaderPool.Put(br)
		_ = upstream.Close()
		return nil, nil, fmt.Errorf("read CONNECT response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		br.Reset(nil)
		connectReaderPool.Put(br)
		_ = upstream.Close()
		return nil, nil, fmt.Errorf("gateway answered %s", resp.Status)
	}
	// RFC 9110 §9.3.6: ignore any Content-Length/Transfer-Encoding framing on a
	// 2xx CONNECT response. Do not call resp.Body.Close(), which would drain
	// tunnel bytes (or block on client-first protocols) from br.
	capped.capped = false
	_ = upstream.SetDeadline(time.Time{})
	if br.Buffered() == 0 {
		br.Reset(nil)
		connectReaderPool.Put(br)
		return upstream, upstream, nil
	}
	return upstream, br, nil
}

func (f *Forwarder) connectRequest(dst netip.AddrPort) []byte {
	target := dst.String()
	var b strings.Builder
	fmt.Fprintf(&b, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
	fmt.Fprintf(&b, "Proxy-Authorization: %s\r\n", f.cfg.Authorization)
	fmt.Fprintf(&b, "%s: %s\r\n", HeaderSandboxID, f.cfg.Identity.SandboxID)
	if f.cfg.Identity.Namespace != "" {
		fmt.Fprintf(&b, "%s: %s\r\n", HeaderSandboxNamespace, f.cfg.Identity.Namespace)
	}
	if f.cfg.Identity.TenantName != "" {
		fmt.Fprintf(&b, "%s: %s\r\n", HeaderTenantName, f.cfg.Identity.TenantName)
	}
	b.WriteString("\r\n")
	return []byte(b.String())
}

// ProbeGateway checks that the gateway is reachable over the same path as a
// tunnel (forwarder mark, DNS, nft scope, TLS trust) without sending CONNECT.
func (f *Forwarder) ProbeGateway(ctx context.Context) error {
	conn, err := f.dialGateway(ctx)
	if err != nil {
		return err
	}
	return conn.Close()
}

func (f *Forwarder) dialGatewayConn(ctx context.Context) (net.Conn, error) {
	d := &net.Dialer{Timeout: f.dialTimeout, Control: MarkControl(f.cfg.Mark)}
	if f.resolveHost == nil {
		conn, err := d.DialContext(ctx, "tcp", f.gatewayAddr)
		if err != nil {
			return nil, err
		}
		return f.readyGatewayConn(ctx, conn)
	}
	dialCtx, cancel := context.WithTimeout(ctx, f.dialTimeout)
	ips, err := f.resolveHost(dialCtx, f.cfg.Host)
	cancel()
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("resolve %q: no addresses found", f.cfg.Host)
	}
	deadline, _ := dialCtx.Deadline()
	return dialResolvedAddrs(ctx, deadline, ips, f.cfg.Port, func(attemptCtx context.Context, addr string) (net.Conn, error) {
		return d.DialContext(attemptCtx, "tcp", addr)
	}, f.readyGatewayConn)
}

func (f *Forwarder) readyGatewayConn(ctx context.Context, conn net.Conn) (net.Conn, error) {
	if f.cfg.Scheme != "https" {
		return conn, nil
	}
	tlsConn := tls.Client(conn, &tls.Config{
		ServerName: f.cfg.Host,
		RootCAs:    f.cfg.RootCAs,
		MinVersion: tls.VersionTLS12,
	})
	hsCtx, cancel := context.WithTimeout(ctx, f.handshakeTimeout)
	defer cancel()
	if err := tlsConn.HandshakeContext(hsCtx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("gateway TLS handshake: %w", err)
	}
	return tlsConn, nil
}

// dialResolvedAddrs dials only the authorized literal IPs, sharing the remaining
// budget across candidates and staggering the two families when both are present.
func dialResolvedAddrs(
	ctx context.Context,
	deadline time.Time,
	ips []netip.Addr,
	port int,
	dial func(ctx context.Context, addr string) (net.Conn, error),
	ready func(ctx context.Context, conn net.Conn) (net.Conn, error),
) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dialCtx, cancelDial := context.WithDeadline(ctx, deadline)
	defer cancelDial()
	portStr := strconv.Itoa(port)
	attemptTCP := func(attemptCtx context.Context, ip netip.Addr) (net.Conn, error) {
		if err := context.Cause(attemptCtx); err != nil {
			return nil, err
		}
		attemptDeadline, _ := attemptCtx.Deadline()
		if !time.Now().Before(attemptDeadline) {
			return nil, context.DeadlineExceeded
		}
		conn, err := dial(attemptCtx, net.JoinHostPort(ip.Unmap().String(), portStr))
		if cause := context.Cause(attemptCtx); cause != nil {
			err = cause
		}
		if err == nil && !time.Now().Before(attemptDeadline) {
			err = context.DeadlineExceeded
		}
		if err != nil {
			if conn != nil {
				_ = conn.Close()
			}
			return nil, err
		}
		return conn, nil
	}

	if len(ips) == 0 {
		return nil, errors.New("no gateway addresses to dial")
	}
	primaryIPv4 := ips[0].Unmap().Is4()
	for i, ip := range ips[1:] {
		if ip.Unmap().Is4() == primaryIPv4 {
			continue
		}
		if i > 0 {
			// Resolvers can share the snapshot across dials. Preserve it and the
			// relative order of every candidate after the first two.
			ordered := make([]netip.Addr, 0, len(ips))
			ordered = append(ordered, ips[0], ip)
			ordered = append(ordered, ips[1:i+1]...)
			ips = append(ordered, ips[i+2:]...)
		}
		return dialStaggered(ctx, dialCtx, ips, func(attemptCtx context.Context, ip netip.Addr) (net.Conn, error) {
			conn, err := attemptTCP(attemptCtx, ip)
			if err != nil {
				return nil, err
			}
			// TLS has its own deadline and ends early if another candidate wins.
			return ready(ctx, conn)
		})
	}

	var lastErr error
	for i, ip := range ips {
		now := time.Now()
		attemptCtx, cancel := context.WithDeadline(dialCtx, now.Add(deadline.Sub(now)/time.Duration(len(ips)-i)))
		conn, err := attemptTCP(attemptCtx, ip)
		cancel()
		if err == nil {
			return ready(ctx, conn)
		}
		lastErr = err
		if dialCtx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

func dialStaggered(
	ctx, dialCtx context.Context,
	ips []netip.Addr,
	attempt func(context.Context, netip.Addr) (net.Conn, error),
) (net.Conn, error) {
	type result struct {
		index int
		conn  net.Conn
		err   error
	}
	results := make(chan result)
	deadline, _ := dialCtx.Deadline()
	// A TCP slice reserves time for queued candidates. Stop enforcing slices
	// as soon as every candidate has started so in-flight dials can run until
	// the shared deadline. A slice does not expire an ongoing TLS handshake.
	sliceTimers := make(map[int]*time.Timer, 2)
	stopSlices := func() {
		for index, timer := range sliceTimers {
			timer.Stop()
			delete(sliceTimers, index)
		}
	}
	defer stopSlices()
	next, inFlight := 0, 0
	start := func() {
		index, candidates := next, len(ips)-next
		next++
		inFlight++
		attemptCtx, cancel := context.WithCancelCause(dialCtx)
		if len(ips) > 2 && candidates > 1 {
			sliceTimers[index] = time.AfterFunc(time.Until(deadline)/time.Duration(candidates), func() {
				cancel(context.DeadlineExceeded)
			})
		}
		if next == len(ips) {
			stopSlices()
		}
		go func() {
			defer cancel(nil)
			conn, err := attempt(attemptCtx, ips[index])
			// The worker owns the connection until the scheduler receives it.
			// Cancellation releases workers even after the winner is returned.
			select {
			case results <- result{index, conn, err}:
			case <-ctx.Done():
				if conn != nil {
					_ = conn.Close()
				}
			}
		}()
	}
	start()
	timer := time.NewTimer(min(gatewayFallbackDelay, time.Until(deadline)/2))
	defer timer.Stop()
	fallback := timer.C
	var lastErr error
	for inFlight > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-fallback:
			fallback = nil
			if dialCtx.Err() == nil {
				start()
			}
		case done := <-results:
			inFlight--
			if timer := sliceTimers[done.index]; timer != nil {
				timer.Stop()
				delete(sliceTimers, done.index)
			}
			if done.err == nil {
				if err := ctx.Err(); err != nil {
					_ = done.conn.Close()
					return nil, err
				}
				return done.conn, nil
			}
			lastErr = done.err
			if next < len(ips) && dialCtx.Err() == nil {
				// A failure opens the next slot immediately, including before the stagger.
				fallback = nil
				for inFlight < 2 && next < len(ips) {
					start()
				}
			}
		}
	}
	return nil, lastErr
}

type closeWriter interface {
	CloseWrite() error
}

// relay copies bytes in both directions, preserving half-closes on clean EOF
// and aborting both connections if either copy fails.
func relay(client, upstream net.Conn, upstreamReader io.Reader) {
	var (
		wg      sync.WaitGroup
		aborted atomic.Bool
	)
	abort := func() {
		if aborted.CompareAndSwap(false, true) {
			reset(client)
			reset(upstream)
		}
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, err := io.Copy(upstream, client); err != nil {
			abort()
			return
		}
		if cw, ok := upstream.(closeWriter); ok {
			_ = cw.CloseWrite()
		} else {
			_ = upstream.Close()
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := io.Copy(client, upstreamReader); err != nil {
			abort()
			return
		}
		if cw, ok := client.(closeWriter); ok {
			_ = cw.CloseWrite()
		} else {
			_ = client.Close()
		}
	}()
	wg.Wait()
	_ = client.Close()
	_ = upstream.Close()
}

// reset closes c with SO_LINGER 0 so the peer sees an RST, not a clean EOF.
func reset(c net.Conn) {
	raw := c
	if tlsConn, ok := c.(*tls.Conn); ok {
		raw = tlsConn.NetConn()
	}
	if tc, ok := raw.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = raw.Close()
}
