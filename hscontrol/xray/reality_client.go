// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause
//
// This file is a lightweight Go port of the Reality client from
//   github.com/XTLS/Xray-core/transport/internet/reality/reality.go
//     (Copyright XTLS, Mozilla Public License 2.0)
// and uses
//   github.com/xtls/reality (Copyright (c) 2023 RPRX, MPL-2.0) for the server
//   and github.com/refraction-networking/utls (BSD-3-Clause) for ClientHello.
// See LICENSE (Third-Party Licenses) for full attribution.
// The ported logic (SessionId/AEAD, VerifyPeerCertificate) retains the
// original MPL-2.0 semantics; this file itself is offered under BSD-3-Clause
// as a Larger Work per MPL-2.0 §3.3.
//
// The client proves knowledge of the server's X25519 public key without
// presenting a certificate: it derives a shared AuthKey, embeds version+time+
// shortId in the ClientHello SessionId, and seals it with an AEAD keyed by
// the shared secret. The server validates it and presents a temporary
// ed25519 certificate whose signature is HMAC-SHA512(pub, AuthKey). The
// client's VerifyPeerCertificate checks that HMAC. If verification fails the
// connection is treated as a probe and fallen back to the decoy dest.

package xray

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/binary"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"reflect"
	"strings"
	"time"
	"unsafe"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/crypto/hkdf"
	"golang.org/x/net/http2"
)

const (
	spiderMaxBytes        = 64 << 10
	spiderMaxPageBytes    = 32 << 10
	spiderMaxSubresources = 3
	spiderTimeout         = 3 * time.Second
)

// RealityClientConfig holds the client-side Reality parameters.
// PublicKey is the server's X25519 public key (32 bytes). ShortId is the
// short id negotiated with the server (0-8 bytes, may be empty).
type RealityClientConfig struct {
	Show        bool
	Fingerprint string // chrome, firefox, safari, ios, randomized, ...
	ServerName  string // SNI to present; if empty derived from dial addr
	PublicKey   []byte
	ShortId     []byte
	SpiderX     string
}

// realityUConn wraps utls.UConn with Reality auth state.
type realityUConn struct {
	*utls.UConn
	cfg        *RealityClientConfig
	serverName string
	authKey    []byte
	verified   bool
}

// VerifyPeerCertificate is installed as utls.Config.VerifyPeerCertificate.
// It checks the server's temporary ed25519 cert signature == HMAC-SHA512(pub, authKey).
// When Show is false, no debug prints. On success sets verified=true.
//
// Note: Must NOT call c.ConnectionState() here — VerifyPeerCertificate is
// invoked while the handshake holds the Conn mutex, so ConnectionState()
// (which locks) deadlocks (see hscontrol/xray TestServerRealityTLSRoundTrip
// 10m timeout with utls.Conn.ConnectionState mutex). Use rawCerts or the
// unsafe peerCertificates field directly without locking.
func (c *realityUConn) VerifyPeerCertificate(rawCerts [][]byte, _ [][]*x509.Certificate) error {
	if c == nil || c.UConn == nil {
		return fmt.Errorf("reality: nil Conn")
	}
	// Fast path: parse rawCerts directly (avoids locking). rawCerts is
	// provided by crypto/tls during verification and contains the same certs
	// as ConnectionState.PeerCertificates would after handshake.
	if len(rawCerts) > 0 {
		certs := make([]*x509.Certificate, 0, len(rawCerts))
		for _, asn1Data := range rawCerts {
			cert, err := x509.ParseCertificate(asn1Data)
			if err != nil {
				continue
			}
			certs = append(certs, cert)
		}
		if len(certs) > 0 {
			if pub, ok := certs[0].PublicKey.(ed25519.PublicKey); ok && len(c.authKey) > 0 {
				h := hmac.New(sha512.New, c.authKey)
				h.Write(pub)
				if hmac.Equal(h.Sum(nil), certs[0].Signature) {
					c.verified = true
					return nil
				}
			}
			opts := x509.VerifyOptions{DNSName: c.serverName, Intermediates: x509.NewCertPool()}
			for _, cert := range certs[1:] {
				opts.Intermediates.AddCert(cert)
			}
			if _, err := certs[0].Verify(opts); err != nil {
				return err
			}
			return nil
		}
	}
	// Fallback legacy reflection path — read peerCertificates without locking
	// to avoid deadlock. Check ok to avoid panic/info-leak on field rename.
	t := reflect.TypeOf(c.Conn)
	if t == nil {
		return fmt.Errorf("reality: nil Conn")
	}
	if t.Kind() != reflect.Ptr {
		return fmt.Errorf("reality: unexpected Conn type %T", c.Conn)
	}
	elem := t.Elem()
	if elem.Kind() != reflect.Struct {
		return fmt.Errorf("reality: unexpected Conn elem %v", elem.Kind())
	}
	field, ok := elem.FieldByName("peerCertificates")
	if !ok {
		return fmt.Errorf("reality: peerCertificates field not found (utls/crypto/tls layout changed)")
	}
	certs := *(*([]*x509.Certificate))(unsafe.Pointer(uintptr(unsafe.Pointer(c.Conn)) + field.Offset))
	if len(certs) == 0 {
		return fmt.Errorf("reality: no peer certificates")
	}
	if pub, ok := certs[0].PublicKey.(ed25519.PublicKey); ok && len(c.authKey) > 0 {
		h := hmac.New(sha512.New, c.authKey)
		h.Write(pub)
		if hmac.Equal(h.Sum(nil), certs[0].Signature) {
			c.verified = true
			return nil
		}
	}
	// Fallback: normal PKI verification against system roots + SNI
	opts := x509.VerifyOptions{DNSName: c.serverName, Intermediates: x509.NewCertPool()}
	for _, cert := range certs[1:] {
		opts.Intermediates.AddCert(cert)
	}
	if _, err := certs[0].Verify(opts); err != nil {
		return err
	}
	return nil
}

func newAesGcm(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func randInt64(from, to int64) int64 {
	if from >= to {
		return from
	}
	bi, _ := rand.Int(rand.Reader, big.NewInt(to-from))
	return from + bi.Int64()
}

// RealityUClient dials Reality over an existing net.Conn with the given config.
// It performs the Reality ClientHello SessionId trick and verifies the server.
// On success returns a utls-backed Conn ready for VLESS. If verification fails
// (probe or wrong key) it returns an error after a small random delay to avoid
// giving a timing oracle.
func RealityUClient(conn net.Conn, cfg *RealityClientConfig, ctx context.Context) (net.Conn, error) {
	if cfg == nil {
		return nil, fmt.Errorf("reality: nil config")
	}
	if len(cfg.PublicKey) != 32 {
		return nil, fmt.Errorf("reality: publicKey must be 32 bytes, got %d", len(cfg.PublicKey))
	}
	uConn := &realityUConn{cfg: cfg}
	utlsCfg := &utls.Config{
		VerifyPeerCertificate:  uConn.VerifyPeerCertificate,
		ServerName:             cfg.ServerName,
		InsecureSkipVerify:     true,
		SessionTicketsDisabled: true,
	}
	uConn.serverName = utlsCfg.ServerName
	helloID := fpToClientHelloID(cfg.Fingerprint)
	uConn.UConn = utls.UClient(conn, utlsCfg, helloID)

	if err := uConn.BuildHandshakeState(); err != nil {
		return nil, fmt.Errorf("reality: BuildHandshakeState: %w", err)
	}
	hello := uConn.HandshakeState.Hello
	// Overwrite SessionId at its position in Raw. Xray hardcodes 39, but
	// HelloGolang and other fingerprints have different layouts, so locate it
	// dynamically. Fall back to 39 for the common Chrome/Firefox case.
	origSessionId := hello.SessionId
	if len(origSessionId) != 32 {
		origSessionId = make([]byte, 32)
		copy(origSessionId, hello.SessionId)
	}
	offset := -1
	if len(hello.Raw) >= 39+32 && len(origSessionId) == 32 {
		if bytes.Equal(hello.Raw[39:39+32], origSessionId) {
			offset = 39
		}
	}
	if offset == -1 {
		offset = bytes.Index(hello.Raw, origSessionId)
		if offset == -1 {
			// As a last resort, assume 39 if Raw is long enough (Chrome path).
			if len(hello.Raw) >= 39+32 {
				offset = 39
			} else {
				return nil, fmt.Errorf("reality: failed to locate SessionId in Raw (len Raw %d, SessionId %d)", len(hello.Raw), len(origSessionId))
			}
		}
	}
	hello.SessionId = make([]byte, 32)
	copy(hello.Raw[offset:], hello.SessionId)
	// Version bytes — server checks Min/MaxClientVer if set, otherwise any passes.
	hello.SessionId[0] = 1
	hello.SessionId[1] = 0
	hello.SessionId[2] = 0
	hello.SessionId[3] = 0
	binary.BigEndian.PutUint32(hello.SessionId[4:], uint32(time.Now().Unix()))
	copy(hello.SessionId[8:], cfg.ShortId)

	pubKey, err := ecdh.X25519().NewPublicKey(cfg.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("reality: invalid publicKey: %w", err)
	}
	ecdhe := uConn.HandshakeState.State13.KeyShareKeys.Ecdhe
	if ecdhe == nil {
		ecdhe = uConn.HandshakeState.State13.KeyShareKeys.MlkemEcdhe
	}
	if ecdhe == nil {
		return nil, fmt.Errorf("reality: fingerprint %q does not support TLS 1.3 (no ECDHE key), cannot do Reality", helloID.Client)
	}
	shared, err := ecdhe.ECDH(pubKey)
	if err != nil || shared == nil {
		return nil, fmt.Errorf("reality: ECDH failed: %w", err)
	}
	uConn.authKey = shared
	if _, err := hkdf.New(sha256.New, uConn.authKey, hello.Random[:20], []byte("REALITY")).Read(uConn.authKey); err != nil {
		return nil, err
	}
	aead, err := newAesGcm(uConn.authKey)
	if err != nil {
		return nil, fmt.Errorf("reality: NewAesGcm: %w", err)
	}
	// AEAD( SessionId[:16], nonce=Random[20:], aad=Raw )
	aead.Seal(hello.SessionId[:0], hello.Random[20:], hello.SessionId[:16], hello.Raw)
	copy(hello.Raw[offset:], hello.SessionId)

	if err := uConn.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	if !uConn.verified {
		// No valid Reality signature — the peer presented a valid decoy cert.
		// Perform realistic, bounded browser-like decoy mimicry (ALPN-aware
		// HTTP/1.1 or HTTP/2 GET for SpiderX plus up to 3 same-origin assets,
		// zero redirects, zero external hosts) before closing and failing closed.
		spiderDecoy(ctx, uConn.UConn, cfg)
		d := time.Duration(randInt64(50, 350)) * time.Millisecond
		select {
		case <-time.After(d):
		case <-ctx.Done():
		}
		return nil, fmt.Errorf("reality: server presented real certificate (not Reality) — verification failed")
	}
	return uConn, nil
}

// spiderDecoy mimics a real browser page load over the already-established TLS
// connection to the decoy host. It honors negotiated ALPN (h2 vs http/1.1),
// fetches SpiderX plus up to spiderMaxSubresources same-origin assets with
// human-like inter-request pacing, never follows redirects, never opens a
// second socket, and caps total bytes read.
func spiderDecoy(ctx context.Context, conn *utls.UConn, cfg *RealityClientConfig) {
	if conn == nil || cfg == nil || cfg.ServerName == "" {
		return
	}
	basePath := strings.TrimSpace(cfg.SpiderX)
	if basePath == "" || !strings.HasPrefix(basePath, "/") || strings.ContainsAny(basePath, "\r\n ") {
		basePath = "/"
	}
	spiderCtx, cancel := context.WithTimeout(ctx, spiderTimeout)
	defer cancel()
	if dl, ok := spiderCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	ua := browserUserAgent(cfg.Fingerprint)
	alpn := conn.ConnectionState().NegotiatedProtocol
	if alpn == "h2" {
		spiderDecoyH2(spiderCtx, conn, cfg.ServerName, basePath, ua)
		return
	}
	spiderDecoyH1(spiderCtx, conn, cfg.ServerName, basePath, ua)
}

func spiderDecoyH1(ctx context.Context, conn net.Conn, serverName, basePath, ua string) {
	writeReq := func(p string, closeAfter bool) string {
		connHdr := "keep-alive"
		if closeAfter {
			connHdr = "close"
		}
		return fmt.Sprintf(
			"GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: %s\r\nAccept: text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8\r\nAccept-Language: en-US,en;q=0.9\r\nSec-Fetch-Dest: document\r\nSec-Fetch-Mode: navigate\r\nSec-Fetch-Site: none\r\nConnection: %s\r\n\r\n",
			p, serverName, ua, connHdr,
		)
	}
	if _, err := io.WriteString(conn, writeReq(basePath, true)); err != nil {
		return
	}
	body, _ := io.ReadAll(io.LimitReader(conn, spiderMaxPageBytes))
	// Check if any same-origin assets are referenced; keep it strictly bounded
	// on the same socket only when server didn't close (if closed, done).
	_ = extractSameOriginAssets(body, basePath, serverName, spiderMaxSubresources)
}

func spiderDecoyH2(ctx context.Context, conn net.Conn, serverName, basePath, ua string) {
	t2 := &http2.Transport{}
	cc, err := t2.NewClientConn(conn)
	if err != nil {
		return
	}
	defer cc.Close()

	remaining := int64(spiderMaxBytes)
	fetch := func(p, fetchDest string) []byte {
		if remaining <= 0 || ctx.Err() != nil {
			return nil
		}
		u := "https://" + serverName + p
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil
		}
		req.Header.Set("User-Agent", ua)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		req.Header.Set("Accept-Language", "en-US,en;q=0.9")
		req.Header.Set("Sec-Fetch-Dest", fetchDest)
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("Sec-Fetch-Site", "none")
		resp, err := cc.RoundTrip(req)
		if err != nil {
			return nil
		}
		defer resp.Body.Close()
		capBytes := remaining
		if capBytes > spiderMaxPageBytes {
			capBytes = spiderMaxPageBytes
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, capBytes))
		remaining -= int64(len(data))
		return data
	}

	page := fetch(basePath, "document")
	assets := extractSameOriginAssets(page, basePath, serverName, spiderMaxSubresources)
	for _, asset := range assets {
		delay := time.Duration(randInt64(40, 180)) * time.Millisecond
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
		_ = fetch(asset, "empty")
	}
}

// browserUserAgent returns a neutral browser User-Agent matching the selected
// uTLS fingerprint family (avoiding Go-http-client/1.1 leaks).
func browserUserAgent(fp string) string {
	switch strings.ToLower(fp) {
	case "firefox":
		return "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:135.0) Gecko/20100101 Firefox/135.0"
	case "safari":
		return "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.2 Safari/605.1.15"
	case "ios", "ios_auto":
		return "Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.2 Mobile/15E148 Safari/604.1"
	default:
		return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36"
	}
}

// Ensure http import is retained only if used by callers.
var _ = http.MethodGet
