// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package xray

import (
	"bytes"
	"compress/zlib"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"unicode"
)

const (
	// MagicInviteVersion is the current wire format version for Magic Strings.
	MagicInviteVersion = 1

	magicTagLenBytes   = 3 // 3 raw bytes == 4 base64url characters (no padding)
	magicTagLenChars   = 4
	magicMaxTokenLen   = 8192
	magicMaxDecodedLen = 16 * 1024
)

var (
	errMagicEmpty     = errors.New("invite code is empty — please paste the full Magic String you received")
	errMagicTooShort  = errors.New("invite code looks cut off — make sure you copied the whole string including the last 4 characters")
	errMagicTooLong   = errors.New("invite code is unexpectedly long — make sure you only pasted the single Magic String")
	errMagicBadFormat = errors.New("invite code has unexpected characters — double-check that nothing extra was copied")
	errMagicChecksum  = errors.New("invite code did not verify (looks mistyped or incomplete) — please re-copy the full string")
	errMagicCorrupt   = errors.New("invite code could not be read — ask the network owner for a fresh Magic String")
)

// MagicInvite holds everything a non-technical user needs to join a
// StealthScale network with a single copy/paste string.
//
// Field order is fixed and omitempty is deterministic so encoding the same
// invite always produces the exact same Magic String.
//
// Security note: the deterministic last-4 encoding is anti-fingerprinting
// obfuscation and typo/truncation detection so the string does not look like
// plain "ip:port:password" in chat apps or logs. It is NOT encryption: anyone
// holding the complete Magic String can decode it and join with the embedded
// credentials, so treat it like a private password or invite link.
type MagicInvite struct {
	Version     int    `json:"v"`
	Label       string `json:"m,omitempty"` // Friendly network name (e.g. "Family Network")
	Coordinator string `json:"c,omitempty"` // Coordinator URL (e.g. https://ctl.example.com)
	AuthKey     string `json:"a,omitempty"` // Optional pre-auth key for one-step join
	UUID        string `json:"u"`           // VLESS node UUID
	Address     string `json:"h"`           // Server host / IP
	Port        int    `json:"p"`           // Server port
	Security    string `json:"s,omitempty"` // e.g. reality_xtls
	Dest        string `json:"d,omitempty"` // Reality decoy destination (e.g. www.cloudflare.com:443)
	ServerName  string `json:"n,omitempty"` // Optional explicit SNI matching Dest
	FP          string `json:"f,omitempty"` // uTLS fingerprint (e.g. chrome)
	PublicKey   string `json:"k,omitempty"` // Reality public key (hex)
	ShortID     string `json:"i,omitempty"` // Reality short id (hex)
	SpiderX     string `json:"x,omitempty"` // Optional Reality spiderX path
	Flow        string `json:"w,omitempty"` // Optional flow (e.g. xtls-rprx-vision)
}

// magicKeystream generates a deterministic byte stream derived solely from the
// 3-byte tag (which itself encodes the hash of the compressed main body and is
// rendered as the last 4 characters of the Magic String).
func magicKeystream(tag [magicTagLenBytes]byte, length int) []byte {
	out := make([]byte, 0, length)
	var counter uint32
	for len(out) < length {
		h := sha256.New()
		h.Write([]byte("stscale-magic-stream-v1:"))
		h.Write(tag[:])
		var ctr [4]byte
		binary.BigEndian.PutUint32(ctr[:], counter)
		h.Write(ctr[:])
		sum := h.Sum(nil)
		need := length - len(out)
		if need > len(sum) {
			need = len(sum)
		}
		out = append(out, sum[:need]...)
		counter++
	}
	return out
}

func magicTag(compressed []byte) [magicTagLenBytes]byte {
	h := sha256.New()
	h.Write([]byte("stscale-magic-v1:"))
	h.Write(compressed)
	sum := h.Sum(nil)
	var tag [magicTagLenBytes]byte
	copy(tag[:], sum[:magicTagLenBytes])
	return tag
}

// EncodeMagicInvite deterministically encodes inv into a disguised, URL-safe
// Magic String whose last 4 characters encode and verify the main body.
func EncodeMagicInvite(inv *MagicInvite) (string, error) {
	if inv == nil {
		return "", errors.New("nil invite")
	}
	norm := *inv
	if norm.Version == 0 {
		norm.Version = MagicInviteVersion
	}
	if norm.Security == "" || norm.Security == "reality" {
		norm.Security = "reality_xtls"
	}
	if norm.FP == "" && norm.Security == "reality_xtls" {
		norm.FP = "chrome"
	}
	if norm.Flow == "" && norm.Security == "reality_xtls" {
		norm.Flow = "xtls-rprx-vision"
	}
	if norm.SpiderX == "/" {
		norm.SpiderX = ""
	}
	if err := norm.Validate(); err != nil {
		return "", err
	}

	rawJSON, err := json.Marshal(&norm)
	if err != nil {
		return "", fmt.Errorf("marshaling invite: %w", err)
	}

	var buf bytes.Buffer
	zw, err := zlib.NewWriterLevel(&buf, zlib.BestCompression)
	if err != nil {
		return "", fmt.Errorf("creating compressor: %w", err)
	}
	if _, err := zw.Write(rawJSON); err != nil {
		_ = zw.Close()
		return "", fmt.Errorf("compressing invite: %w", err)
	}
	if err := zw.Close(); err != nil {
		return "", fmt.Errorf("finalizing invite compression: %w", err)
	}
	compressed := buf.Bytes()

	tag := magicTag(compressed)
	ks := magicKeystream(tag, len(compressed))
	masked := make([]byte, len(compressed))
	for i := range compressed {
		masked[i] = compressed[i] ^ ks[i]
	}

	body := base64.RawURLEncoding.EncodeToString(masked)
	tag4 := base64.RawURLEncoding.EncodeToString(tag[:])
	return body + tag4, nil
}

// DecodeMagicInvite parses a Magic String, reverses its deterministic last-4
// body mask, verifies the trailing 4-character checksum in constant time, and
// returns the decoded invite.
func DecodeMagicInvite(token string) (*MagicInvite, error) {
	cleaned := cleanMagicInput(token)
	if cleaned == "" {
		return nil, errMagicEmpty
	}
	if len(cleaned) > magicMaxTokenLen {
		return nil, errMagicTooLong
	}
	if len(cleaned) < magicTagLenChars+4 {
		return nil, errMagicTooShort
	}

	bodyStr := cleaned[:len(cleaned)-magicTagLenChars]
	tagStr := cleaned[len(cleaned)-magicTagLenChars:]

	tagBytes, err := base64.RawURLEncoding.DecodeString(tagStr)
	if err != nil || len(tagBytes) != magicTagLenBytes {
		return nil, errMagicBadFormat
	}
	masked, err := base64.RawURLEncoding.DecodeString(bodyStr)
	if err != nil || len(masked) == 0 {
		return nil, errMagicBadFormat
	}

	var tag [magicTagLenBytes]byte
	copy(tag[:], tagBytes)
	ks := magicKeystream(tag, len(masked))
	compressed := make([]byte, len(masked))
	for i := range masked {
		compressed[i] = masked[i] ^ ks[i]
	}

	expected := magicTag(compressed)
	if !hmac.Equal(expected[:], tag[:]) {
		return nil, errMagicChecksum
	}

	zr, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, errMagicCorrupt
	}
	defer zr.Close()

	limited := io.LimitReader(zr, magicMaxDecodedLen+1)
	rawJSON, err := io.ReadAll(limited)
	if err != nil || len(rawJSON) > magicMaxDecodedLen {
		return nil, errMagicCorrupt
	}

	var inv MagicInvite
	if err := json.Unmarshal(rawJSON, &inv); err != nil {
		return nil, errMagicCorrupt
	}
	if inv.Version == 0 {
		inv.Version = MagicInviteVersion
	}
	if inv.Security == "" || inv.Security == "reality" {
		inv.Security = "reality_xtls"
	}
	if inv.FP == "" && inv.Security == "reality_xtls" {
		inv.FP = "chrome"
	}
	if inv.SpiderX == "" && inv.Security == "reality_xtls" {
		inv.SpiderX = "/"
	}
	if err := inv.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", errMagicCorrupt, err)
	}
	return &inv, nil
}

// cleanMagicInput strips surrounding quotes and all Unicode whitespace so
// invites pasted from wrapped messages or emails still decode cleanly.
func cleanMagicInput(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"'`+"`")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Validate checks that the invite carries the minimum valid transport fields.
func (m *MagicInvite) Validate() error {
	if m == nil {
		return errors.New("nil invite")
	}
	if m.Version != MagicInviteVersion {
		return fmt.Errorf("unsupported invite version %d", m.Version)
	}
	if strings.TrimSpace(m.Address) == "" {
		return errors.New("missing server address")
	}
	if m.Port <= 0 || m.Port > 65535 {
		return fmt.Errorf("invalid server port %d", m.Port)
	}
	if strings.TrimSpace(m.UUID) == "" {
		return errors.New("missing device ID")
	}
	return nil
}

// MagicInviteFromVLESS constructs a MagicInvite from a VLESSConfig plus
// optional coordinator URL, pre-auth key, and human-friendly network label.
func MagicInviteFromVLESS(cfg *VLESSConfig, coordinator, authKey, label string) *MagicInvite {
	if cfg == nil {
		return nil
	}
	sec := cfg.Security
	if sec == "" || sec == "reality" {
		sec = "reality_xtls"
	}
	fp := cfg.FP
	if fp == "" && sec == "reality_xtls" {
		fp = "chrome"
	}
	flow := cfg.Flow
	if flow == "" && sec == "reality_xtls" {
		flow = "xtls-rprx-vision"
	}
	return &MagicInvite{
		Version:     MagicInviteVersion,
		Label:       strings.TrimSpace(label),
		Coordinator: strings.TrimSpace(coordinator),
		AuthKey:     strings.TrimSpace(authKey),
		UUID:        strings.TrimSpace(cfg.ID),
		Address:     strings.TrimSpace(cfg.Address),
		Port:        cfg.Port,
		Security:    sec,
		Dest:        strings.TrimSpace(cfg.Dest),
		ServerName:  strings.TrimSpace(cfg.ServerName),
		FP:          fp,
		PublicKey:   strings.TrimSpace(cfg.PublicKey),
		ShortID:     strings.TrimSpace(cfg.ShortID),
		SpiderX:     strings.TrimSpace(cfg.SpiderX),
		Flow:        flow,
	}
}

// ToVLESSConfig converts a MagicInvite back into a VLESSConfig ready for dialing.
func (m *MagicInvite) ToVLESSConfig() *VLESSConfig {
	if m == nil {
		return nil
	}
	sec := m.Security
	if sec == "" || sec == "reality" {
		sec = "reality_xtls"
	}
	fp := m.FP
	if fp == "" && sec == "reality_xtls" {
		fp = "chrome"
	}
	spx := m.SpiderX
	if spx == "" && sec == "reality_xtls" {
		spx = "/"
	}
	return &VLESSConfig{
		ID:         m.UUID,
		Network:    "tcp",
		Address:    m.Address,
		Port:       m.Port,
		Security:   sec,
		Dest:       m.Dest,
		ServerName: m.ServerName,
		FP:         fp,
		PublicKey:  m.PublicKey,
		ShortID:    m.ShortID,
		SpiderX:    spx,
		Flow:       m.Flow,
	}
}

// ParseJoinInput accepts either a disguised Magic String (preferred) or a raw
// legacy vless:// URI so users always have a smooth paste experience.
func ParseJoinInput(raw string) (*MagicInvite, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errMagicEmpty
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "vless://") {
		cfg, err := ParseVLESSURI(trimmed)
		if err != nil {
			return nil, fmt.Errorf("could not read vless:// link: %w", err)
		}
		return MagicInviteFromVLESS(cfg, "", "", ""), nil
	}
	return DecodeMagicInvite(trimmed)
}

// DecoyDisplayName returns a friendly non-technical name for a Reality decoy
// destination (e.g. "www.cloudflare.com:443" -> "Cloudflare").
func DecoyDisplayName(dest string) string {
	d := strings.TrimSpace(dest)
	if host, _, err := net.SplitHostPort(d); err == nil && host != "" {
		d = host
	}
	d = strings.ToLower(strings.TrimPrefix(d, "www."))
	switch {
	case strings.Contains(d, "cloudflare"):
		return "Cloudflare"
	case strings.Contains(d, "microsoft"):
		return "Microsoft"
	case strings.Contains(d, "apple"):
		return "Apple"
	case strings.Contains(d, "amazon"):
		return "Amazon"
	case d == "":
		return "Default"
	default:
		return d
	}
}

// MagicTag returns the trailing 4-character verification/decoy suffix of a
// valid Magic String (useful for UI display without exposing the full secret).
func MagicTag(token string) string {
	c := cleanMagicInput(token)
	if len(c) < magicTagLenChars {
		return ""
	}
	return c[len(c)-magicTagLenChars:]
}

// MaskedAddress renders a subtle non-leaky preview of an address for TUI/UI
// confirmation cards (e.g. "ctl.example.com" -> "c***.example.com",
// "203.0.113.42" -> "203.***.***.42").
func MaskedAddress(addr string) string {
	a := strings.TrimSpace(addr)
	if a == "" {
		return "hidden"
	}
	if ip := net.ParseIP(a); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return fmt.Sprintf("%d.***.***.%d", v4[0], v4[3])
		}
		return "IPv6 (masked)"
	}
	parts := strings.Split(a, ".")
	if len(parts) >= 2 && len(parts[0]) > 1 {
		parts[0] = parts[0][:1] + "***"
		return strings.Join(parts, ".")
	}
	if len(a) > 3 {
		return a[:1] + "***" + a[len(a)-1:]
	}
	return "***"
}
