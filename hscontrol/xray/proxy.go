// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package xray

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/rs/zerolog/log"
)

const (
	maxDNSQuerySize   = 4096
	defaultExitDialTO = 10 * time.Second
	defaultProxyHdrTO = 10 * time.Second
	socks5Version     = 0x05
	socks5AuthNone    = 0x00
	socks5CmdConnect  = 0x01
	socks5AtypIPv4    = 0x01
	socks5AtypDomain  = 0x03
	socks5AtypIPv6    = 0x04
)

var (
	blockedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("ff00::/8"),
	}

	errNonLoopbackProxy = errors.New("refusing to bind local proxy on non-loopback address without explicit opt-in")
	errRealityRequired  = errors.New("refusing non-Reality VLESS transport: security=reality_xtls with pbk is required")
	errBlockedExitDest  = errors.New("exit destination blocked by SSRF policy")
	errExitNoPublicIP   = errors.New("exit destination did not resolve to any allowed address")
	errExitDNSDisabled  = errors.New("exit DNS forwarding is disabled")
	errInvalidTarget    = errors.New("invalid target host:port")
	errDNSFrameTooLarge = errors.New("DNS frame exceeds maximum size")
)

// isBlockedExitAddr returns true for loopback, private, CGNAT, link-local,
// metadata, multicast, and unspecified addresses (including IPv4-mapped IPv6).
func isBlockedExitAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	a := addr.Unmap()
	if a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() || a.IsMulticast() || a.IsUnspecified() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// writeVLESSCommandHeader writes:
//
//	version(0x00) || uuid(16) || addonsLen(0x01) || cmd(1)
//
// followed by target framing for TCP commands.
func writeVLESSCommandHeader(w io.Writer, uuidStr string, cmd byte, target string) error {
	u, err := uuid.FromString(uuidStr)
	if err != nil {
		return fmt.Errorf("invalid VLESS UUID %q: %w", uuidStr, err)
	}
	b := u.Bytes()
	header := make([]byte, 0, 1+vlessUUIDLen+2+2+1+1+255)
	header = append(header, vlessVersion)
	header = append(header, b...)
	header = append(header, 1, cmd)

	if cmd == vlessAddonTCP {
		if err := writeVLESSTarget(&bufWriter{&header}, target); err != nil {
			return err
		}
	}

	_, err = w.Write(header)
	return err
}

type bufWriter struct{ buf *[]byte }

func (bw *bufWriter) Write(p []byte) (int, error) {
	*bw.buf = append(*bw.buf, p...)
	return len(p), nil
}

func writeVLESSTarget(w io.Writer, target string) error {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil || host == "" {
		return fmt.Errorf("%w: %q", errInvalidTarget, target)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return fmt.Errorf("%w: invalid port %q", errInvalidTarget, portStr)
	}
	header := make([]byte, 0, 2+1+1+len(host))
	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], uint16(port))
	header = append(header, portBuf[:]...)

	if addr, err := netip.ParseAddr(host); err == nil {
		a := addr.Unmap()
		if a.Is4() {
			v4 := a.As4()
			header = append(header, vlessAtypIPv4)
			header = append(header, v4[:]...)
		} else {
			v6 := a.As16()
			header = append(header, vlessAtypIPv6)
			header = append(header, v6[:]...)
		}
	} else {
		if len(host) > 255 {
			return fmt.Errorf("%w: domain too long", errInvalidTarget)
		}
		header = append(header, vlessAtypDomain, byte(len(host)))
		header = append(header, host...)
	}
	_, err = w.Write(header)
	return err
}

func readVLESSExitTarget(r io.Reader) (host string, port uint16, err error) {
	var hdr [3]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return "", 0, fmt.Errorf("reading exit target header: %w", err)
	}
	port = binary.BigEndian.Uint16(hdr[:2])
	if port == 0 {
		return "", 0, fmt.Errorf("%w: port 0", errInvalidTarget)
	}
	switch hdr[2] {
	case vlessAtypIPv4:
		var ip [4]byte
		if _, err := io.ReadFull(r, ip[:]); err != nil {
			return "", 0, fmt.Errorf("reading IPv4 target: %w", err)
		}
		return netip.AddrFrom4(ip).String(), port, nil
	case vlessAtypIPv6:
		var ip [16]byte
		if _, err := io.ReadFull(r, ip[:]); err != nil {
			return "", 0, fmt.Errorf("reading IPv6 target: %w", err)
		}
		return netip.AddrFrom16(ip).String(), port, nil
	case vlessAtypDomain:
		var l [1]byte
		if _, err := io.ReadFull(r, l[:]); err != nil {
			return "", 0, fmt.Errorf("reading domain length: %w", err)
		}
		if l[0] == 0 {
			return "", 0, fmt.Errorf("%w: empty domain", errInvalidTarget)
		}
		dom := make([]byte, l[0])
		if _, err := io.ReadFull(r, dom); err != nil {
			return "", 0, fmt.Errorf("reading domain target: %w", err)
		}
		return string(dom), port, nil
	default:
		return "", 0, fmt.Errorf("%w: unknown atyp %d", errInvalidTarget, hdr[2])
	}
}

func (s *Server) safeDialExit(ctx context.Context, host string, port uint16) (net.Conn, error) {
	timeout := s.cfg.ExitNode.DialTimeout
	if timeout <= 0 {
		timeout = defaultExitDialTO
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var ips []netip.Addr
	if addr, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{addr}
	} else {
		resolved, err := net.DefaultResolver.LookupNetIP(dialCtx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("resolving exit target: %w", err)
		}
		ips = resolved
	}

	var allowed []netip.Addr
	for _, ip := range ips {
		if !s.cfg.ExitNode.AllowPrivate && isBlockedExitAddr(ip) {
			continue
		}
		allowed = append(allowed, ip.Unmap())
	}
	if len(allowed) == 0 {
		return nil, errExitNoPublicIP
	}

	var lastErr error
	var d net.Dialer
	for _, ip := range allowed {
		// Dial the validated IP literal directly so DNS rebinding cannot
		// bypass the SSRF check.
		conn, err := d.DialContext(dialCtx, "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(int(port))))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// handleExitTCP serves a VLESS TCP exit tunnel stream. Destination hosts and
// IPs are intentionally never logged.
func (s *Server) handleExitTCP(ctx context.Context, client net.Conn) {
	timeout := s.cfg.ExitNode.DialTimeout
	if timeout <= 0 {
		timeout = defaultExitDialTO
	}
	_ = client.SetReadDeadline(time.Now().Add(timeout))
	host, port, err := readVLESSExitTarget(client)
	if err != nil {
		log.Debug().Err(err).Msg("xray: invalid exit TCP target")
		return
	}
	_ = client.SetReadDeadline(time.Time{})

	upstream, err := s.safeDialExit(ctx, host, port)
	if err != nil {
		// Fail closed without replying or logging destination details.
		log.Debug().Msg("xray: exit TCP dial refused")
		return
	}
	defer upstream.Close()

	if _, err := client.Write([]byte{vlessVersion}); err != nil {
		return
	}

	relayStream(client, upstream, true)
}

// handleExitDNS serves length-prefixed DNS-over-VLESS queries forwarded to the
// exit node's configured upstream resolver (DoH HTTPS URL or host:port UDP/TCP).
// Query names and answers are never logged.
func (s *Server) handleExitDNS(ctx context.Context, client net.Conn) {
	if !s.cfg.ExitNode.AllowDNS {
		log.Debug().Msg("xray: exit DNS refused (disabled)")
		return
	}
	upstream := strings.TrimSpace(s.cfg.ExitNode.DNSUpstream)
	if upstream == "" {
		upstream = "https://cloudflare-dns.com/dns-query"
	}

	if _, err := client.Write([]byte{vlessVersion}); err != nil {
		return
	}

	timeout := s.cfg.ExitNode.DialTimeout
	if timeout <= 0 {
		timeout = defaultExitDialTO
	}
	httpClient := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
				h, pStr, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				p, err := strconv.Atoi(pStr)
				if err != nil || p <= 0 || p > 65535 {
					return nil, errInvalidTarget
				}
				return s.safeDialExit(dialCtx, h, uint16(p))
			},
		},
	}
	defer httpClient.CloseIdleConnections()

	var lenBuf [2]byte
	for {
		_ = client.SetReadDeadline(time.Now().Add(30 * time.Second))
		if _, err := io.ReadFull(client, lenBuf[:]); err != nil {
			return
		}
		qLen := int(binary.BigEndian.Uint16(lenBuf[:]))
		if qLen == 0 || qLen > maxDNSQuerySize {
			return
		}
		query := make([]byte, qLen)
		if _, err := io.ReadFull(client, query); err != nil {
			return
		}
		_ = client.SetReadDeadline(time.Time{})

		respBytes, err := s.forwardDNSQuery(ctx, httpClient, upstream, query, timeout)
		if err != nil || len(respBytes) > maxDNSQuerySize {
			return
		}
		binary.BigEndian.PutUint16(lenBuf[:], uint16(len(respBytes)))
		if _, err := client.Write(lenBuf[:]); err != nil {
			return
		}
		if _, err := client.Write(respBytes); err != nil {
			return
		}
	}
}

func (s *Server) forwardDNSQuery(
	ctx context.Context,
	httpClient *http.Client,
	upstream string,
	query []byte,
	timeout time.Duration,
) ([]byte, error) {
	if strings.HasPrefix(upstream, "https://") {
		qCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		req, err := http.NewRequestWithContext(qCtx, http.MethodPost, upstream, bytes.NewReader(query))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/dns-message")
		req.Header.Set("Accept", "application/dns-message")
		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("upstream DoH returned HTTP %d", resp.StatusCode)
		}
		return io.ReadAll(io.LimitReader(resp.Body, maxDNSQuerySize+1))
	}

	// Plain UDP upstream (host:port) for private/local DNS resolvers.
	host, portStr, err := net.SplitHostPort(upstream)
	if err != nil {
		return nil, fmt.Errorf("invalid dns_upstream %q: %w", upstream, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("invalid dns_upstream port %q", portStr)
	}
	qCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var targetIP netip.Addr
	if addr, err := netip.ParseAddr(host); err == nil {
		if !s.cfg.ExitNode.AllowPrivate && isBlockedExitAddr(addr) {
			return nil, errBlockedExitDest
		}
		targetIP = addr.Unmap()
	} else {
		ips, err := net.DefaultResolver.LookupNetIP(qCtx, "ip", host)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			if !s.cfg.ExitNode.AllowPrivate && isBlockedExitAddr(ip) {
				continue
			}
			targetIP = ip.Unmap()
			break
		}
		if !targetIP.IsValid() {
			return nil, errExitNoPublicIP
		}
	}
	var d net.Dialer
	conn, err := d.DialContext(qCtx, "udp", net.JoinHostPort(targetIP.String(), strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := qCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	buf := make([]byte, maxDNSQuerySize)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

func relayBidirectional(a, b net.Conn) {
	relayStream(a, b, false)
}

// relayStream copies traffic in both directions. When closeAOnUnsupported is
// true (server-side exit relay), EOF from b falls back to closing a if a does
// not support CloseWrite (e.g. *utls.UConn) so the remote client never hangs
// waiting for EOF.
func relayStream(a, b net.Conn, closeAOnUnsupported bool) {
	var wg sync.WaitGroup
	wg.Add(2)
	pipe := func(dst, src net.Conn, closeOnUnsupported bool) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			err := cw.CloseWrite()
			if err != nil && closeOnUnsupported && errors.Is(err, errors.ErrUnsupported) {
				_ = dst.Close()
			}
		} else if closeOnUnsupported {
			_ = dst.Close()
		}
	}
	go pipe(a, b, closeAOnUnsupported)
	go pipe(b, a, false)
	wg.Wait()
}

// DialVLESSTCP opens a TCP tunnel through the VLESS+Reality server to target
// (host:port), ensuring DNS resolution happens remotely on the exit node.
// Unless cfg.AllowInsecureTLS is true, real Reality (reality_xtls + pbk) is
// enforced (fail-closed).
func DialVLESSTCP(ctx context.Context, cfg *VLESSConfig, target string) (net.Conn, error) {
	return dialVLESSCommand(ctx, cfg, vlessAddonTCP, target, false)
}

// DialVLESSTCPWithOptions is like DialVLESSTCP with an explicit opt-in to
// bypass strict Reality enforcement (for non-stealth tests only).
func DialVLESSTCPWithOptions(ctx context.Context, cfg *VLESSConfig, target string, allowNonReality bool) (net.Conn, error) {
	return dialVLESSCommand(ctx, cfg, vlessAddonTCP, target, allowNonReality)
}

// QueryDNSOverVLESS sends a raw DNS wire query over an authenticated
// VLESS+Reality stream (with Vision padding/chaff) and returns the raw DNS
// wire response.
func QueryDNSOverVLESS(ctx context.Context, cfg *VLESSConfig, query []byte) ([]byte, error) {
	return queryDNSWithOptions(ctx, cfg, query, false)
}

func queryDNSWithOptions(ctx context.Context, cfg *VLESSConfig, query []byte, allowNonReality bool) ([]byte, error) {
	if len(query) == 0 || len(query) > maxDNSQuerySize {
		return nil, errDNSFrameTooLarge
	}
	conn, err := dialVLESSCommand(ctx, cfg, vlessAddonDNS, "", allowNonReality)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(defaultExitDialTO))
	}

	var lenBuf [2]byte
	binary.BigEndian.PutUint16(lenBuf[:], uint16(len(query)))
	if _, err := conn.Write(lenBuf[:]); err != nil {
		return nil, err
	}
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
		return nil, err
	}
	rLen := int(binary.BigEndian.Uint16(lenBuf[:]))
	if rLen == 0 || rLen > maxDNSQuerySize {
		return nil, errDNSFrameTooLarge
	}
	resp := make([]byte, rLen)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func dialVLESSCommand(ctx context.Context, cfg *VLESSConfig, cmd byte, target string, allowNonReality bool) (net.Conn, error) {
	if cfg == nil {
		return nil, fmt.Errorf("nil VLESS config")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	sec := normalizeListenerSecurity(cfg.Security)
	if !allowNonReality && (sec != "reality_xtls" || cfg.PublicKey == "") {
		return nil, errRealityRequired
	}

	// Enable XTLS-Vision packet-length padding and chaff framing by default on
	// Reality streams (or whenever flow=xtls-rprx-vision is configured).
	useVision := sec == "reality_xtls" || strings.EqualFold(cfg.Flow, "xtls-rprx-vision")
	wireCmd := cmd
	if useVision {
		switch cmd {
		case vlessAddonTCP:
			wireCmd = vlessAddonVisionTCP
		case vlessAddonDNS:
			wireCmd = vlessAddonVisionDNS
		}
	}

	conn, timeout, err := dialVLESSConn(ctx, cfg)
	if err != nil {
		return nil, err
	}

	if useVision {
		if err := writeVLESSCommandHeader(conn, cfg.ID, wireCmd, ""); err != nil {
			conn.Close()
			return nil, err
		}
		conn = NewVisionConn(conn, true)
		if cmd == vlessAddonTCP {
			if err := writeVLESSTarget(conn, target); err != nil {
				conn.Close()
				return nil, err
			}
		}
	} else if err := writeVLESSCommandHeader(conn, cfg.ID, wireCmd, target); err != nil {
		conn.Close()
		return nil, err
	}

	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err != nil {
		conn.Close()
		return nil, fmt.Errorf("reading VLESS exit ack: %w", err)
	}
	_ = conn.SetReadDeadline(time.Time{})
	if ack[0] != vlessVersion {
		conn.Close()
		return nil, fmt.Errorf("unexpected VLESS exit version %d", ack[0])
	}
	return conn, nil
}

// LocalProxyConfig configures the local SOCKS5 + HTTP CONNECT + DNS tunnel
// proxy that routes network activity through StealthScale (VLESS+Reality).
type LocalProxyConfig struct {
	VLESS                  *VLESSConfig
	ListenAddr             string // Default: 127.0.0.1:1080
	DNSListenAddr          string // Optional: e.g. 127.0.0.1:5353
	AllowRemoteBind        bool
	AllowInsecureTransport bool
	DialTimeout            time.Duration
}

// LocalProxy accepts local SOCKS5, HTTP CONNECT, and optional UDP/TCP DNS
// requests and tunnels every single one over VLESS+Reality with zero direct
// fallback (fail-closed).
type LocalProxy struct {
	cfg     LocalProxyConfig
	tcpLn   net.Listener
	dnsUDP  *net.UDPConn
	dnsTCP  net.Listener
	mu      sync.Mutex
	started bool
}

// NewLocalProxy validates cfg and constructs a LocalProxy.
func NewLocalProxy(cfg LocalProxyConfig) (*LocalProxy, error) {
	if cfg.VLESS == nil {
		return nil, fmt.Errorf("nil VLESS config")
	}
	if err := cfg.VLESS.Validate(); err != nil {
		return nil, err
	}
	sec := normalizeListenerSecurity(cfg.VLESS.Security)
	if !cfg.AllowInsecureTransport && (sec != "reality_xtls" || cfg.VLESS.PublicKey == "") {
		return nil, errRealityRequired
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "127.0.0.1:1080"
	}
	if !cfg.AllowRemoteBind {
		if err := ensureLoopbackBind(cfg.ListenAddr); err != nil {
			return nil, err
		}
		if cfg.DNSListenAddr != "" {
			if err := ensureLoopbackBind(cfg.DNSListenAddr); err != nil {
				return nil, err
			}
		}
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultExitDialTO
	}
	return &LocalProxy{cfg: cfg}, nil
}

func ensureLoopbackBind(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%w: %q", errInvalidTarget, addr)
	}
	if host == "localhost" {
		return nil
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Unmap().IsLoopback() {
		return fmt.Errorf("%w: %q", errNonLoopbackProxy, addr)
	}
	return nil
}

// Start binds the TCP proxy (and optional DNS forwarder) listeners.
func (p *LocalProxy) Start(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started {
		return nil
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", p.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("binding local proxy %s: %w", p.cfg.ListenAddr, err)
	}
	p.tcpLn = ln

	if p.cfg.DNSListenAddr != "" {
		udpConn, err := lc.ListenPacket(ctx, "udp", p.cfg.DNSListenAddr)
		if err != nil {
			_ = ln.Close()
			return fmt.Errorf("binding local DNS UDP %s: %w", p.cfg.DNSListenAddr, err)
		}
		p.dnsUDP = udpConn.(*net.UDPConn)
		dnsTCP, err := lc.Listen(ctx, "tcp", p.cfg.DNSListenAddr)
		if err != nil {
			_ = udpConn.Close()
			_ = ln.Close()
			return fmt.Errorf("binding local DNS TCP %s: %w", p.cfg.DNSListenAddr, err)
		}
		p.dnsTCP = dnsTCP
	}
	p.started = true
	return nil
}

// Addr returns the bound TCP proxy address after Start.
func (p *LocalProxy) Addr() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tcpLn == nil {
		return ""
	}
	return p.tcpLn.Addr().String()
}

// DNSAddr returns the bound DNS forwarder address after Start, if enabled.
func (p *LocalProxy) DNSAddr() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dnsUDP == nil {
		return ""
	}
	return p.dnsUDP.LocalAddr().String()
}

// Run serves proxy (and optional DNS) traffic until ctx is cancelled.
func (p *LocalProxy) Run(ctx context.Context) error {
	if err := p.Start(ctx); err != nil {
		return err
	}
	var wg sync.WaitGroup
	go func() {
		<-ctx.Done()
		p.Close()
	}()

	if p.dnsUDP != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.serveDNSUDP(ctx)
		}()
	}
	if p.dnsTCP != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.serveDNSTCP(ctx)
		}()
	}

	for {
		conn, err := p.tcpLn.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				wg.Wait()
				return nil
			}
			continue
		}
		go p.handleClient(ctx, conn)
	}
}

// Close closes all listeners.
func (p *LocalProxy) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tcpLn != nil {
		_ = p.tcpLn.Close()
	}
	if p.dnsUDP != nil {
		_ = p.dnsUDP.Close()
	}
	if p.dnsTCP != nil {
		_ = p.dnsTCP.Close()
	}
}

func (p *LocalProxy) handleClient(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(defaultProxyHdrTO))
	br := bufio.NewReader(conn)
	first, err := br.Peek(1)
	if err != nil {
		return
	}
	switch first[0] {
	case socks5Version:
		p.handleSOCKS5(ctx, conn, br)
	case 'C':
		p.handleHTTPConnect(ctx, conn, br)
	default:
		// Refuse unknown protocols instead of leaking or redirecting.
		return
	}
}

func (p *LocalProxy) handleSOCKS5(ctx context.Context, conn net.Conn, br *bufio.Reader) {
	var verN [2]byte
	if _, err := io.ReadFull(br, verN[:]); err != nil || verN[0] != socks5Version {
		return
	}
	methods := make([]byte, verN[1])
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	// Accept NO AUTH (0x00).
	if _, err := conn.Write([]byte{socks5Version, socks5AuthNone}); err != nil {
		return
	}

	var reqHdr [4]byte
	if _, err := io.ReadFull(br, reqHdr[:]); err != nil || reqHdr[0] != socks5Version {
		return
	}
	if reqHdr[1] != socks5CmdConnect {
		// Reject BIND / UDP ASSOCIATE cleanly — never leak UDP directly.
		_, _ = conn.Write([]byte{socks5Version, 0x07, 0x00, socks5AtypIPv4, 0, 0, 0, 0, 0, 0})
		return
	}

	var host string
	switch reqHdr[3] {
	case socks5AtypIPv4:
		var ip [4]byte
		if _, err := io.ReadFull(br, ip[:]); err != nil {
			return
		}
		host = netip.AddrFrom4(ip).String()
	case socks5AtypIPv6:
		var ip [16]byte
		if _, err := io.ReadFull(br, ip[:]); err != nil {
			return
		}
		host = netip.AddrFrom16(ip).String()
	case socks5AtypDomain:
		var l [1]byte
		if _, err := io.ReadFull(br, l[:]); err != nil || l[0] == 0 {
			return
		}
		dom := make([]byte, l[0])
		if _, err := io.ReadFull(br, dom); err != nil {
			return
		}
		host = string(dom)
	default:
		_, _ = conn.Write([]byte{socks5Version, 0x08, 0x00, socks5AtypIPv4, 0, 0, 0, 0, 0, 0})
		return
	}

	var portBuf [2]byte
	if _, err := io.ReadFull(br, portBuf[:]); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(portBuf[:])
	target := net.JoinHostPort(host, strconv.Itoa(int(port)))

	_ = conn.SetReadDeadline(time.Time{})
	dialCtx, cancel := context.WithTimeout(ctx, p.cfg.DialTimeout)
	defer cancel()
	upstream, err := dialVLESSCommand(dialCtx, p.cfg.VLESS, vlessAddonTCP, target, p.cfg.AllowInsecureTransport)
	if err != nil {
		_, _ = conn.Write([]byte{socks5Version, 0x05, 0x00, socks5AtypIPv4, 0, 0, 0, 0, 0, 0})
		return
	}
	defer upstream.Close()

	if _, err := conn.Write([]byte{socks5Version, 0x00, 0x00, socks5AtypIPv4, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	relayBidirectional(&bufferedConn{Conn: conn, r: br}, upstream)
}

func (p *LocalProxy) handleHTTPConnect(ctx context.Context, conn net.Conn, br *bufio.Reader) {
	line, err := br.ReadString('\n')
	if err != nil {
		return
	}
	parts := strings.Fields(line)
	if len(parts) < 3 || parts[0] != http.MethodConnect {
		_, _ = io.WriteString(conn, "HTTP/1.1 405 Method Not Allowed\r\nConnection: close\r\n\r\n")
		return
	}
	target := parts[1]
	// Drain remaining request headers (bounded to prevent memory abuse).
	for i := 0; i < 64; i++ {
		h, err := br.ReadString('\n')
		if err != nil {
			return
		}
		if h == "\r\n" || h == "\n" {
			break
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	dialCtx, cancel := context.WithTimeout(ctx, p.cfg.DialTimeout)
	defer cancel()
	upstream, err := dialVLESSCommand(dialCtx, p.cfg.VLESS, vlessAddonTCP, target, p.cfg.AllowInsecureTransport)
	if err != nil {
		_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n")
		return
	}
	defer upstream.Close()

	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	relayBidirectional(&bufferedConn{Conn: conn, r: br}, upstream)
}

func dnsServFail(query []byte) []byte {
	if len(query) < 12 {
		return nil
	}
	resp := make([]byte, len(query))
	copy(resp, query)
	resp[2] = (query[2] & 0x01) | 0x80 // QR=1, preserve RD
	resp[3] = 0x82                     // RA=1, RCODE=SERVFAIL (2)
	return resp
}

func (p *LocalProxy) serveDNSUDP(ctx context.Context) {
	buf := make([]byte, maxDNSQuerySize)
	for {
		n, addr, err := p.dnsUDP.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		query := make([]byte, n)
		copy(query, buf[:n])
		go func(q []byte, dst *net.UDPAddr) {
			qCtx, cancel := context.WithTimeout(ctx, p.cfg.DialTimeout)
			defer cancel()
			resp, err := p.queryDNS(qCtx, q)
			if err != nil {
				resp = dnsServFail(q)
			}
			if len(resp) > 0 {
				_, _ = p.dnsUDP.WriteToUDP(resp, dst)
			}
		}(query, addr)
	}
}

func (p *LocalProxy) serveDNSTCP(ctx context.Context) {
	for {
		conn, err := p.dnsTCP.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		go func(c net.Conn) {
			defer c.Close()
			var lenBuf [2]byte
			_ = c.SetReadDeadline(time.Now().Add(defaultProxyHdrTO))
			if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
				return
			}
			qLen := int(binary.BigEndian.Uint16(lenBuf[:]))
			if qLen == 0 || qLen > maxDNSQuerySize {
				return
			}
			q := make([]byte, qLen)
			if _, err := io.ReadFull(c, q); err != nil {
				return
			}
			qCtx, cancel := context.WithTimeout(ctx, p.cfg.DialTimeout)
			defer cancel()
			resp, err := p.queryDNS(qCtx, q)
			if err != nil {
				resp = dnsServFail(q)
			}
			if len(resp) == 0 || len(resp) > maxDNSQuerySize {
				return
			}
			binary.BigEndian.PutUint16(lenBuf[:], uint16(len(resp)))
			_, _ = c.Write(lenBuf[:])
			_, _ = c.Write(resp)
		}(conn)
	}
}

func (p *LocalProxy) queryDNS(ctx context.Context, query []byte) ([]byte, error) {
	conn, err := dialVLESSCommand(ctx, p.cfg.VLESS, vlessAddonDNS, "", p.cfg.AllowInsecureTransport)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	var lenBuf [2]byte
	binary.BigEndian.PutUint16(lenBuf[:], uint16(len(query)))
	if _, err := conn.Write(lenBuf[:]); err != nil {
		return nil, err
	}
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
		return nil, err
	}
	rLen := int(binary.BigEndian.Uint16(lenBuf[:]))
	if rLen == 0 || rLen > maxDNSQuerySize {
		return nil, errDNSFrameTooLarge
	}
	resp := make([]byte, rLen)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return nil, err
	}
	return resp, nil
}
