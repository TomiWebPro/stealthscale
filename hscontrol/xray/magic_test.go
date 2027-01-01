// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package xray

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMagicInviteRoundTripAndDeterminism(t *testing.T) {
	inv := &MagicInvite{
		Version:     MagicInviteVersion,
		Label:       "Home Team",
		Coordinator: "https://ctl.example.com",
		AuthKey:     "preauth-secret-token-12345",
		UUID:        "123e4567-e89b-12d3-a456-426614174000",
		Address:     "203.0.113.42",
		Port:        443,
		Security:    "reality_xtls",
		Dest:        "www.cloudflare.com:443",
		FP:          "chrome",
		PublicKey:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ShortID:     "0123456789abcdef",
		Flow:        "xtls-rprx-vision",
	}

	tok1, err := EncodeMagicInvite(inv)
	require.NoError(t, err)
	tok2, err := EncodeMagicInvite(inv)
	require.NoError(t, err)

	// Deterministic encoding.
	assert.Equal(t, tok1, tok2)
	assert.Greater(t, len(tok1), 16)

	// Disguised: must not leak readable ip, port, password, or URI schemes.
	assert.NotContains(t, tok1, "203.0.113.42")
	assert.NotContains(t, tok1, "preauth-secret-token-12345")
	assert.NotContains(t, tok1, "vless://")
	assert.NotContains(t, tok1, "https://")
	assert.NotContains(t, tok1, ":")

	// Whitespace/newlines from chat apps are tolerated.
	wrapped := "  \"" + tok1[:20] + "\n" + tok1[20:] + "\"  "
	decoded, err := DecodeMagicInvite(wrapped)
	require.NoError(t, err)
	assert.Equal(t, inv.Label, decoded.Label)
	assert.Equal(t, inv.Coordinator, decoded.Coordinator)
	assert.Equal(t, inv.AuthKey, decoded.AuthKey)
	assert.Equal(t, inv.UUID, decoded.UUID)
	assert.Equal(t, inv.Address, decoded.Address)
	assert.Equal(t, inv.Port, decoded.Port)
	assert.Equal(t, inv.Dest, decoded.Dest)
	assert.Equal(t, inv.PublicKey, decoded.PublicKey)
	assert.Equal(t, inv.ShortID, decoded.ShortID)
	assert.Equal(t, "/", decoded.SpiderX)

	// Last 4 characters encode & verify the main body.
	assert.Len(t, MagicTag(tok1), 4)
	flippedLast := tok1[:len(tok1)-1] + flipB64Char(tok1[len(tok1)-1])
	_, err = DecodeMagicInvite(flippedLast)
	require.Error(t, err)

	flippedBody := flipB64Char(tok1[0]) + tok1[1:]
	_, err = DecodeMagicInvite(flippedBody)
	require.Error(t, err)

	// Truncation caught cleanly.
	_, err = DecodeMagicInvite(tok1[:len(tok1)-2])
	require.Error(t, err)

	// Different payload yields different last-4 tag.
	inv2 := *inv
	inv2.Port = 8443
	tokOther, err := EncodeMagicInvite(&inv2)
	require.NoError(t, err)
	assert.NotEqual(t, MagicTag(tok1), MagicTag(tokOther))

	// ParseJoinInput falls back to legacy vless:// URI cleanly.
	vlessURI := inv.ToVLESSConfig().URI()
	fromURI, err := ParseJoinInput(vlessURI)
	require.NoError(t, err)
	assert.Equal(t, inv.UUID, fromURI.UUID)
	assert.Equal(t, inv.Address, fromURI.Address)
	assert.Equal(t, inv.Port, fromURI.Port)

	// Friendly decoy names & masked address preview.
	assert.Equal(t, "Cloudflare", DecoyDisplayName("www.cloudflare.com:443"))
	assert.Equal(t, "Microsoft", DecoyDisplayName("www.microsoft.com:443"))
	assert.Equal(t, "203.***.***.42", MaskedAddress("203.0.113.42"))
	assert.True(t, strings.HasPrefix(MaskedAddress("ctl.example.com"), "c***."))
}

func flipB64Char(b byte) string {
	if b == 'A' {
		return "B"
	}
	return "A"
}
