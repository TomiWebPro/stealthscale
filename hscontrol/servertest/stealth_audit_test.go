// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package servertest

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tomiwebpro/stealthscale/hscontrol/derp"
	derpserver "github.com/tomiwebpro/stealthscale/hscontrol/derp/server"
	"github.com/tomiwebpro/stealthscale/hscontrol/stealth"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
	"github.com/tomiwebpro/stealthscale/hscontrol/webui"
	"github.com/tomiwebpro/stealthscale/hscontrol/xray"
	"tailscale.com/net/stun"
	"tailscale.com/types/key"
)

// TestStealthAudit_ControlPlaneSurfaceAndHeaders verifies that when
// enforce_control is enabled, fork-identifying routes, OpenAPI/docs specs,
// and the /verify oracle return 404; HTML responses carry no Google Fonts
// links; and Referrer-Policy: no-referrer is present even on auth routes.
func TestStealthAudit_ControlPlaneSurfaceAndHeaders(t *testing.T) {
	ts := NewServer(t, WithXRayReality("127.0.0.1", 43000, 43000, "www.cloudflare.com:443"))
	handler := ts.App.HTTPHandler()

	// Routes that must disappear (404) under enforce_control:true.
	hidden := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/ts2021"},
		{http.MethodPost, "/ts2021"},
		{http.MethodGet, "/version"},
		{http.MethodPost, "/verify"},
		{http.MethodGet, "/apple"},
		{http.MethodGet, "/windows"},
		{http.MethodGet, "/api/v1/openapi"},
		{http.MethodGet, "/api/v1/openapi.json"},
		{http.MethodGet, "/api/v1/docs"},
		{http.MethodGet, "/api/v2/openapi"},
		{http.MethodGet, "/api/v2/openapi.json"},
		{http.MethodGet, "/api/v2/docs"},
	}
	for _, tc := range hidden {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusNotFound, w.Code, "%s %s must return 404 when enforce_control=true", tc.method, tc.path)
	}

	// HTML responses must not reference external fonts/CDNs and must always emit Referrer-Policy.
	authID, err := types.NewAuthID()
	require.NoError(t, err)
	for _, path := range []string{"/", "/register/" + authID.String(), "/auth/" + authID.String()} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, "no-referrer", w.Header().Get("Referrer-Policy"), "path=%s must set Referrer-Policy: no-referrer", path)
		body := w.Body.String()
		assert.NotContains(t, body, "fonts.googleapis.com", "path=%s must not load Google Fonts", path)
		assert.NotContains(t, body, "fonts.gstatic.com", "path=%s must not preconnect to Google Fonts", path)
	}
}

// TestStealthAudit_WebUIHardening verifies decoupled auth (enforce=false still
// requires auth when enforce_control=true), loopback/token guard on first-run
// setup, rejection of non-Reality overrides when enforce=true, masked pre-auth
// keys, and 404 for nonexistent node VLESS lookups.
func TestStealthAudit_WebUIHardening(t *testing.T) {
	ts := NewServer(t, WithXRayReality("127.0.0.1", 43010, 43010, "www.cloudflare.com:443"))
	user := ts.CreateUser(t, "audit-user")
	nv := ts.CreateRegisteredNode(t, user, "audit-node")
	rawPAK := ts.CreatePreAuthKey(t, types.UserID(user.ID))
	apiKey := ts.CreateAPIKey(t, nil)

	// Decouple test: Enforce=false, EnforceControl=true must STILL gate WebUI API.
	cfgDecoupled := *ts.Cfg
	cfgDecoupled.XRay.Stealth.Enforce = false
	cfgDecoupled.XRay.Stealth.EnforceControl = true
	hDecoupled := webui.Handler(&cfgDecoupled, ts.State())

	req := httptest.NewRequest(http.MethodGet, "/web/api/nodes", nil)
	w := httptest.NewRecorder()
	hDecoupled.ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnauthorized, w.Code, "WebUI must still require auth even when Enforce=false")

	// Enforce=true forbids downgrading a node to security=none.
	h := webui.Handler(ts.Cfg, ts.State())
	downReq := httptest.NewRequest(
		http.MethodPost,
		"/web/api/vless/"+nv.ID().String(),
		strings.NewReader(`{"address":"127.0.0.1","port":43011,"security":"none"}`),
	)
	downReq.Header.Set("Authorization", "Bearer "+apiKey)
	downReq.Header.Set("Content-Type", "application/json")
	dw := httptest.NewRecorder()
	h.ServeHTTP(dw, downReq)
	assert.Equal(t, http.StatusBadRequest, dw.Code, "downgrade to security=none must be rejected when Enforce=true")

	// Nonexistent node lookup returns 404.
	missingReq := httptest.NewRequest(http.MethodGet, "/web/api/vless/999999", nil)
	missingReq.Header.Set("Authorization", "Bearer "+apiKey)
	mw := httptest.NewRecorder()
	h.ServeHTTP(mw, missingReq)
	assert.Equal(t, http.StatusNotFound, mw.Code, "nonexistent node VLESS lookup must return 404")

	// Pre-auth key list must mask the raw secret.
	pakReq := httptest.NewRequest(http.MethodGet, "/web/api/preauthkeys", nil)
	pakReq.Header.Set("Authorization", "Bearer "+apiKey)
	pw := httptest.NewRecorder()
	h.ServeHTTP(pw, pakReq)
	require.Equal(t, http.StatusOK, pw.Code)
	assert.NotContains(t, pw.Body.String(), rawPAK, "GET /web/api/preauthkeys must not return plaintext keys")

	// Non-loopback /web/api/setup without STEALTHSCALE_WEBUI_SETUP_TOKEN must be forbidden.
	t.Setenv("STEALTHSCALE_WEBUI_SETUP_TOKEN", "")
	setupReq := httptest.NewRequest(
		http.MethodPost,
		"/web/api/setup",
		strings.NewReader(`{"username":"attacker","password":"strongpassword123"}`),
	)
	setupReq.RemoteAddr = "198.51.100.42:54321"
	setupReq.Header.Set("Content-Type", "application/json")
	sw := httptest.NewRecorder()
	h.ServeHTTP(sw, setupReq)
	assert.Equal(t, http.StatusForbidden, sw.Code, "remote unauthenticated first-run setup must be blocked")

	// Login page must not advertise StealthScale branding, API key prefixes,
	// or localStorage persistence for API keys (theme preference is fine).
	authReq := httptest.NewRequest(http.MethodGet, "/web/auth.html", nil)
	aw := httptest.NewRecorder()
	h.ServeHTTP(aw, authReq)
	assert.Equal(t, http.StatusOK, aw.Code)
	authBody := aw.Body.String()
	assert.NotContains(t, authBody, "StealthScale Admin")
	assert.NotContains(t, authBody, "hskey-api-")
	assert.NotContains(t, authBody, `localStorage.setItem("stscale_apikey"`)
	assert.NotContains(t, authBody, `localStorage.getItem("stscale_apikey"`)
	assert.Contains(t, authBody, `sessionStorage.setItem("stscale_apikey"`)
}

// TestStealthAudit_DefaultsHardened verifies shipped defaults in LoadConfig /
// LoadServerConfig block telemetry, bind control/metrics to loopback, and
// reject mismatched Reality SNIs or non-Reality modes under enforce=true.
func TestStealthAudit_DefaultsHardened(t *testing.T) {
	viper.Reset()
	require.NoError(t, types.LoadConfig("", false))
	assert.True(t, viper.GetBool("disable_check_updates"), "update check must default to disabled")
	assert.True(t, viper.GetBool("log.redact_client_ips"), "client IP log redaction must default to enabled")
	assert.Equal(t, "127.0.0.1:8080", viper.GetString("listen_addr"))
	assert.Equal(t, "127.0.0.1:9090", viper.GetString("metrics_listen_addr"))
	assert.NotContains(t, viper.GetStringSlice("xray.reality.server_names"), "www.microsoft.com")
	assert.NotContains(t, viper.GetStringSlice("xray.reality.server_names"), "microsoft.com")
	assert.False(t, viper.GetBool("xray.exit_node.enabled"))
	assert.False(t, viper.GetBool("xray.exit_node.allow_private"))

	// Mismatched server_names vs dest must fail validation.
	viper.Set("server_url", "https://ctl.example.com")
	viper.Set("noise.private_key_path", "noise.key")
	viper.Set("dns.override_local_dns", false)
	viper.Set("xray.reality.dest", "www.cloudflare.com:443")
	viper.Set("xray.reality.server_names", []string{"www.microsoft.com"})
	_, err := types.LoadServerConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not match xray.reality.dest")

	// Non-Reality security under stealth.enforce=true must fail validation.
	viper.Set("xray.reality.server_names", []string{"www.cloudflare.com"})
	viper.Set("xray.security", "none")
	viper.Set("xray.stealth.enforce", true)
	_, err = types.LoadServerConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires xray.security=reality_xtls")

	// ACME CT-log exposure must fail closed when enforce_control=true.
	viper.Set("xray.security", "reality_xtls")
	viper.Set("tls_letsencrypt_hostname", "ctl.example.com")
	viper.Set("tls_letsencrypt_allow_ct_exposure", false)
	_, err = types.LoadServerConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Certificate Transparency")
	viper.Set("tls_letsencrypt_hostname", "")

	// External OIDC issuer must fail closed when enforce_control=true.
	viper.Set("oidc.issuer", "https://idp.example.com")
	viper.Set("oidc.client_id", "cid")
	viper.Set("oidc.client_secret", "csecret")
	viper.Set("oidc.allow_external_in_stealth", false)
	_, err = types.LoadServerConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "oidc.issuer")
	viper.Set("oidc.issuer", "")

	// require_decoy_proxy=true without decoy_proxy must fail closed.
	viper.Set("xray.reality.require_decoy_proxy", true)
	viper.Set("xray.reality.decoy_proxy", "")
	_, err = types.LoadServerConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "require_decoy_proxy")
	viper.Set("xray.reality.require_decoy_proxy", false)

	// Empty / all-zero short_id or short_ids must be rejected under enforce=true.
	viper.Set("xray.reality.short_ids", []string{"0000000000000000"})
	_, err = types.LoadServerConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "short_ids")
	viper.Set("xray.reality.short_ids", []string{})

	// Inline xray.secret and xray.secret_path are mutually exclusive.
	viper.Set("xray.secret", "deadbeef")
	viper.Set("xray.secret_path", "/nonexistent/secret")
	_, err = types.LoadServerConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")
}

// TestStealthAudit_RealityRejectsAdversarialProbes verifies that wrong ShortId,
// wrong public key, and mismatched SNI are all rejected by the live Reality
// listener (never returning a VLESS ack).
func TestStealthAudit_RealityRejectsAdversarialProbes(t *testing.T) {
	destAddr, closeDest := startLocalRealityDestReality(t)
	defer closeDest()
	primeRealityLensForTest(destAddr)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	sharedPort := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	ts := NewServer(t, WithXRayReality("127.0.0.1", sharedPort, sharedPort, destAddr))
	ts.Cfg.XRay.Reality.ServerNames = []string{"www.cloudflare.com", "cloudflare.com"}
	ts.Cfg.XRay.StrictUUID = true
	user := ts.CreateUser(t, "probe-user")
	nv := ts.CreateRegisteredNode(t, user, "probe-node")
	ts.StartXRay(t)

	rc := ts.Cfg.XRay.Reality
	base := xray.VLESSConfig{
		ID:        xray.NodeUUID(nv.ID(), ts.Cfg.XRay.Secret),
		Address:   "127.0.0.1",
		Port:      sharedPort,
		Security:  "reality_xtls",
		Timeout:   2 * time.Second,
		Dest:      destAddr,
		FP:        "chrome",
		PublicKey: rc.PublicKey,
		ShortID:   rc.ShortID,
		SpiderX:   "/",
	}

	// 1. Valid baseline succeeds.
	validCtx, validCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer validCancel()
	c, err := xray.DialVLESS(validCtx, &base)
	require.NoError(t, err)
	_ = c.Close()

	// 2. Wrong ShortID must fail.
	badSID := base
	badSID.ShortID = "deadbeefdeadbeef"
	ctx1, cancel1 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel1()
	_, err = xray.DialVLESS(ctx1, &badSID)
	assert.Error(t, err, "wrong ShortID must fail Reality verification")

	// 3. Wrong public key must fail.
	badPBK := base
	wrongKey := make([]byte, 32)
	_, _ = rand.Read(wrongKey)
	badPBK.PublicKey = bytesToHex(wrongKey)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	_, err = xray.DialVLESS(ctx2, &badPBK)
	assert.Error(t, err, "wrong public key must fail Reality verification")

	// 4. Unlisted/mismatched SNI must fail.
	badSNI := base
	badSNI.ServerName = "www.microsoft.com"
	ctx3, cancel3 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel3()
	_, err = xray.DialVLESS(ctx3, &badSNI)
	assert.Error(t, err, "mismatched SNI must fail Reality verification")

	// 5. Unknown UUID must be rejected when strict_uuid=true.
	badUUID := base
	badUUID.ID = "00000000-0000-4000-8000-000000000099"
	ctx4, cancel4 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel4()
	_, err = xray.DialVLESS(ctx4, &badUUID)
	assert.Error(t, err, "unknown UUID must be rejected when strict_uuid=true")
}

// TestStealthAudit_DERPAndMetricsFailClosed verifies DERP gating fails closed
// when stealth is not ready or no checker is registered, and that ServeSTUN
// silently drops UDP packets until the stealth gate opens.
func TestStealthAudit_DERPAndMetricsFailClosed(t *testing.T) {
	ts := NewServer(t, WithXRayReality("127.0.0.1", 43020, 43020, "www.cloudflare.com:443"))
	ts.Cfg.DERP.ServerEnabled = true
	checker := stealth.New(&ts.Cfg.XRay)
	checker.SetReady(false)
	derp.SetStealthChecker(checker)
	t.Cleanup(func() { derp.SetStealthChecker(nil) })

	assert.False(t, derp.ShouldIncludeDERP(ts.Cfg))
	assert.False(t, derp.IsStealthSatisfied(&ts.Cfg.XRay))

	// With no runtime checker registered, enforced Reality must STILL fail closed.
	derp.SetStealthChecker(nil)
	assert.False(t, derp.IsStealthSatisfied(&ts.Cfg.XRay))

	// Live UDP STUN gate: reserve a loopback port, start ServeSTUN closed, and
	// confirm packets are dropped until allow() flips to true.
	probePC, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	stunAddr := probePC.LocalAddr().String()
	require.NoError(t, probePC.Close())

	ds, err := derpserver.NewDERPServer("https://127.0.0.1:443", key.NewNode(), &types.DERPConfig{
		STUNAddr: stunAddr,
	})
	require.NoError(t, err)

	var allow atomic.Bool
	stunCtx, cancelSTUN := context.WithCancel(context.Background())
	defer cancelSTUN()
	go ds.ServeSTUN(stunCtx, allow.Load)

	// Give ServeSTUN a moment to bind the UDP socket.
	time.Sleep(50 * time.Millisecond)

	cli, err := net.DialTimeout("udp", stunAddr, time.Second)
	require.NoError(t, err)
	defer cli.Close()

	txID := stun.NewTxID()
	reqPkt := stun.Request(txID)

	// Gate closed: STUN must stay completely silent.
	_, err = cli.Write(reqPkt)
	require.NoError(t, err)
	_ = cli.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	buf := make([]byte, 256)
	_, err = cli.Read(buf)
	assert.Error(t, err, "STUN must drop UDP packets while stealth gate is closed")

	// Gate open: STUN must respond with a matching transaction ID.
	allow.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	var gotReply bool
	for time.Now().Before(deadline) {
		_, err = cli.Write(reqPkt)
		require.NoError(t, err)
		_ = cli.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
		n, rerr := cli.Read(buf)
		if rerr == nil {
			gotTxID, _, perr := stun.ParseResponse(buf[:n])
			if perr == nil && gotTxID == txID {
				gotReply = true
				break
			}
		}
	}
	assert.True(t, gotReply, "STUN must respond once stealth gate opens")
}

// TestVLESSProxy_EndToEndTCPAndDNSAndSSRF verifies the complete data-plane
// routing feature: SOCKS5 CONNECT, HTTP CONNECT, and UDP DNS forwarder all
// route through VLESS+Reality to the exit node, while SSRF policy blocks
// loopback targets when allow_private=false.
func TestVLESSProxy_EndToEndTCPAndDNSAndSSRF(t *testing.T) {
	destAddr, closeDest := startLocalRealityDestReality(t)
	defer closeDest()
	primeRealityLensForTest(destAddr)

	// Target echo HTTP server on loopback (simulates a remote website reached via exit node).
	targetHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "routed-via-stealthscale-ok")
	}))
	defer targetHTTP.Close()
	targetAddr := targetHTTP.Listener.Addr().String()

	// Mock UDP DNS server returning a fixed response with matching TxID.
	dnsPC, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer dnsPC.Close()
	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, rerr := dnsPC.ReadFrom(buf)
			if rerr != nil {
				return
			}
			resp := make([]byte, n)
			copy(resp, buf[:n])
			if n >= 4 {
				resp[2] = 0x81
				resp[3] = 0x80
			}
			_, _ = dnsPC.WriteTo(resp, addr)
		}
	}()

	// Allocate shared Reality port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	sharedPort := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	// Case A: AllowPrivate=false must BLOCK loopback targets (SSRF protection).
	tsBlocked := NewServer(t, WithXRayReality("127.0.0.1", sharedPort, sharedPort, destAddr))
	tsBlocked.Cfg.XRay.ExitNode = types.ExitNodeConfig{
		Enabled:      true,
		AllowPrivate: false,
		AllowDNS:     true,
		DNSUpstream:  dnsPC.LocalAddr().String(),
		DialTimeout:  3 * time.Second,
	}
	userB := tsBlocked.CreateUser(t, "ssrf-user")
	nvB := tsBlocked.CreateRegisteredNode(t, userB, "ssrf-node")
	tsBlocked.StartXRay(t)

	vlessBlocked := &xray.VLESSConfig{
		ID:        xray.NodeUUID(nvB.ID(), tsBlocked.Cfg.XRay.Secret),
		Address:   "127.0.0.1",
		Port:      sharedPort,
		Security:  "reality_xtls",
		Timeout:   3 * time.Second,
		Dest:      destAddr,
		FP:        "chrome",
		PublicKey: tsBlocked.Cfg.XRay.Reality.PublicKey,
		ShortID:   tsBlocked.Cfg.XRay.Reality.ShortID,
		SpiderX:   "/",
	}
	ctxSSRF, cancelSSRF := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelSSRF()
	_, err = xray.DialVLESSTCP(ctxSSRF, vlessBlocked, targetAddr)
	assert.Error(t, err, "exit node with allow_private=false must block loopback SSRF target")
	tsBlocked.App.StopXRayServer(context.Background())

	// Case B: AllowPrivate=true (test-only for local echo + mock DNS) tunnels
	// SOCKS5, HTTP CONNECT, and UDP DNS end-to-end through Reality+VLESS.
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	sharedPort2 := ln2.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln2.Close())

	ts := NewServer(t, WithXRayReality("127.0.0.1", sharedPort2, sharedPort2, destAddr))
	ts.Cfg.XRay.ExitNode = types.ExitNodeConfig{
		Enabled:      true,
		AllowPrivate: true,
		AllowDNS:     true,
		DNSUpstream:  dnsPC.LocalAddr().String(),
		DialTimeout:  3 * time.Second,
	}
	user := ts.CreateUser(t, "exit-user")
	nv := ts.CreateRegisteredNode(t, user, "exit-node")
	ts.StartXRay(t)

	vlessCfg := &xray.VLESSConfig{
		ID:        xray.NodeUUID(nv.ID(), ts.Cfg.XRay.Secret),
		Address:   "127.0.0.1",
		Port:      sharedPort2,
		Security:  "reality_xtls",
		Timeout:   3 * time.Second,
		Dest:      destAddr,
		FP:        "chrome",
		PublicKey: ts.Cfg.XRay.Reality.PublicKey,
		ShortID:   ts.Cfg.XRay.Reality.ShortID,
		SpiderX:   "/",
	}

	// Refuse non-loopback proxy bind without opt-in.
	_, err = xray.NewLocalProxy(xray.LocalProxyConfig{
		VLESS:      vlessCfg,
		ListenAddr: "0.0.0.0:1080",
	})
	assert.Error(t, err, "local proxy must refuse non-loopback bind by default")

	// Start local proxy + local DNS forwarder on ephemeral loopback ports.
	proxy, err := xray.NewLocalProxy(xray.LocalProxyConfig{
		VLESS:         vlessCfg,
		ListenAddr:    "127.0.0.1:0",
		DNSListenAddr: "127.0.0.1:0",
		DialTimeout:   3 * time.Second,
	})
	require.NoError(t, err)
	proxyCtx, stopProxy := context.WithCancel(context.Background())
	defer stopProxy()
	require.NoError(t, proxy.Start(proxyCtx))
	go func() { _ = proxy.Run(proxyCtx) }()

	// 1. SOCKS5 CONNECT round-trip.
	tHost, tPortStr, err := net.SplitHostPort(targetAddr)
	require.NoError(t, err)
	tPort, err := strconv.Atoi(tPortStr)
	require.NoError(t, err)

	sConn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	require.NoError(t, err)
	defer sConn.Close()
	_ = sConn.SetDeadline(time.Now().Add(4 * time.Second))
	_, err = sConn.Write([]byte{0x05, 0x01, 0x00})
	require.NoError(t, err)
	var authResp [2]byte
	_, err = io.ReadFull(sConn, authResp[:])
	require.NoError(t, err)
	require.Equal(t, []byte{0x05, 0x00}, authResp[:])

	ip4 := netip.MustParseAddr(tHost).As4()
	reqPkt := []byte{0x05, 0x01, 0x00, 0x01, ip4[0], ip4[1], ip4[2], ip4[3], byte(tPort >> 8), byte(tPort)}
	_, err = sConn.Write(reqPkt)
	require.NoError(t, err)
	var sResp [10]byte
	_, err = io.ReadFull(sConn, sResp[:])
	require.NoError(t, err)
	require.Equal(t, byte(0x00), sResp[1], "SOCKS5 CONNECT must succeed")
	_, err = io.WriteString(sConn, "GET / HTTP/1.1\r\nHost: "+targetAddr+"\r\nConnection: close\r\n\r\n")
	require.NoError(t, err)
	sBody, err := io.ReadAll(sConn)
	require.NoError(t, err)
	assert.Contains(t, string(sBody), "routed-via-stealthscale-ok")

	// 2. HTTP CONNECT round-trip.
	hConn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	require.NoError(t, err)
	defer hConn.Close()
	_ = hConn.SetDeadline(time.Now().Add(4 * time.Second))
	_, err = io.WriteString(hConn, "CONNECT "+targetAddr+" HTTP/1.1\r\nHost: "+targetAddr+"\r\n\r\n")
	require.NoError(t, err)
	br := bufio.NewReader(hConn)
	statusLine, err := br.ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, statusLine, "200 Connection Established")
	_, err = br.ReadString('\n') // blank line
	require.NoError(t, err)
	_, err = io.WriteString(hConn, "GET / HTTP/1.1\r\nHost: "+targetAddr+"\r\nConnection: close\r\n\r\n")
	require.NoError(t, err)
	hBody, err := io.ReadAll(br)
	require.NoError(t, err)
	assert.Contains(t, string(hBody), "routed-via-stealthscale-ok")

	// 3. DNS-over-VLESS+Reality round-trip.
	dConn, err := net.DialTimeout("udp", proxy.DNSAddr(), 2*time.Second)
	require.NoError(t, err)
	defer dConn.Close()
	_ = dConn.SetDeadline(time.Now().Add(4 * time.Second))
	dnsQuery := []byte{
		0xab, 0xcd, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x07, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 0x03, 'c', 'o', 'm', 0x00,
		0x00, 0x01, 0x00, 0x01,
	}
	_, err = dConn.Write(dnsQuery)
	require.NoError(t, err)
	dnsResp := make([]byte, 512)
	n, err := dConn.Read(dnsResp)
	require.NoError(t, err)
	require.GreaterOrEqual(t, n, 4)
	assert.Equal(t, uint16(0xabcd), binary.BigEndian.Uint16(dnsResp[:2]))
	assert.Equal(t, byte(0x81), dnsResp[2])
	assert.Equal(t, byte(0x80), dnsResp[3])
}

func bytesToHex(b []byte) string {
	const hexChars = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = hexChars[v>>4]
		out[i*2+1] = hexChars[v&0x0f]
	}
	return string(out)
}
