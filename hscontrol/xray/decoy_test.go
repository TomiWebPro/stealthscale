// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package xray

import (
	"bufio"
	"context"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	reality "github.com/xtls/reality"
)

func TestDecoyDialerAndProxyRouting(t *testing.T) {
	// 1. require_decoy_proxy=true without proxy URL must fail closed.
	_, err := NewDecoyDialer("", true)
	assert.ErrorIs(t, err, errDecoyProxyRequired)

	// 2. Credential redaction in proxy URLs.
	assert.Equal(t, "socks5h://%3Credacted%3E:%3Credacted%3E@proxy.local:1080", RedactProxyURL("socks5h://alice:s3cr3t@proxy.local:1080"))

	// 3. Mock SOCKS5 proxy capturing remote target domain (ATYP=0x03).
	sLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer sLn.Close()
	var gotSOCKSATYP atomic.Uint32
	var gotSOCKSTarget atomic.Value
	go func() {
		for {
			c, aerr := sLn.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var greet [3]byte
				if _, err := io.ReadFull(conn, greet[:]); err != nil {
					return
				}
				_, _ = conn.Write([]byte{0x05, 0x00})
				var hdr [4]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil {
					return
				}
				gotSOCKSATYP.Store(uint32(hdr[3]))
				if hdr[3] == 0x03 {
					var l [1]byte
					_, _ = io.ReadFull(conn, l[:])
					dom := make([]byte, l[0])
					_, _ = io.ReadFull(conn, dom)
					var port [2]byte
					_, _ = io.ReadFull(conn, port[:])
					gotSOCKSTarget.Store(string(dom))
				}
				_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 80})
				_, _ = io.WriteString(conn, "socks5-ok")
			}(c)
		}
	}()

	sDial, err := NewDecoyDialer("socks5h://"+sLn.Addr().String(), true)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := sDial(ctx, "tcp", "www.cloudflare.com:443")
	require.NoError(t, err)
	body, err := io.ReadAll(conn)
	require.NoError(t, err)
	conn.Close()
	assert.Equal(t, "socks5-ok", string(body))
	assert.Equal(t, uint32(0x03), gotSOCKSATYP.Load(), "SOCKS5 decoy dialer must send domain name (remote DNS)")
	assert.Equal(t, "www.cloudflare.com", gotSOCKSTarget.Load())

	// 4. Mock HTTP CONNECT proxy requiring Basic auth.
	hLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer hLn.Close()
	var sawAuth atomic.Bool
	go func() {
		for {
			c, aerr := hLn.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if strings.HasPrefix(strings.ToLower(line), "proxy-authorization: basic ") {
						sawAuth.Store(true)
					}
					if line == "\r\n" || line == "\n" {
						break
					}
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\nhttp-connect-ok")
			}(c)
		}
	}()

	hDial, err := NewDecoyDialer("http://u:p@"+hLn.Addr().String(), true)
	require.NoError(t, err)
	hConn, err := hDial(ctx, "tcp", "www.cloudflare.com:443")
	require.NoError(t, err)
	hBody, err := io.ReadAll(hConn)
	require.NoError(t, err)
	hConn.Close()
	assert.True(t, sawAuth.Load())
	assert.Equal(t, "http-connect-ok", string(hBody))

	// 5. Unreachable proxy must fail closed (zero direct fallback).
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()
	dDial, err := NewDecoyDialer("socks5h://"+deadAddr, true)
	require.NoError(t, err)
	_, err = dDial(ctx, "tcp", "127.0.0.1:1")
	assert.Error(t, err)

	// 6. PrimePostHandshakeRecordsLens must strictly use rc.DialContext.
	var primeCalls atomic.Int32
	rc := &reality.Config{
		Type:        "tcp",
		Dest:        "prime-test.invalid:443",
		ServerNames: map[string]bool{"prime-test.invalid": true},
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			primeCalls.Add(1)
			return nil, io.EOF
		},
	}
	PrimePostHandshakeRecordsLens(ctx, rc)
	require.Eventually(t, func() bool { return primeCalls.Load() >= 1 }, 2*time.Second, 20*time.Millisecond)

	// 7. Same-origin decoy asset extractor blocks external/data/javascript URLs.
	html := []byte(`
		<link rel="stylesheet" href="/assets/app.css">
		<script src="https://evil.example/track.js"></script>
		<script src="//cdn.example/lib.js"></script>
		<img src="logo.png">
		<a href="https://www.cloudflare.com/about">about</a>
		<a href="javascript:alert(1)">x</a>
		<img src="data:image/png;base64,AAA">
		<script src="/assets/extra1.js"></script>
		<script src="/assets/extra2.js"></script>
	`)
	assets := extractSameOriginAssets(html, "/index.html", "www.cloudflare.com", 3)
	assert.Equal(t, []string{"/assets/app.css", "/logo.png", "/about"}, assets)
}
