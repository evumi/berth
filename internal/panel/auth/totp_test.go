package auth

import (
	"strings"
	"testing"
	"time"
)

// RFC 6238 appendix B, SHA-1 vectors (8 digits, secret "12345678901234567890").
func TestHOTPRFC6238Vectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	for _, tc := range []struct {
		unix int64
		want string
	}{
		{59, "94287082"},
		{1111111109, "07081804"},
		{1111111111, "14050471"},
		{1234567890, "89005924"},
		{2000000000, "69279037"},
		{20000000000, "65353130"},
	} {
		step := TOTPStep(time.Unix(tc.unix, 0))
		if got := hotp(secret, uint64(step), 8); got != tc.want {
			t.Errorf("T=%d: got %s want %s", tc.unix, got, tc.want)
		}
		// The 6-digit code is the low six digits of the 8-digit one.
		if got := TOTPCode(secret, step); got != tc.want[2:] {
			t.Errorf("T=%d: 6-digit got %s want %s", tc.unix, got, tc.want[2:])
		}
	}
}

// RFC 4226 appendix D.
func TestHOTPRFC4226Vectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	want := []string{"755224", "287082", "359152", "969429", "338314", "254676", "287922", "162583", "399871", "520489"}
	for i, w := range want {
		if got := hotp(secret, uint64(i), 6); got != w {
			t.Errorf("counter %d: got %s want %s", i, got, w)
		}
	}
}

func TestVerifyTOTP(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := time.Unix(1111111111, 0)
	cur := TOTPStep(now)
	code := func(d int64) string { return TOTPCode(secret, cur+d) }
	for _, tc := range []struct {
		name     string
		code     string
		last     int64
		wantStep int64
		wantOK   bool
	}{
		{"current", code(0), 0, cur, true},
		{"previous step (drift)", code(-1), 0, cur - 1, true},
		{"next step (drift)", code(1), 0, cur + 1, true},
		{"two steps back", code(-2), 0, 0, false},
		{"two steps ahead", code(2), 0, 0, false},
		{"spaces and dashes are ignored", code(0)[:3] + " " + code(0)[3:], 0, cur, true},
		{"wrong code", "000000", 0, 0, false}, // vectors above: none of these steps yields 000000
		{"replay of the same step", code(0), cur, 0, false},
		{"replay of an older step", code(-1), cur, 0, false},
		{"a newer step than the last is fine", code(1), cur, cur + 1, true},
		{"too short", code(0)[:5], 0, 0, false},
		{"too long", code(0) + "1", 0, 0, false},
		{"letters", "abcdef", 0, 0, false},
		{"empty", "", 0, 0, false},
	} {
		step, ok := VerifyTOTP(secret, tc.code, now, tc.last)
		if ok != tc.wantOK || (ok && step != tc.wantStep) {
			t.Errorf("%s: got (%d,%v) want (%d,%v)", tc.name, step, ok, tc.wantStep, tc.wantOK)
		}
	}
}

func TestTOTPURI(t *testing.T) {
	secret := []byte("12345678901234567890")
	got := TOTPURI("Berth", "ada@example.com", secret)
	for _, want := range []string{
		"otpauth://totp/Berth:ada@example.com?",
		"secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ",
		"issuer=Berth",
		"digits=6",
		"period=30",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%s lacks %q", got, want)
		}
	}
	if s := TOTPSecretBase32(secret); s != "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" {
		t.Errorf("base32 = %s", s)
	}
}

func TestNewTOTPSecret(t *testing.T) {
	a, err := NewTOTPSecret()
	if err != nil || len(a) != 20 {
		t.Fatalf("len %d err %v", len(a), err)
	}
	if b, _ := NewTOTPSecret(); string(a) == string(b) {
		t.Fatal("two secrets are equal")
	}
}

func TestRecoveryCodes(t *testing.T) {
	codes, err := NewRecoveryCodes(RecoveryCodeCount)
	if err != nil || len(codes) != RecoveryCodeCount {
		t.Fatalf("%d codes, err %v", len(codes), err)
	}
	seen := map[string]bool{}
	for _, c := range codes {
		if seen[c] {
			t.Fatalf("duplicate %s", c)
		}
		seen[c] = true
		n, ok := NormalizeRecoveryCode(c)
		if !ok || len(n) != 12 || c[6] != '-' || strings.Replace(c, "-", "", 1) != n {
			t.Fatalf("code %q normalizes to %q ok=%v", c, n, ok)
		}
	}
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"ABCDEF-GHJKMN", "abcdefghjkmn", true},
		{" abcdef ghjkmn ", "abcdefghjkmn", true},
		{"0o1il2-345678", "001112345678", true},
		{"abcdef-ghjkm", "", false},
		{"abcdef-ghjkmnp", "", false},
		{"abcdef-ghjkmu", "", false}, // u is not in the alphabet
		{"", "", false},
		{"abcdef-ghjkmé", "", false},
	} {
		got, ok := NormalizeRecoveryCode(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%q: got (%q,%v) want (%q,%v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
	k1, k2 := []byte("0123456789abcdef0123456789abcdef"), []byte("fedcba9876543210fedcba9876543210")
	a, b := RecoveryCodeHash(k1, "usr_a", "abcdefghjkmn"), RecoveryCodeHash(k1, "usr_b", "abcdefghjkmn")
	if string(a) == string(b) {
		t.Fatal("hash is not bound to the user")
	}
	if string(a) != string(RecoveryCodeHash(k1, "usr_a", "abcdefghjkmn")) {
		t.Fatal("hash is not deterministic")
	}
	// Keyed: another key (or the legacy unkeyed form) gives another hash, so a copy of the
	// table alone cannot be searched.
	if string(a) == string(RecoveryCodeHash(k2, "usr_a", "abcdefghjkmn")) || string(a) == string(LegacyRecoveryCodeHash("usr_a", "abcdefghjkmn")) {
		t.Fatal("hash does not depend on the key")
	}
}
