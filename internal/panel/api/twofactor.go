package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

// Optional TOTP two-factor sign-in (docs/API.md "Two-factor authentication").
//
// A password (or an emailed code) followed by a code from an authenticator app. A passkey
// already is two factors (possession plus user verification) and SSO delegates the second
// factor to the identity provider, so neither is asked for a code. Sessions are only issued
// by startSession; every first-factor-only path goes through challengeIfTwoFactor first.

const (
	flowLogin2FA = "login_2fa"
	// A challenge lives five minutes, can be answered once, and survives five wrong codes.
	twoFactorTTL      = 5 * time.Minute
	twoFactorMaxMiss  = 5
	totpSecretPurpose = "totp"
	// Wrong codes per user and window, across sign-in, enrolment and every other place a code
	// is checked. A person needs two or three; ten leaves room for typos. An attempt is
	// charged before it is checked (so parallel guesses cannot slip past) and given back when
	// the code was right, so only failures count. Someone who knows the password can still
	// spend the budget with wrong codes; what bounds that is the sign-in limiter in front of
	// it and the five misses a challenge survives, and the owner's way out is the window.
	totpAttemptLimit  = 10
	totpAttemptWindow = 15 * time.Minute

	codeTwoFactorRequired = "two_factor_required"
)

var errTwoFactorRequired = &Error{Status: http.StatusUnauthorized, Code: codeTwoFactorRequired, Message: "enter the code from your authenticator app or a recovery code"}

// userSealer is what the API needs from internal/panel/secrets to keep TOTP secrets
// (*secrets.Box satisfies it).
type userSealer interface {
	SealUserSecret(userID, purpose string, value []byte) (cipherText, nonce []byte, err error)
	OpenUserSecret(userID, purpose string, cipherText, nonce []byte) ([]byte, error)
	// RecoveryCodeKey is the HMAC key recovery codes are stored under.
	RecoveryCodeKey() []byte
}

func (s *server) sealer() (userSealer, error) {
	b, ok := s.d.Secrets.(userSealer)
	if !ok {
		return nil, unavailable("secrets")
	}
	return b, nil
}

// secondFactor is a code from the request: a six-digit TOTP code or a recovery code.
type secondFactor struct {
	Code         string `json:"code"`
	RecoveryCode string `json:"recovery_code"`
}

func (f secondFactor) empty() bool { return f.Code == "" && f.RecoveryCode == "" }

// twoFactorEnrollment is the user's confirmed enrollment, or nil when two-factor is off.
func (s *server) twoFactorEnrollment(ctx context.Context, userID string) (*store.TOTP, error) {
	t, err := s.d.Store.System().TOTP(ctx, userID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil || !t.Enabled {
		return nil, err
	}
	return t, nil
}

// errSecondFactorNeeded is what a signed-in change answers when two-factor is on and no code
// came with it: 422, not 401, which the web client reads as "signed out". The code tells the
// form to ask for one.
var errSecondFactorNeeded = &Error{Status: http.StatusUnprocessableEntity, Code: codeTwoFactorRequired, Field: "code", Message: "enter the code from your authenticator app or a recovery code"}

// allowSecondFactor charges one code attempt to the user (and, for a sign-in, to the client
// through the login limiter) and writes the 429 itself when there is no room left.
func (s *server) allowSecondFactor(w http.ResponseWriter, r *http.Request, u *core.User, signIn bool) bool {
	if signIn {
		_, known := auth.VerifyDeviceToken(s.d.DeviceKey, auth.DeviceTokenFor(r, s.secure(r)), u.Email, s.now())
		if ok, wait := s.limiter.AllowLogin(r, u.Email, known); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(max(int(wait.Round(time.Second)/time.Second), 1)))
			s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many login attempts; try again later"})
			return false
		}
	}
	if ok, wait := s.totpAttempts.allow("totp:"+u.ID, s.now()); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many code attempts; try again in a few minutes"))
		return false
	}
	return true
}

// checkSecondFactor verifies f against the user's enrollment and spends it: a TOTP step is
// recorded so it cannot be used again, a recovery code is used up. It returns "totp" or
// "recovery_code". errBadCode is a wrong, replayed or already used code; core.ErrNotFound
// means the user has two-factor off.
func (s *server) checkSecondFactor(ctx context.Context, u *core.User, f secondFactor) (string, error) {
	kind, err := s.verifySecondFactor(ctx, u, f)
	if !errors.Is(err, errBadCode) {
		// allowSecondFactor charged this attempt; only a wrong code keeps the charge.
		s.totpAttempts.refund("totp:" + u.ID)
	}
	return kind, err
}

func (s *server) verifySecondFactor(ctx context.Context, u *core.User, f secondFactor) (string, error) {
	t, err := s.twoFactorEnrollment(ctx, u.ID)
	if err != nil {
		return "", err
	}
	if t == nil {
		return "", core.ErrNotFound
	}
	sys := s.d.Store.System()
	switch {
	case f.Code != "" && f.RecoveryCode != "":
		return "", invalid("code", "send a code or a recovery code, not both")
	case f.Code != "":
		if len(f.Code) > 32 {
			return "", errBadCode
		}
		box, err := s.sealer()
		if err != nil {
			return "", err
		}
		secret, err := box.OpenUserSecret(u.ID, totpSecretPurpose, t.Secret, t.Nonce)
		if err != nil {
			return "", err
		}
		step, ok := auth.VerifyTOTP(secret, f.Code, s.now(), t.LastStep)
		if !ok {
			return "", errBadCode
		}
		// One compare-and-set: of two requests racing with the same code, one wins.
		if err := sys.AcceptTOTPStep(ctx, u.ID, step); errors.Is(err, core.ErrConflict) {
			return "", errBadCode
		} else if err != nil {
			return "", err
		}
		return "totp", nil
	case f.RecoveryCode != "":
		code, ok := auth.NormalizeRecoveryCode(f.RecoveryCode)
		if !ok || len(f.RecoveryCode) > 64 {
			return "", errBadCode
		}
		box, err := s.sealer()
		if err != nil {
			return "", err
		}
		// Codes issued before the hash was keyed are still honoured, once: the row is used
		// up on the spot, so nothing is rewritten.
		err = sys.UseRecoveryCode(ctx, u.ID, auth.RecoveryCodeHash(box.RecoveryCodeKey(), u.ID, code), s.now())
		if errors.Is(err, core.ErrNotFound) {
			err = sys.UseRecoveryCode(ctx, u.ID, auth.LegacyRecoveryCodeHash(u.ID, code), s.now())
		}
		if errors.Is(err, core.ErrNotFound) {
			return "", errBadCode
		} else if err != nil {
			return "", err
		}
		return "recovery_code", nil
	}
	return "", errTwoFactorRequired
}

// loginChallenge is the payload of a sign-in challenge. Fingerprint pins the password the
// first factor was checked against: a reset in between invalidates the challenge.
type loginChallenge struct {
	Method      string `json:"method"` // the first factor: "password" or "email_code"
	Fingerprint []byte `json:"fp"`
	Misses      int    `json:"misses"`
}

func passwordFingerprint(u *core.User) []byte { return auth.HashToken("pw:" + u.PasswordHash) }

// challengeIfTwoFactor answers a sign-in that proved only a first factor. With two-factor off
// it does nothing (handled false) and the caller starts the session. With it on, it answers
// with a single-use challenge and no cookies (handled true).
func (s *server) challengeIfTwoFactor(w http.ResponseWriter, r *http.Request, u *core.User, method string) (handled bool, err error) {
	t, err := s.twoFactorEnrollment(r.Context(), u.ID)
	if err != nil || t == nil {
		return false, err
	}
	tok, err := s.putFlow(r.Context(), &store.AuthFlow{Kind: flowLogin2FA, UserID: u.ID}, twoFactorTTL,
		loginChallenge{Method: method, Fingerprint: passwordFingerprint(u)})
	if err != nil {
		return false, err
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"two_factor_required": true,
		"challenge":           tok,
		"expires_in":          int(twoFactorTTL / time.Second),
		"methods":             []string{"totp", "recovery_code"},
	})
	return true, nil
}

// restoreChallenge puts a consumed challenge back after an attempt that must not count against
// it (rate limited) or that failed (misses incremented by the caller). The expiry is kept.
func (s *server) restoreChallenge(ctx context.Context, f *store.AuthFlow, data loginChallenge) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	f.Data = b
	if err := s.d.Store.System().PutAuthFlow(ctx, f); err != nil && !errors.Is(err, core.ErrConflict) {
		return err
	}
	return nil
}

// loginTwoFactor finishes a sign-in: POST /auth/login/2fa {challenge, code | recovery_code}.
func (s *server) loginTwoFactor(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Challenge string `json:"challenge"`
		secondFactor
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	var data loginChallenge
	// Consuming first makes every guess serial: a parallel burst finds nothing to try.
	f, err := s.takeFlow(ctx, flowLogin2FA, in.Challenge, &data)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	u, err := s.d.Store.System().UserByID(ctx, f.UserID)
	if errors.Is(err, core.ErrNotFound) || (err == nil && string(passwordFingerprint(u)) != string(data.Fingerprint)) {
		s.writeError(w, r, notFound("sign-in request"))
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if in.empty() {
		_ = s.restoreChallenge(ctx, f, data)
		s.writeError(w, r, errTwoFactorRequired)
		return
	}
	if !s.allowSecondFactor(w, r, u, true) {
		// Refused attempts do not use up the challenge.
		_ = s.restoreChallenge(ctx, f, data)
		return
	}
	kind, err := s.checkSecondFactor(ctx, u, in.secondFactor)
	switch {
	case errors.Is(err, core.ErrNotFound):
		// Two-factor was switched off meanwhile; the challenge is void, sign in again.
		s.writeError(w, r, notFound("sign-in request"))
		return
	case errors.Is(err, errBadCode):
		s.log.InfoContext(ctx, "two-factor code rejected", "user", u.ID)
		if data.Misses++; data.Misses < twoFactorMaxMiss {
			_ = s.restoreChallenge(ctx, f, data)
		}
		s.writeError(w, r, err)
		return
	case err != nil:
		if e, ok := errors.AsType[*Error](err); ok && e.Status < 500 {
			_ = s.restoreChallenge(ctx, f, data)
		}
		s.writeError(w, r, err)
		return
	}
	if err := s.startSession(w, r, u); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.limiter.LoginSucceeded(r, u.Email)
	ar := r.WithContext(auth.WithUser(ctx, u))
	s.auditTarget(ar, "user.login", "user:"+u.ID, map[string]any{"user_id": u.ID, "method": data.Method, "two_factor": kind})
	if kind == "recovery_code" {
		s.recoveryCodeUsed(ar, u)
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

// recoveryCodeUsed records that a recovery code was spent (audit, and a notice to the account's
// email) wherever one is accepted: sign-in, accepting an invitation, and the signed-in changes
// that ask for a second factor. r carries the user.
func (s *server) recoveryCodeUsed(r *http.Request, u *core.User) {
	ctx := r.Context()
	left, _ := s.d.Store.System().RecoveryCodesRemaining(ctx, u.ID)
	s.auditTarget(r, "user.two_factor.recovery.use", "user:"+u.ID, map[string]any{"user_id": u.ID, "remaining": left})
	s.notifyAccount(u.Email, "Berth · 恢复码已被使用 / A recovery code was used",
		twoFactorMail("recovery_used", s.now().Format(mailTimeFormat), left, s.securityURL(ctx, u.ID)))
}

// requireTwoFactorCode gates a signed-in change that adds a way in (a passkey, a linked SSO
// account) or renews the password: with two-factor on, the password step-up alone is not
// enough, because anyone holding a session and the password would otherwise add a way around the
// second factor. It is a no-op with two-factor off, and writes the error and returns false
// when the code is missing or wrong. A sign-in through SSO or a passkey skips the code by
// design (docs/API.md "Two-factor authentication"), which is why adding either needs one.
func (s *server) requireTwoFactorCode(w http.ResponseWriter, r *http.Request, f secondFactor) bool {
	ctx, u := r.Context(), s.user(r)
	t, err := s.twoFactorEnrollment(ctx, u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return false
	}
	if t == nil {
		return true
	}
	if f.empty() {
		s.writeError(w, r, errSecondFactorNeeded)
		return false
	}
	if !s.allowSecondFactor(w, r, u, false) {
		return false
	}
	kind, err := s.checkSecondFactor(ctx, u, f)
	if err != nil {
		s.writeSecondFactorError(w, r, err)
		return false
	}
	if kind == "recovery_code" {
		s.recoveryCodeUsed(r, u)
	}
	return true
}

// --- Account settings (session + CSRF; browser sessions only) -------------------------------

func (s *server) twoFactorRoutes(r chi.Router) {
	r.Post("/account/two-factor/totp/start", s.totpStart)
	r.Post("/account/two-factor/totp/enable", s.totpEnable)
	r.Post("/account/two-factor/disable", s.totpDisable)
	r.Post("/account/two-factor/recovery-codes", s.totpRegenerate)
}

type twoFactorView struct {
	Enabled bool `json:"enabled"`
	// Pending: an enrollment was started but not confirmed yet.
	Pending                bool       `json:"pending"`
	RecoveryCodesRemaining int        `json:"recovery_codes_remaining"`
	EnabledAt              *time.Time `json:"enabled_at"`
}

func (s *server) twoFactorStatus(ctx context.Context, userID string) (twoFactorView, error) {
	t, err := s.d.Store.System().TOTP(ctx, userID)
	if errors.Is(err, core.ErrNotFound) {
		return twoFactorView{}, nil
	}
	if err != nil {
		return twoFactorView{}, err
	}
	v := twoFactorView{Enabled: t.Enabled, Pending: !t.Enabled}
	if t.Enabled {
		at := t.EnabledAt
		v.EnabledAt = &at
		if v.RecoveryCodesRemaining, err = s.d.Store.System().RecoveryCodesRemaining(ctx, userID); err != nil {
			return v, err
		}
	}
	return v, nil
}

// totpIssuer names the service in the authenticator app: the panel host tells apart the
// accounts of someone who runs several panels.
func (s *server) totpIssuer() string {
	if h := s.panelHost(); h != "" {
		return "Berth (" + h + ")"
	}
	return "Berth"
}

func (s *server) totpStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if err := s.recentAuth(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	box, err := s.sealer()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx, u := r.Context(), s.user(r)
	cur, err := s.d.Store.System().UserByID(ctx, u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if t, err := s.twoFactorEnrollment(ctx, u.ID); err != nil {
		s.writeError(w, r, err)
		return
	} else if t != nil {
		s.writeError(w, r, conflict("two-factor authentication is already on"))
		return
	}
	secret, err := auth.NewTOTPSecret()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ct, nonce, err := box.SealUserSecret(u.ID, totpSecretPurpose, secret)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Store.System().BeginTOTP(ctx, &store.TOTP{UserID: u.ID, Secret: ct, Nonce: nonce, CreatedAt: s.now()}); err != nil {
		if errors.Is(err, core.ErrConflict) {
			err = conflict("two-factor authentication is already on")
		}
		s.writeError(w, r, err)
		return
	}
	issuer := s.totpIssuer()
	// The secret leaves the server only here, once per start; it is never logged or audited.
	writeJSON(w, http.StatusOK, map[string]any{
		"secret":  auth.TOTPSecretBase32(secret),
		"uri":     auth.TOTPURI(issuer, cur.Email, secret),
		"issuer":  issuer,
		"account": cur.Email,
		"digits":  auth.TOTPDigits,
		"period":  auth.TOTPPeriod,
	})
}

// newRecoveryCodes returns fresh codes and their hashes for userID.
func newRecoveryCodes(key []byte, userID string) (codes []string, hashes [][]byte, err error) {
	codes, err = auth.NewRecoveryCodes(auth.RecoveryCodeCount)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range codes {
		n, _ := auth.NormalizeRecoveryCode(c)
		hashes = append(hashes, auth.RecoveryCodeHash(key, userID, n))
	}
	return codes, hashes, nil
}

func (s *server) totpEnable(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if err := s.recentAuth(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	box, err := s.sealer()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx, u := r.Context(), s.user(r)
	t, err := s.d.Store.System().TOTP(ctx, u.ID)
	if errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, conflict("start two-factor setup first"))
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if t.Enabled {
		s.writeError(w, r, conflict("two-factor authentication is already on"))
		return
	}
	if !s.allowSecondFactor(w, r, u, false) {
		return
	}
	secret, err := box.OpenUserSecret(u.ID, totpSecretPurpose, t.Secret, t.Nonce)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// 422 for both a wrong and an absurd code: a 401 from a signed-in session reads as
	// "signed out" in the web client.
	step, ok := auth.VerifyTOTP(secret, in.Code, s.now(), 0)
	if !ok || len(in.Code) > 32 {
		s.writeError(w, r, &Error{Status: http.StatusUnprocessableEntity, Code: codeInvalid, Field: "code", Message: "that code is not right; check the time on your phone and try the next code"})
		return
	}
	s.totpAttempts.refund("totp:" + u.ID)
	codes, hashes, err := newRecoveryCodes(box.RecoveryCodeKey(), u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Store.System().EnableTOTP(ctx, u.ID, step, hashes, s.now()); err != nil {
		if errors.Is(err, core.ErrConflict) {
			err = conflict("two-factor authentication is already on")
		}
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "user.two_factor.enable", "user:"+u.ID, map[string]any{"user_id": u.ID})
	s.notifyAccount(u.Email, "Berth · 两步验证已开启 / Two-factor authentication was turned on",
		twoFactorMail("enabled", s.now().Format(mailTimeFormat), len(codes), s.securityURL(ctx, u.ID)))
	writeJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes})
}

// requireSecondFactor is the gate of the changes that weaken or renew two-factor: a recent
// authentication (the password or a passkey, see recentAuth) and a valid code of the current
// enrollment. It writes the error and returns false when either is missing.
func (s *server) requireSecondFactor(w http.ResponseWriter, r *http.Request) (secondFactor, bool) {
	var in secondFactor
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return in, false
	}
	w.Header().Set("Cache-Control", "no-store")
	if err := s.recentAuth(r); err != nil {
		s.writeError(w, r, err)
		return in, false
	}
	if in.empty() {
		s.writeError(w, r, invalid("code", "enter the code from your authenticator app or a recovery code"))
		return in, false
	}
	if !s.allowSecondFactor(w, r, s.user(r), false) {
		return in, false
	}
	return in, true
}

func (s *server) totpDisable(w http.ResponseWriter, r *http.Request) {
	in, ok := s.requireSecondFactor(w, r)
	if !ok {
		return
	}
	ctx, u := r.Context(), s.user(r)
	kind, err := s.checkSecondFactor(ctx, u, in)
	if err != nil {
		s.writeSecondFactorError(w, r, err)
		return
	}
	if err := s.d.Store.System().DisableTOTP(ctx, u.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "user.two_factor.disable", "user:"+u.ID, map[string]any{"user_id": u.ID, "with": kind})
	s.notifyAccount(u.Email, "Berth · 两步验证已关闭 / Two-factor authentication was turned off",
		twoFactorMail("disabled", s.now().Format(mailTimeFormat), 0, s.securityURL(ctx, u.ID)))
	noContent(w)
}

func (s *server) totpRegenerate(w http.ResponseWriter, r *http.Request) {
	in, ok := s.requireSecondFactor(w, r)
	if !ok {
		return
	}
	ctx, u := r.Context(), s.user(r)
	if _, err := s.checkSecondFactor(ctx, u, in); err != nil {
		s.writeSecondFactorError(w, r, err)
		return
	}
	box, err := s.sealer()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	codes, hashes, err := newRecoveryCodes(box.RecoveryCodeKey(), u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Store.System().ReplaceRecoveryCodes(ctx, u.ID, hashes); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "user.two_factor.recovery.regenerate", "user:"+u.ID, map[string]any{"user_id": u.ID})
	s.notifyAccount(u.Email, "Berth · 恢复码已重新生成 / Your recovery codes were regenerated",
		twoFactorMail("recovery_new", s.now().Format(mailTimeFormat), len(codes), s.securityURL(ctx, u.ID)))
	writeJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes})
}

// writeSecondFactorError maps checkSecondFactor's errors for the account routes. "Not enrolled"
// is a conflict (the sign-in routes treat it as a void challenge). A wrong code is 422, never
// 401: the web client treats a 401 from a signed-in session as "signed out" and leaves the page.
func (s *server) writeSecondFactorError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, core.ErrNotFound) {
		err = conflict("two-factor authentication is not on")
	} else if errors.Is(err, errBadCode) {
		err = invalid("code", "the code is wrong or has expired")
	}
	s.writeError(w, r, err)
}

// --- Platform administrators ------------------------------------------------------------------

// resetUserTwoFactor turns off another user's two-factor sign-in (a lost device without
// recovery codes): DELETE /platform/accounts/users/{user}/two-factor. It needs the admin's own
// recent authentication, is audited, and the user is told by mail. An admin cannot use it on
// themselves, where the current code is required (Account → Security).
func (s *server) resetUserTwoFactor(w http.ResponseWriter, r *http.Request) {
	if !s.allowAccountAdmin(w, r) {
		return
	}
	if err := s.recentAuth(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx := r.Context()
	target, err := s.d.Store.System().UserByID(ctx, chi.URLParam(r, "user"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if target.ID == s.user(r).ID {
		s.writeError(w, r, conflict("turn off your own two-factor authentication in Account → Security"))
		return
	}
	if err := s.d.Store.System().DisableTOTP(ctx, target.ID); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			err = notFound("two-factor enrollment")
		}
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "platform.user.two_factor.reset", "user:"+target.ID, map[string]any{"user_id": target.ID})
	s.notifyAccount(target.Email, "Berth · 两步验证已被管理员重置 / An administrator reset your two-factor authentication",
		twoFactorMail("reset", s.now().Format(mailTimeFormat), 0, s.securityURL(ctx, target.ID)))
	noContent(w)
}

// platformUserView is a row of the platform's user list: the user plus whether they use
// two-factor sign-in, so the reset action is offered only where it applies.
type platformUserView struct {
	*core.User
	TwoFactor bool `json:"two_factor"`
}

func (s *server) viewPlatformUsers(ctx context.Context, users []core.User) ([]platformUserView, error) {
	ids := make([]string, len(users))
	for i := range users {
		ids[i] = users[i].ID
	}
	on, err := s.d.Store.System().TOTPEnabledUsers(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]platformUserView, len(users))
	for i := range users {
		out[i] = platformUserView{User: &users[i], TwoFactor: on[users[i].ID]}
	}
	return out, nil
}
