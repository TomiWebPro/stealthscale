package webui

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tomiwebpro/stealthscale/hscontrol/types"
)

const (
	webSessionCookieName = "stscale_session"
	webSessionTTL        = 7 * 24 * time.Hour
)

type webSession struct {
	username  string
	expiresAt time.Time
}

func isSecureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}

	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func signWebSession(username string, expUnix int64, passwordHash []byte) string {
	payload := username + "." + strconv.FormatInt(expUnix, 10)
	mac := hmac.New(sha256.New, passwordHash)
	_, _ = mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	userEnc := base64.RawURLEncoding.EncodeToString([]byte(username))

	return userEnc + "." + strconv.FormatInt(expUnix, 10) + "." + sig
}

func issueWebSessionCookie(w http.ResponseWriter, r *http.Request, cred *types.WebCredential) {
	if cred == nil || len(cred.PasswordHash) == 0 {
		return
	}

	exp := time.Now().Add(webSessionTTL)
	token := signWebSession(cred.Username, exp.Unix(), cred.PasswordHash)

	http.SetCookie(w, &http.Cookie{
		Name:     webSessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  exp,
		MaxAge:   int(webSessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecureRequest(r),
	})
}

func clearWebSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     webSessionCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecureRequest(r),
	})
}

func validWebSession(
	r *http.Request,
	lookup func(username string) ([]byte, bool),
) (webSession, bool) {
	if lookup == nil {
		return webSession{}, false
	}

	c, err := r.Cookie(webSessionCookieName)
	if err != nil || c.Value == "" {
		return webSession{}, false
	}

	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 {
		return webSession{}, false
	}

	userBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || len(userBytes) == 0 {
		return webSession{}, false
	}

	expUnix, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return webSession{}, false
	}

	expiresAt := time.Unix(expUnix, 0)
	if time.Now().After(expiresAt) {
		return webSession{}, false
	}

	username := string(userBytes)
	hash, ok := lookup(username)
	if !ok || len(hash) == 0 {
		return webSession{}, false
	}

	expected := signWebSession(username, expUnix, hash)
	if !hmac.Equal([]byte(c.Value), []byte(expected)) {
		return webSession{}, false
	}

	return webSession{
		username:  username,
		expiresAt: expiresAt,
	}, true
}
