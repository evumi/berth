package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Known-device cookie: set on every successful login, it tells the login limiter that this
// browser has logged in to the account before, which exempts it from the per-email cap
// (ratelimit.go). It is not a credential: it never logs anyone in, and the password is still
// checked. Format: "d1.<base64url user id>.<expiry unix>.<base64url HMAC-SHA256>", the MAC over
// the user id, the normalized email and the expiry with a key derived from the master key.
const (
	DeviceCookie     = "berth_device"
	HostDeviceCookie = "__Host-berth_device"
	DeviceTTL        = 90 * 24 * time.Hour
	devicePrefix = "d1."
	// deviceMaxLen bounds what VerifyDeviceToken parses.
	deviceMaxLen = 256
)

// DeviceKey derives the known-device MAC key from the panel master key.
func DeviceKey(master []byte) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte("berth-login-device-v1"))
	return m.Sum(nil)
}

func deviceMAC(key []byte, userID, email string, exp int64) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("device|" + userID + "|" + NormalizeEmail(email) + "|" + strconv.FormatInt(exp, 10)))
	return m.Sum(nil)
}

// NewDeviceToken returns a token for (user, email) valid until exp.
func NewDeviceToken(key []byte, userID, email string, exp time.Time) string {
	e := exp.Unix()
	return devicePrefix + base64.RawURLEncoding.EncodeToString([]byte(userID)) + "." + strconv.FormatInt(e, 10) + "." +
		base64.RawURLEncoding.EncodeToString(deviceMAC(key, userID, email, e))
}

// VerifyDeviceToken reports whether tok is an unexpired token for email, and for which user.
func VerifyDeviceToken(key []byte, tok, email string, now time.Time) (userID string, ok bool) {
	if len(key) == 0 || len(tok) > deviceMaxLen {
		return "", false
	}
	rest, found := strings.CutPrefix(tok, devicePrefix)
	if !found {
		return "", false
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 3 {
		return "", false
	}
	uid, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || len(uid) == 0 {
		return "", false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || now.Unix() >= exp {
		return "", false
	}
	mac, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(mac, deviceMAC(key, string(uid), email, exp)) {
		return "", false
	}
	return string(uid), true
}

// DeviceToken returns the known-device cookie value, or "".
func DeviceToken(r *http.Request) string {
	return DeviceTokenFor(r, false)
}

// DeviceTokenFor returns the known-device cookie value, requiring __Host-berth_device when secure is true.
func DeviceTokenFor(r *http.Request, secure bool) string {
	return UniqueCookie(r, HostDeviceCookie, DeviceCookie, secure)
}

// SetDeviceCookie sets the known-device cookie. On TLS hosts it uses __Host- with Path=/ so
// sibling subdomains cannot toss it; on plain HTTP it stays scoped to /api/v1/auth.
func SetDeviceCookie(w http.ResponseWriter, tok string, exp time.Time, secure bool) {
	SetDeviceCookieAt(w, tok, time.Now(), exp, secure)
}

// SetDeviceCookieAt sets the known-device cookie with Max-Age computed relative to now.
func SetDeviceCookieAt(w http.ResponseWriter, tok string, now, exp time.Time, secure bool) {
	path := "/api/v1/auth"
	if secure {
		path = "/"
	}
	http.SetCookie(w, &http.Cookie{Name: hostCookieName(DeviceCookie, secure), Value: tok, Path: path, Expires: exp,
		MaxAge: int(exp.Sub(now).Seconds()), HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode})
}
