package api

import (
	"context"
	"encoding/base32"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
)

type tfEnv struct {
	h   *harness
	clk *secClock
}

func newTFEnv(t *testing.T) *tfEnv {
	t.Helper()
	clk := &secClock{t: time.Unix(1_800_000_000, 0).UTC()}
	return &tfEnv{h: newHarness(t, func(d *Deps) { d.Clock = clk.now }), clk: clk}
}

// calm moves the clock past the per-user attempt window, so a test is not throttled by the
// attempts of the one before.
func (e *tfEnv) calm() { e.clk.add(totpAttemptWindow + time.Minute) }

type tfChallenge struct {
	Required  bool     `json:"two_factor_required"`
	Challenge string   `json:"challenge"`
	ExpiresIn int      `json:"expires_in"`
	Methods   []string `json:"methods"`
}

// fresh returns a code for a step newer than any used so far: it moves the clock one period on.
func (e *tfEnv) fresh(secret []byte) string {
	e.clk.add(auth.TOTPPeriod * time.Second)
	return auth.TOTPCode(secret, auth.TOTPStep(e.clk.now()))
}

type tfUser struct {
	user     *core.User
	password string
	secret   []byte
	codes    []string
}

// enroll turns two-factor on for the signed-in client and returns the shared secret and the
// recovery codes.
func (e *tfEnv) enroll(t *testing.T, c *client) (secret []byte, codes []string) {
	t.Helper()
	var start struct {
		Secret, URI, Issuer, Account string
		Digits, Period               int
	}
	c.must(200, "POST", "/account/two-factor/totp/start", map[string]string{}, &start)
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(start.Secret)
	if err != nil || len(secret) != 20 {
		t.Fatalf("secret %q: %v", start.Secret, err)
	}
	var out struct {
		Codes []string `json:"recovery_codes"`
	}
	c.must(200, "POST", "/account/two-factor/totp/enable", map[string]string{"code": e.fresh(secret)}, &out)
	if len(out.Codes) != auth.RecoveryCodeCount {
		t.Fatalf("recovery codes = %v", out.Codes)
	}
	return secret, out.Codes
}

// userWithTwoFactor creates a user, signs in and enrolls.
func (e *tfEnv) userWithTwoFactor(t *testing.T, email, password string) (*tfUser, *client) {
	t.Helper()
	u := e.h.createUser(email, password)
	c := e.h.login(email, password)
	secret, codes := e.enroll(t, c)
	return &tfUser{user: u, password: password, secret: secret, codes: codes}, c
}

// first runs the password step and returns the challenge.
func (e *tfEnv) first(t *testing.T, c *client, u *tfUser) tfChallenge {
	t.Helper()
	var ch tfChallenge
	r := c.must(200, "POST", "/auth/login", map[string]string{"email": u.user.Email, "password": u.password}, &ch)
	if !ch.Required || ch.Challenge == "" || ch.ExpiresIn != 300 || strings.Contains(string(r.body), `"user"`) {
		t.Fatalf("challenge = %s", r.body)
	}
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("challenge is cacheable")
	}
	if cookies := r.header.Values("Set-Cookie"); len(cookies) != 0 {
		t.Fatalf("cookies set before the second factor: %v", cookies)
	}
	return ch
}

func signedIn(t *testing.T, c *client) bool {
	t.Helper()
	return c.do("GET", "/me", nil).status == 200
}

func TestTwoFactorEnrollment(t *testing.T) {
	e := newTFEnv(t)
	c := setupAdmin(t, e.h, "admin@example.com", "password-1")

	var sec struct {
		TwoFactor twoFactorView `json:"two_factor"`
	}
	c.must(200, "GET", "/account/security", nil, &sec)
	if sec.TwoFactor.Enabled || sec.TwoFactor.Pending {
		t.Fatalf("fresh account: %+v", sec.TwoFactor)
	}
	// Enrollment is a credential change: it needs a recent authentication.
	e.clk.add(auth11)
	if r := c.do("POST", "/account/two-factor/totp/start", map[string]string{}); r.status != 403 || r.errCode() != "reauth_required" {
		t.Fatalf("stale session: %d %s", r.status, r.body)
	}
	c.must(200, "POST", "/account/reauth", map[string]string{"password": "password-1"}, nil)

	var start struct {
		Secret  string `json:"secret"`
		URI     string `json:"uri"`
		Issuer  string `json:"issuer"`
		Account string `json:"account"`
	}
	r := c.must(200, "POST", "/account/two-factor/totp/start", map[string]string{}, &start)
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("secret response is cacheable")
	}
	secret, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(start.Secret)
	if len(secret) != 20 || start.Account != "admin@example.com" ||
		!strings.HasPrefix(start.URI, "otpauth://totp/") || !strings.Contains(start.URI, "secret="+start.Secret) || !strings.Contains(start.URI, "issuer=") {
		t.Fatalf("start = %+v", start)
	}
	c.must(200, "GET", "/account/security", nil, &sec)
	if sec.TwoFactor.Enabled || !sec.TwoFactor.Pending {
		t.Fatalf("pending: %+v", sec.TwoFactor)
	}
	// A pending enrollment takes no part in sign-in.
	h := e.h
	h.login("admin@example.com", "password-1")

	for name, code := range map[string]string{"wrong": "000000", "empty": "", "letters": "abcdef", "long": strings.Repeat("1", 64)} {
		if r := c.do("POST", "/account/two-factor/totp/enable", map[string]string{"code": code}); r.status == 200 || r.status >= 500 {
			t.Errorf("%s code: %d %s", name, r.status, r.body)
		}
	}
	var out struct {
		Codes []string `json:"recovery_codes"`
	}
	good := auth.TOTPCode(secret, auth.TOTPStep(e.clk.now()))
	r = c.must(200, "POST", "/account/two-factor/totp/enable", map[string]string{"code": good}, &out)
	if r.header.Get("Cache-Control") != "no-store" || len(out.Codes) != 10 {
		t.Fatalf("enable: %s", r.body)
	}
	seen := map[string]bool{}
	for _, code := range out.Codes {
		if seen[code] || len(code) != 13 || code[6] != '-' {
			t.Fatalf("recovery code %q (dup %v)", code, seen[code])
		}
		seen[code] = true
	}
	c.must(200, "GET", "/account/security", nil, &sec)
	if !sec.TwoFactor.Enabled || sec.TwoFactor.Pending || sec.TwoFactor.RecoveryCodesRemaining != 10 || sec.TwoFactor.EnabledAt == nil {
		t.Fatalf("enabled: %+v", sec.TwoFactor)
	}
	// Starting again is refused while it is on; so is confirming again.
	if r := c.do("POST", "/account/two-factor/totp/start", map[string]string{}); r.status != 409 {
		t.Fatalf("start while enabled: %d", r.status)
	}
	if r := c.do("POST", "/account/two-factor/totp/enable", map[string]string{"code": e.fresh(secret)}); r.status != 409 {
		t.Fatalf("enable twice: %d", r.status)
	}
	assertAudit(t, h, "user.two_factor.enable")
	// Neither the secret nor a recovery code is stored or sent back in clear.
	raw := string(h.rawDB())
	for _, leak := range []string{start.Secret, string(secret), out.Codes[0], strings.ReplaceAll(out.Codes[0], "-", "")} {
		if strings.Contains(raw, leak) {
			t.Fatalf("%q is stored in clear", leak)
		}
	}
	// After enrolling, nothing the account page reads carries the secret again.
	if r := c.must(200, "GET", "/account/security", nil, nil); strings.Contains(string(r.body), start.Secret) {
		t.Fatal("the secret is readable after enrollment")
	}
}

func TestTwoFactorEnableWithoutStart(t *testing.T) {
	e := newTFEnv(t)
	c := setupAdmin(t, e.h, "admin@example.com", "password-1")
	if r := c.do("POST", "/account/two-factor/totp/enable", map[string]string{"code": "123456"}); r.status != 409 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	for _, p := range []string{"/account/two-factor/disable", "/account/two-factor/recovery-codes"} {
		if r := c.do("POST", p, map[string]string{"code": "123456"}); r.status != 409 {
			t.Fatalf("%s without two-factor: %d %s", p, r.status, r.body)
		}
	}
}

func TestTwoFactorLogin(t *testing.T) {
	e := newTFEnv(t)
	setupWorld(t, e.h)
	u, _ := e.userWithTwoFactor(t, "ada@example.com", "password-1")
	h := e.h

	t.Run("password alone is not a session", func(t *testing.T) {
		e.calm()
		c := h.client()
		e.first(t, c, u)
		if signedIn(t, c) {
			t.Fatal("signed in with the first factor only")
		}
		// A wrong password never reaches the second step.
		if r := c.do("POST", "/auth/login", map[string]string{"email": u.user.Email, "password": "nope-nope"}); r.status != 401 {
			t.Fatalf("wrong password: %d", r.status)
		}
	})

	t.Run("totp code finishes the sign-in", func(t *testing.T) {
		e.calm()
		c := h.client()
		ch := e.first(t, c, u)
		var out struct {
			User core.User `json:"user"`
		}
		r := c.must(200, "POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": e.fresh(u.secret)}, &out)
		if out.User.Email != u.user.Email || r.header.Get("Cache-Control") != "no-store" || len(r.header.Values("Set-Cookie")) < 2 {
			t.Fatalf("finish: %d %s %v", r.status, r.body, r.header)
		}
		if !signedIn(t, c) {
			t.Fatal("no session after the second factor")
		}
		// The challenge was used up.
		if r := h.client().do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": e.fresh(u.secret)}); r.status != 404 {
			t.Fatalf("challenge reuse: %d %s", r.status, r.body)
		}
	})

	t.Run("wrong, malformed and missing codes", func(t *testing.T) {
		e.calm()
		c := h.client()
		ch := e.first(t, c, u)
		for _, code := range []string{"000000", "12345", "abcdef", "", strings.Repeat("9", 100)} {
			// An empty code is two_factor_required; the rest bad_code. All 401, and the challenge stays.
			r := c.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": code})
			if r.status != 401 {
				t.Fatalf("code %q: %d %s", code, r.status, r.body)
			}
		}
		if signedIn(t, c) {
			t.Fatal("a wrong code signed in")
		}
		// The challenge survived the misses (4 counted, the empty one did not): the right code works.
		c.must(200, "POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": e.fresh(u.secret)}, nil)
	})

	t.Run("a spent code is refused, also on a new challenge", func(t *testing.T) {
		e.calm()
		c := h.client()
		ch := e.first(t, c, u)
		code := e.fresh(u.secret)
		c.must(200, "POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": code}, nil)
		c2 := h.client()
		ch2 := e.first(t, c2, u)
		if r := c2.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch2.Challenge, "code": code}); r.status != 401 || r.errCode() != "bad_code" {
			t.Fatalf("replay: %d %s", r.status, r.body)
		}
		// The previous step is inside the window but older than the last accepted one.
		old := auth.TOTPCode(u.secret, auth.TOTPStep(e.clk.now())-1)
		if r := c2.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch2.Challenge, "code": old}); r.status != 401 {
			t.Fatalf("older step: %d", r.status)
		}
	})

	t.Run("recovery code works once", func(t *testing.T) {
		e.calm()
		c := h.client()
		ch := e.first(t, c, u)
		// Typed carelessly: upper case, spaces instead of the dash.
		typed := strings.ToUpper(strings.Replace(u.codes[0], "-", " ", 1))
		c.must(200, "POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "recovery_code": typed}, nil)
		if !signedIn(t, c) {
			t.Fatal("recovery code did not sign in")
		}
		c2 := h.client()
		ch2 := e.first(t, c2, u)
		if r := c2.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch2.Challenge, "recovery_code": u.codes[0]}); r.status != 401 {
			t.Fatalf("second use: %d %s", r.status, r.body)
		}
		// A different one still works.
		c2.must(200, "POST", "/auth/login/2fa", map[string]string{"challenge": ch2.Challenge, "recovery_code": u.codes[1]}, nil)
		assertAudit(t, h, "user.two_factor.recovery.use")
		var sec struct {
			TwoFactor twoFactorView `json:"two_factor"`
		}
		c2.must(200, "GET", "/account/security", nil, &sec)
		if sec.TwoFactor.RecoveryCodesRemaining != 8 {
			t.Fatalf("remaining = %d", sec.TwoFactor.RecoveryCodesRemaining)
		}
	})

	t.Run("sending both is refused", func(t *testing.T) {
		e.calm()
		c := h.client()
		ch := e.first(t, c, u)
		r := c.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": e.fresh(u.secret), "recovery_code": u.codes[2]})
		if r.status != 422 {
			t.Fatalf("%d %s", r.status, r.body)
		}
	})

	t.Run("challenge expires", func(t *testing.T) {
		e.calm()
		c := h.client()
		ch := e.first(t, c, u)
		e.clk.add(twoFactorTTL + time.Second)
		if r := c.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": e.fresh(u.secret)}); r.status != 404 {
			t.Fatalf("expired: %d %s", r.status, r.body)
		}
	})

	t.Run("five wrong codes burn the challenge", func(t *testing.T) {
		e.calm()
		c := h.client()
		ch := e.first(t, c, u)
		for i := range twoFactorMaxMiss {
			if r := c.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": "000000"}); r.status != 401 {
				t.Fatalf("miss %d: %d %s", i, r.status, r.body)
			}
		}
		if r := c.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": e.fresh(u.secret)}); r.status != 404 {
			t.Fatalf("after five misses: %d %s", r.status, r.body)
		}
	})

	t.Run("unknown challenge", func(t *testing.T) {
		for _, ch := range []string{"", "nope", strings.Repeat("x", 500)} {
			if r := h.client().do("POST", "/auth/login/2fa", map[string]string{"challenge": ch, "code": "123456"}); r.status != 404 {
				t.Fatalf("%q: %d", ch, r.status)
			}
		}
	})
}

func TestTwoFactorChallengeVoidAfterPasswordChange(t *testing.T) {
	e := newTFEnv(t)
	u, _ := e.userWithTwoFactor(t, "ada@example.com", "password-1")
	c := e.h.client()
	ch := e.first(t, c, u)
	hash, _ := auth.HashPassword("another-password")
	if err := e.h.db.System().ChangePassword(context.Background(), u.user.ID, u.user.PasswordHash, hash, nil, false, e.clk.now()); err != nil {
		t.Fatal(err)
	}
	if r := c.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": e.fresh(u.secret)}); r.status != 404 {
		t.Fatalf("%d %s", r.status, r.body)
	}
}

func TestTwoFactorDisabledMeanwhile(t *testing.T) {
	e := newTFEnv(t)
	u, _ := e.userWithTwoFactor(t, "ada@example.com", "password-1")
	c := e.h.client()
	ch := e.first(t, c, u)
	if err := e.h.db.System().DisableTOTP(context.Background(), u.user.ID); err != nil {
		t.Fatal(err)
	}
	if r := c.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": "123456"}); r.status != 404 {
		t.Fatalf("%d %s", r.status, r.body)
	}
}

// Two users never touch each other's state: a code, a recovery code or a challenge of one is
// worthless for the other.
func TestTwoFactorCrossUser(t *testing.T) {
	e := newTFEnv(t)
	a, ca := e.userWithTwoFactor(t, "a@example.com", "password-a1")
	b, cb := e.userWithTwoFactor(t, "b@example.com", "password-b1")
	h := e.h

	// b's challenge cannot be finished with a's code or a's recovery codes.
	c := h.client()
	ch := e.first(t, c, b)
	if r := c.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": e.fresh(a.secret)}); r.status != 401 {
		t.Fatalf("a's code on b's challenge: %d %s", r.status, r.body)
	}
	if r := c.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "recovery_code": a.codes[0]}); r.status != 401 {
		t.Fatalf("a's recovery code on b's challenge: %d %s", r.status, r.body)
	}
	if signedIn(t, c) {
		t.Fatal("signed in")
	}
	// ... and nothing of a was spent by those attempts.
	var sec struct {
		TwoFactor twoFactorView `json:"two_factor"`
	}
	ca.must(200, "GET", "/account/security", nil, &sec)
	if sec.TwoFactor.RecoveryCodesRemaining != 10 {
		t.Fatalf("a lost recovery codes: %d", sec.TwoFactor.RecoveryCodesRemaining)
	}
	// b disabling with a's code fails and leaves a's two-factor on.
	cb.must(200, "POST", "/account/reauth", map[string]string{"password": b.password}, nil)
	if r := cb.do("POST", "/account/two-factor/disable", map[string]string{"code": e.fresh(a.secret)}); r.status != 422 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	ca.must(200, "GET", "/account/security", nil, &sec)
	if !sec.TwoFactor.Enabled {
		t.Fatal("a lost two-factor")
	}
	// Each can still sign in with their own.
	c1, c2 := h.client(), h.client()
	ch1, ch2 := e.first(t, c1, a), e.first(t, c2, b)
	c1.must(200, "POST", "/auth/login/2fa", map[string]string{"challenge": ch1.Challenge, "code": e.fresh(a.secret)}, nil)
	c2.must(200, "POST", "/auth/login/2fa", map[string]string{"challenge": ch2.Challenge, "code": e.fresh(b.secret)}, nil)
}

func TestTwoFactorDisableAndRegenerate(t *testing.T) {
	e := newTFEnv(t)
	setupWorld(t, e.h)
	u, c := e.userWithTwoFactor(t, "ada@example.com", "password-1")
	h := e.h
	reauth := func() { c.must(200, "POST", "/account/reauth", map[string]string{"password": u.password}, nil) }

	// Both need a recent authentication and a code.
	e.clk.add(auth11)
	for _, p := range []string{"/account/two-factor/disable", "/account/two-factor/recovery-codes"} {
		if r := c.do("POST", p, map[string]string{"code": e.fresh(u.secret)}); r.status != 403 || r.errCode() != "reauth_required" {
			t.Fatalf("%s stale: %d %s", p, r.status, r.body)
		}
	}
	reauth()
	for _, p := range []string{"/account/two-factor/disable", "/account/two-factor/recovery-codes"} {
		if r := c.do("POST", p, map[string]string{}); r.status != 422 {
			t.Fatalf("%s without a code: %d %s", p, r.status, r.body)
		}
		// 422, not 401: a signed-in client treats 401 as "session gone".
		if r := c.do("POST", p, map[string]string{"code": "000000"}); r.status != 422 || r.errCode() != "invalid" {
			t.Fatalf("%s wrong code: %d %s", p, r.status, r.body)
		}
	}

	// Regenerating replaces every code, spent or not.
	var out struct {
		Codes []string `json:"recovery_codes"`
	}
	r := c.must(200, "POST", "/account/two-factor/recovery-codes", map[string]string{"code": e.fresh(u.secret)}, &out)
	if r.header.Get("Cache-Control") != "no-store" || len(out.Codes) != 10 {
		t.Fatalf("regenerate: %s", r.body)
	}
	assertAudit(t, h, "user.two_factor.recovery.regenerate")
	anon := h.client()
	ch := e.first(t, anon, u)
	if r := anon.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "recovery_code": u.codes[0]}); r.status != 401 {
		t.Fatalf("old recovery code: %d", r.status)
	}
	anon.must(200, "POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "recovery_code": out.Codes[0]}, nil)
	// A recovery code is accepted by regenerate too (a lost device).
	reauth()
	c.must(200, "POST", "/account/two-factor/recovery-codes", map[string]string{"recovery_code": out.Codes[1]}, &out)

	// Disable.
	reauth()
	c.must(204, "POST", "/account/two-factor/disable", map[string]string{"code": e.fresh(u.secret)}, nil)
	assertAudit(t, h, "user.two_factor.disable")
	h.login(u.user.Email, u.password) // a plain login again
	var sec struct {
		TwoFactor twoFactorView `json:"two_factor"`
	}
	c.must(200, "GET", "/account/security", nil, &sec)
	if sec.TwoFactor.Enabled || sec.TwoFactor.RecoveryCodesRemaining != 0 {
		t.Fatalf("after disable: %+v", sec.TwoFactor)
	}
	// It can be turned on again with a new secret.
	secret2, _ := e.enroll(t, c)
	if string(secret2) == string(u.secret) {
		t.Fatal("secret reused")
	}
}

func TestTwoFactorDisableWithRecoveryCode(t *testing.T) {
	e := newTFEnv(t)
	u, c := e.userWithTwoFactor(t, "ada@example.com", "password-1")
	c.must(204, "POST", "/account/two-factor/disable", map[string]string{"recovery_code": u.codes[3]}, nil)
	e.h.login(u.user.Email, u.password)
}

func TestTwoFactorAttemptsLimited(t *testing.T) {
	e := newTFEnv(t)
	u, _ := e.userWithTwoFactor(t, "ada@example.com", "password-1")

	// Per user: ten attempts per window, whichever challenge or client they come from.
	e.calm()
	for range totpAttemptLimit {
		e.h.s.totpAttempts.allow("totp:"+u.user.ID, e.clk.now())
	}
	anon := e.h.client()
	ch := e.first(t, anon, u)
	r := anon.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": e.fresh(u.secret)})
	if r.status != 429 || r.header.Get("Retry-After") == "" {
		t.Fatalf("over the user's limit: %d %s", r.status, r.body)
	}
}

// Per client: the login limiter's backoff applies to the second step like to the first, so one
// address cannot go on guessing codes with fresh challenges.
func TestTwoFactorLimitedPerClient(t *testing.T) {
	e := newTFEnv(t)
	u, _ := e.userWithTwoFactor(t, "ada@example.com", "password-1")
	e.calm()
	limited := false
	for i := 0; i < 12 && !limited; i++ {
		anon := e.h.client()
		r := anon.do("POST", "/auth/login", map[string]string{"email": u.user.Email, "password": u.password})
		if r.status == 429 {
			limited = true
			break
		}
		var ch tfChallenge
		r.json(t, &ch)
		r = anon.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": "000000"})
		limited = r.status == 429
		if !limited && r.status != 401 {
			t.Fatalf("round %d: %d %s", i, r.status, r.body)
		}
	}
	if !limited {
		t.Fatal("twelve rounds of wrong codes from one address were never slowed down")
	}
}

func TestTwoFactorChallengeSurvivesRateLimit(t *testing.T) {
	e := newTFEnv(t)
	u, _ := e.userWithTwoFactor(t, "ada@example.com", "password-1")
	anon := e.h.client()
	ch := e.first(t, anon, u)
	// Use up the per-user budget elsewhere (with an unrelated challenge each time).
	for range totpAttemptLimit {
		e.h.s.totpAttempts.allow("totp:"+u.user.ID, e.clk.now())
	}
	if r := anon.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": e.fresh(u.secret)}); r.status != 429 {
		t.Fatalf("%d", r.status)
	}
	// The refusals did not use the challenge up.
	if _, err := e.h.db.System().ConsumeAuthFlow(context.Background(), flowLogin2FA, auth.HashToken(ch.Challenge), e.clk.now()); err != nil {
		t.Fatalf("challenge lost to a rate-limited attempt: %v", err)
	}
}

func TestTwoFactorEmailCodeLogin(t *testing.T) {
	e := newCodeEnv(t, true)
	// The email-code flow lives on codeEnv's clock; enroll through the plain API.
	u := e.h.createUser("ada@example.com", "password-1")
	c := e.h.login(u.Email, "password-1")
	var start struct{ Secret string }
	c.must(200, "POST", "/account/two-factor/totp/start", map[string]string{}, &start)
	secret, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(start.Secret)
	c.must(200, "POST", "/account/two-factor/totp/enable", map[string]string{"code": auth.TOTPCode(secret, auth.TOTPStep(e.now.UTC()))}, nil)
	select { // the notice that two-factor was turned on
	case m := <-e.mails:
		if !strings.Contains(m.subject, "Two-factor") {
			t.Fatalf("unexpected mail %q", m.subject)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no notice mail")
	}

	anon := e.h.client()
	anon.must(204, "POST", "/auth/code/send", map[string]string{"email": u.Email}, nil)
	code := e.code(t)
	var ch tfChallenge
	r := anon.must(200, "POST", "/auth/code/verify", map[string]string{"email": u.Email, "code": code}, &ch)
	if !ch.Required || len(r.header.Values("Set-Cookie")) != 0 || signedIn(t, anon) {
		t.Fatalf("a mailbox alone signed in: %s", r.body)
	}
	e.advance(31 * time.Second)
	anon.must(200, "POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": auth.TOTPCode(secret, auth.TOTPStep(e.now.UTC()))}, nil)
	if !signedIn(t, anon) {
		t.Fatal("no session")
	}
}

func TestTwoFactorInvitationAcceptance(t *testing.T) {
	e := newTFEnv(t)
	w := setupWorld(t, e.h)
	u, _ := e.userWithTwoFactor(t, "existing@example.com", "original password")
	var link accountLinkTest
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/invitations", map[string]string{"email": u.user.Email, "role": "viewer"}, &link)
	in := linkInput(t, link.URL)
	in["password"] = u.password
	anon := e.h.client()
	// The password alone is not enough, and nothing was consumed by trying.
	if r := anon.do("POST", "/auth/invitations/accept", in); r.status != 401 || r.errCode() != "two_factor_required" {
		t.Fatalf("no code: %d %s", r.status, r.body)
	}
	if signedIn(t, anon) {
		t.Fatal("signed in without the code")
	}
	in["code"] = "000000"
	if r := anon.do("POST", "/auth/invitations/accept", in); r.status != 401 || r.errCode() != "bad_code" {
		t.Fatalf("wrong code: %d %s", r.status, r.body)
	}
	// A wrong password says nothing about two-factor.
	good := in["password"]
	in["password"], in["code"] = "wrong password", e.fresh(u.secret)
	if r := e.h.client().do("POST", "/auth/invitations/accept", in); r.status != 401 || r.errCode() != "unauthorized" {
		t.Fatalf("wrong password: %d %s", r.status, r.body)
	}
	delete(in, "code")
	in["password"] = good
	if r := e.h.client().do("POST", "/auth/invitations/accept", in); r.errCode() != "two_factor_required" {
		t.Fatalf("%d %s", r.status, r.body)
	}
	in["code"] = e.fresh(u.secret)
	anon.must(200, "POST", "/auth/invitations/accept", in, nil)
	if !signedIn(t, anon) {
		t.Fatal("no session")
	}
}

// A password reset is not an account-recovery bypass of two-factor: it keeps the enrollment, so
// the new password alone still does not sign in. (Passkeys and SSO bindings are removed.)
func TestTwoFactorSurvivesPasswordReset(t *testing.T) {
	e := newTFEnv(t)
	w := setupWorld(t, e.h)
	u, _ := e.userWithTwoFactor(t, "reset@example.com", "old password")
	var link accountLinkTest
	w.owner.must(201, "POST", "/platform/accounts/users/"+u.user.ID+"/reset-password", map[string]bool{}, &link)
	in := linkInput(t, link.URL)
	delete(in, "org")
	in["password"] = "new password"
	e.h.client().must(204, "POST", "/auth/reset-password", in, nil)
	u.password = "new password"
	anon := e.h.client()
	ch := e.first(t, anon, u)
	if signedIn(t, anon) {
		t.Fatal("reset removed the second factor")
	}
	anon.must(200, "POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "recovery_code": u.codes[0]}, nil)
}

func TestTwoFactorAdminReset(t *testing.T) {
	e := newTFEnv(t)
	w := setupWorld(t, e.h)
	h := e.h
	u, _ := e.userWithTwoFactor(t, "lost@example.com", "password-1")
	plain := h.createUser("plain@example.com", "password-2")
	other := h.login(plain.Email, "password-2")

	var list struct {
		Items []struct {
			ID        string `json:"id"`
			TwoFactor bool   `json:"two_factor"`
		} `json:"items"`
	}
	w.owner.must(200, "GET", "/platform/accounts/users", nil, &list)
	got := map[string]bool{}
	for _, it := range list.Items {
		got[it.ID] = it.TwoFactor
	}
	if !got[u.user.ID] || got[plain.ID] || len(got) < 3 {
		t.Fatalf("two_factor flags = %v", got)
	}

	path := "/platform/accounts/users/" + u.user.ID + "/two-factor"
	// Not an admin.
	other.must(403, "DELETE", path, nil, nil)
	w.owner.must(404, "DELETE", "/platform/accounts/users/"+plain.ID+"/two-factor", nil, nil) // nothing to reset
	w.owner.must(404, "DELETE", "/platform/accounts/users/usr_doesnotexist/two-factor", nil, nil)
	// A stale admin session must re-authenticate first.
	e.clk.add(auth11)
	if r := w.owner.do("DELETE", path, nil); r.status != 403 || r.errCode() != "reauth_required" {
		t.Fatalf("stale: %d %s", r.status, r.body)
	}
	w.owner.must(200, "POST", "/account/reauth", map[string]string{"password": "correct horse battery"}, nil)
	w.owner.must(204, "DELETE", path, nil, nil)
	assertAudit(t, h, "platform.user.two_factor.reset")
	// The user signs in with the password alone, and the codes are gone.
	h.login(u.user.Email, u.password)
	if n, _ := h.db.System().RecoveryCodesRemaining(context.Background(), u.user.ID); n != 0 {
		t.Fatalf("recovery codes survive: %d", n)
	}
	// An admin resets their own through Account → Security, with the code, not this route.
	var me struct {
		User core.User `json:"user"`
	}
	w.owner.must(200, "GET", "/me", nil, &me)
	w.owner.must(409, "DELETE", "/platform/accounts/users/"+me.User.ID+"/two-factor", nil, nil)
}

// SSO is trusted as the identity provider's own multi-factor sign-in: an SSO login of an
// account with two-factor on is not asked for a code (docs/API.md "Two-factor authentication").
func TestTwoFactorSSOSignInIsTrusted(t *testing.T) {
	e := newSSOEnv(t)
	// Linking an identity needs a code once two-factor is on (TestTwoFactorGatesAccountChanges),
	// so it is linked first here.
	e.link(t, e.admin)
	var start struct{ Secret string }
	e.admin.must(200, "POST", "/account/two-factor/totp/start", map[string]string{}, &start)
	secret, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(start.Secret)
	e.admin.must(200, "POST", "/account/two-factor/totp/enable", map[string]string{"code": auth.TOTPCode(secret, auth.TOTPStep(time.Now()))}, nil)

	b := e.browser(e.h.client())
	if final := e.signIn(t, b); final != "/o/x/projects" {
		t.Fatalf("sso sign-in: %s", final)
	}
	if !signedIn(t, b) {
		t.Fatal("SSO sign-in did not give a session")
	}
	// The password of the same account still needs the code.
	pw := e.h.client()
	var ch tfChallenge
	pw.must(200, "POST", "/auth/login", map[string]string{"email": "admin@example.com", "password": "password-1"}, &ch)
	if !ch.Required || signedIn(t, pw) {
		t.Fatalf("password login skipped two-factor: %+v", ch)
	}
}

// A passkey is two factors by itself (the device plus user verification), so passkey sign-in
// does not ask for a code either.
func TestTwoFactorPasskeySignInSatisfiesIt(t *testing.T) {
	h := localhostHarness(t)
	c := setupAdmin(t, h, "pk@example.com", "password-1")
	a := newAuthenticator(t, h.srv.URL)
	registerPasskey(t, c, a, "Laptop")
	var start struct{ Secret string }
	c.must(200, "POST", "/account/two-factor/totp/start", map[string]string{}, &start)
	secret, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(start.Secret)
	c.must(200, "POST", "/account/two-factor/totp/enable", map[string]string{"code": auth.TOTPCode(secret, auth.TOTPStep(time.Now()))}, nil)

	b := h.client()
	var begin flowResp
	b.must(200, "POST", "/auth/passkey/begin", map[string]any{"conditional": true}, &begin)
	var out struct {
		User core.User `json:"user"`
	}
	b.must(200, "POST", "/auth/passkey/finish", map[string]any{"flow": begin.Flow, "credential": a.get(t, begin.Options)}, &out)
	if out.User.Email != "pk@example.com" || !signedIn(t, b) {
		t.Fatalf("passkey sign-in: %+v", out)
	}
	// ... while the password route is a two-step sign-in.
	pw := h.client()
	var ch tfChallenge
	pw.must(200, "POST", "/auth/login", map[string]string{"email": "pk@example.com", "password": "password-1"}, &ch)
	if !ch.Required {
		t.Fatal("password login skipped two-factor")
	}
}

func TestTwoFactorBearerTokensRefused(t *testing.T) {
	// Account settings never answer an OAuth bearer (session-only routes, oauth_test.go); this
	// pins the two-factor ones, which a bearer holder could otherwise use to lock the user out.
	for _, key := range []string{"POST /account/two-factor/totp/start", "POST /account/two-factor/totp/enable",
		"POST /account/two-factor/disable", "POST /account/two-factor/recovery-codes", "DELETE /platform/accounts/users/{user}/two-factor", "POST /auth/login/2fa"} {
		if !sessionOnly[key] {
			t.Errorf("%s is not session-only", key)
		}
	}
}

// Two-factor is not bypassed by the changes that add a way in: with it on, the password step-up
// alone does not change the password, add a passkey or link an SSO account.
func TestTwoFactorGatesAccountChanges(t *testing.T) {
	e := newTFEnv(t)
	setupWorld(t, e.h)
	u, c := e.userWithTwoFactor(t, "ada@example.com", "password-1")
	change := func(extra map[string]string) resp {
		body := map[string]string{"current_password": "password-1", "new_password": "password-2-new"}
		for k, v := range extra {
			body[k] = v
		}
		return c.do("POST", "/account/password", body)
	}
	if r := change(nil); r.status != 422 || r.errCode() != "two_factor_required" {
		t.Fatalf("no code: %d %s", r.status, r.body)
	}
	// 422 (never 401, which the web client reads as signed out) for a wrong code too.
	if r := change(map[string]string{"code": "000000"}); r.status != 422 {
		t.Fatalf("wrong code: %d %s", r.status, r.body)
	}
	e.h.login(u.user.Email, "password-1") // still the old password: needs the code, but it is the one that works
	// A wrong password never spends the code.
	code := e.fresh(u.secret)
	if r := c.do("POST", "/account/password", map[string]string{"current_password": "nope-nope", "new_password": "password-2-new", "code": code}); r.status != 422 {
		t.Fatalf("wrong password: %d %s", r.status, r.body)
	}
	c.must(200, "POST", "/account/password", map[string]string{"current_password": "password-1", "new_password": "password-2-new", "code": code}, nil)
	// A recovery code stands in, and using one is audited like at sign-in.
	c.must(200, "POST", "/account/password", map[string]string{"current_password": "password-2-new", "new_password": "password-3-new", "recovery_code": u.codes[0]}, nil)
	assertAudit(t, e.h, "user.two_factor.recovery.use")
	if r := c.do("POST", "/account/password", map[string]string{"current_password": "password-3-new", "new_password": "password-4-new", "recovery_code": u.codes[0]}); r.status != 422 {
		t.Fatalf("spent recovery code: %d %s", r.status, r.body)
	}
}

func TestTwoFactorGatesPasskeyRegistration(t *testing.T) {
	h := localhostHarness(t)
	c := setupAdmin(t, h, "pk@example.com", "password-1")
	var start struct{ Secret string }
	c.must(200, "POST", "/account/two-factor/totp/start", map[string]string{}, &start)
	secret, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(start.Secret)
	var enabled struct {
		Codes []string `json:"recovery_codes"`
	}
	c.must(200, "POST", "/account/two-factor/totp/enable", map[string]string{"code": auth.TOTPCode(secret, auth.TOTPStep(time.Now()))}, &enabled)

	a := newAuthenticator(t, h.srv.URL)
	if r := c.do("POST", "/account/passkeys/begin", nil); r.status != 422 || r.errCode() != "two_factor_required" {
		t.Fatalf("no code: %d %s", r.status, r.body)
	}
	if r := c.do("POST", "/account/passkeys/begin", map[string]string{"code": "000000"}); r.status != 422 {
		t.Fatalf("wrong code: %d %s", r.status, r.body)
	}
	var begin flowResp
	c.must(200, "POST", "/account/passkeys/begin", map[string]string{"recovery_code": enabled.Codes[0]}, &begin)
	c.must(201, "POST", "/account/passkeys/finish", map[string]any{"flow": begin.Flow, "name": "Laptop", "credential": a.create(t, begin.Options)}, nil)
	assertAudit(t, h, "user.two_factor.recovery.use")
}

func TestTwoFactorGatesSSOLink(t *testing.T) {
	e := newSSOEnv(t)
	var start struct{ Secret string }
	e.admin.must(200, "POST", "/account/two-factor/totp/start", map[string]string{}, &start)
	secret, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(start.Secret)
	var enabled struct {
		Codes []string `json:"recovery_codes"`
	}
	e.admin.must(200, "POST", "/account/two-factor/totp/enable", map[string]string{"code": auth.TOTPCode(secret, auth.TOTPStep(time.Now()))}, &enabled)
	if r := e.admin.do("POST", "/account/sso/oidc/link", map[string]string{"return_to": "/o/x/account"}); r.status != 422 || r.errCode() != "two_factor_required" {
		t.Fatalf("no code: %d %s", r.status, r.body)
	}
	var out struct{ URL string }
	e.admin.must(200, "POST", "/account/sso/oidc/link", map[string]string{"return_to": "/o/x/account", "recovery_code": enabled.Codes[0]}, &out)
	if out.URL == "" {
		t.Fatal("no provider URL")
	}
}

// An invitation accepted with a recovery code is audited like a sign-in with one, and a bad
// invitation never spends the code.
func TestTwoFactorInvitationRecoveryCode(t *testing.T) {
	e := newTFEnv(t)
	w := setupWorld(t, e.h)
	u, _ := e.userWithTwoFactor(t, "existing@example.com", "original password")
	var link accountLinkTest
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/invitations", map[string]string{"email": u.user.Email, "role": "viewer"}, &link)
	in := linkInput(t, link.URL)
	in["password"] = u.password
	in["recovery_code"] = u.codes[2]
	bad := linkInput(t, link.URL)
	bad["token"] = strings.Repeat("a", 43)
	bad["password"], bad["recovery_code"] = u.password, u.codes[2]
	if r := e.h.client().do("POST", "/auth/invitations/accept", bad); r.status != 404 {
		t.Fatalf("unknown invitation: %d %s", r.status, r.body)
	}
	e.h.client().must(200, "POST", "/auth/invitations/accept", in, nil)
	assertAudit(t, e.h, "user.two_factor.recovery.use")
}

// Only wrong codes count against the per-user limit: a person who signs in correctly many
// times in a window is never throttled, while the wrong ones still are.
func TestTwoFactorOnlyFailuresCount(t *testing.T) {
	e := newTFEnv(t)
	u, _ := e.userWithTwoFactor(t, "ada@example.com", "password-1")
	e.calm()
	for range totpAttemptLimit + 5 {
		c := e.h.client()
		ch := e.first(t, c, u)
		c.must(200, "POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": e.fresh(u.secret)}, nil)
	}
	// Failures do add up: the budget is gone after the limit's worth of them.
	e.calm()
	for range totpAttemptLimit {
		e.h.s.totpAttempts.allow("totp:"+u.user.ID, e.clk.now())
	}
	c := e.h.client()
	ch := e.first(t, c, u)
	if r := c.do("POST", "/auth/login/2fa", map[string]string{"challenge": ch.Challenge, "code": e.fresh(u.secret)}); r.status != 429 {
		t.Fatalf("over the limit: %d %s", r.status, r.body)
	}
}

// An over-long code at enrolment is an ordinary wrong-code answer (422), not the 401 the web
// client reads as a signed-out session.
func TestTwoFactorEnrollOverlongCode(t *testing.T) {
	e := newTFEnv(t)
	c := setupAdmin(t, e.h, "admin@example.com", "password-1")
	c.must(200, "POST", "/account/two-factor/totp/start", map[string]string{}, nil)
	if r := c.do("POST", "/account/two-factor/totp/enable", map[string]string{"code": strings.Repeat("1", 64)}); r.status != 422 {
		t.Fatalf("over-long code: %d %s", r.status, r.body)
	}
	if r := c.do("POST", "/account/two-factor/totp/enable", map[string]string{"code": "000000"}); r.status != 422 {
		t.Fatalf("wrong code: %d %s", r.status, r.body)
	}
}

// Recovery codes are stored under a key derived from the master key; codes issued before that
// (unkeyed hash) still work once.
func TestTwoFactorLegacyRecoveryCode(t *testing.T) {
	e := newTFEnv(t)
	u, c := e.userWithTwoFactor(t, "ada@example.com", "password-1")
	ctx := context.Background()
	// Swap one stored hash for the unkeyed form, as a pre-upgrade database would hold.
	norm, _ := auth.NormalizeRecoveryCode(u.codes[4])
	box := e.h.s.d.Secrets.(userSealer)
	if err := e.h.db.System().ReplaceRecoveryCodes(ctx, u.user.ID, [][]byte{auth.LegacyRecoveryCodeHash(u.user.ID, norm), auth.RecoveryCodeHash(box.RecoveryCodeKey(), u.user.ID, "0123456789ab")}); err != nil {
		t.Fatal(err)
	}
	c.must(204, "POST", "/account/two-factor/disable", map[string]string{"recovery_code": u.codes[4]}, nil)
}
