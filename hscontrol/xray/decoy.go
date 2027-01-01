// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package xray

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	utls "github.com/refraction-networking/utls"
	reality "github.com/xtls/reality"
)

var (
	errDecoyProxyRequired = errors.New("decoy_proxy is required when require_decoy_proxy=true (refusing direct decoy egress)")
	errUnsupportedProxy   = errors.New("unsupported decoy_proxy scheme (expected socks5, socks5h, http, or https)")

	// Cached TLS 1.3 session tickets per decoy SNI for legitimate resumption
	// mimicry on decoy fallback/warming connections.
	decoySessionCache = utls.NewLRUClientSessionCache(64)

	subresourceRe = regexp.MustCompile(`(?i)(?:href|src)\s*=\s*["']([^"'#]+)["']`)

	postHandshakePrimeMu sync.Mutex
)

// RedactProxyURL removes any embedded username/password from raw so proxy URLs
// can be safely printed in logs, errors, and config dumps.
func RedactProxyURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "<redacted-proxy-url>"
	}
	if u.User != nil {
		u.User = url.UserPassword("<redacted>", "<redacted>")
	}
	return u.String()
}

// NewDecoyDialer returns a DialContext function for Reality server-to-decoy
// egress (MirrorConn, ProbeRealityDest, and post-handshake record priming).
// When proxyURL is configured, all decoy connections tunnel through that proxy
// with zero direct fallback. When requireProxy is true and proxyURL is empty,
// construction fails closed immediately.
func NewDecoyDialer(proxyURL string, requireProxy bool) (func(ctx context.Context, network, address string) (net.Conn, error), error) {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		if requireProxy {
			return nil, errDecoyProxyRequired
		}
		var d net.Dialer
		return d.DialContext, nil
	}

	u, err := url.Parse(proxyURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid decoy_proxy URL %q", RedactProxyURL(proxyURL))
	}
	switch strings.ToLower(u.Scheme) {
	case "socks5", "socks5h":
		return func(ctx context.Context, network, address string) (net.Conn, error) {
			return dialViaSOCKS5(ctx, u, address)
		}, nil
	case "http", "https":
		return func(ctx context.Context, network, address string) (net.Conn, error) {
			return dialViaHTTPConnect(ctx, u, address)
		}, nil
	default:
		return nil, fmt.Errorf("%w: %q", errUnsupportedProxy, u.Scheme)
	}
}

func dialViaSOCKS5(ctx context.Context, proxyURL *url.URL, targetAddr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil, fmt.Errorf("decoy SOCKS5 invalid target %q: %w", targetAddr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("decoy SOCKS5 invalid port %q", portStr)
	}
	proxyAddr := proxyURL.Host
	if _, _, splitErr := net.SplitHostPort(proxyAddr); splitErr != nil {
		proxyAddr = net.JoinHostPort(proxyAddr, "1080")
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("decoy SOCKS5 proxy %s unreachable (no direct fallback): %w", RedactProxyURL(proxyURL.String()), err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	}

	hasAuth := proxyURL.User != nil
	if hasAuth {
		_, err = conn.Write([]byte{0x05, 0x02, 0x00, 0x02})
	} else {
		_, err = conn.Write([]byte{0x05, 0x01, 0x00})
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		conn.Close()
		return nil, err
	}
	if methodResp[0] != 0x05 {
		conn.Close()
		return nil, fmt.Errorf("decoy SOCKS5 invalid version %d", methodResp[0])
	}
	switch methodResp[1] {
	case 0x00:
		// no auth
	case 0x02:
		if !hasAuth {
			conn.Close()
			return nil, fmt.Errorf("decoy SOCKS5 requires credentials")
		}
		user := proxyURL.User.Username()
		pass, _ := proxyURL.User.Password()
		if len(user) > 255 || len(pass) > 255 {
			conn.Close()
			return nil, fmt.Errorf("decoy SOCKS5 credentials too long")
		}
		authReq := make([]byte, 0, 3+len(user)+len(pass))
		authReq = append(authReq, 0x01, byte(len(user)))
		authReq = append(authReq, user...)
		authReq = append(authReq, byte(len(pass)))
		authReq = append(authReq, pass...)
		if _, err := conn.Write(authReq); err != nil {
			conn.Close()
			return nil, err
		}
		clear(authReq)
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil || authResp[1] != 0x00 {
			conn.Close()
			return nil, fmt.Errorf("decoy SOCKS5 auth failed")
		}
	default:
		conn.Close()
		return nil, fmt.Errorf("decoy SOCKS5 unsupported auth method %d", methodResp[1])
	}

	// Send CONNECT using ATYP=DOMAIN so DNS resolution happens at the proxy
	// (prevents local DNS leak of the decoy destination).
	req := make([]byte, 0, 7+len(host))
	req = append(req, 0x05, 0x01, 0x00)
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 0x01)
			req = append(req, ip4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			conn.Close()
			return nil, fmt.Errorf("decoy SOCKS5 hostname too long")
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	req = append(req, byte(port>>8), byte(port))
	if _, err := conn.Write(req); err != nil {
		conn.Close()
		return nil, err
	}

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		conn.Close()
		return nil, err
	}
	if hdr[0] != 0x05 || hdr[1] != 0x00 {
		conn.Close()
		return nil, fmt.Errorf("decoy SOCKS5 CONNECT refused (code %d)", hdr[1])
	}
	var skipLen int
	switch hdr[3] {
	case 0x01:
		skipLen = 4 + 2
	case 0x04:
		skipLen = 16 + 2
	case 0x03:
		var l [1]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			conn.Close()
			return nil, err
		}
		skipLen = int(l[0]) + 2
	default:
		conn.Close()
		return nil, fmt.Errorf("decoy SOCKS5 invalid reply atyp %d", hdr[3])
	}
	if _, err := io.CopyN(io.Discard, conn, int64(skipLen)); err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func dialViaHTTPConnect(ctx context.Context, proxyURL *url.URL, targetAddr string) (net.Conn, error) {
	proxyAddr := proxyURL.Host
	if _, _, splitErr := net.SplitHostPort(proxyAddr); splitErr != nil {
		if strings.EqualFold(proxyURL.Scheme, "https") {
			proxyAddr = net.JoinHostPort(proxyAddr, "443")
		} else {
			proxyAddr = net.JoinHostPort(proxyAddr, "8080")
		}
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("decoy HTTP proxy %s unreachable (no direct fallback): %w", RedactProxyURL(proxyURL.String()), err)
	}
	if strings.EqualFold(proxyURL.Scheme, "https") {
		host, _, _ := net.SplitHostPort(proxyAddr)
		tc := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
		if err := tc.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, fmt.Errorf("decoy HTTPS proxy handshake failed: %w", err)
		}
		conn = tc
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	}

	var req strings.Builder
	req.WriteString("CONNECT ")
	req.WriteString(targetAddr)
	req.WriteString(" HTTP/1.1\r\nHost: ")
	req.WriteString(targetAddr)
	req.WriteString("\r\n")
	if proxyURL.User != nil {
		user := proxyURL.User.Username()
		pass, _ := proxyURL.User.Password()
		tok := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
		req.WriteString("Proxy-Authorization: Basic ")
		req.WriteString(tok)
		req.WriteString("\r\n")
	}
	req.WriteString("\r\n")
	if _, err := io.WriteString(conn, req.String()); err != nil {
		conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("decoy HTTP CONNECT response: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("decoy HTTP CONNECT refused: HTTP %d", resp.StatusCode)
	}
	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

// PrimePostHandshakeRecordsLens replaces reality.DetectPostHandshakeRecordsLens
// so post-handshake NewSessionTicket record-length and CCS-limit probing ALWAYS
// dials through rc.DialContext (honoring decoy_proxy / require_decoy_proxy)
// instead of leaking the server's real IP via raw net.Dial.
func PrimePostHandshakeRecordsLens(ctx context.Context, rc *reality.Config) {
	if rc == nil || rc.DialContext == nil {
		return
	}
	postHandshakePrimeMu.Lock()
	defer postHandshakePrimeMu.Unlock()

	dial := rc.DialContext
	for sni := range rc.ServerNames {
		for alpn := range 3 {
			key := rc.Dest + " " + sni + " " + strconv.Itoa(alpn)
			if _, loaded := reality.GlobalPostHandshakeRecordsLens.LoadOrStore(key, false); loaded {
				continue
			}
			go primeOnePostHandshake(ctx, dial, rc.Type, rc.Dest, sni, alpn, key)
			go primeOneCCSLimit(ctx, dial, rc.Type, rc.Dest, sni, alpn, key)
		}
	}
}

func primeOnePostHandshake(
	ctx context.Context,
	dial func(context.Context, string, string) (net.Conn, error),
	network, dest, sni string,
	alpn int,
	key string,
) {
	defer func() {
		val, _ := reality.GlobalPostHandshakeRecordsLens.Load(key)
		if _, ok := val.(bool); ok {
			reality.GlobalPostHandshakeRecordsLens.Store(key, []int{})
		}
	}()
	pCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	target, err := dial(pCtx, network, dest)
	if err != nil {
		return
	}
	defer target.Close()

	detectConn := &postHandshakeDetectConn{Conn: target, key: key}
	fp := utls.HelloChrome_Auto
	nextProtos := []string{"h2", "http/1.1"}
	if alpn != 2 {
		fp = utls.HelloGolang
	}
	if alpn == 1 {
		nextProtos = []string{"http/1.1"}
	}
	if alpn == 0 {
		nextProtos = nil
	}
	uConn := utls.UClient(detectConn, &utls.Config{
		ServerName:         sni,
		NextProtos:         nextProtos,
		ClientSessionCache: decoySessionCache,
	}, fp)
	if err := uConn.HandshakeContext(pCtx); err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, uConn)
}

func primeOneCCSLimit(
	ctx context.Context,
	dial func(context.Context, string, string) (net.Conn, error),
	network, dest, sni string,
	alpn int,
	key string,
) {
	pCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	target, err := dial(pCtx, network, dest)
	if err != nil {
		return
	}
	defer target.Close()

	fp := utls.HelloChrome_Auto
	nextProtos := []string{"h2", "http/1.1"}
	if alpn != 2 {
		fp = utls.HelloGolang
	}
	if alpn == 1 {
		nextProtos = []string{"http/1.1"}
	}
	if alpn == 0 {
		nextProtos = nil
	}
	dc := &ccsLimitDetectConn{Conn: target, key: key}
	uConn := utls.UClient(dc, &utls.Config{
		ServerName: sni,
		NextProtos: nextProtos,
	}, fp)
	_ = uConn.HandshakeContext(pCtx)
}

type postHandshakeDetectConn struct {
	net.Conn
	key     string
	ccsSent bool
}

func (c *postHandshakeDetectConn) Write(b []byte) (int, error) {
	if len(b) >= 3 && bytes.Equal(b[:3], []byte{20, 3, 3}) {
		c.ccsSent = true
	}
	return c.Conn.Write(b)
}

func (c *postHandshakeDetectConn) Read(b []byte) (int, error) {
	if !c.ccsSent {
		return c.Conn.Read(b)
	}
	_ = c.Conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	data, _ := io.ReadAll(io.LimitReader(c.Conn, 64<<10))
	var lens []int
	for len(data) >= 5 && bytes.Equal(data[:3], []byte{23, 3, 3}) {
		length := int(binary.BigEndian.Uint16(data[3:5])) + 5
		if length <= 0 || length > len(data) {
			break
		}
		lens = append(lens, length)
		data = data[length:]
	}
	reality.GlobalPostHandshakeRecordsLens.Store(c.key, lens)
	return 0, io.EOF
}

var decoyCCSMsg = []byte{0x14, 0x03, 0x03, 0x00, 0x01, 0x01}

type ccsLimitDetectConn struct {
	net.Conn
	key string
}

func (c *ccsLimitDetectConn) Write(b []byte) (int, error) {
	if len(b) >= 3 && bytes.Equal(b[:3], []byte{20, 3, 3}) {
		var hasAlert atomic.Bool
		go func() {
			defer hasAlert.Store(true)
			buf := make([]byte, 512)
			for {
				_, err := c.Conn.Read(buf)
				if err != nil {
					return
				}
				if buf[0] == 0x15 {
					return
				}
			}
		}()
		sendProbe := func(count int) bool {
			_, _ = c.Conn.Write(bytes.Repeat(decoyCCSMsg, count))
			time.Sleep(500 * time.Millisecond)
			return hasAlert.Load()
		}
		if sendProbe(2) {
			reality.GlobalMaxCSSMsgCount.Store(c.key, 1)
			return c.Conn.Write(b)
		}
		if sendProbe(15) {
			reality.GlobalMaxCSSMsgCount.Store(c.key, 16)
			return c.Conn.Write(b)
		}
		if sendProbe(16) {
			reality.GlobalMaxCSSMsgCount.Store(c.key, 32)
			return c.Conn.Write(b)
		}
		reality.GlobalMaxCSSMsgCount.Store(c.key, math.MaxInt)
		return c.Conn.Write(b)
	}
	return c.Conn.Write(b)
}

// extractSameOriginAssets returns up to maxAssets unique same-origin paths
// discovered in an HTML decoy page (e.g. stylesheets/scripts/images) so decoy
// spidering behaves like a real browser load without touching external hosts.
func extractSameOriginAssets(html []byte, basePath, serverName string, maxAssets int) []string {
	if maxAssets <= 0 {
		return nil
	}
	seen := map[string]struct{}{basePath: {}}
	out := make([]string, 0, maxAssets)
	for _, m := range subresourceRe.FindAllSubmatch(html, 32) {
		if len(out) >= maxAssets {
			break
		}
		raw := strings.TrimSpace(string(m[1]))
		if raw == "" || strings.HasPrefix(raw, "data:") || strings.HasPrefix(raw, "javascript:") || strings.HasPrefix(raw, "mailto:") {
			continue
		}
		var p string
		if strings.HasPrefix(raw, "//") {
			continue
		} else if strings.Contains(raw, "://") {
			u, err := url.Parse(raw)
			if err != nil || !strings.EqualFold(u.Hostname(), serverName) {
				continue
			}
			p = u.RequestURI()
		} else if strings.HasPrefix(raw, "/") {
			p = raw
		} else {
			p = path.Join(path.Dir(basePath), raw)
			if !strings.HasPrefix(p, "/") {
				p = "/" + p
			}
		}
		if strings.ContainsAny(p, "\r\n ") || len(p) > 256 {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}
