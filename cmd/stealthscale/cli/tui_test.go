// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package cli

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pterm/pterm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientv1 "github.com/tomiwebpro/stealthscale/gen/client/v1"
	"github.com/tomiwebpro/stealthscale/hscontrol/xray"
)

func capturePterm(t *testing.T, fn func()) string {
	t.Helper()

	var buf bytes.Buffer
	pterm.SetDefaultOutput(&buf)
	pterm.DisableColor()
	t.Cleanup(func() {
		pterm.SetDefaultOutput(os.Stdout)
		pterm.EnableColor()
	})

	fn()
	return buf.String()
}

func TestTUICommandsRegistered(t *testing.T) {
	var foundTUI, foundPeers bool
	for _, c := range rootCmd.Commands() {
		switch c.Name() {
		case "tui":
			foundTUI = true
			assert.Contains(t, c.Aliases, "dashboard")
			assert.Contains(t, c.Aliases, "menu")
			assert.Contains(t, c.Aliases, "home")
		case "peers":
			foundPeers = true
			assert.Contains(t, c.Aliases, "status")
			assert.Contains(t, c.Aliases, "devices")
		}
	}
	assert.True(t, foundTUI, "tui command must be registered on rootCmd")
	assert.True(t, foundPeers, "peers command must be registered on rootCmd")
	require.NoError(t, inviteCmd.Args(inviteCmd, []string{}))
	require.NoError(t, inviteCmd.Args(inviteCmd, []string{"1"}))
	require.Error(t, inviteCmd.Args(inviteCmd, []string{"1", "2"}))
}

func TestHumanRelativeTime(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)

	assert.Equal(t, "Never", humanRelativeTime(time.Time{}, now))
	assert.Equal(t, "just now", humanRelativeTime(now.Add(10*time.Second), now))
	assert.Equal(t, "just now", humanRelativeTime(now.Add(-20*time.Second), now))
	assert.Equal(t, "1 min ago", humanRelativeTime(now.Add(-1*time.Minute), now))
	assert.Equal(t, "7 min ago", humanRelativeTime(now.Add(-7*time.Minute), now))
	assert.Equal(t, "1 hour ago", humanRelativeTime(now.Add(-1*time.Hour), now))
	assert.Equal(t, "5 hours ago", humanRelativeTime(now.Add(-5*time.Hour), now))
	assert.Equal(t, "yesterday", humanRelativeTime(now.Add(-30*time.Hour), now))
	assert.Equal(t, "4 days ago", humanRelativeTime(now.Add(-96*time.Hour), now))
}

func TestIsWildcardAddress(t *testing.T) {
	assert.True(t, isWildcardAddress(""))
	assert.True(t, isWildcardAddress("   "))
	assert.True(t, isWildcardAddress("0.0.0.0"))
	assert.True(t, isWildcardAddress("::"))
	assert.True(t, isWildcardAddress("[::]"))

	assert.False(t, isWildcardAddress("203.0.113.10"))
	assert.False(t, isWildcardAddress("vpn.example.com"))
}

func TestFriendlyErrorAdvice(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		wantTitle    string
		wantInAdvice string
	}{
		{
			name:         "magic string checksum",
			err:          errors.New("invite code did not verify"),
			wantTitle:    "Magic String",
			wantInAdvice: "last 4 characters",
		},
		{
			name:         "placeholder 0.0.0.0 address",
			err:          errors.New("dial tcp 0.0.0.0:443: connect"),
			wantTitle:    "placeholder address",
			wantInAdvice: "--address",
		},
		{
			name:         "unauthorized API key",
			err:          errors.New("HTTP 401 unauthorized"),
			wantTitle:    "API key",
			wantInAdvice: "Magic String",
		},
		{
			name:         "connection refused",
			err:          errors.New("dial tcp 1.2.3.4:443: connection refused"),
			wantTitle:    "Nothing answered",
			wantInAdvice: "firewall",
		},
		{
			name:         "timeout",
			err:          errors.New("context deadline exceeded"),
			wantTitle:    "timed out",
			wantInAdvice: "Cloudflare",
		},
		{
			name:         "vless dial failed",
			err:          errors.New("VLESS dial failed: handshake error"),
			wantTitle:    "disguised connection",
			wantInAdvice: "fresh Magic String",
		},
		{
			name:         "permission denied",
			err:          errors.New("open /dev/net/tun: permission denied"),
			wantTitle:    "administrator/root",
			wantInAdvice: "Browser & apps proxy",
		},
		{
			name:         "missing local socket",
			err:          errors.New("dial unix /run/stealthscale.sock: no such file or directory"),
			wantTitle:    "No StealthScale server",
			wantInAdvice: "stscale join",
		},
		{
			name:         "expired node key",
			err:          errRegisterNodeKeyExpired,
			wantTitle:    "expired",
			wantInAdvice: "fresh Magic String",
		},
		{
			name:         "interactive approval timeout",
			err:          errInteractiveRegistrationTimedOut,
			wantTitle:    "timed out",
			wantInAdvice: "approve",
		},
		{
			name:         "unknown fallback",
			err:          errors.New("unexpected widget glitch"),
			wantTitle:    "interrupted",
			wantInAdvice: "technical detail",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			title, advice := friendlyErrorAdvice(tc.err)
			assert.Contains(t, title, tc.wantTitle)
			assert.Contains(t, advice, tc.wantInAdvice)
		})
	}
}

func TestRenderFriendlyPeers(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	lastSeen := now.Add(-15 * time.Minute)

	emptyOut := capturePterm(t, func() {
		renderFriendlyPeers(nil, now)
	})
	assert.Contains(t, emptyOut, "No devices yet")
	assert.Contains(t, emptyOut, "Invite someone")

	out := capturePterm(t, func() {
		renderFriendlyPeers([]clientv1.Node{
			{
				Id:          "1",
				GivenName:   "home-laptop",
				Online:      true,
				IpAddresses: []string{"100.64.0.1"},
				User:        clientv1.User{Name: "alice"},
			},
			{
				Id:          "2",
				GivenName:   "office-pc",
				Online:      false,
				LastSeen:    &lastSeen,
				IpAddresses: []string{"100.64.0.2"},
				User:        clientv1.User{Name: "bob"},
			},
		}, now)
		renderHowToConnectToPeersBox()
	})

	assert.Contains(t, out, "Online")
	assert.Contains(t, out, "Offline")
	assert.Contains(t, out, "home-laptop")
	assert.Contains(t, out, "office-pc")
	assert.Contains(t, out, "alice")
	assert.Contains(t, out, "bob")
	assert.Contains(t, out, "100.64.0.1")
	assert.Contains(t, out, "15 min ago")
	assert.Contains(t, out, "127.0.0.1:1080")
	assert.Contains(t, out, "Magic String")
}

func TestFriendlyConnectionGuide(t *testing.T) {
	proxyOut := capturePterm(t, func() {
		friendlyConnectionGuide("proxy", "127.0.0.1:1080", "127.0.0.1:5353", "")
	})
	assert.Contains(t, proxyOut, "127.0.0.1:1080")
	assert.Contains(t, proxyOut, "127.0.0.1:5353")
	assert.Contains(t, proxyOut, "SOCKS")
	assert.Contains(t, proxyOut, "Ctrl+C")

	tunOut := capturePterm(t, func() {
		friendlyConnectionGuide("tun", "", "", "stscale0")
	})
	assert.Contains(t, tunOut, "Whole Device Tunnel")
	assert.Contains(t, tunOut, "stscale0")
	assert.Contains(t, tunOut, "Ctrl+C")

	joinOut := capturePterm(t, func() {
		friendlyConnectionGuide("join", "", "", "")
	})
	assert.Contains(t, joinOut, "Joined Network Successfully")
	assert.Contains(t, joinOut, "stscale peers")
}

func TestInviteOneLineRemainsPipeClean(t *testing.T) {
	setVLESSConfig(t)

	require.NoError(t, inviteCmd.Flags().Set("one-line", "true"))
	t.Cleanup(func() {
		require.NoError(t, inviteCmd.Flags().Set("one-line", "false"))
	})

	stdout, _ := captureStreams(t, func() {
		require.NoError(t, inviteCmd.RunE(inviteCmd, []string{"1"}))
	})

	token := strings.TrimSpace(stdout)
	assert.NotEmpty(t, token)
	assert.NotContains(t, token, "\n")
	assert.NotContains(t, token, "How your friend connects")

	inv, err := xray.DecodeMagicInvite(token)
	require.NoError(t, err, "one-line invite must decode cleanly")
	assert.Equal(t, "0.0.0.0", inv.Address)
	assert.Positive(t, inv.Port)
}

func TestTUINonInteractiveGuards(t *testing.T) {
	err := tuiCmd.RunE(tuiCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stscale status")

	err = inviteCmd.RunE(inviteCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing node ID")
}
