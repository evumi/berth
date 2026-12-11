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
	SessionCookie     = "berth_session"
	HostSessionCookie = "__Host-berth_session"
	CSRFCookie        = "berth_csrf"
	HostCSRFCookie    = "__Host-berth_csrf"
	CSRFHeader        = "X-Berth-CSRF"
	// SessionTTL is the lifetime of a login session.
	SessionTTL = 30 * 24 * time.Hour
	// DemoSessionTTL is the shorter lifetime of a public demo login session.
	DemoSessionTTL = 6 * time.Hour
)

// hostCookieName prefixes name with __Host- on TLS requests so sibling subdomains cannot toss
// cookies onto the panel origin (RFC 6265bis).
func hostCookieName(base string, secure bool) string {
	if secure {
		return "__Host-" + base
	}
	return base
}

// UniqueCookie returns the single cookie value for hostName/plainName, rejecting duplicate
// same-name cookies (cookie tossing). When requireHost is true (TLS panel hosts), only
// hostName is accepted so an unprefixed sibling-domain cookie can never fixate a session.
func UniqueCookie(r *http.Request, hostName, plainName string, requireHost bool) string {
	var hostVal, plainVal string
	var hostCount, plainCount int
	for _, c := range r.Cookies() {
		switch c.Name {
		case hostName:
			hostCount++
			hostVal = c.Value
		case plainName:
			plainCount++
			plainVal = c.Value
		}
	}
	if hostCount > 1 {
		return ""
	}
	if hostCount == 1 {
		return hostVal
	}
	if requireHost || plainCount != 1 {
		return ""
	}
	return plainVal
}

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
// On TLS hosts (secure=true), cookies carry the __Host- prefix with Path=/.
func SetSessionCookies(w http.ResponseWriter, session, csrf string, expires time.Time, secure bool) {
	SetSessionCookiesAt(w, session, csrf, time.Now(), expires, secure)
}

// SetSessionCookiesAt sets the session and CSRF cookies with Max-Age computed relative to now,
// keeping injected clocks deterministic independent of wall-clock time.
func SetSessionCookiesAt(w http.ResponseWriter, session, csrf string, now, expires time.Time, secure bool) {
	maxAge := int(expires.Sub(now).Seconds())
	http.SetCookie(w, &http.Cookie{Name: hostCookieName(SessionCookie, secure), Value: session, Path: "/", Expires: expires, MaxAge: maxAge,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
	http.SetCookie(w, &http.Cookie{Name: hostCookieName(CSRFCookie, secure), Value: csrf, Path: "/", Expires: expires, MaxAge: maxAge,
		HttpOnly: false, Secure: secure, SameSite: http.SameSiteLaxMode})
}

// ClearSessionCookies expires both cookies (and any legacy unprefixed pair on TLS hosts).
func ClearSessionCookies(w http.ResponseWriter, secure bool) {
	names := []struct {
		name     string
		httpOnly bool
	}{{SessionCookie, true}, {CSRFCookie, false}}
	if secure {
		names = append([]struct {
			name     string
			httpOnly bool
		}{{HostSessionCookie, true}, {HostCSRFCookie, false}}, names...)
	}
	for _, c := range names {
		http.SetCookie(w, &http.Cookie{Name: c.name, Value: "", Path: "/", MaxAge: -1, Expires: time.Unix(0, 0),
			HttpOnly: c.httpOnly, Secure: secure, SameSite: http.SameSiteLaxMode})
	}
}

// SessionToken returns the session cookie value, or "". Prefers __Host-berth_session and rejects
// duplicate same-name cookies.
func SessionToken(r *http.Request) string {
	return SessionTokenFor(r, false)
}

// SessionTokenFor returns the session cookie value, requiring __Host-berth_session when secure is true.
func SessionTokenFor(r *http.Request, secure bool) string {
	return UniqueCookie(r, HostSessionCookie, SessionCookie, secure)
}

// CSRFTokenFor returns the CSRF cookie value, requiring __Host-berth_csrf when secure is true.
func CSRFTokenFor(r *http.Request, secure bool) string {
	return UniqueCookie(r, HostCSRFCookie, CSRFCookie, secure)
}

// safeMethod reports methods that must not change state and so skip CSRF checks.
func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// CheckCSRF implements the double-submit check: for unsafe methods the X-Berth-CSRF header
// must equal the CSRF cookie, and both must be non-empty.
func CheckCSRF(r *http.Request) bool {
	return CheckCSRFFor(r, false)
}

// CheckCSRFFor implements the double-submit check, requiring __Host-berth_csrf when secure is true.
func CheckCSRFFor(r *http.Request, secure bool) bool {
	if safeMethod(r.Method) {
		return true
	}
	cv := CSRFTokenFor(r, secure)
	if cv == "" {
		return false
	}
	h := r.Header.Get(CSRFHeader)
	return h != "" && subtle.ConstantTimeCompare([]byte(h), []byte(cv)) == 1
}
