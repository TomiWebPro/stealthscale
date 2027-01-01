// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package webui

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/tomiwebpro/stealthscale/hscontrol/derp"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
	"github.com/tomiwebpro/stealthscale/hscontrol/xray"
)

// DecoyController allows the WebUI to swap and probe the live Reality decoy
// without restarting listeners or dropping active sessions.
type DecoyController interface {
	SetRealityDecoy(ctx context.Context, dest string, serverNames []string) error
	ProbeRealityDecoy(ctx context.Context) error
}

// DecoyPreset describes a curated decoy destination with plain-English copy
// and honest consequence warnings for non-technical operators.
type DecoyPreset struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Dest        string   `json:"dest"`
	ServerNames []string `json:"serverNames"`
	Risk        string   `json:"risk"` // "recommended", "moderate", "caution"
	Badge       string   `json:"badge"`
	Summary     string   `json:"summary"`
	Warnings    []string `json:"warnings"`
}

func builtInDecoyPresets() []DecoyPreset {
	return []DecoyPreset{
		{
			ID:          "cloudflare",
			Name:        "Cloudflare",
			Dest:        "www.cloudflare.com:443",
			ServerNames: []string{"www.cloudflare.com", "cloudflare.com"},
			Risk:        "recommended",
			Badge:       "Recommended",
			Summary:     "Global CDN used by millions of websites. Its TLS certificate fits cleanly inside Reality's pre-read limit and works reliably in most regions.",
			Warnings: []string{
				"Switching away from another decoy immediately invalidates existing Magic Strings and vless:// links.",
			},
		},
		{
			ID:          "microsoft",
			Name:        "Microsoft",
			Dest:        "www.microsoft.com:443",
			ServerNames: []string{"www.microsoft.com", "microsoft.com"},
			Risk:        "caution",
			Badge:       "Caution: large cert",
			Summary:     "Popular corporate disguise that looks like normal Windows / Microsoft 365 web traffic on enterprise networks.",
			Warnings: []string{
				"Microsoft's TLS certificate chain (~8273 bytes) can exceed Reality's 8192-byte pre-read limit (Xray-core#6402), which may cause failed or flaky handshakes on some networks.",
				"Make sure your server can reach www.microsoft.com:443 cleanly before switching, and send fresh Magic Strings to every user afterward.",
				"If your hosting provider or region blocks Microsoft endpoints, the stealth gate will close and hide DERP relays until you switch back.",
			},
		},
		{
			ID:          "apple",
			Name:        "Apple",
			Dest:        "www.apple.com:443",
			ServerNames: []string{"www.apple.com", "apple.com"},
			Risk:        "moderate",
			Badge:       "Moderate",
			Summary:     "High-trust consumer web traffic common on phones and laptops worldwide.",
			Warnings: []string{
				"Verify Apple responds quickly with TLS 1.3 from your server's region — slow or geo-routed decoys add handshake delay.",
				"All existing Magic Strings must be re-shared after changing the decoy.",
			},
		},
		{
			ID:          "amazon",
			Name:        "Amazon",
			Dest:        "www.amazon.com:443",
			ServerNames: []string{"www.amazon.com", "amazon.com"},
			Risk:        "moderate",
			Badge:       "Moderate",
			Summary:     "Widely accessed retail and cloud domain that blends into everyday consumer browsing.",
			Warnings: []string{
				"Amazon edge servers vary by country and may throttle or challenge automated probes differently across networks.",
				"All existing Magic Strings must be re-shared after changing the decoy.",
			},
		},
	}
}

// RegisterWithDecoy mounts the WebUI handler with live Reality decoy control
// and onboarding Magic String helpers.
func RegisterWithDecoy(r chi.Router, cfg *types.Config, st State, dc DecoyController, onChange ...ChangeFunc) {
	h := HandlerWithOptions(cfg, st, dc, onChange...)
	r.Handle("/web", h)
	r.Handle("/web/*", h)
	r.Handle("/admin", h)
	r.Handle("/admin/*", h)
}

func isWildcardListenAddr(addr string) bool {
	a := strings.TrimSpace(addr)
	return a == "" || a == "0.0.0.0" || a == "::" || a == "[::]"
}

func suggestedPublicAddress(cfg *types.Config) string {
	if cfg == nil {
		return ""
	}
	if !isWildcardListenAddr(cfg.XRay.ListenAddr) {
		return cfg.XRay.ListenAddr
	}
	if cfg.ServerURL != "" {
		host := strings.TrimPrefix(cfg.ServerURL, "https://")
		host = strings.TrimPrefix(host, "http://")
		if idx := strings.Index(host, "/"); idx != -1 {
			host = host[:idx]
		}
		if h, _, err := net.SplitHostPort(host); err == nil && h != "" {
			return h
		}
		return host
	}
	return ""
}

func handleDecoy(w http.ResponseWriter, r *http.Request, cfg *types.Config, dc DecoyController) {
	switch r.Method {
	case http.MethodGet:
		dest := ""
		var serverNames []string
		sec := ""
		enabled := false
		if cfg != nil {
			enabled = cfg.XRay.Enabled
			sec = cfg.XRay.Security
			dest = cfg.XRay.Reality.Dest
			serverNames = append([]string(nil), cfg.XRay.Reality.ServerNames...)
		}
		if dest == "" {
			dest = "www.cloudflare.com:443"
		}
		if len(serverNames) == 0 {
			serverNames = types.DefaultServerNamesForDest(dest)
		}
		presets := builtInDecoyPresets()
		activePreset := "custom"
		var activeWarnings []string
		for _, p := range presets {
			if strings.EqualFold(p.Dest, dest) {
				activePreset = p.ID
				activeWarnings = p.Warnings
				break
			}
		}
		writeJSON(w, map[string]any{
			"enabled":          enabled,
			"security":         sec,
			"dest":             dest,
			"friendlyName":     xray.DecoyDisplayName(dest),
			"serverNames":      serverNames,
			"activePreset":     activePreset,
			"activeWarnings":   activeWarnings,
			"presets":          presets,
			"canSwapLive":      dc != nil && enabled && (sec == "" || sec == "reality" || sec == "reality_xtls"),
			"stealthSatisfied": cfg != nil && derp.IsStealthSatisfied(&cfg.XRay),
			"publicAddress":    suggestedPublicAddress(cfg),
			"listenIsWildcard": cfg != nil && isWildcardListenAddr(cfg.XRay.ListenAddr),
		})
	case http.MethodPost:
		var req struct {
			Dest        string   `json:"dest"`
			ServerNames []string `json:"serverNames"`
			Acknowledge bool     `json:"acknowledgeWarnings"`
		}
		if !decodeJSONBody(w, r, &req) {
			return
		}
		dest := strings.TrimSpace(req.Dest)
		if dest == "" {
			http.Error(w, "decoy destination is required (for example www.cloudflare.com:443)", http.StatusBadRequest)
			return
		}
		if !strings.Contains(dest, ":") {
			dest += ":443"
		}
		host, portStr, err := net.SplitHostPort(dest)
		if err != nil || strings.TrimSpace(host) == "" {
			http.Error(w, "invalid decoy destination — use host:port (for example www.cloudflare.com:443)", http.StatusBadRequest)
			return
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port <= 0 || port > 65535 {
			http.Error(w, "invalid decoy port — must be between 1 and 65535", http.StatusBadRequest)
			return
		}
		names := make([]string, 0, len(req.ServerNames))
		for _, sn := range req.ServerNames {
			sn = strings.TrimSpace(sn)
			if sn == "" {
				continue
			}
			if !types.ServerNameMatchesDest(dest, sn) {
				http.Error(w, "server name "+sn+" does not match "+dest+" — mismatched SNIs expose your server to active probing", http.StatusBadRequest)
				return
			}
			names = append(names, sn)
		}
		if len(names) == 0 {
			names = types.DefaultServerNamesForDest(dest)
		}

		warnings := []string{
			"Existing Magic Strings and vless:// links now point to the old decoy — share a fresh Magic String with every device.",
		}
		if strings.Contains(strings.ToLower(dest), "microsoft") {
			warnings = append(warnings,
				"Microsoft's certificate chain (~8273 bytes) can exceed Reality's 8192-byte pre-read limit (Xray-core#6402). Test a join right away and switch back to Cloudflare if handshakes fail.",
			)
		}
		if !req.Acknowledge {
			http.Error(w, "please confirm you understand the decoy swap warnings before applying", http.StatusBadRequest)
			return
		}

		live := false
		if dc != nil {
			probeCtx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
			defer cancel()
			if err := dc.SetRealityDecoy(probeCtx, dest, names); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			live = true
		} else if cfg != nil {
			cfg.XRay.Reality.Dest = dest
			cfg.XRay.Reality.ServerNames = names
		}

		writeJSON(w, map[string]any{
			"status":              "decoy updated",
			"live":                live,
			"dest":                dest,
			"friendlyName":        xray.DecoyDisplayName(dest),
			"serverNames":         names,
			"clientsMustReinvite": true,
			"warnings":            warnings,
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleDecoyProbe(w http.ResponseWriter, r *http.Request, dc DecoyController) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if dc == nil {
		writeJSON(w, map[string]any{
			"ok":      false,
			"message": "Live decoy probing is unavailable in this mode.",
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	if err := dc.ProbeRealityDecoy(ctx); err != nil {
		writeJSON(w, map[string]any{
			"ok":      false,
			"message": "Could not reach the current decoy site: " + err.Error(),
		})
		return
	}
	writeJSON(w, map[string]any{
		"ok":      true,
		"message": "Decoy site responded cleanly with a real TLS handshake.",
	})
}

func handleMagicGenerate(w http.ResponseWriter, r *http.Request, cfg *types.Config, st State) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		NodeID        string `json:"nodeID"`
		Address       string `json:"address"`
		Coordinator   string `json:"coordinator"`
		Label         string `json:"label"`
		AuthKey       string `json:"authKey"`
		CreateAuthKey bool   `json:"createAuthKey"`
		UserID        *uint  `json:"userID"`
		Reusable      bool   `json:"reusable"`
		Ephemeral     bool   `json:"ephemeral"`
		Expiry        string `json:"expiry"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}

	nodeIDInt, err := strconv.ParseUint(strings.TrimSpace(req.NodeID), 10, 64)
	if err != nil || nodeIDInt == 0 {
		http.Error(w, "please select a machine first", http.StatusBadRequest)
		return
	}
	nodeID := types.NodeID(nodeIDInt)
	if st.ListNodes(nodeID).Len() == 0 {
		http.Error(w, "machine not found", http.StatusNotFound)
		return
	}

	sec := cfg.XRay.Security
	if sec == "" || sec == "reality" {
		sec = "reality_xtls"
	}
	vlessCfg := &xray.VLESSConfig{
		ID:        xray.NodeUUID(nodeID, cfg.XRay.Secret),
		Network:   "tcp",
		Address:   cfg.XRay.ListenAddr,
		Port:      xray.NodePort(nodeID, cfg.XRay.Secret, cfg.XRay.BaseListenPort, cfg.XRay.MaxListenPort),
		Security:  sec,
		Timeout:   cfg.XRay.Timeout,
		Dest:      cfg.XRay.Reality.Dest,
		FP:        cfg.XRay.UTLSFingerprint,
		PublicKey: cfg.XRay.Reality.PublicKey,
		ShortID:   cfg.XRay.Reality.ShortID,
		SpiderX:   cfg.XRay.Reality.SpiderX,
	}
	if vr, ok := any(st).(interface {
		NodeVLESS(nodeID types.NodeID) *xray.VLESSConfig
	}); ok {
		if ov := vr.NodeVLESS(nodeID); ov != nil {
			vlessCfg.Address = ov.Address
			vlessCfg.Port = ov.Port
			vlessCfg.Security = ov.Security
		}
	}

	warnings := []string{}
	addr := strings.TrimSpace(req.Address)
	if addr != "" {
		vlessCfg.Address = addr
	} else if isWildcardListenAddr(vlessCfg.Address) {
		suggested := suggestedPublicAddress(cfg)
		if suggested != "" {
			vlessCfg.Address = suggested
		} else {
			warnings = append(warnings, "Server address is set to a wildcard (0.0.0.0) — enter your public IP or domain name so remote devices can reach you.")
		}
	}

	coordinator := strings.TrimSpace(req.Coordinator)
	if coordinator == "" {
		coordinator = cfg.ServerURL
	}

	authKey := strings.TrimSpace(req.AuthKey)
	if req.CreateAuthKey && authKey == "" {
		if ws, ok := any(st).(interface {
			CreatePreAuthKey(*types.UserID, bool, bool, *time.Time, []string) (*types.PreAuthKeyNew, error)
		}); ok {
			var uid *types.UserID
			if req.UserID != nil && *req.UserID > 0 {
				id := types.UserID(*req.UserID)
				uid = &id
			} else if n := st.ListNodes(nodeID); n.Len() > 0 {
				if nu := n.At(0).UserID(); nu.Valid() {
					id := types.UserID(nu.Get())
					uid = &id
				}
			}
			var exp *time.Time
			if strings.TrimSpace(req.Expiry) != "" {
				if tm, perr := time.Parse(time.RFC3339, strings.TrimSpace(req.Expiry)); perr == nil {
					exp = &tm
				}
			} else {
				tm := time.Now().Add(24 * time.Hour)
				exp = &tm
			}
			pak, cerr := ws.CreatePreAuthKey(uid, req.Reusable, req.Ephemeral, exp, nil)
			if cerr != nil {
				http.Error(w, "could not create pre-auth key: "+cerr.Error(), http.StatusInternalServerError)
				return
			}
			if pak != nil {
				authKey = pak.Key
			}
		} else {
			warnings = append(warnings, "Automatic pre-auth key creation is unavailable in this mode; the invite will use interactive approval.")
		}
	}

	inv := xray.MagicInviteFromVLESS(vlessCfg, coordinator, authKey, req.Label)
	magic, err := xray.EncodeMagicInvite(inv)
	if err != nil {
		http.Error(w, "could not generate Magic String: "+err.Error(), http.StatusBadRequest)
		return
	}

	if strings.Contains(strings.ToLower(vlessCfg.Dest), "microsoft") {
		warnings = append(warnings, "This server is currently disguised as Microsoft — if a friend's device fails to connect, consider switching back to Cloudflare in Decoy strategy.")
	}
	if authKey == "" {
		warnings = append(warnings, "No pre-auth key is embedded — the joining device will show an approval link after pasting this string.")
	}

	writeJSON(w, map[string]any{
		"magic":       magic,
		"tag":         xray.MagicTag(magic),
		"vlessURI":    vlessCfg.URI(),
		"joinCommand": "stscale join",
		"preview": map[string]any{
			"label":          inv.Label,
			"decoyName":      xray.DecoyDisplayName(inv.Dest),
			"decoyDest":      inv.Dest,
			"maskedAddress":  xray.MaskedAddress(inv.Address),
			"port":           inv.Port,
			"hasAuthKey":     inv.AuthKey != "",
			"hasCoordinator": inv.Coordinator != "",
			"security":       inv.Security,
		},
		"warnings": warnings,
	})
}

func handleMagicDecode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Magic string `json:"magic"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	inv, err := xray.ParseJoinInput(req.Magic)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	format := "magic"
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(req.Magic)), "vless://") {
		format = "vless_uri"
	}
	writeJSON(w, map[string]any{
		"valid":          true,
		"format":         format,
		"tag":            xray.MagicTag(req.Magic),
		"label":          inv.Label,
		"decoyName":      xray.DecoyDisplayName(inv.Dest),
		"decoyDest":      inv.Dest,
		"maskedAddress":  xray.MaskedAddress(inv.Address),
		"port":           inv.Port,
		"security":       inv.Security,
		"hasAuthKey":     inv.AuthKey != "",
		"hasCoordinator": inv.Coordinator != "",
		"flow":           inv.Flow,
	})
}
