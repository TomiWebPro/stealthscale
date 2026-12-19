// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package xray

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
	reality "github.com/xtls/reality"
)

func primeRealityLens(key string) {
	// Test-only helper for the self-signed 127.0.0.1 dest. Production
	// dests (www.cloudflare.com, www.microsoft.com) must go through
	// reality.DetectPostHandshakeRecordsLens which dials the real dest;
	// pre-populating the lens would hide the 2044-byte EncryptedExtensions
	// handling bug (tls.go:341) and the 5s poll in tls.go:404.
	if !strings.Contains(key, "127.0.0.1") {
		return
	}
	reality.GlobalPostHandshakeRecordsLens.Store(key, []int{})
	reality.GlobalMaxCSSMsgCount.Store(key, 1)
}

func TestNodeUUIDDeterministic(t *testing.T) {
	id := types.NodeID(42)

	first := NodeUUID(id, "")
	second := NodeUUID(id, "")

	assert.Equal(t, first, second, "UUID must be stable across calls")
	assert.NotEqual(t, NodeUUID(types.NodeID(43), ""), first, "different nodes must get different UUIDs")

	parsed, err := uuid.FromString(first)
	require.NoError(t, err, "UUID must be a valid UUID")
	assert.Equal(t, uuid.V5, parsed.Version())
}

func TestNodePortDeterministic(t *testing.T) {
	minPort, maxPort := 10001, 10100
	id := types.NodeID(7)

	first := NodePort(id, "", minPort, maxPort)
	second := NodePort(id, "", minPort, maxPort)

	assert.Equal(t, first, second, "port must be stable across calls")
	assert.GreaterOrEqual(t, first, minPort)
	assert.LessOrEqual(t, first, maxPort)

	ports := make(map[int]bool)
	for i := 1; i <= 50; i++ {
		p := NodePort(types.NodeID(i), "", minPort, maxPort)
		assert.GreaterOrEqual(t, p, minPort)
		assert.LessOrEqual(t, p, maxPort)
		ports[p] = true
	}
	assert.Greater(t, len(ports), 1, "port derivation must spread across the range")
}

func TestNodePortDegenerateRange(t *testing.T) {
	assert.Equal(t, 443, NodePort(types.NodeID(1), "", 443, 443))
}

func vlessHeader(t *testing.T, nodeID types.NodeID) []byte {
	t.Helper()

	u, err := uuid.FromString(NodeUUID(nodeID, ""))
	require.NoError(t, err)

	header := make([]byte, 1+vlessUUIDLen+vlessAddonsLenLen)
	header[0] = vlessVersion
	copy(header[1:1+vlessUUIDLen], u.Bytes())
	header[1+vlessUUIDLen] = 0 // no addons

	return header
}

func TestParseVLESSRequest(t *testing.T) {
	nodeID := types.NodeID(99)
	header := vlessHeader(t, nodeID)

	payload := []byte("payload-after-header")
	stream := bytes.NewReader(append(header, payload...))

	clientUUID, rest, err := ParseVLESSRequest(stream)
	require.NoError(t, err)
	assert.Equal(t, NodeUUID(nodeID, ""), clientUUID)

	got, err := io.ReadAll(rest)
	require.NoError(t, err)
	assert.Equal(t, payload, got)
}

func TestParseVLESSRequestRejectsBadVersion(t *testing.T) {
	nodeID := types.NodeID(99)
	u, err := uuid.FromString(NodeUUID(nodeID, ""))
	require.NoError(t, err)

	stream := bytes.NewReader(append([]byte{1}, append(u.Bytes(), 0)...))

	_, _, err = ParseVLESSRequest(stream)
	assert.Error(t, err)
}

func TestParseVLESSRequestSkipsAddons(t *testing.T) {
	nodeID := types.NodeID(99)
	u, err := uuid.FromString(NodeUUID(nodeID, ""))
	require.NoError(t, err)

	// addon: command (tcp) + port + addrType (domain) + len + domain
	addon := make([]byte, 0, 16)
	var cmd [2]byte
	binary.BigEndian.PutUint16(cmd[:], vlessCommandTCP)
	addon = append(addon, cmd[:]...)
	var port [2]byte
	binary.BigEndian.PutUint16(port[:], 443)
	addon = append(addon, port[:]...)
	addon = append(addon, 0x02) // domain
	addon = append(addon, 9)    // length
	addon = append(addon, []byte("example.com")...)
	var pathLen [2]byte
	addon = append(addon, pathLen[:]...)

	stream := bytes.NewReader([]byte{0})
	data := make([]byte, 0, 1+vlessUUIDLen+1+len(addon)+len("rest-of-stream"))
	data = append(data, 0)
	data = append(data, u.Bytes()...)
	data = append(data, byte(len(addon)))
	data = append(data, addon...)
	data = append(data, []byte("rest-of-stream")...)
	stream = bytes.NewReader(data)

	clientUUID, rest, err := ParseVLESSRequest(stream)
	require.NoError(t, err)
	assert.Equal(t, NodeUUID(nodeID, ""), clientUUID)

	got, err := io.ReadAll(rest)
	require.NoError(t, err)
	assert.Equal(t, []byte("rest-of-stream"), got)
}

// TestParseVLESSRequestRejectsLongAddons is a failure-mode test: when an
// attacker or buggy client claims more addon bytes than are actually present
// on the wire, ParseVLESSRequest must fail cleanly rather than blocking
// indefinitely waiting for data that will never arrive (which would stall
// the HTTP/2 stream and waste a goroutine).
func TestParseVLESSRequestRejectsLongAddons(t *testing.T) {
	t.Parallel()

	nodeID := types.NodeID(99)
	u, err := uuid.FromString(NodeUUID(nodeID, ""))
	require.NoError(t, err)

	// Build header with addons length = 255 but only provide 10 actual bytes.
	data := make([]byte, 0, 1+vlessUUIDLen+1+10)
	data = append(data, 0)                                // version
	data = append(data, u.Bytes()...)                     // UUID
	data = append(data, 255)                              // addons len = 255
	data = append(data, []byte("only-ten-bytes")[:10]...) // short payload

	_, _, err = ParseVLESSRequest(bytes.NewReader(data))
	assert.Error(t, err, "oversized addon claim should return an error")
	assert.Contains(t, err.Error(), "addons", "error must mention addons so callers can distinguish from other failures")
}

func testXRayConfig() types.XRayConfig {
	return types.XRayConfig{
		Enabled:        true,
		ListenAddr:     "127.0.0.1",
		BaseListenPort: 20001,
		MaxListenPort:  20010,
		Security:       "none",
		Timeout:        time.Second,
	}
}

func TestServerAcceptsValidNode(t *testing.T) {
	cfg := testXRayConfig()
	nodeID := types.NodeID(1001)

	handlerCalls := make(chan string, 1)
	server, err := NewServer(&cfg, func(conn net.Conn) {
		payload, err := io.ReadAll(conn)
		require.NoError(t, err)
		handlerCalls <- string(payload)
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer server.Shutdown(context.Background())

	config, err := server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", cfg.ListenAddr, config.Port), time.Second)
	require.NoError(t, err)
	defer conn.Close()

	_, err = conn.Write(vlessHeader(t, nodeID))
	require.NoError(t, err)

	// The server must confirm the session with the VLESS version byte
	// before any payload flows.
	var ack [1]byte
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, err = io.ReadFull(conn, ack[:])
	require.NoError(t, err, "server should ack the VLESS handshake")
	assert.Equal(t, uint8(vlessVersion), ack[0], "server should reply with the VLESS version byte")

	_, err = conn.Write([]byte("hello-vless"))
	require.NoError(t, err)

	// Half-close so the handler's ReadAll sees EOF after the payload.
	tcpConn, ok := conn.(*net.TCPConn)
	require.True(t, ok)
	require.NoError(t, tcpConn.CloseWrite())

	select {
	case got := <-handlerCalls:
		assert.Equal(t, "hello-vless", got)
	case <-time.After(2 * time.Second):
		t.Fatal("handler was never invoked")
	}
}

func TestServerRejectsWrongUUID(t *testing.T) {
	cfg := testXRayConfig()
	nodeID := types.NodeID(1002)
	otherNode := types.NodeID(1003)

	handlerCalls := make(chan struct{}, 1)
	server, err := NewServer(&cfg, func(conn net.Conn) {
		handlerCalls <- struct{}{}
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer server.Shutdown(context.Background())

	config, err := server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", cfg.ListenAddr, config.Port), time.Second)
	require.NoError(t, err)
	defer conn.Close()

	// Correct header shape, wrong UUID (belongs to another node).
	_, err = conn.Write(vlessHeader(t, otherNode))
	require.NoError(t, err)

	// The server must close the connection without invoking the handler.
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = conn.Read(make([]byte, 1))
	assert.Error(t, err, "connection should be closed after UUID mismatch")

	select {
	case <-handlerCalls:
		t.Fatal("handler must not be called for an invalid UUID")
	case <-time.After(500 * time.Millisecond):
	}
}

func TestServerEnsureListenerIdempotent(t *testing.T) {
	cfg := testXRayConfig()
	server, err := NewServer(&cfg, func(conn net.Conn) {})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer server.Shutdown(context.Background())

	_, err = server.EnsureNodeListener(ctx, types.NodeID(1), nil)
	require.NoError(t, err)
	_, err = server.EnsureNodeListener(ctx, types.NodeID(1), nil)
	require.NoError(t, err, "second EnsureNodeListener must be a no-op")
}

func TestServerShutdown(t *testing.T) {
	cfg := testXRayConfig()
	server, err := NewServer(&cfg, func(conn net.Conn) {})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, err = server.EnsureNodeListener(ctx, types.NodeID(2), nil)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		done <- server.Shutdown(context.Background())
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not complete")
	}
}

// startLocalRealityDest starts a minimal TLS 1.3 dest server that Reality
// steals its handshake from. It presents a self-signed cert for both decoys
// so SNI verification is not a factor. Returns the address (host:port) and a
// shutdown func.
func startLocalRealityDest(t *testing.T) (string, func()) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	require.NoError(t, err)
	serial, err := cryptorand.Int(cryptorand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	require.NoError(t, err)
	template := x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "www.cloudflare.com"},
		DNSNames:     []string{"www.cloudflare.com", "www.microsoft.com", "cloudflare.com", "microsoft.com"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(cryptorand.Reader, &template, &template, &priv.PublicKey, priv)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(priv)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)

	tlsCfg := &tls.Config{Certificates: []tls.Certificate{cert}}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				select {
				case <-done:
					return
				default:
					continue
				}
			}
			go func(c net.Conn) {
				defer c.Close()
				// Keep the connection open long enough for Reality to probe it.
				// The TLS handshake is driven by the peer's ClientHello; we just
				// wait and discard.
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				_, _ = io.Copy(io.Discard, c)
			}(conn)
		}
	}()
	addr := ln.Addr().String()
	return addr, func() {
		close(done)
		ln.Close()
	}
}

// TestServerRealityTLSRoundTrip exercises the full Reality path: a server
// using xtls/reality that steals a local dest's TLS handshake, and a client
// using the vendored RealityUClient (utls + Reality auth). The handshake must
// succeed and VLESS payload must round-trip, proving the transport is not
// silently regressed to the old self-signed decoy.
func TestServerRealityTLSRoundTrip(t *testing.T) {
	destAddr, closeDest := startLocalRealityDest(t)
	defer closeDest()

	cfg := testXRayConfig()
	cfg.Security = "reality_xtls"
	cfg.UTLSFingerprint = "chrome"
	cfg.Reality.Dest = destAddr
	cfg.Reality.ServerNames = []string{"www.cloudflare.com", "www.microsoft.com", "cloudflare.com", "microsoft.com", "127.0.0.1"}
	// Derive stable Reality keypair/shortId from an ephemeral secret.
	// Use a temp dir so InitIdentity persists correctly.
	tmpDir := t.TempDir()
	require.NoError(t, cfg.InitIdentity(tmpDir))

	// Prime the global post-handshake lens so the server doesn't block
	// waiting for DetectPostHandshakeRecordsLens (which would fail against
	// our self-signed local dest because it verifies the cert). An empty
	// slice means "no post-handshake records to mimic".
	for _, sni := range cfg.Reality.ServerNames {
		for alpn := 0; alpn < 3; alpn++ {
			key := destAddr + " " + sni + " " + fmt.Sprintf("%d", alpn)
			// Import is via the reality package's globals — we set them here
			// to avoid the 5s polling loop in reality.Server.
			primeRealityLens(key)
		}
	}

	nodeID := types.NodeID(2001)

	handlerCalls := make(chan string, 1)
	server, err := NewServer(&cfg, func(conn net.Conn) {
		payload, _ := io.ReadAll(conn)
		if len(payload) > 0 {
			handlerCalls <- string(payload)
		}
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer server.Shutdown(context.Background())

	config, err := server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	clientCfg := &VLESSConfig{
		ID:        NodeUUID(nodeID, cfg.Secret),
		Network:   "tcp",
		Address:   cfg.ListenAddr,
		Port:      config.Port,
		Security:  "reality_xtls",
		Timeout:   5 * time.Second,
		Dest:      destAddr,
		FP:        "chrome",
		PublicKey: cfg.Reality.PublicKey,
		ShortID:   cfg.Reality.ShortID,
		SpiderX:   "/",
	}

	conn, err := DialVLESS(context.Background(), clientCfg)
	require.NoError(t, err, "reality_xtls handshake must succeed with RealityUClient")
	defer conn.Close()

	_, err = conn.Write([]byte("stealth-payload"))
	require.NoError(t, err)

	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}

	select {
	case got := <-handlerCalls:
		assert.Equal(t, "stealth-payload", got)
	case <-time.After(8 * time.Second):
		t.Fatal("handler was never invoked over reality_xtls (Reality handshake likely failed)")
	}
}

func TestBufferedConnPreservesBufferedBytes(t *testing.T) {
	raw := bytes.NewReader([]byte("buffered-payload"))
	br := bufio.NewReader(raw)

	// Simulate: bufio already consumed everything; the wrapper must still
	// yield it via Read.
	conn := &bufferedConn{
		Conn: net.Conn(new(nopConn)),
		r:    br,
	}

	got, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.Equal(t, []byte("buffered-payload"), got)
}

// nopConn is a net.Conn that does nothing; used to test bufferedConn in
// isolation.
type nopConn struct{}

func (n *nopConn) Read(_ []byte) (int, error)    { return 0, io.EOF }
func (n *nopConn) Write(_ []byte) (int, error)   { return 0, io.EOF }
func (n *nopConn) Close() error                  { return nil }
func (n *nopConn) LocalAddr() net.Addr           { return dummyAddr("local") }
func (n *nopConn) RemoteAddr() net.Addr          { return dummyAddr("remote") }
func (n *nopConn) SetDeadline(_ time.Time) error { return nil }
func (n *nopConn) SetReadDeadline(_ time.Time) error {
	return nil
}
func (n *nopConn) SetWriteDeadline(_ time.Time) error { return nil }

type dummyAddr string

func (a dummyAddr) Network() string { return "test" }
func (a dummyAddr) String() string  { return string(a) }

// TestEnsureNodeListenerRebindsOnOverride pins the
// per-node endpoint override on the transport: a
// listener started for the derived endpoint is
// rebound when a per-node override names a different
// port, and the derived endpoint stops accepting.
func TestEnsureNodeListenerRebindsOnOverride(t *testing.T) {
	cfg := testXRayConfig()
	server, err := NewServer(&cfg, func(conn net.Conn) {})
	require.NoError(t, err)

	ctx := t.Context()

	defer func() { _ = server.Shutdown(context.Background()) }()

	nodeID := types.NodeID(1001)

	derived, err := server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	// A second call with the same effective endpoint is
	// a no-op: the listener is not rebound.
	first := server.listeners[nodeID]

	again, err := server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	assert.Equal(t, derived.Port, again.Port)
	assert.Same(t, first, server.listeners[nodeID], "same effective endpoint must not rebind")

	// An override on a different port rebinds the listener.
	overridePort := derived.Port + 50

	override := &VLESSConfig{ //nolint:exhaustruct_v5 // test fixture: only fields under test
		ID:       NodeUUID(nodeID, ""),
		Network:  "tcp",
		Address:  cfg.ListenAddr,
		Port:     overridePort,
		Security: "none",
	}

	reb, err := server.EnsureNodeListener(ctx, nodeID, override)
	require.NoError(t, err)

	assert.Equal(t, overridePort, reb.Port)

	// The derived endpoint no longer accepts...
	derivedDialer := &net.Dialer{Timeout: 250 * time.Millisecond} //nolint:exhaustruct_v5 // test fixture: only fields under test

	_, err = derivedDialer.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", cfg.ListenAddr, derived.Port))
	require.Error(t, err, "the derived endpoint must stop accepting after the rebind")

	// ...and the overridden endpoint serves the VLESS handshake.
	overrideDialer := &net.Dialer{Timeout: 2 * time.Second} //nolint:exhaustruct_v5 // test fixture: only fields under test

	conn, err := overrideDialer.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", cfg.ListenAddr, overridePort))
	require.NoError(t, err)

	defer conn.Close()

	_, err = conn.Write(vlessHeader(t, nodeID))
	require.NoError(t, err)

	var ack [1]byte

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))

	_, err = io.ReadFull(conn, ack[:])
	require.NoError(t, err, "the rebound listener must serve the VLESS handshake")

	assert.Equal(t, uint8(vlessVersion), ack[0])
}

// TestEnsureNodeListenerInFlightSurvivesRebind pins
// that rebinding a node's listener (a per-node
// endpoint override with a changed port) does not
// disturb in-flight connections: an established,
// handshaked VLESS stream keeps its deadline and
// keeps carrying payload.
func TestEnsureNodeListenerInFlightSurvivesRebind(t *testing.T) {
	cfg := testXRayConfig()
	handlerCalls := make(chan string, 1)

	server, err := NewServer(&cfg, func(conn net.Conn) {
		payload, err := io.ReadAll(conn)
		require.NoError(t, err)

		handlerCalls <- string(payload)
	})
	require.NoError(t, err)

	ctx := t.Context()

	defer func() { _ = server.Shutdown(context.Background()) }()

	nodeID := types.NodeID(1002)

	derived, err := server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	dialer := &net.Dialer{Timeout: time.Second} //nolint:exhaustruct_v5 // test fixture: only fields under test

	conn, err := dialer.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", cfg.ListenAddr, derived.Port))
	require.NoError(t, err)

	defer conn.Close()

	// Complete the VLESS handshake on the derived endpoint.
	_, err = conn.Write(vlessHeader(t, nodeID))
	require.NoError(t, err)

	var ack [1]byte

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))

	_, err = io.ReadFull(conn, ack[:])
	require.NoError(t, err, "server should ack the VLESS handshake")

	// Rebind to an overridden port while the connection is open.
	override := &VLESSConfig{ //nolint:exhaustruct_v5 // test fixture: only fields under test
		ID:       NodeUUID(nodeID, ""),
		Network:  "tcp",
		Address:  cfg.ListenAddr,
		Port:     derived.Port + 50,
		Security: "none",
	}

	_, err = server.EnsureNodeListener(ctx, nodeID, override)
	require.NoError(t, err)

	// The in-flight connection keeps its deadline: it is not
	// closed by the rebind, so a read blocks until the
	// deadline instead of returning EOF as a torn-down
	// stream would.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(250*time.Millisecond)))

	_, err = conn.Read(make([]byte, 1))

	var netErr net.Error

	require.ErrorAs(t, err, &netErr)
	assert.True(t, netErr.Timeout(), "in-flight connection must keep its deadline across the rebind")

	// The stream still carries payload to the handler.
	_, err = conn.Write([]byte("still-alive"))
	require.NoError(t, err)

	tcpConn, ok := conn.(*net.TCPConn)
	require.True(t, ok)

	require.NoError(t, tcpConn.CloseWrite())

	select {
	case got := <-handlerCalls:
		assert.Equal(t, "still-alive", got)
	case <-time.After(2 * time.Second):
		t.Fatal("handler was never invoked on the in-flight connection")
	}
}

// TestNodeEndpointSecurityVariantFailsClosed pins that
// a per-node endpoint override naming a security
// variant the server has no credentials for fails
// closed: the connection is closed without the VLESS
// ack instead of being silently downgraded to plain
// VLESS.
func TestNodeEndpointSecurityVariantFailsClosed(t *testing.T) {
	// A "none" server has no TLS or Reality credentials.
	cfg := testXRayConfig()
	server, err := NewServer(&cfg, func(conn net.Conn) {})
	require.NoError(t, err)

	ctx := t.Context()

	defer func() { _ = server.Shutdown(context.Background()) }()

	nodeID := types.NodeID(1003)

	override := &VLESSConfig{ //nolint:exhaustruct_v5 // test fixture: only fields under test
		ID:       NodeUUID(nodeID, ""),
		Network:  "tcp",
		Address:  cfg.ListenAddr,
		Port:     20050,
		Security: "tls",
	}

	_, err = server.EnsureNodeListener(ctx, nodeID, override)
	require.NoError(t, err)

	dialer := &net.Dialer{Timeout: time.Second} //nolint:exhaustruct_v5 // test fixture: only fields under test

	conn, err := dialer.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", cfg.ListenAddr, 20050))
	require.NoError(t, err)

	defer conn.Close()

	_, err = conn.Write(vlessHeader(t, nodeID))
	require.NoError(t, err)

	// The server must close the stream without acking: a
	// silent downgrade to plain VLESS would ack here.
	var ack [1]byte

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))

	_, err = io.ReadFull(conn, ack[:])
	require.Error(t, err, "a security variant without server credentials must fail closed")
}

// TestEnsureNodeListenerRebindsOnSecurityVariant pins that
// the effective security variant is part of the endpoint:
// an override that keeps the derived address/port but
// changes the security variant rebinds the listener, so the
// transport serves the overridden variant instead of
// silently keeping the old one (a none->tls upgrade that
// stayed plaintext would be a silent downgrade — the API
// reports the new variant either way).
func TestEnsureNodeListenerRebindsOnSecurityVariant(t *testing.T) {
	// A "none" server has no TLS or Reality credentials.
	cfg := testXRayConfig()
	server, err := NewServer(&cfg, func(conn net.Conn) {})
	require.NoError(t, err)

	ctx := t.Context()

	defer func() { _ = server.Shutdown(context.Background()) }()

	nodeID := types.NodeID(1004)

	derived, err := server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	first := server.listeners[nodeID]
	require.NotNil(t, first)
	assert.Equal(t, "none", first.security)

	// An override naming the same address and port but the
	// tls variant: only the security differs.
	override := &VLESSConfig{ //nolint:exhaustruct_v5 // test fixture: only fields under test
		ID:       NodeUUID(nodeID, ""),
		Network:  "tcp",
		Address:  derived.Address,
		Port:     derived.Port,
		Security: "tls",
	}

	_, err = server.EnsureNodeListener(ctx, nodeID, override)
	require.NoError(t, err)

	// The listener was rebound and now carries the
	// overridden variant...
	reb := server.listeners[nodeID]
	require.NotNil(t, reb)
	assert.NotSame(t, first, reb, "a security-only override must rebind the listener")
	assert.Equal(t, "tls", reb.security)

	// ...so the endpoint fails closed (no TLS credentials
	// on this server) instead of acking the plain VLESS
	// handshake it served before the override.
	dialer := &net.Dialer{Timeout: time.Second} //nolint:exhaustruct_v5 // test fixture: only fields under test

	conn, err := dialer.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", cfg.ListenAddr, derived.Port))
	require.NoError(t, err)

	defer conn.Close()

	_, err = conn.Write(vlessHeader(t, nodeID))
	require.NoError(t, err)

	var ack [1]byte

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))

	_, err = io.ReadFull(conn, ack[:])
	require.Error(t, err, "the overridden security variant must be enforced: a server without TLS credentials must fail closed, not keep serving plain VLESS")

	// An override matching the running endpoint and variant
	// is still a no-op: no second rebind.
	same := &VLESSConfig{ //nolint:exhaustruct_v5 // test fixture: only fields under test
		ID:       NodeUUID(nodeID, ""),
		Network:  "tcp",
		Address:  derived.Address,
		Port:     derived.Port,
		Security: "tls",
	}

	_, err = server.EnsureNodeListener(ctx, nodeID, same)
	require.NoError(t, err)

	assert.Same(t, reb, server.listeners[nodeID], "an unchanged endpoint and variant must not rebind")
}

// TestEnsureNodeListenerRebindsToDerivedOnOverrideClear pins
// the override lifecycle's clear transition: an operator-applied
// per-node endpoint override that is cleared (state.SetNodeVLESS
// with nil → EnsureNodeListener with nil) must rebind the node's
// listener back to the config-derived endpoint — the overridden
// port stops accepting and the derived endpoint serves the VLESS
// handshake again. Without the rebind-back, a cleared override
// would leave the node stranded on the override port while every
// read path (GET /web/api/vless/{id}, the node listing) reports
// the derived endpoint.
func TestEnsureNodeListenerRebindsToDerivedOnOverrideClear(t *testing.T) {
	cfg := testXRayConfig()
	server, err := NewServer(&cfg, func(conn net.Conn) {})
	require.NoError(t, err)

	ctx := t.Context()

	defer func() { _ = server.Shutdown(context.Background()) }()

	nodeID := types.NodeID(1005)

	derived, err := server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	// Apply an override on a different port.
	overridePort := derived.Port + 60

	override := &VLESSConfig{ //nolint:exhaustruct_v5 // test fixture: only fields under test
		ID:       NodeUUID(nodeID, ""),
		Network:  "tcp",
		Address:  cfg.ListenAddr,
		Port:     overridePort,
		Security: "none",
	}

	_, err = server.EnsureNodeListener(ctx, nodeID, override)
	require.NoError(t, err)

	// The overridden port serves the VLESS handshake.
	overrideDialer := &net.Dialer{Timeout: 2 * time.Second} //nolint:exhaustruct_v5 // test fixture: only fields under test

	overrideConn, err := overrideDialer.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", cfg.ListenAddr, overridePort))
	require.NoError(t, err)

	_, err = overrideConn.Write(vlessHeader(t, nodeID))
	require.NoError(t, err)

	var overrideAck [1]byte

	require.NoError(t, overrideConn.SetReadDeadline(time.Now().Add(2*time.Second)))

	_, err = io.ReadFull(overrideConn, overrideAck[:])
	require.NoError(t, err, "the overridden endpoint must serve the VLESS handshake")

	overrideConn.Close()

	// Clear the override — the transport re-derives the endpoint
	// (state.NodeVLESS returns nil after SetNodeVLESS(id, nil)).
	cleared, err := server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	// The listener moved back to the derived endpoint...
	reb := server.listeners[nodeID]
	require.NotNil(t, reb)
	assert.Equal(t, derived.Port, reb.port, "clearing the override must rebind to the derived port")
	assert.Equal(t, cfg.ListenAddr, reb.addr)
	assert.Equal(t, "none", reb.security)
	assert.Equal(t, derived.Port, cleared.Port)

	// ...the overridden port no longer accepts...
	refuseDialer := &net.Dialer{Timeout: 250 * time.Millisecond} //nolint:exhaustruct_v5 // test fixture: only fields under test

	_, err = refuseDialer.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", cfg.ListenAddr, overridePort))
	require.Error(t, err, "the overridden port must stop accepting after the override is cleared")

	// ...and the derived endpoint serves the VLESS handshake
	// again.
	derivedConn, err := overrideDialer.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", cfg.ListenAddr, derived.Port))
	require.NoError(t, err)

	defer derivedConn.Close()

	_, err = derivedConn.Write(vlessHeader(t, nodeID))
	require.NoError(t, err)

	var ack [1]byte

	require.NoError(t, derivedConn.SetReadDeadline(time.Now().Add(2*time.Second)))

	_, err = io.ReadFull(derivedConn, ack[:])
	require.NoError(t, err, "the derived endpoint must serve the VLESS handshake again after the override is cleared")

	assert.Equal(t, uint8(vlessVersion), ack[0])

	// A matching call after the clear is still a no-op.
	_, err = server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	assert.Same(t, reb, server.listeners[nodeID], "an unchanged derived endpoint must not rebind")
}

// TestEnsureNodeListenerFailedRebindKeepsPreviousListener pins
// the rebind failure mode: a rebind whose replacement endpoint
// cannot be bound (its port is held by another process) must
// leave the node's previous listener running — the rebind binds
// the replacement before tearing the running listener down — and
// return the error to the applier, so a failed override apply
// never strands the node without a listener while the stored
// override advertises the dead endpoint.
func TestEnsureNodeListenerFailedRebindKeepsPreviousListener(t *testing.T) {
	cfg := testXRayConfig()
	server, err := NewServer(&cfg, func(conn net.Conn) {})
	require.NoError(t, err)

	ctx := t.Context()

	defer func() { _ = server.Shutdown(context.Background()) }()

	nodeID := types.NodeID(1006)

	derived, err := server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	first := server.listeners[nodeID]
	require.NotNil(t, first)

	// Hold an ephemeral port so the rebind target is occupied.
	blocker, err := listenerConfig.Listen(ctx, "tcp", net.JoinHostPort(cfg.ListenAddr, "0"))
	require.NoError(t, err)

	defer blocker.Close()

	blockerAddr, ok := blocker.Addr().(*net.TCPAddr)
	require.True(t, ok, "the blocker listener must have a TCP address")

	blockerPort := blockerAddr.Port

	// Rebind onto the held port: the apply fails...
	override := &VLESSConfig{ //nolint:exhaustruct_v5 // test fixture: only fields under test
		ID:       NodeUUID(nodeID, ""),
		Network:  "tcp",
		Address:  cfg.ListenAddr,
		Port:     blockerPort,
		Security: "none",
	}

	_, err = server.EnsureNodeListener(ctx, nodeID, override)
	require.Error(t, err, "a rebind onto a held port must fail")
	require.ErrorContains(t, err, "listening for node")
	require.ErrorContains(t, err, strconv.Itoa(blockerPort))

	// ...and the previous listener is still the one
	// serving: the node is not left without a listener.
	assert.Same(t, first, server.listeners[nodeID], "a failed rebind must leave the previous listener running")

	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", cfg.ListenAddr, derived.Port)) //nolint:exhaustruct_v5 // test fixture: only the timeout is under test
	require.NoError(t, err)

	defer conn.Close()

	_, err = conn.Write(vlessHeader(t, nodeID))
	require.NoError(t, err)

	var ack [1]byte

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))

	_, err = io.ReadFull(conn, ack[:])
	require.NoError(t, err, "the previous listener must keep serving after a failed rebind")
	assert.Equal(t, uint8(vlessVersion), ack[0])
}

// TestEnsureNodeListenerSamePortAddressRebind pins the
// same-port rebind fallback: an override that changes only the
// listen address (same port) cannot bind-first while the running
// listener holds the port, so the rebind tears the old listener
// down and retries the bind — the apply succeeds and the node
// keeps serving on the port (the wildcard listener covers
// loopback).
func TestEnsureNodeListenerSamePortAddressRebind(t *testing.T) {
	cfg := testXRayConfig()
	server, err := NewServer(&cfg, func(conn net.Conn) {})
	require.NoError(t, err)

	ctx := t.Context()

	defer func() { _ = server.Shutdown(context.Background()) }()

	nodeID := types.NodeID(1007)

	derived, err := server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	first := server.listeners[nodeID]
	require.NotNil(t, first)

	// The override moves the listener to the wildcard
	// address on the same port: bind-first cannot succeed
	// while the 127.0.0.1 listener holds the port.
	override := &VLESSConfig{ //nolint:exhaustruct_v5 // test fixture: only fields under test
		ID:       NodeUUID(nodeID, ""),
		Network:  "tcp",
		Address:  "0.0.0.0",
		Port:     derived.Port,
		Security: "none",
	}

	reb, err := server.EnsureNodeListener(ctx, nodeID, override)
	require.NoError(t, err, "a same-port address-only rebind must succeed via the teardown-retry fallback")
	assert.Equal(t, derived.Port, reb.Port)

	// The listener was rebound to the wildcard address...
	rebNL := server.listeners[nodeID]
	require.NotNil(t, rebNL)
	assert.NotSame(t, first, rebNL, "an address-only rebind must rebind the listener")
	assert.Equal(t, "0.0.0.0", rebNL.addr)

	// ...and the port keeps serving the VLESS handshake
	// (the wildcard listener covers loopback).
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", cfg.ListenAddr, derived.Port)) //nolint:exhaustruct_v5 // test fixture: only the timeout is under test
	require.NoError(t, err)

	defer conn.Close()

	_, err = conn.Write(vlessHeader(t, nodeID))
	require.NoError(t, err)

	var ack [1]byte

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))

	_, err = io.ReadFull(conn, ack[:])
	require.NoError(t, err, "the rebound listener must serve the VLESS handshake")
	assert.Equal(t, uint8(vlessVersion), ack[0])
}

func reserveFreePort(t *testing.T) int {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test fixture
	require.NoError(t, err)

	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	return port
}

func dialVLESSAndSend(
	t *testing.T,
	ctx context.Context,
	addr string,
	nodeID types.NodeID,
	payload string,
) (byte, error) {
	t.Helper()

	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", addr)
	require.NoError(t, err)

	defer conn.Close()

	header := vlessHeader(t, nodeID)
	_, err = conn.Write(append(header, payload...))

	// A rejected UUID may close the connection mid-write; that is
	// fine here — the read below is what the test asserts on.
	_ = err

	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.CloseWrite()
	}

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))

	var ack [1]byte

	_, err = io.ReadFull(conn, ack[:])

	return ack[0], err
}

func TestSharedListenerRoutesByUUID(t *testing.T) {
	port := reserveFreePort(t)

	cfg := testXRayConfig()
	cfg.BaseListenPort = port
	cfg.MaxListenPort = port

	payloads := make(chan string, 4)

	server, err := NewServer(&cfg, func(conn net.Conn) {
		payload, err := io.ReadAll(conn)
		require.NoError(t, err)

		payloads <- string(payload)
	})
	require.NoError(t, err)

	ctx := t.Context()
	defer func() { _ = server.Shutdown(context.Background()) }()

	addr := fmt.Sprintf("%s:%d", cfg.ListenAddr, port)

	for _, nodeID := range []types.NodeID{2001, 2002} {
		config, err := server.EnsureNodeListener(ctx, nodeID, nil)
		require.NoError(t, err)
		assert.Equal(t, port, config.Port)
	}

	server.mu.Lock()
	assert.Len(t, server.shares, 1, "nodes on the same port must share one TCP listener")

	server.mu.Unlock()

	for _, tc := range []struct {
		id      types.NodeID
		payload string
	}{
		{id: 2001, payload: "from-node-2001"},
		{id: 2002, payload: "from-node-2002"},
	} {
		ack, err := dialVLESSAndSend(t, ctx, addr, tc.id, tc.payload)
		require.NoError(t, err)
		assert.Equal(t, uint8(vlessVersion), ack)

		select {
		case got := <-payloads:
			assert.Equal(t, tc.payload, got)
		case <-time.After(2 * time.Second):
			t.Fatalf("handler was not invoked for node %d", tc.id)
		}
	}

	// The shared endpoint accepts a not-yet-registered UUID so a new
	// node can bootstrap its Noise registration over VLESS.
	ack, err := dialVLESSAndSend(t, ctx, addr, types.NodeID(9999), "bootstrap")
	require.NoError(t, err)
	assert.Equal(t, uint8(vlessVersion), ack)
	assert.Equal(t, "bootstrap", <-payloads)
}

func TestSharedListenerBindsBeforeFirstNode(t *testing.T) {
	port := reserveFreePort(t)

	cfg := testXRayConfig()
	cfg.BaseListenPort = port
	cfg.MaxListenPort = port

	payloads := make(chan string, 1)

	server, err := NewServer(&cfg, func(conn net.Conn) {
		payload, err := io.ReadAll(conn)
		require.NoError(t, err)

		payloads <- string(payload)
	})
	require.NoError(t, err)

	ctx := t.Context()
	defer func() { _ = server.Shutdown(context.Background()) }()

	require.NoError(t, server.EnsureSharedListener(ctx))

	ack, err := dialVLESSAndSend(t, ctx, fmt.Sprintf("%s:%d", cfg.ListenAddr, port), types.NodeID(1), "first-node")
	require.NoError(t, err)
	assert.Equal(t, uint8(vlessVersion), ack)
	assert.Equal(t, "first-node", <-payloads)
}

func TestSharedListenerRebindKeepsOtherNodesServing(t *testing.T) {
	port := reserveFreePort(t)

	cfg := testXRayConfig()
	cfg.BaseListenPort = port
	cfg.MaxListenPort = port

	payloads := make(chan string, 4)

	server, err := NewServer(&cfg, func(conn net.Conn) {
		payload, err := io.ReadAll(conn)
		require.NoError(t, err)

		payloads <- string(payload)
	})
	require.NoError(t, err)

	ctx := t.Context()
	defer func() { _ = server.Shutdown(context.Background()) }()

	for _, nodeID := range []types.NodeID{2101, 2102} {
		_, err := server.EnsureNodeListener(ctx, nodeID, nil)
		require.NoError(t, err)
	}

	overridePort := reserveFreePort(t)
	override := &VLESSConfig{ //nolint:exhaustruct_v5 // test fixture: only fields under test
		ID:       NodeUUID(2101, ""),
		Network:  "tcp",
		Address:  cfg.ListenAddr,
		Port:     overridePort,
		Security: "none",
	}

	_, err = server.EnsureNodeListener(ctx, types.NodeID(2101), override)
	require.NoError(t, err)

	// The shared listener stays up for node 2102.
	ack, err := dialVLESSAndSend(t, ctx, fmt.Sprintf("%s:%d", cfg.ListenAddr, port), types.NodeID(2102), "node-2102")
	require.NoError(t, err)
	assert.Equal(t, uint8(vlessVersion), ack)
	assert.Equal(t, "node-2102", <-payloads)

	// Node 2101 is no longer accepted on the shared port...
	_, err = dialVLESSAndSend(t, ctx, fmt.Sprintf("%s:%d", cfg.ListenAddr, port), types.NodeID(2101), "stale")
	require.Error(t, err)

	// ...and is served on its overridden port.
	ack, err = dialVLESSAndSend(t, ctx, fmt.Sprintf("%s:%d", cfg.ListenAddr, override.Port), types.NodeID(2101), "node-2101")
	require.NoError(t, err)
	assert.Equal(t, uint8(vlessVersion), ack)
	assert.Equal(t, "node-2101", <-payloads)
}

func TestSharedListenerStaysBoundAfterLastNodeRebind(t *testing.T) {
	port := reserveFreePort(t)

	cfg := testXRayConfig()
	cfg.BaseListenPort = port
	cfg.MaxListenPort = port

	payloads := make(chan string, 4)

	server, err := NewServer(&cfg, func(conn net.Conn) {
		payload, err := io.ReadAll(conn)
		require.NoError(t, err)

		payloads <- string(payload)
	})
	require.NoError(t, err)

	ctx := t.Context()
	defer func() { _ = server.Shutdown(context.Background()) }()

	require.NoError(t, server.EnsureSharedListener(ctx))

	const nodeID = types.NodeID(2201)

	_, err = server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	overridePort := reserveFreePort(t)
	override := &VLESSConfig{ //nolint:exhaustruct_v5 // test fixture: only fields under test
		ID:       NodeUUID(nodeID, ""),
		Network:  "tcp",
		Address:  cfg.ListenAddr,
		Port:     overridePort,
		Security: "none",
	}

	_, err = server.EnsureNodeListener(ctx, nodeID, override)
	require.NoError(t, err)

	// The open config-derived share must remain bound with zero nodes.
	server.mu.Lock()
	_, stillBound := server.shares[endpointKey{
		addr:     cfg.ListenAddr,
		port:     port,
		security: "none",
	}]
	server.mu.Unlock()

	assert.True(t, stillBound, "open shared listener must stay bound after its last node moves away")

	sharedAddr := fmt.Sprintf("%s:%d", cfg.ListenAddr, port)

	// The rebound node's UUID is rejected on the shared port...
	_, err = dialVLESSAndSend(t, ctx, sharedAddr, nodeID, "stale-uuid")
	require.Error(t, err)

	// ...unknown UUIDs can still bootstrap through the open share...
	ack, err := dialVLESSAndSend(t, ctx, sharedAddr, types.NodeID(2299), "bootstrap-after-rebind")
	require.NoError(t, err)
	assert.Equal(t, uint8(vlessVersion), ack)
	assert.Equal(t, "bootstrap-after-rebind", <-payloads)

	// ...and the node is served on its overridden port.
	ack, err = dialVLESSAndSend(t, ctx, fmt.Sprintf("%s:%d", cfg.ListenAddr, overridePort), nodeID, "override")
	require.NoError(t, err)
	assert.Equal(t, uint8(vlessVersion), ack)
	assert.Equal(t, "override", <-payloads)
}

func TestOverrideCollidingWithLiveListenerFailsClosed(t *testing.T) {
	cfg := testXRayConfig()

	ownerID := types.NodeID(2301)
	nodeID := types.NodeID(2302)

	// Pick a node whose derived port differs from the owner's so the
	// override is a genuine collision on the owner's live listener.
	for NodePort(ownerID, "", cfg.BaseListenPort, cfg.MaxListenPort) ==
		NodePort(nodeID, "", cfg.BaseListenPort, cfg.MaxListenPort) {
		nodeID++
	}

	payloads := make(chan string, 4)

	server, err := NewServer(&cfg, func(conn net.Conn) {
		payload, err := io.ReadAll(conn)
		require.NoError(t, err)

		payloads <- string(payload)
	})
	require.NoError(t, err)

	ctx := t.Context()
	defer func() { _ = server.Shutdown(context.Background()) }()

	ownerCfg, err := server.EnsureNodeListener(ctx, ownerID, nil)
	require.NoError(t, err)

	nodeCfg, err := server.EnsureNodeListener(ctx, nodeID, nil)
	require.NoError(t, err)

	conflicting := &VLESSConfig{ //nolint:exhaustruct_v5 // test fixture: only fields under test
		ID:       NodeUUID(nodeID, ""),
		Network:  "tcp",
		Address:  ownerCfg.Address,
		Port:     ownerCfg.Port,
		Security: "none",
	}

	_, err = server.EnsureNodeListener(ctx, nodeID, conflicting)
	require.Error(t, err)
	require.ErrorIs(t, err, errEndpointInUse)
	require.ErrorContains(t, err, "listening for node")
	require.ErrorContains(t, err, strconv.Itoa(ownerCfg.Port))

	ownerAddr := fmt.Sprintf("%s:%d", ownerCfg.Address, ownerCfg.Port)

	// The owner keeps serving and rejects the conflicting node's UUID.
	ack, err := dialVLESSAndSend(t, ctx, ownerAddr, ownerID, "owner")
	require.NoError(t, err)
	assert.Equal(t, uint8(vlessVersion), ack)
	assert.Equal(t, "owner", <-payloads)

	_, err = dialVLESSAndSend(t, ctx, ownerAddr, nodeID, "conflict")
	require.Error(t, err)

	// The conflicting node kept its own derived listener.
	nodeAddr := fmt.Sprintf("%s:%d", nodeCfg.Address, nodeCfg.Port)
	ack, err = dialVLESSAndSend(t, ctx, nodeAddr, nodeID, "still-own")
	require.NoError(t, err)
	assert.Equal(t, uint8(vlessVersion), ack)
	assert.Equal(t, "still-own", <-payloads)
}

func TestSharedListenerShutdownClosesEmptyOpenShare(t *testing.T) {
	port := reserveFreePort(t)

	cfg := testXRayConfig()
	cfg.BaseListenPort = port
	cfg.MaxListenPort = port

	server, err := NewServer(&cfg, func(net.Conn) {})
	require.NoError(t, err)

	ctx := t.Context()

	require.NoError(t, server.EnsureSharedListener(ctx))
	require.NoError(t, server.Shutdown(ctx))

	_, err = (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", cfg.ListenAddr, port))
	require.Error(t, err, "shutdown must close the open shared listener")
}
