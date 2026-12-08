package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Passkeys (WebAuthn). The relying party is the hostname the panel is reached at, when that
// is one of the panel's own names or a loopback name (auth.PasskeyRP). Challenges live in
// single-use server-side flows; the browser only carries the flow id.

const (
	flowPasskeyLogin    = "passkey_login"
	flowPasskeyRegister = "passkey_register"
	flowPasskeyReauth   = "passkey_reauth"
	passkeyFlowTTL      = 5 * time.Minute
	maxPasskeys         = 20
	passkeyBodyLimit    = 64 << 10
)

type passkeyFlow struct {
	RPID    string               `json:"rp_id"`
	Session webauthn.SessionData `json:"session"`
}

var errPasskeyFailed = &Error{Status: http.StatusUnauthorized, Code: codeUnauthorized, Message: "passkey sign-in failed"}

func (s *server) passkeyRP(r *http.Request) (auth.RelyingParty, bool) {
	var hosts, origins []string
	if s.d.PanelURL != nil {
		hosts, origins = s.d.PanelURL.Hosts(), s.d.PanelURL.Origins()
	}
	if s.d.PanelHost != "" {
		hosts = append(hosts, s.d.PanelHost)
	}
	if s.d.PanelOrigin != "" {
		origins = append(origins, s.d.PanelOrigin)
	}
	return auth.PasskeyRP(r.Host, hosts, origins)
}

// relyingParty is passkeyRP plus the library instance, or a 503 explaining why.
func (s *server) relyingParty(r *http.Request) (auth.RelyingParty, *webauthn.WebAuthn, error) {
	rp, ok := s.passkeyRP(r)
	if !ok {
		return rp, nil, unavailable("passkeys on this address (open the panel by its domain, or http://localhost for local use)")
	}
	wa, err := rp.WebAuthn()
	return rp, wa, err
}

func (s *server) passkeyUser(ctx context.Context, u *core.User) (*auth.PasskeyUser, error) {
	handle, err := s.d.Store.System().WebAuthnHandle(ctx, u.ID, auth.NewWebAuthnHandle())
	if err != nil {
		return nil, err
	}
	keys, err := s.d.Store.System().Passkeys(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	return auth.NewPasskeyUser(handle, u.Email, u.Name, keys)
}

type passkeyFinishReq struct {
	Flow       string          `json:"flow"`
	Name       string          `json:"name"`
	Credential json.RawMessage `json:"credential"`
}

// ---- registration (signed in, recent authentication) ----

func (s *server) passkeyRegisterBegin(w http.ResponseWriter, r *http.Request) {
	// With two-factor on the ceremony starts only with a code; finish needs the flow this
	// returns, which is bound to this session and user.
	var in secondFactor
	if err := decodeOptional(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.recentAuth(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	rp, wa, err := s.relyingParty(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx, u := r.Context(), s.user(r)
	pu, err := s.passkeyUser(ctx, u)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(pu.Passkeys) >= maxPasskeys {
		s.writeError(w, r, conflict("an account can have at most "+strconv.Itoa(maxPasskeys)+" passkeys"))
		return
	}
	if !s.requireTwoFactorCode(w, r, in) {
		return
	}
	creation, sess, err := wa.BeginRegistration(pu, webauthn.WithExclusions(pu.Descriptors()))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	id, err := s.putFlow(ctx, &store.AuthFlow{Kind: flowPasskeyRegister, UserID: u.ID, SessionHash: auth.SessionHashFrom(ctx)},
		passkeyFlowTTL, passkeyFlow{RPID: rp.ID, Session: *sess})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"flow": id, "options": creation})
}

func (s *server) passkeyRegisterFinish(w http.ResponseWriter, r *http.Request) {
	var in passkeyFinishReq
	if err := decode(w, r, &in, passkeyBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	name, err := validPasskeyName(in.Name)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.recentAuth(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx, u := r.Context(), s.user(r)
	var data passkeyFlow
	f, err := s.takeFlow(ctx, flowPasskeyRegister, in.Flow, &data)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if f.UserID != u.ID || subtle.ConstantTimeCompare(f.SessionHash, auth.SessionHashFrom(ctx)) != 1 {
		s.writeError(w, r, notFound("sign-in request"))
		return
	}
	rp, wa, err := s.relyingParty(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if rp.ID != data.RPID {
		s.writeError(w, r, invalid("credential", "the passkey was created for another address"))
		return
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(in.Credential)
	if err != nil {
		s.writeError(w, r, invalid("credential", "the passkey response could not be read"))
		return
	}
	pu, err := s.passkeyUser(ctx, u)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	cred, err := wa.CreateCredential(pu, data.Session, parsed)
	if err != nil {
		s.log.InfoContext(ctx, "passkey registration rejected", "user", u.ID, "err", err)
		s.writeError(w, r, invalid("credential", "the passkey could not be verified"))
		return
	}
	raw, transports, err := auth.PasskeyRecord(cred)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	p := &store.Passkey{ID: ids.New("pky"), UserID: u.ID, CredentialID: cred.ID, Name: name, RPID: rp.ID, Credential: raw,
		SignCount: cred.Authenticator.SignCount, Transports: transports, BackupEligible: cred.Flags.BackupEligible,
		BackupState: cred.Flags.BackupState, CreatedAt: s.now()}
	err = s.d.Store.Tx(ctx, func(st store.Store) error {
		keys, err := st.System().Passkeys(ctx, u.ID)
		if err != nil {
			return err
		}
		if len(keys) >= maxPasskeys {
			return conflict("an account can have at most " + strconv.Itoa(maxPasskeys) + " passkeys")
		}
		if err := st.System().CreatePasskey(ctx, p); err != nil {
			if errors.Is(err, core.ErrConflict) {
				return conflict("this passkey is already registered")
			}
			return err
		}
		return nil
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "user.passkey.add", "user:"+u.ID, map[string]any{"user_id": u.ID, "passkey_id": p.ID, "rp_id": rp.ID})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, viewPasskey(*p))
}

// ---- sign-in (public; discoverable credentials) ----

func (s *server) passkeyLoginBegin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Conditional bool `json:"conditional"`
	}
	if err := decodeOptional(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	_, wa, err := s.relyingParty(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// Starting is cheap and happens on every visit of the sign-in page (autofill); the login
	// limiter applies to the attempt itself (finish).
	if !s.allowFlowStart(w, r) {
		return
	}
	mediation := protocol.MediationDefault
	if in.Conditional {
		mediation = protocol.MediationConditional
	}
	assertion, sess, err := wa.BeginDiscoverableMediatedLogin(mediation, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	rp, _ := s.passkeyRP(r)
	id, err := s.putFlow(r.Context(), &store.AuthFlow{Kind: flowPasskeyLogin}, passkeyFlowTTL, passkeyFlow{RPID: rp.ID, Session: *sess})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"flow": id, "options": assertion})
}

// allowFlowStart bounds new sign-in flows (rows in auth_flows) per client.
func (s *server) allowFlowStart(w http.ResponseWriter, r *http.Request) bool {
	if ok, wait := s.flowStarts.allow(s.limiter.Client(r), s.now()); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many sign-in attempts; try again later"))
		return false
	}
	return true
}

// allowLogin applies the login limiter to key and writes the 429.
func (s *server) allowLogin(w http.ResponseWriter, r *http.Request, key string, known bool) bool {
	ok, wait := s.limiter.AllowLogin(r, key, known)
	if !ok {
		secs := max(int(wait.Round(time.Second)/time.Second), 1)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many login attempts; try again later"})
	}
	return ok
}

func (s *server) passkeyLoginFinish(w http.ResponseWriter, r *http.Request) {
	var in passkeyFinishReq
	if err := decode(w, r, &in, passkeyBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx := r.Context()
	var data passkeyFlow
	if _, err := s.takeFlow(ctx, flowPasskeyLogin, in.Flow, &data); err != nil {
		s.writeError(w, r, err)
		return
	}
	rp, wa, err := s.relyingParty(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(in.Credential)
	if err != nil || rp.ID != data.RPID {
		s.writeError(w, r, errPasskeyFailed)
		return
	}
	u, err := s.d.Store.System().UserByWebAuthnHandle(ctx, parsed.Response.UserHandle)
	if errors.Is(err, core.ErrNotFound) {
		// Count the failure against this client like an unknown email.
		if s.allowLogin(w, r, "passkey:unknown", false) {
			s.writeError(w, r, errPasskeyFailed)
		}
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	_, known := auth.VerifyDeviceToken(s.d.DeviceKey, auth.DeviceTokenFor(r, s.secure(r)), u.Email, s.now())
	if !s.allowLogin(w, r, u.Email, known) {
		return
	}
	pu, err := s.passkeyUser(ctx, u)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	_, cred, err := wa.ValidatePasskeyLogin(func(_, _ []byte) (webauthn.User, error) { return pu, nil }, data.Session, parsed)
	if err != nil {
		s.log.InfoContext(ctx, "passkey sign-in rejected", "user", u.ID, "err", err)
		s.writeError(w, r, errPasskeyFailed)
		return
	}
	if err := s.recordPasskeyUse(ctx, pu, cred); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.startSession(w, r, u); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.limiter.LoginSucceeded(r, u.Email)
	s.auditTarget(r.WithContext(auth.WithUser(ctx, u)), "user.login", "user:"+u.ID, map[string]any{"user_id": u.ID, "method": "passkey"})
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

// recordPasskeyUse stores the new counter and flags. A counter that went backwards means the
// authenticator may have been cloned: the assertion is refused.
func (s *server) recordPasskeyUse(ctx context.Context, pu *auth.PasskeyUser, cred *webauthn.Credential) error {
	p := pu.Stored(cred.ID)
	if p == nil {
		return errPasskeyFailed
	}
	if cred.Authenticator.CloneWarning {
		s.log.WarnContext(ctx, "passkey sign counter went backwards; refused", "user", p.UserID, "passkey", p.ID)
		return errPasskeyFailed
	}
	raw, _, err := auth.PasskeyRecord(cred)
	if err != nil {
		return err
	}
	p.Credential, p.SignCount, p.BackupState, p.LastUsedAt = raw, cred.Authenticator.SignCount, cred.Flags.BackupState, s.now()
	return s.d.Store.System().UpdatePasskeyUse(ctx, p)
}

// ---- step-up with a passkey (signed in) ----

func (s *server) reauthPasskeyBegin(w http.ResponseWriter, r *http.Request) {
	rp, wa, err := s.relyingParty(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx, u := r.Context(), s.user(r)
	pu, err := s.passkeyUser(ctx, u)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(pu.Passkeys) == 0 {
		s.writeError(w, r, conflict("you have no passkeys; use your password"))
		return
	}
	assertion, sess, err := wa.BeginLogin(pu, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	id, err := s.putFlow(ctx, &store.AuthFlow{Kind: flowPasskeyReauth, UserID: u.ID, SessionHash: auth.SessionHashFrom(ctx)},
		passkeyFlowTTL, passkeyFlow{RPID: rp.ID, Session: *sess})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"flow": id, "options": assertion})
}

func (s *server) reauthPasskeyFinish(w http.ResponseWriter, r *http.Request) {
	var in passkeyFinishReq
	if err := decode(w, r, &in, passkeyBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if !s.allowStepUp(w, r) {
		return
	}
	ctx, u := r.Context(), s.user(r)
	var data passkeyFlow
	f, err := s.takeFlow(ctx, flowPasskeyReauth, in.Flow, &data)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if f.UserID != u.ID || subtle.ConstantTimeCompare(f.SessionHash, auth.SessionHashFrom(ctx)) != 1 {
		s.writeError(w, r, notFound("sign-in request"))
		return
	}
	rp, wa, err := s.relyingParty(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(in.Credential)
	if err != nil || rp.ID != data.RPID {
		s.writeError(w, r, invalid("credential", "the passkey could not be verified"))
		return
	}
	pu, err := s.passkeyUser(ctx, u)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	cred, err := wa.ValidateLogin(pu, data.Session, parsed)
	if err != nil {
		s.log.InfoContext(ctx, "passkey step-up rejected", "user", u.ID, "err", err)
		s.writeError(w, r, invalid("credential", "the passkey could not be verified"))
		return
	}
	if err := s.recordPasskeyUse(ctx, pu, cred); err != nil {
		s.writeError(w, r, invalid("credential", "the passkey could not be verified"))
		return
	}
	if err := s.markAuthenticated(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reauth_until": s.reauthUntil(ctx)})
}
