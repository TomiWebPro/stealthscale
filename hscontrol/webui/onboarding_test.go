// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
	"github.com/tomiwebpro/stealthscale/hscontrol/xray"
)

type stubDecoyController struct {
	lastDest  string
	lastNames []string
	probeErr  error
	swapErr   error
}

func (s *stubDecoyController) SetRealityDecoy(_ context.Context, dest string, serverNames []string) error {
	if s.swapErr != nil {
		return s.swapErr
	}
	s.lastDest = dest
	s.lastNames = append([]string(nil), serverNames...)
	return nil
}

func (s *stubDecoyController) ProbeRealityDecoy(_ context.Context) error {
	return s.probeErr
}

func TestOnboardingMagicAndDecoyEndpoints(t *testing.T) {
	cfg := &types.Config{
		ServerURL: "https://ctl.example.com",
		XRay: types.XRayConfig{
			Enabled:        true,
			ListenAddr:     "0.0.0.0",
			BaseListenPort: 443,
			MaxListenPort:  443,
			Security:       "reality_xtls",
			Secret:         "test-secret-value",
			Reality: types.RealityConfig{
				Dest:        "www.cloudflare.com:443",
				ServerNames: []string{"www.cloudflare.com", "cloudflare.com"},
				PublicKey:   strings.Repeat("a", 64),
				ShortID:     "0123456789abcdef",
			},
			Stealth: types.StealthConfig{
				Enforce:        true,
				EnforceControl: false, // unit test focuses on handler contracts
			},
		},
	}

	st := &mockState{
		nodes: []types.NodeView{(&types.Node{ID: 1, Hostname: "laptop"}).View()},
	}
	dc := &stubDecoyController{}
	h := HandlerWithOptions(cfg, st, dc)

	// 1. GET /web/api/decoy returns Cloudflare active + Microsoft caution preset.
	req := httptest.NewRequest(http.MethodGet, "/web/api/decoy", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	var decoyResp struct {
		ActivePreset string        `json:"activePreset"`
		FriendlyName string        `json:"friendlyName"`
		Presets      []DecoyPreset `json:"presets"`
		CanSwapLive  bool          `json:"canSwapLive"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &decoyResp))
	assert.Equal(t, "cloudflare", decoyResp.ActivePreset)
	assert.Equal(t, "Cloudflare", decoyResp.FriendlyName)
	assert.True(t, decoyResp.CanSwapLive)
	var foundMS bool
	for _, p := range decoyResp.Presets {
		if p.ID == "microsoft" {
			foundMS = true
			assert.Equal(t, "caution", p.Risk)
			assert.NotEmpty(t, p.Warnings)
		}
	}
	assert.True(t, foundMS, "Microsoft preset must be offered with caution warnings")

	// 2. POST /web/api/decoy rejects missing warning acknowledgement.
	req = httptest.NewRequest(http.MethodPost, "/web/api/decoy", strings.NewReader(`{"dest":"www.microsoft.com:443"}`))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)

	// 3. POST /web/api/decoy rejects mismatched SNI.
	req = httptest.NewRequest(http.MethodPost, "/web/api/decoy", strings.NewReader(`{"dest":"www.cloudflare.com:443","serverNames":["www.microsoft.com"],"acknowledgeWarnings":true}`))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)

	// 4. POST /web/api/decoy swaps live to Microsoft once acknowledged and warns.
	req = httptest.NewRequest(http.MethodPost, "/web/api/decoy", strings.NewReader(`{"dest":"www.microsoft.com:443","acknowledgeWarnings":true}`))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "www.microsoft.com:443", dc.lastDest)
	assert.Contains(t, w.Body.String(), "8192")
	assert.Contains(t, w.Body.String(), `"clientsMustReinvite":true`)

	// 5. POST /web/api/decoy/probe succeeds.
	req = httptest.NewRequest(http.MethodPost, "/web/api/decoy/probe", strings.NewReader(`{}`))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"ok":true`)

	// 6. POST /web/api/magic generates a disguised Magic String with deterministic last-4 tag.
	req = httptest.NewRequest(http.MethodPost, "/web/api/magic", strings.NewReader(`{"nodeID":"1","address":"203.0.113.42","label":"Family","authKey":"secret-join-key"}`))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	var magicResp struct {
		Magic   string         `json:"magic"`
		Tag     string         `json:"tag"`
		Preview map[string]any `json:"preview"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &magicResp))
	assert.Len(t, magicResp.Tag, 4)
	assert.True(t, strings.HasSuffix(magicResp.Magic, magicResp.Tag))
	assert.NotContains(t, magicResp.Magic, "203.0.113.42")
	assert.NotContains(t, magicResp.Magic, "secret-join-key")
	assert.Equal(t, "203.***.***.42", magicResp.Preview["maskedAddress"])

	inv, err := xray.DecodeMagicInvite(magicResp.Magic)
	require.NoError(t, err)
	assert.Equal(t, "Family", inv.Label)
	assert.Equal(t, "203.0.113.42", inv.Address)
	assert.Equal(t, "secret-join-key", inv.AuthKey)

	// 7. POST /web/api/magic/decode verifies valid token and rejects corrupted token.
	req = httptest.NewRequest(http.MethodPost, "/web/api/magic/decode", strings.NewReader(`{"magic":"`+magicResp.Magic+`"}`))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"valid":true`)

	bad := magicResp.Magic[:len(magicResp.Magic)-1] + "!"
	req = httptest.NewRequest(http.MethodPost, "/web/api/magic/decode", strings.NewReader(`{"magic":"`+bad+`"}`))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}
