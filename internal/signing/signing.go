// Package signing signs the requests the platform sends to apps (queue and alarm deliveries,
// cron HTTP targets): Berth-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256(secret, t "." body)>.
// The secret is the environment's BERTH_SIGNING_SECRET, used as its bytes. Standard library
// only, so the panel, the agent and tests share it; the SDK verifiers check the same vectors
// (sdk/testdata/signature-vectors.json). The secret itself is a per-environment platform secret
// (store.SecretSigning, 64 hex characters).
package signing

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Header is the request header that carries the signature.
const Header = "Berth-Signature"

// Tolerance is how far a timestamp may be from the receiver's clock.
const Tolerance = 5 * time.Minute

// Sign is the lowercase hex HMAC-SHA256 of t "." body.
func Sign(secret []byte, t int64, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(strconv.FormatInt(t, 10)))
	m.Write([]byte{'.'})
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// HeaderValue is the Berth-Signature value for body at t.
func HeaderValue(secret []byte, t time.Time, body []byte) string {
	return HeaderAt(secret, t.Unix(), body)
}

// HeaderAt is the Berth-Signature value for body at unix time t.
func HeaderAt(secret []byte, t int64, body []byte) string {
	return "t=" + strconv.FormatInt(t, 10) + ",v1=" + Sign(secret, t, body)
}

// Verification failures.
var (
	ErrMissing   = errors.New("signing: no signature")
	ErrMalformed = errors.New("signing: malformed signature header")
	ErrExpired   = errors.New("signing: timestamp outside the tolerance")
	ErrMismatch  = errors.New("signing: signature does not match")
)

// Verify checks a Berth-Signature header against body. Several v1 values are accepted (one
// must match), so a secret can be rotated; unknown keys are ignored. tolerance <= 0 means
// Tolerance.
func Verify(secret []byte, header string, body []byte, now time.Time, tolerance time.Duration) error {
	if strings.TrimSpace(header) == "" {
		return ErrMissing
	}
	if tolerance <= 0 {
		tolerance = Tolerance
	}
	var t int64
	haveT := false
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return ErrMalformed
		}
		switch k {
		case "t":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || haveT {
				return ErrMalformed
			}
			t, haveT = n, true
		case "v1":
			sigs = append(sigs, v)
		}
	}
	if !haveT || len(sigs) == 0 {
		return ErrMalformed
	}
	d := now.Unix() - t
	if d < 0 {
		d = -d
	}
	if d > int64(tolerance/time.Second) {
		return ErrExpired
	}
	want := []byte(Sign(secret, t, body))
	for _, s := range sigs {
		if hmac.Equal([]byte(strings.ToLower(s)), want) {
			return nil
		}
	}
	return ErrMismatch
}
