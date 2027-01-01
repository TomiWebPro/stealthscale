package webui

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
)

func TestWebSessionLifecycle(t *testing.T) {
	hashV1 := []byte("$2a$10$hashversionone000000000000000000000000000000000000000")
	hashV2 := []byte("$2a$10$hashversiontwo000000000000000000000000000000000000000")
	cred := &types.WebCredential{Username: "admin", PasswordHash: hashV1}

	// Issue cookie over HTTPS -> Secure flag set.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/web/api/login", nil)
	req.TLS = &tls.ConnectionState{}
	issueWebSessionCookie(w, req, cred)

	cookies := w.Result().Cookies()
	require.Len(t, cookies, 1)
	cookie := cookies[0]
	assert.Equal(t, webSessionCookieName, cookie.Name)
	assert.True(t, cookie.HttpOnly)
	assert.True(t, cookie.Secure)
	assert.Equal(t, http.SameSiteLaxMode, cookie.SameSite)

	// Valid cookie authenticates with matching hash.
	authReq := httptest.NewRequest(http.MethodGet, "/web/api/nodes", nil)
	authReq.AddCookie(cookie)
	sess, ok := validWebSession(authReq, func(username string) ([]byte, bool) {
		assert.Equal(t, "admin", username)
		return hashV1, true
	})
	assert.True(t, ok)
	assert.Equal(t, "admin", sess.username)

	// Rotating the password hash invalidates the session immediately.
	_, ok = validWebSession(authReq, func(_ string) ([]byte, bool) {
		return hashV2, true
	})
	assert.False(t, ok)

	// Unknown user rejects the session.
	_, ok = validWebSession(authReq, func(_ string) ([]byte, bool) {
		return nil, false
	})
	assert.False(t, ok)

	// Tampered cookie is rejected.
	tamperedReq := httptest.NewRequest(http.MethodGet, "/web/api/nodes", nil)
	tamperedReq.AddCookie(&http.Cookie{
		Name:  webSessionCookieName,
		Value: cookie.Value + "x",
	})
	_, ok = validWebSession(tamperedReq, func(_ string) ([]byte, bool) {
		return hashV1, true
	})
	assert.False(t, ok)

	// Expired cookie is rejected.
	expiredToken := signWebSession("admin", time.Now().Add(-time.Minute).Unix(), hashV1)
	expiredReq := httptest.NewRequest(http.MethodGet, "/web/api/nodes", nil)
	expiredReq.AddCookie(&http.Cookie{Name: webSessionCookieName, Value: expiredToken})
	_, ok = validWebSession(expiredReq, func(_ string) ([]byte, bool) {
		return hashV1, true
	})
	assert.False(t, ok)

	// Clear cookie sets MaxAge < 0 and ignores spoofable X-Forwarded-Proto,
	// honoring explicit forceSecure instead.
	clearW := httptest.NewRecorder()
	clearReq := httptest.NewRequest(http.MethodPost, "/web/api/logout", nil)
	clearReq.Header.Set("X-Forwarded-Proto", "https")
	clearWebSessionCookie(clearW, clearReq)
	cleared := clearW.Result().Cookies()
	require.Len(t, cleared, 1)
	assert.Equal(t, -1, cleared[0].MaxAge)
	assert.False(t, cleared[0].Secure, "must not trust spoofable X-Forwarded-Proto header")

	clearW2 := httptest.NewRecorder()
	clearWebSessionCookie(clearW2, clearReq, true)
	cleared2 := clearW2.Result().Cookies()
	require.Len(t, cleared2, 1)
	assert.True(t, cleared2[0].Secure, "explicit forceSecure must set Secure cookie attribute")
}
