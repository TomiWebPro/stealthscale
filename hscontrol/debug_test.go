// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package hscontrol

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/stretchr/testify/assert"
	_ "github.com/tomiwebpro/stealthscale/hscontrol/xray"
)

// TestStealthAudit_MetricsAndDebugAccess verifies /metrics rejects public and
// RFC 1918 LAN clients with 403, allows loopback callers, and does not expose
// decoy dest or sni labels on Reality handshake metrics.
func TestStealthAudit_MetricsAndDebugAccess(t *testing.T) {
	handler := protectedDebugHandler(promhttp.Handler())

	for _, remote := range []string{"203.0.113.10:12345", "192.168.1.50:12345", "10.0.0.5:12345"} {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.RemoteAddr = remote
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code, "remote=%s must be denied access to /metrics", remote)
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code, "loopback caller must reach /metrics")

	for _, line := range strings.Split(w.Body.String(), "\n") {
		if strings.Contains(line, "stealthscale_reality_handshake") && !strings.HasPrefix(line, "#") {
			assert.NotContains(t, line, "dest=", "Reality metric must not expose dest label: %s", line)
			assert.NotContains(t, line, "sni=", "Reality metric must not expose sni label: %s", line)
		}
	}
}
