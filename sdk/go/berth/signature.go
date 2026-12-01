package berth

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// SignatureHeader carries the signature of a push delivery:
// t=<unix seconds>,v1=<hex HMAC-SHA256(secret, t "." body)>.
const SignatureHeader = "Berth-Signature"

// Tolerance is how far a signature's timestamp may be from now, in both directions.
const Tolerance = 5 * time.Minute

// Signature verification failures.
var (
	ErrSignatureMissing   = errors.New("berth: no signature")
	ErrSignatureMalformed = errors.New("berth: malformed signature header")
	ErrSignatureExpired   = errors.New("berth: signature timestamp outside the tolerance")
	ErrSignatureMismatch  = errors.New("berth: signature does not match")
)

// Sign returns the lowercase hex HMAC-SHA256 of t "." body. Apps rarely need it; it is here
// for tests that build signed requests.
func Sign(secret string, t int64, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(strconv.FormatInt(t, 10)))
	m.Write([]byte{'.'})
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// SignatureHeaderValue is the Berth-Signature value for body at t.
func SignatureHeaderValue(secret string, t time.Time, body []byte) string {
	u := t.Unix()
	return "t=" + strconv.FormatInt(u, 10) + ",v1=" + Sign(secret, u, body)
}

// VerifySignature reports whether a Berth-Signature header is valid for the raw request body
// now. secret is BERTH_SIGNING_SECRET, used as its bytes.
func VerifySignature(secret, header string, body []byte) bool {
	return VerifySignatureAt(secret, header, body, time.Now()) == nil
}

// VerifySignatureAt checks a Berth-Signature header against the raw request body at now (zero:
// time.Now()). Several v1 values are accepted (one must match), so the secret can be rotated;
// unknown keys are ignored. The error is one of the ErrSignature* values.
func VerifySignatureAt(secret, header string, body []byte, now time.Time) error {
	if secret == "" {
		return ErrSignatureMismatch
	}
	if strings.TrimSpace(header) == "" {
		return ErrSignatureMissing
	}
	if now.IsZero() {
		now = time.Now()
	}
	var t int64
	haveT := false
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return ErrSignatureMalformed
		}
		switch k {
		case "t":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || haveT {
				return ErrSignatureMalformed
			}
			t, haveT = n, true
		case "v1":
			sigs = append(sigs, v)
		}
	}
	if !haveT || len(sigs) == 0 {
		return ErrSignatureMalformed
	}
	d := now.Unix() - t
	if d < 0 {
		d = -d
	}
	if d > int64(Tolerance/time.Second) {
		return ErrSignatureExpired
	}
	want := []byte(Sign(secret, t, body))
	for _, s := range sigs {
		if hmac.Equal([]byte(strings.ToLower(s)), want) {
			return nil
		}
	}
	return ErrSignatureMismatch
}

// MaxDeliveryBody bounds what SignatureMiddleware and Handler read: a batch holds up to 100
// messages of 256 KiB each, base64 for bytes.
const MaxDeliveryBody = 64 << 20

// SignatureMiddleware verifies the signature of every request before passing it to next, with the body
// restored so next can read it. A missing or invalid signature gets 401, a body over
// MaxDeliveryBody gets 413; either way the platform retries the delivery. An empty secret means
// env BERTH_SIGNING_SECRET, read once here; when that is empty too every request gets 401.
func SignatureMiddleware(secret string, next http.Handler) http.Handler {
	if secret == "" {
		secret = os.Getenv("BERTH_SIGNING_SECRET")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if secret == "" {
			http.Error(w, "BERTH_SIGNING_SECRET is not set", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxDeliveryBody))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "cannot read body", http.StatusBadRequest)
			return
		}
		if !VerifySignature(secret, r.Header.Get(SignatureHeader), body) {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		next.ServeHTTP(w, r)
	})
}
