package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"time"
)

const (
	SessionCookie = "berth_session"
	CSRFCookie    = "berth_csrf"
	CSRFHeader    = "X-Berth-CSRF"
	// SessionTTL is the lifetime of a login session.
	SessionTTL = 30 * 24 * time.Hour
)

// NewToken returns 32 random bytes as base64url (no padding) and its SHA-256 for storage.
func NewToken() (token string, hash []byte) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("auth: crypto/rand failed: " + err.Error())
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, HashToken(token)
}

// HashToken is the stored form of a session or join token.
func HashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// SetSessionCookies sets the HttpOnly session cookie and the script-readable CSRF cookie.
func SetSessionCookies(w http.ResponseWriter, session, csrf string, expires time.Time, secure bool) {
	maxAge := int(time.Until(expires).Seconds())
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Value: session, Path: "/", Expires: expires, MaxAge: maxAge,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
	http.SetCookie(w, &http.Cookie{Name: CSRFCookie, Value: csrf, Path: "/", Expires: expires, MaxAge: maxAge,
		HttpOnly: false, Secure: secure, SameSite: http.SameSiteLaxMode})
}

// ClearSessionCookies expires both cookies.
func ClearSessionCookies(w http.ResponseWriter, secure bool) {
	for _, c := range []struct {
		name     string
		httpOnly bool
	}{{SessionCookie, true}, {CSRFCookie, false}} {
		http.SetCookie(w, &http.Cookie{Name: c.name, Value: "", Path: "/", MaxAge: -1, Expires: time.Unix(0, 0),
			HttpOnly: c.httpOnly, Secure: secure, SameSite: http.SameSiteLaxMode})
	}
}

// SessionToken returns the session cookie value, or "".
func SessionToken(r *http.Request) string {
	c, err := r.Cookie(SessionCookie)
	if err != nil {
		return ""
	}
	return c.Value
}

// safeMethod reports methods that must not change state and so skip CSRF checks.
func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// CheckCSRF implements the double-submit check: for unsafe methods the X-Berth-CSRF header
// must equal the berth_csrf cookie, and both must be non-empty.
func CheckCSRF(r *http.Request) bool {
	if safeMethod(r.Method) {
		return true
	}
	c, err := r.Cookie(CSRFCookie)
	if err != nil || c.Value == "" {
		return false
	}
	h := r.Header.Get(CSRFHeader)
	return h != "" && subtle.ConstantTimeCompare([]byte(h), []byte(c.Value)) == 1
}
