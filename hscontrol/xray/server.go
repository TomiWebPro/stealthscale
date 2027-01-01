// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause
//
// XTLS-Reality server via github.com/xtls/reality (MPL-2.0, Copyright (c) 2023 RPRX)
// and uTLS via github.com/refraction-networking/utls (BSD-3-Clause).
// See LICENSE (Third-Party Licenses).

package xray

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	utls "github.com/refraction-networking/utls"
	"github.com/rs/zerolog/log"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
	reality "github.com/xtls/reality"
)

var (
	// Metrics omit decoy dest and sni labels so a metrics scrape never
	// exposes the configured Reality target or active SNI set.
	realityHandshakeSuccess = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "stealthscale",
		Name:      "reality_handshake_success_total",
		Help:      "total count of successful Reality handshakes",
	})
	realityHandshakeFailure = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "stealthscale",
		Name:      "reality_handshake_failure_total",
		Help:      "total count of failed Reality handshakes",
	}, []string{"reason"})

	// listenerConfig binds every VLESS listener (net.Listen cannot carry a
	// context).
	listenerConfig net.ListenConfig

	// errEndpointInUse is returned when a per-node override targets an
	// endpoint already bound for another node. It is distinct from a TCP
	// bind failure so EnsureNodeListener does not tear down the node's own
	// listener before retrying.
	errEndpointInUse = errors.New("endpoint already in use by another node")
)

// bufferedConn is a net.Conn whose reads go through a bufio.Reader, so
// bytes that were buffered while parsing the VLESS header are not lost.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

// CloseWrite forwards TCP/TLS half-close to the underlying connection when
// supported (e.g. *net.TCPConn, *reality.Conn, *tls.Conn) so bidirectional
// exit relays propagate EOF instead of deadlocking.
func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.ErrUnsupported
}

// Server serves VLESS connections for individual nodes. Nodes whose effective
// endpoint shares an address, port and security variant share a single TCP
// listener; the deterministic UUID derived from the node ID selects the node
// after the handshake. Once a connection passes the VLESS header check, the
// raw stream is handed to the handler, which runs the Tailscale noise protocol
// over it.
type Server struct {
	cfg           *types.XRayConfig
	handler       func(net.Conn)
	tlsConfig     *utls.Config
	realityConfig *reality.Config

	mu             sync.Mutex
	listeners      map[types.NodeID]*nodeListener
	shares         map[endpointKey]*listenerShare
	httpHandler    http.Handler
	redactClientIP bool
}

// endpointKey identifies one bound VLESS endpoint. Nodes whose
// effective endpoints share an address, port and security
// variant share a single TCP listener; the VLESS UUID after the
// handshake selects the node.
type endpointKey struct {
	addr     string
	port     int
	security string
}

// listenerShare is one bound TCP listener serving one or more
// nodes. Sharing lets multiple nodes share a single port (for
// example :443 when listen_port and max_listen_port are equal)
// instead of each node needing its own port.
type listenerShare struct {
	addr     string
	port     int
	security string
	ln       net.Listener
	cancel   context.CancelFunc
	done     chan struct{}
	nodes    map[types.NodeID]struct{}
	// open is true for the shared config-derived endpoint. It must accept
	// connections whose UUID is not yet attached to a registered node so a
	// brand-new node can complete Noise registration over VLESS; approval
	// still happens in the control plane (pre-auth key or interactive auth).
	// An open share stays bound even with zero nodes so probes still receive
	// the decoy handshake.
	open bool
}

type nodeListener struct {
	nodeID types.NodeID
	// addr, port and security are the effective endpoint
	// the node is bound to: the per-node override when one
	// is applied, the config-derived endpoint otherwise.
	// They decide whether a new EnsureNodeListener call
	// must rebind, and which security variant handleConn
	// negotiates on the shared listener's connections.
	addr     string
	port     int
	security string
	share    *listenerShare
}

// NewServer creates a VLESS server. handler is invoked with the
// authenticated payload connection (after the VLESS header has been
// consumed) and is expected to serve it until it closes.
//
// Security modes:
//   - none: plain VLESS
//   - tls/xtls: TLS-wrapped VLESS (requires cert_file/key_file)
//   - reality_xtls: VLESS+Reality via XTLS+uTLS (default, stealth). Reality
//     steals the dest site's TLS handshake; uTLS shapes ClientHello. The real
//     Reality implementation (github.com/xtls/reality, MPL-2.0) is used on the
//     server and a lightweight vendored client (reality_client.go) on the
//     client side.
func NewServer(cfg *types.XRayConfig, handler func(net.Conn)) (*Server, error) {
	s := &Server{
		cfg:       cfg,
		handler:   handler,
		listeners: make(map[types.NodeID]*nodeListener),
		shares:    make(map[endpointKey]*listenerShare),
	}

	security := normalizeListenerSecurity(cfg.Security)

	switch security {
	case "tls", "xtls":
		cert, err := utls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("loading xray TLS credentials: %w", err)
		}
		s.tlsConfig = &utls.Config{
			Certificates: []utls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}
		applyUTLSFingerprint(s.tlsConfig, cfg.UTLSFingerprint)
	case "reality_xtls":
		// Fail-closed: reality_xtls must not silently downgrade to plain TLS
		// when cert_file/key_file are leftover. Operator must explicitly set
		// security: tls to use certs; otherwise Reality is required. This
		// avoids fingerprintable locally-issued certs disabling stealth.
		if cfg.CertFile != "" || cfg.KeyFile != "" {
			return nil, fmt.Errorf("xray: security=reality_xtls but cert_file/key_file are set — refusing silent TLS fallback; set security: \"tls\" explicitly if you intend plain TLS, or unset cert_file/key_file for true Reality")
		}
		rc, err := buildRealityConfig(cfg)
		if err != nil {
			return nil, fmt.Errorf("building reality config: %w", err)
		}
		s.realityConfig = rc
		// Prime the global post-handshake NewSessionTicket record-length cache
		// strictly through rc.DialContext (honoring decoy_proxy /
		// require_decoy_proxy instead of reality.DetectPostHandshakeRecordsLens,
		// which ignores DialContext and leaks the server IP via net.Dial).
		PrimePostHandshakeRecordsLens(context.Background(), rc)
		fp := cfg.UTLSFingerprint
		if fp == "" {
			fp = "chrome"
		}
		log.Info().
			Str("security", "reality_xtls").
			Str("utls", fp).
			Msg("xray: reality_xtls stealth transport enabled (xtls/reality)")
		log.Debug().
			Str("reality_dest", rc.Dest).
			Strs("server_names", cfg.Reality.ServerNames).
			Msg("xray: reality decoy configuration loaded")
	case "none", "":
		// no TLS
	default:
		return nil, fmt.Errorf("unsupported xray security mode %q", cfg.Security)
	}

	return s, nil
}

// normalizeListenerSecurity maps config/override security aliases to the
// transport variant a listener serves. Empty means plain VLESS: NewServer only
// configures TLS credentials for an explicit tls/xtls variant.
func normalizeListenerSecurity(security string) string {
	switch security {
	case "", "none":
		return "none"
	case "reality":
		return "reality_xtls"
	default:
		return security
	}
}

func buildRealityConfig(cfg *types.XRayConfig) (*reality.Config, error) {
	dest := cfg.Reality.Dest
	if dest == "" {
		dest = "www.cloudflare.com:443"
	}
	// Normalise dest to host:port
	if !strings.Contains(dest, ":") {
		dest += ":443"
	}
	if strings.Contains(dest, "://") {
		if h, err := parseDestHost(dest); err == nil {
			dest = h
			if !strings.Contains(dest, ":") {
				dest += ":443"
			}
		}
	}
	privHex := cfg.Reality.PrivateKey
	var privBytes []byte
	if privHex == "" {
		// No key derived (e.g. test without InitIdentity). Generate ephemeral
		// so the transport still works; production always has a persistent key
		// via XRayConfig.InitIdentity.
		privBytes = make([]byte, 32)
		if _, err := rand.Read(privBytes); err != nil {
			return nil, fmt.Errorf("generating ephemeral reality key: %w", err)
		}
	} else {
		b, err := hex.DecodeString(privHex)
		if err != nil {
			return nil, fmt.Errorf("invalid reality private key hex: %w", err)
		}
		if len(b) != 32 {
			return nil, fmt.Errorf("reality private key must be 32 bytes, got %d", len(b))
		}
		privBytes = b
	}
	serverNames := make(map[string]bool)
	for _, sn := range cfg.Reality.ServerNames {
		sn = strings.TrimSpace(sn)
		if sn != "" {
			serverNames[sn] = true
		}
	}
	if len(serverNames) == 0 {
		for _, sn := range types.DefaultServerNamesForDest(dest) {
			serverNames[sn] = true
		}
	}
	shortIds := make(map[[8]byte]bool)
	ids := cfg.Reality.ShortIDs
	if len(ids) == 0 && cfg.Reality.ShortID != "" {
		ids = []string{cfg.Reality.ShortID}
	}
	for _, sidHex := range ids {
		sidHex = strings.TrimSpace(sidHex)
		if sidHex == "" {
			if cfg.Stealth.Enforce {
				log.Warn().Msg("xray: rejecting empty reality short_id under stealth.enforce=true")
				continue
			}
			// Empty shortId is allowed only when stealth.enforce is false.
			var zero [8]byte
			shortIds[zero] = true
			continue
		}
		b, err := hex.DecodeString(sidHex)
		if err != nil {
			// Skip malformed entries but log
			log.Warn().Int("len", len(sidHex)).Msg("xray: skipping invalid reality short_id")
			continue
		}
		if len(b) > 8 {
			log.Warn().Int("len", len(b)).Msg("xray: reality short_id too long (max 8 bytes), truncating is insecure — rejecting")
			continue
		}
		var arr [8]byte
		copy(arr[:], b)
		if cfg.Stealth.Enforce && arr == ([8]byte{}) {
			log.Warn().Msg("xray: rejecting all-zero reality short_id under stealth.enforce=true")
			continue
		}
		shortIds[arr] = true
	}
	if len(shortIds) == 0 {
		// At least allow the derived shortId
		if cfg.Reality.ShortID != "" {
			if b, err := hex.DecodeString(cfg.Reality.ShortID); err == nil {
				if len(b) > 8 {
					log.Warn().Int("len", len(b)).Msg("xray: derived short_id too long, ignoring")
				} else {
					var arr [8]byte
					copy(arr[:], b)
					shortIds[arr] = true
				}
			}
		}
	}

	if len(shortIds) == 0 && cfg.Stealth.Enforce {
		return nil, fmt.Errorf("xray: no valid non-zero reality short_id configured under stealth.enforce=true")
	}
	decoyDial, err := NewDecoyDialer(cfg.Reality.DecoyProxy, cfg.Reality.RequireDecoyProxy)
	if err != nil {
		return nil, fmt.Errorf("configuring reality decoy dialer: %w", err)
	}
	maxTimeDiff := cfg.Reality.MaxTimeDiff
	if maxTimeDiff == 0 {
		maxTimeDiff = 2 * time.Minute
	}
	show := false
	rc := &reality.Config{
		DialContext:            decoyDial,
		Type:                   "tcp",
		Dest:                   dest,
		ServerNames:            serverNames,
		PrivateKey:             privBytes,
		ShortIds:               shortIds,
		MinClientVer:           []byte{1, 0, 0},
		MaxTimeDiff:            maxTimeDiff,
		Show:                   show,
		SessionTicketsDisabled: true,
	}
	return rc, nil
}

func applyUTLSFingerprint(cfg *utls.Config, fp string) {
	switch strings.ToLower(fp) {
	case "chrome", "":
		cfg.CipherSuites = []uint16{
			tls.TLS_AES_128_GCM_SHA256,
			tls.TLS_AES_256_GCM_SHA384,
			tls.TLS_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
		}
		cfg.CurvePreferences = []utls.CurveID{utls.X25519, utls.CurveP256, utls.CurveP384}
	case "firefox":
		cfg.CipherSuites = []uint16{
			tls.TLS_AES_128_GCM_SHA256,
			tls.TLS_CHACHA20_POLY1305_SHA256,
			tls.TLS_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
		}
		cfg.CurvePreferences = []utls.CurveID{utls.X25519, utls.CurveP256, utls.CurveP384, utls.CurveP521}
	case "safari":
		cfg.CipherSuites = []uint16{
			tls.TLS_AES_128_GCM_SHA256,
			tls.TLS_AES_256_GCM_SHA384,
			tls.TLS_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		}
		cfg.CurvePreferences = []utls.CurveID{utls.X25519, utls.CurveP256}
	case "randomized":
		// Randomized mimics Chrome but shuffles order for anti-fingerprinting.
		cfg.CipherSuites = []uint16{
			tls.TLS_CHACHA20_POLY1305_SHA256,
			tls.TLS_AES_128_GCM_SHA256,
			tls.TLS_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
		}
		cfg.CurvePreferences = []utls.CurveID{utls.X25519, utls.CurveP256}
	default:
		// Unknown fingerprint defaults to Chrome.
		cfg.CipherSuites = []uint16{
			tls.TLS_AES_128_GCM_SHA256,
			tls.TLS_AES_256_GCM_SHA384,
			tls.TLS_CHACHA20_POLY1305_SHA256,
		}
		cfg.CurvePreferences = []utls.CurveID{utls.X25519, utls.CurveP256}
	}
}

func parseDestHost(dest string) (string, error) {
	// Accept dest as host:port or URL. If it contains ://, parse as URL.
	if strings.Contains(dest, "://") {
		// Simple extract host between // and next /
		rest := dest
		if idx := strings.Index(rest, "://"); idx != -1 {
			rest = rest[idx+3:]
		}
		if slash := strings.Index(rest, "/"); slash != -1 {
			rest = rest[:slash]
		}
		return rest, nil
	}
	return dest, nil
}

// NodeConfig returns the VLESS endpoint configuration for a node,
// independent of whether a listener is currently running.
func (s *Server) NodeConfig(nodeID types.NodeID) *VLESSConfig {
	return &VLESSConfig{
		ID:        NodeUUID(nodeID, s.cfg.Secret),
		Network:   "tcp",
		Address:   s.cfg.ListenAddr,
		Port:      NodePort(nodeID, s.cfg.Secret, s.cfg.BaseListenPort, s.cfg.MaxListenPort),
		Security:  normalizeListenerSecurity(s.cfg.Security),
		Timeout:   s.cfg.Timeout,
		Dest:      s.cfg.Reality.Dest,
		FP:        s.cfg.UTLSFingerprint,
		PublicKey: s.cfg.Reality.PublicKey,
		ShortID:   s.cfg.Reality.ShortID,
		SpiderX:   s.cfg.Reality.SpiderX,
	}
}

// EnsureSharedListener binds the shared config-derived endpoint
// (listen_addr:listen_port) when listen_port == max_listen_port. All
// nodes share this single listener (e.g. :443) and are selected by
// their VLESS UUID after the Reality handshake. Binding it at startup
// also gives unauthenticated probes the decoy Reality handshake even
// before the first node registers.
func (s *Server) EnsureSharedListener(ctx context.Context) error {
	if s.cfg.BaseListenPort != s.cfg.MaxListenPort {
		return nil
	}

	key := endpointKey{
		addr:     s.cfg.ListenAddr,
		port:     s.cfg.BaseListenPort,
		security: normalizeListenerSecurity(s.cfg.Security),
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.acquireShareLocked(ctx, key, true); err != nil {
		return fmt.Errorf("listening on shared VLESS port %d: %w", key.port, err)
	}

	return nil
}

// SetRedactClientIPs controls whether client remote IP addresses are redacted
// from xray transport logs.
func (s *Server) SetRedactClientIPs(redact bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.redactClientIP = redact
}

func (s *Server) logRemoteAddr(conn net.Conn) string {
	s.mu.Lock()
	redact := s.redactClientIP
	s.mu.Unlock()
	if redact || conn == nil || conn.RemoteAddr() == nil {
		return "<redacted>"
	}
	return conn.RemoteAddr().String()
}

// currentRealityConfig returns the active Reality config under s.mu.
func (s *Server) currentRealityConfig() (*reality.Config, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	if s.cfg != nil && len(s.cfg.Reality.ServerNames) > 0 {
		names = append([]string(nil), s.cfg.Reality.ServerNames...)
	}
	return s.realityConfig, names
}

// UpdateRealityDecoy atomically replaces the active Reality decoy destination
// and matching SNI list without restarting listeners or dropping existing
// sessions. New handshakes immediately use the new decoy.
func (s *Server) UpdateRealityDecoy(ctx context.Context, dest string, serverNames []string) error {
	dest = strings.TrimSpace(dest)
	if dest == "" {
		return errors.New("decoy destination is required")
	}
	if strings.Contains(dest, "://") {
		parsed, err := parseDestHost(dest)
		if err != nil {
			return fmt.Errorf("invalid decoy destination %q: %w", dest, err)
		}
		dest = parsed
	}
	if !strings.Contains(dest, ":") {
		dest += ":443"
	}
	host, portStr, err := net.SplitHostPort(dest)
	if err != nil || strings.TrimSpace(host) == "" {
		return fmt.Errorf("invalid decoy destination %q (expected host:port)", dest)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return fmt.Errorf("invalid decoy port %q", portStr)
	}

	cleanedNames := make([]string, 0, len(serverNames))
	for _, sn := range serverNames {
		sn = strings.TrimSpace(sn)
		if sn == "" {
			continue
		}
		if !types.ServerNameMatchesDest(dest, sn) {
			return fmt.Errorf("server name %q does not match decoy destination %q — mismatched SNIs expose the server to active probing", sn, dest)
		}
		cleanedNames = append(cleanedNames, sn)
	}
	if len(cleanedNames) == 0 {
		cleanedNames = types.DefaultServerNamesForDest(dest)
	}

	s.mu.Lock()
	if s.cfg == nil {
		s.mu.Unlock()
		return errors.New("xray config unavailable")
	}
	if normalizeListenerSecurity(s.cfg.Security) != "reality_xtls" {
		sec := s.cfg.Security
		s.mu.Unlock()
		return fmt.Errorf("runtime decoy swap requires security=reality_xtls (got %q)", sec)
	}
	cfgCopy := *s.cfg
	s.mu.Unlock()

	cfgCopy.Reality.Dest = dest
	cfgCopy.Reality.ServerNames = cleanedNames
	newRC, err := buildRealityConfig(&cfgCopy)
	if err != nil {
		return fmt.Errorf("building updated reality config: %w", err)
	}
	PrimePostHandshakeRecordsLens(ctx, newRC)

	s.mu.Lock()
	s.realityConfig = newRC
	s.cfg.Reality.Dest = dest
	s.cfg.Reality.ServerNames = cleanedNames
	s.mu.Unlock()

	log.Info().
		Str("reality_dest", dest).
		Strs("server_names", cleanedNames).
		Msg("xray: updated reality decoy configuration at runtime")
	return nil
}

// ProbeRealityDest performs a single TLS reachability check against the
// configured Reality decoy destination so the stealth readiness gate can
// fail closed if the decoy becomes unreachable.
func (s *Server) ProbeRealityDest(ctx context.Context) error {
	rc, cfgNames := s.currentRealityConfig()
	if rc == nil {
		return nil
	}
	dial := rc.DialContext
	if dial == nil {
		var d net.Dialer
		dial = d.DialContext
	}
	raw, err := dial(ctx, rc.Type, rc.Dest)
	if err != nil {
		return fmt.Errorf("dialing reality dest: %w", err)
	}
	defer raw.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = raw.SetDeadline(dl)
	}
	sni := ""
	if len(cfgNames) > 0 {
		sni = cfgNames[0]
	}
	if sni == "" {
		if h, _, herr := net.SplitHostPort(rc.Dest); herr == nil {
			sni = h
		} else {
			sni = rc.Dest
		}
	}
	tlsConn := utls.UClient(raw, &utls.Config{
		ServerName: sni,
		MinVersion: tls.VersionTLS12,
	}, utls.HelloChrome_Auto)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("reality dest TLS probe: %w", err)
	}
	_ = tlsConn.Close()
	return nil
}

// SetHTTPHandler installs the control-plane HTTP handler served on the open
// shared endpoint after the TLS handshake. A connection whose first bytes are
// an HTTP request is handed to this handler; VLESS connections (whose first
// byte is the VLESS version, 0x00) continue to node routing. This lets the
// control plane share the same TLS front (for example the Reality listener on
// :443) instead of exposing a separate plaintext port. It is not served on
// exclusive per-node listeners or on plaintext (security "none") endpoints.
func (s *Server) SetHTTPHandler(handler http.Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.httpHandler = handler
}

// EnsureNodeListener starts a listener for the node if one is not
// already running, and returns the node's effective VLESS endpoint
// configuration. override, when non-nil, is the operator-applied
// per-node endpoint setting (state.NodeVLESS) and takes precedence
// over the config-derived endpoint. When the effective endpoint —
// address, port or security variant — differs from the running
// listener's, the listener is rebound to the new endpoint: closing
// the old listener stops new accepts only — in-flight connections
// are served by their own handleConn goroutines and keep their
// deadline.
//
// The rebind is atomic: the replacement endpoint is bound before
// the running listener is torn down. A rebind that cannot bind —
// the replacement port is held by another listener, or the
// replacement cannot bind even after the running listener is
// cleared for a same-port address or security-variant change —
// leaves the node's previous listener running and returns the
// error, so a failed apply never leaves the node without a
// listener.
func (s *Server) EnsureNodeListener(ctx context.Context, nodeID types.NodeID, override *VLESSConfig) (*VLESSConfig, error) {
	config := s.NodeConfig(nodeID)
	if override != nil {
		config = override
	}

	// The listener's security variant drives the handshake dispatch in
	// handleConn. Derive it from the raw variant: the override's when
	// present, the server's own otherwise. When stealth enforcement is on,
	// refuse any per-node downgrade off reality_xtls.
	sec := s.cfg.Security
	if override != nil {
		sec = override.Security
	}
	normSec := normalizeListenerSecurity(sec)
	if s.cfg.Stealth.Enforce && normSec != "reality_xtls" {
		return nil, fmt.Errorf("stealth.enforce=true forbids non-Reality node listener security %q", sec)
	}

	key := endpointKey{addr: config.Address, port: config.Port, security: normSec}

	s.mu.Lock()
	defer s.mu.Unlock()

	if nl, ok := s.listeners[nodeID]; ok {
		if nl.addr == key.addr && nl.port == key.port && nl.security == key.security {
			return config, nil
		}

		// Effective endpoint changed. Try to join an
		// already-bound listener for the new endpoint (which
		// is how several nodes share :443) or bind a new one.
		// Bind-first so a failed rebind leaves the node on its
		// previous listener. An override may only join the
		// config-derived shared endpoint; pointing an override
		// at another node's exclusive listener is a collision and
		// must fail instead of silently serving the override UUID
		// on that node's port.
		share, err := s.acquireShareLocked(ctx, key, override == nil || s.isSharedEndpoint(key))
		if err == nil {
			s.detachNodeLocked(nodeID)
			s.attachNodeLocked(nodeID, share)

			return config, nil
		}

		if errors.Is(err, errEndpointInUse) || nl.port != key.port || len(nl.share.nodes) > 1 {
			// The replacement port is held by another
			// listener, or the node shares its current
			// listener with other nodes that must keep
			// serving: leave the previous binding intact.
			return nil, fmt.Errorf("listening for node %d on port %d: %w", nodeID, key.port, err)
		}

		// Same port, different address or security variant on
		// an exclusive listener: bind-first cannot succeed
		// while the running listener holds the port. Tear it
		// down and retry the bind; if that fails too, roll back
		// by rebinding the original endpoint so the node never
		// ends up without a listener.
		oldKey := endpointKey{addr: nl.addr, port: nl.port, security: nl.security}
		s.detachNodeLocked(nodeID)

		share, retryErr := s.acquireShareLocked(ctx, key, override == nil || s.isSharedEndpoint(key))
		if retryErr == nil {
			s.attachNodeLocked(nodeID, share)

			return config, nil
		}

		rebindErr := fmt.Errorf("listening for node %d on port %d: %w", nodeID, key.port, retryErr)

		oldShare, rollbackErr := s.acquireShareLocked(ctx, oldKey, true)
		if rollbackErr != nil {
			return nil, errors.Join(rebindErr, fmt.Errorf("rolling back node %d to %s:%d: %w", nodeID, oldKey.addr, oldKey.port, rollbackErr))
		}

		s.attachNodeLocked(nodeID, oldShare)

		return nil, rebindErr
	}

	share, err := s.acquireShareLocked(ctx, key, override == nil || s.isSharedEndpoint(key))
	if err != nil {
		return nil, fmt.Errorf("listening for node %d on port %d: %w", nodeID, key.port, err)
	}

	s.attachNodeLocked(nodeID, share)

	return config, nil
}

// isSharedEndpoint reports whether key is the config-derived shared
// endpoint (listen_addr:listen_port when listen_port == max_listen_port),
// the one endpoint multiple nodes are intended to share.
func (s *Server) isSharedEndpoint(key endpointKey) bool {
	return key.addr == s.cfg.ListenAddr &&
		key.port == s.cfg.BaseListenPort &&
		s.cfg.BaseListenPort == s.cfg.MaxListenPort &&
		key.security == normalizeListenerSecurity(s.cfg.Security)
}

// controlHTTPHandler returns the installed control-plane handler when this
// share is the open config-derived endpoint and terminates TLS. Exclusive node
// listeners and plaintext endpoints never expose the control plane.
func (s *Server) controlHTTPHandler(share *listenerShare) http.Handler {
	if !share.open || share.security == "none" {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.httpHandler
}

// acquireShareLocked returns the listener serving key, binding a
// new one when none exists. When allowJoin is false an already-bound
// listener makes the acquisition fail, matching the exclusive-listener
// collision semantics for per-node overrides. Callers hold s.mu.
func (s *Server) acquireShareLocked(ctx context.Context, key endpointKey, allowJoin bool) (*listenerShare, error) {
	if share, ok := s.shares[key]; ok {
		if !allowJoin {
			return nil, fmt.Errorf("%w (%s:%d)", errEndpointInUse, key.addr, key.port)
		}

		return share, nil
	}

	ln, err := listenerConfig.Listen(ctx, "tcp", net.JoinHostPort(key.addr, strconv.Itoa(key.port)))
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(ctx)
	share := &listenerShare{
		addr:     key.addr,
		port:     key.port,
		security: key.security,
		ln:       ln,
		cancel:   cancel,
		done:     make(chan struct{}),
		nodes:    make(map[types.NodeID]struct{}),
		open:     s.isSharedEndpoint(key),
	}
	s.shares[key] = share

	go s.acceptLoop(ctx, share)

	return share, nil
}

// attachNodeLocked binds a node to an existing shared listener.
// Callers hold s.mu.
func (s *Server) attachNodeLocked(nodeID types.NodeID, share *listenerShare) {
	share.nodes[nodeID] = struct{}{}
	s.listeners[nodeID] = &nodeListener{
		nodeID:   nodeID,
		addr:     share.addr,
		port:     share.port,
		security: share.security,
		share:    share,
	}
}

// detachNodeLocked removes a node from its shared listener and
// closes the listener when the last node leaves. The open config-derived
// shared listener stays bound until Shutdown even with zero nodes, so
// probes keep seeing the decoy handshake and new nodes can still bootstrap.
// Callers hold s.mu.
func (s *Server) detachNodeLocked(nodeID types.NodeID) {
	nl, ok := s.listeners[nodeID]
	if !ok {
		return
	}

	delete(s.listeners, nodeID)
	delete(nl.share.nodes, nodeID)

	if len(nl.share.nodes) > 0 || nl.share.open {
		return
	}

	key := endpointKey{addr: nl.addr, port: nl.port, security: nl.security}
	if s.shares[key] == nl.share {
		delete(s.shares, key)
	}

	nl.share.cancel()
	_ = nl.share.ln.Close()
}

// Shutdown closes all shared endpoint listeners and waits for the accept
// loops to exit.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	shares := make([]*listenerShare, 0, len(s.shares))
	for _, share := range s.shares {
		shares = append(shares, share)
	}
	s.shares = make(map[endpointKey]*listenerShare)
	s.listeners = make(map[types.NodeID]*nodeListener)
	s.mu.Unlock()

	for _, share := range shares {
		share.cancel()
		_ = share.ln.Close()
	}

	done := make(chan struct{})
	go func() {
		for _, share := range shares {
			<-share.done
		}
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) acceptLoop(ctx context.Context, share *listenerShare) {
	defer close(share.done)

	for {
		conn, err := share.ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
				log.Error().Err(err).Str("addr", share.ln.Addr().String()).Msg("xray: accept error")
				continue
			}
		}

		go s.handleConn(ctx, share, conn)
	}
}

// nodeForUUID resolves the node owning clientUUID among the nodes
// registered on share. A UUID belonging to a node bound to another endpoint is
// rejected. Unknown UUIDs are rejected on ordinary per-node listeners; the
// open shared config-derived endpoint accepts them (returning node ID 0) so a
// not-yet-registered node can bootstrap registration over VLESS — the control
// plane still requires a pre-auth key or approval. Rejection closes the
// connection without a VLESS version ack.
func (s *Server) nodeForUUID(share *listenerShare, clientUUID string) (types.NodeID, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// A UUID belonging to a node bound elsewhere on this server must be
	// rejected here even on the open shared endpoint — otherwise a node
	// rebound to an override port could keep using the shared port.
	for nodeID := range s.listeners {
		expected := NodeUUID(nodeID, s.cfg.Secret)
		if subtle.ConstantTimeCompare([]byte(expected), []byte(clientUUID)) != 1 {
			continue
		}

		if _, onShare := share.nodes[nodeID]; onShare {
			return nodeID, true
		}

		return 0, false
	}

	// The shared endpoint accepts UUIDs of not-yet-registered nodes only when
	// strict_uuid is false so a brand-new node can complete registration over
	// the stealth stream. When strict_uuid is true, only registered node UUIDs
	// receive a VLESS ack.
	if share.open && (s.cfg == nil || !s.cfg.StrictUUID) {
		return 0, true
	}

	return 0, false
}

func (s *Server) handleConn(ctx context.Context, share *listenerShare, conn net.Conn) {
	defer conn.Close()

	// The listener carries one effective security variant, fixed when the
	// share was bound (server-wide security for the shared endpoint, the
	// override's variant for an overridden endpoint).
	security := share.security

	rc, _ := s.currentRealityConfig()
	switch {
	case rc != nil && security == "reality_xtls":
		rConn, err := reality.Server(ctx, conn, rc)
		if err != nil {
			// xtls/reality already forwards unauthenticated ClientHellos to
			// the decoy dest itself (MirrorConn). Do not dial the dest again
			// here: a second connection without replaying the ClientHello is
			// an observable fingerprint and gives the probe a broken response
			// instead of the genuine decoy handshake.
			realityHandshakeFailure.WithLabelValues("reality_server").Inc()
			// Unauthenticated probes land here on every public :443 scan (the
			// client is relayed to the decoy by xtls/reality). Keep them out of
			// default logs so probe traffic cannot flood operator logs.
			log.Debug().Err(err).Str("addr", share.ln.Addr().String()).Msg("xray: Reality handshake failed")
			return
		}
		realityHandshakeSuccess.Inc()
		conn = rConn
	case s.tlsConfig != nil && (security == "tls" || security == "xtls"):
		tlsConn := utls.Server(conn, s.tlsConfig)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			log.Error().Err(err).Str("addr", share.ln.Addr().String()).Msg("xray: TLS handshake failed")
			return
		}
		conn = tlsConn
	case security == "none":
		// Plain VLESS — no handshake.
	default:
		// The node's endpoint override requests a security
		// variant this server has no credentials for (e.g. a
		// per-node tls override on a reality_xtls server, or
		// a reality_xtls override on a tls server). Fail
		// closed: never silently fall back to plain VLESS or
		// another variant.
		log.Error().
			Str("addr", share.ln.Addr().String()).
			Str("security", security).
			Msg("xray: node endpoint security variant unavailable on this server — closing connection")

		return
	}

	timeout := s.cfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	deadline := time.Now().Add(timeout)
	if err := conn.SetDeadline(deadline); err != nil {
		return
	}

	// The open shared endpoint serves the control plane over the same TLS
	// front: after the Reality/TLS handshake, an HTTP request starts with an
	// ASCII method token, while a VLESS stream starts with the version byte
	// 0x00. Peek the first byte without consuming it and dispatch.
	if handler := s.controlHTTPHandler(share); handler != nil {
		br := bufio.NewReader(conn)
		first, err := br.Peek(1)
		if err != nil {
			log.Warn().Err(err).Str("remote_addr", s.logRemoteAddr(conn)).Msg("xray: reading connection preamble")
			return
		}

		if first[0] != vlessVersion {
			_ = conn.SetDeadline(time.Time{})
			s.serveHTTPConn(handler, conn, br)
			return
		}

		clientUUID, cmd, rest, err := parseVLESSRequestHeader(br)
		if err != nil {
			log.Warn().Err(err).Str("remote_addr", s.logRemoteAddr(conn)).Msg("xray: malformed VLESS header")
			return
		}

		_ = conn.SetDeadline(time.Time{})
		s.routeVLESS(ctx, share, conn, clientUUID, cmd, rest)
		return
	}

	clientUUID, cmd, rest, err := parseVLESSRequestHeader(conn)
	if err != nil {
		log.Warn().Err(err).Str("remote_addr", s.logRemoteAddr(conn)).Msg("xray: malformed VLESS header")
		return
	}

	// The header has been consumed; the payload stream may now run
	// indefinitely.
	_ = conn.SetDeadline(time.Time{})
	s.routeVLESS(ctx, share, conn, clientUUID, cmd, rest)
}

// serveHTTPConn serves the control-plane handler over one already-authenticated
// TLS/Reality connection. srv.Serve blocks until the connection is closed (the
// listener's second Accept waits for trackedConn.Close), so the caller's defer
// conn.Close() does not tear the stream down mid-response.
func (s *Server) serveHTTPConn(handler http.Handler, conn net.Conn, br *bufio.Reader) {
	tracker := &trackedConn{
		Conn: &bufferedConn{Conn: conn, r: br},
		done: make(chan struct{}),
	}

	ln := &singleConnListener{conn: tracker, done: tracker.done}

	//nolint:exhaustruct_v5 // only the HTTP control-plane timeouts relevant to this stream are set
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	if err := srv.Serve(ln); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Debug().Err(err).Msg("xray: control-plane HTTP server stopped")
	}
}

// singleConnListener returns one accepted connection, then blocks on the
// connection's done channel until it closes. That keeps http.Server.Serve
// running for the lifetime of the hijacked TLS stream.
type singleConnListener struct {
	conn   net.Conn
	done   <-chan struct{}
	mu     sync.Mutex
	served bool
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if !l.served {
		l.served = true
		conn := l.conn
		l.mu.Unlock()

		return conn, nil
	}
	l.mu.Unlock()

	<-l.done

	return nil, net.ErrClosed
}

func (l *singleConnListener) Close() error { return nil }

func (l *singleConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

// trackedConn closes done exactly once when the HTTP server closes the
// connection, unblocking singleConnListener.Accept.
type trackedConn struct {
	net.Conn
	once sync.Once
	done chan struct{}
}

func (c *trackedConn) Close() error {
	c.once.Do(func() { close(c.done) })

	return c.Conn.Close()
}

// routeVLESS validates the VLESS UUID against the share and hands the stream
// to the exit-node proxy handler (for vlessAddonTCP / vlessAddonDNS) or the
// control-plane Noise handler (for addon 0) after the version ack.
func (s *Server) routeVLESS(ctx context.Context, share *listenerShare, conn net.Conn, clientUUID string, cmd byte, rest *bufio.Reader) {
	nodeID, ok := s.nodeForUUID(share, clientUUID)
	if !ok {
		// Never log expected UUIDs — they are HMAC(secret,"uuid-namespace")[:16]→UUIDv5,
		// long-term credentials. Logging them leaks them. Log only a truncated
		// got_uuid for debugging.
		gotPrefix := clientUUID
		if len(gotPrefix) > 8 {
			gotPrefix = gotPrefix[:8]
		}
		log.Warn().
			Str("addr", share.ln.Addr().String()).
			Str("got_uuid_prefix", gotPrefix).
			Msg("xray: rejecting connection: unknown VLESS UUID")
		return
	}

	if cmd == vlessAddonTCP || cmd == vlessAddonDNS || cmd == vlessAddonVisionTCP || cmd == vlessAddonVisionDNS {
		// Exit-node tunneling requires an explicitly enabled exit node and a
		// REGISTERED node UUID (never an unknown bootstrap UUID on :443).
		if nodeID == 0 || s.cfg == nil || !s.cfg.ExitNode.Enabled {
			log.Debug().
				Uint64("node_id", uint64(nodeID)).
				Uint8("cmd", cmd).
				Msg("xray: rejecting exit-node tunnel stream")
			return
		}
		var stream net.Conn = &bufferedConn{Conn: conn, r: rest}
		if cmd == vlessAddonVisionTCP || cmd == vlessAddonVisionDNS {
			stream = NewVisionConn(stream, true)
			defer stream.Close()
		}
		if cmd == vlessAddonTCP || cmd == vlessAddonVisionTCP {
			s.handleExitTCP(ctx, stream)
		} else {
			s.handleExitDNS(ctx, stream)
		}
		return
	}

	// VLESS requires the server to confirm the session with a single
	// protocol-version byte before any payload is exchanged.
	if _, err := conn.Write([]byte{vlessVersion}); err != nil {
		log.Error().
			Err(err).
			Uint64("node_id", uint64(nodeID)).
			Msg("xray: writing VLESS version response")
		return
	}

	s.handler(&bufferedConn{Conn: conn, r: rest})
}
