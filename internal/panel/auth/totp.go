package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6238 default; authenticator apps all speak SHA-1.
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Time-based one-time passwords (RFC 6238) for optional two-factor sign-in: HMAC-SHA-1, 30 s
// steps, 6 digits, which every authenticator app supports. A code is accepted one step either
// side of now (clock drift) and never twice (callers store the last accepted step).
const (
	TOTPDigits      = 6
	TOTPPeriod      = 30
	TOTPSecretBytes = 20 // 160 bits, the RFC 4226 recommendation
	totpSkew        = 1
	// RecoveryCodeCount is how many one-time recovery codes enabling or regenerating issues.
	RecoveryCodeCount = 10
)

// NewTOTPSecret returns a fresh random shared secret.
func NewTOTPSecret() ([]byte, error) {
	b := make([]byte, TOTPSecretBytes)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("totp secret: %w", err)
	}
	return b, nil
}

var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

// TOTPSecretBase32 is the form authenticator apps take for manual entry.
func TOTPSecretBase32(secret []byte) string { return base32NoPad.EncodeToString(secret) }

// TOTPURI is the otpauth:// key URI QR codes carry (Google Authenticator key URI format).
// issuer names the service in the app; account is usually the sign-in email.
func TOTPURI(issuer, account string, secret []byte) string {
	label := url.PathEscape(issuer + ":" + account)
	q := url.Values{}
	q.Set("secret", TOTPSecretBase32(secret))
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", strconv.Itoa(TOTPDigits))
	q.Set("period", strconv.Itoa(TOTPPeriod))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// TOTPStep is the time step t falls in.
func TOTPStep(t time.Time) int64 { return t.Unix() / TOTPPeriod }

// hotp is RFC 4226 with dynamic truncation, formatted to digits (6 to 9).
func hotp(secret []byte, counter uint64, digits int) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	m := hmac.New(sha1.New, secret)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	bin := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	mod := uint32(1)
	for range digits {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", digits, bin%mod)
}

// TOTPCode is the code for a step (tests and enrollment helpers).
func TOTPCode(secret []byte, step int64) string { return hotp(secret, uint64(step), TOTPDigits) }

// NormalizeTOTPCode strips the spaces and dashes people type and reports whether what remains
// is exactly TOTPDigits digits.
func NormalizeTOTPCode(s string) (string, bool) {
	s = strings.NewReplacer(" ", "", "-", "").Replace(s)
	if len(s) != TOTPDigits {
		return "", false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return "", false
		}
	}
	return s, true
}

// VerifyTOTP checks code against the steps around now and returns the step it matched. A step
// at or before lastStep is refused (replay). Every candidate is compared in constant time and
// none is skipped, so timing does not reveal which step (or whether any) matched.
func VerifyTOTP(secret []byte, code string, now time.Time, lastStep int64) (int64, bool) {
	code, wellFormed := NormalizeTOTPCode(code)
	cur := TOTPStep(now)
	matched := int64(0)
	ok := 0
	for d := int64(-totpSkew); d <= totpSkew; d++ {
		step := cur + d
		want := hotp(secret, uint64(step), TOTPDigits)
		eq := subtle.ConstantTimeCompare([]byte(code), []byte(want))
		fresh := 0
		if step > lastStep {
			fresh = 1
		}
		hit := eq & fresh
		matched = int64(subtle.ConstantTimeSelect(hit, int(step), int(matched)))
		ok |= hit
	}
	if !wellFormed {
		return 0, false
	}
	return matched, ok == 1
}

// Recovery codes: 12 characters of Crockford base32 (60 bits), shown as xxxxxx-xxxxxx. Only a
// keyed SHA-256 is stored; 60 random bits make an offline search of a leaked table pointless.
const (
	recoveryAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	recoveryChars    = 12
)

// NewRecoveryCodes returns n fresh codes, each distinct.
func NewRecoveryCodes(n int) ([]string, error) {
	seen := make(map[string]bool, n)
	out := make([]string, 0, n)
	for len(out) < n {
		raw := make([]byte, recoveryChars)
		if _, err := rand.Read(raw); err != nil {
			return nil, fmt.Errorf("recovery code: %w", err)
		}
		var sb strings.Builder
		for i, b := range raw {
			if i == recoveryChars/2 {
				sb.WriteByte('-')
			}
			sb.WriteByte(recoveryAlphabet[b&31]) // 256 is a multiple of 32: no modulo bias
		}
		if c := sb.String(); !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out, nil
}

// NormalizeRecoveryCode lower-cases a typed code, drops separators and maps the characters
// Crockford base32 treats as look-alikes (o→0, i and l→1). ok is false unless the result has
// the right length and alphabet.
func NormalizeRecoveryCode(s string) (string, bool) {
	var sb strings.Builder
	for _, r := range strings.ToLower(s) {
		switch r {
		case ' ', '-', '\t':
			continue
		case 'o':
			r = '0'
		case 'i', 'l':
			r = '1'
		}
		if r > 127 || !strings.ContainsRune(recoveryAlphabet, r) {
			return "", false
		}
		sb.WriteRune(r)
	}
	if sb.Len() != recoveryChars {
		return "", false
	}
	return sb.String(), true
}

// RecoveryCodeHash is the stored form of a normalized code: HMAC-SHA-256 under a key derived
// from the panel's master key (secrets.Box.RecoveryCodeKey), bound to its user so a row cannot
// be replayed against another account. Keyed, so a copy of the database alone cannot be
// searched offline for a code, whatever its entropy.
func RecoveryCodeHash(key []byte, userID, normalized string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("berth-recovery-code-v2\x00" + userID + "\x00" + normalized))
	return m.Sum(nil)
}

// LegacyRecoveryCodeHash is the unkeyed form codes were stored in before RecoveryCodeHash was
// keyed. It is only used to recognise a code issued back then when it is spent (the row is
// used up on the spot, so nothing needs rewriting); regenerating codes replaces the rest.
func LegacyRecoveryCodeHash(userID, normalized string) []byte {
	h := sha256.Sum256([]byte("berth-recovery-code-v1\x00" + userID + "\x00" + normalized))
	return h[:]
}
