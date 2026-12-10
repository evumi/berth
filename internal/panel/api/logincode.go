package api

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	flowLoginCode    = "login_code"
	loginCodeTTL     = 10 * time.Minute
	loginCodeResend  = 60 * time.Second
	loginCodeMaxMiss = 5
)

var errBadCode = &Error{Status: http.StatusUnauthorized, Code: codeBadCode, Message: "the code is wrong or has expired"}

// loginCodeData is the flow's payload: the code's hash, never the code.
type loginCodeData struct {
	Hash     []byte `json:"hash"`
	Attempts int    `json:"attempts"`
}

// codeHash binds the code to the address so a leaked row cannot be tried against another
// account's flow.
func codeHash(email, code string) []byte {
	return auth.HashToken(email + "\x00" + code)
}

func loginCodeID(email string) []byte { return auth.HashToken("login-code:" + email) }

func (s *server) loginCodeSend(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	email := auth.NormalizeEmail(in.Email)
	if a, err := mail.ParseAddress(email); email == "" || len(email) > auth.MaxEmailLen || err != nil || a.Address != email {
		s.writeError(w, r, &Error{Status: http.StatusBadRequest, Code: codeInvalid, Message: "enter a valid email address", Field: "email"})
		return
	}
	if !s.allowFlowStart(w, r) {
		return
	}
	if s.d.Mail == nil || !s.d.Mail.Configured(r.Context()) {
		s.writeError(w, r, &Error{Status: http.StatusConflict, Code: codeEmailCodeUnavailable, Message: "sign-in by email code is not available"})
		return
	}
	// Keyed by address whether or not an account exists, so the answer never differs.
	if ok, wait := s.codeSends.allow(email, s.now()); !ok {
		s.writeError(w, r, rateLimited(w, wait, "a code was sent a moment ago; try again later"))
		return
	}
	u, uerr := s.d.Store.System().UserByEmail(r.Context(), email)
	if uerr != nil && !errors.Is(uerr, core.ErrNotFound) {
		s.writeError(w, r, uerr)
		return
	}
	// Unknown addresses do the same work except the write and the mail.
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	code := fmt.Sprintf("%06d", n.Int64())
	data, _ := json.Marshal(loginCodeData{Hash: codeHash(email, code)})
	if uerr == nil && !s.isDemoUser(u.ID) {
		sys, id := s.d.Store.System(), loginCodeID(email)
		// A new code replaces the old one; consuming ignores the expiry on purpose.
		if _, cerr := sys.ConsumeAuthFlow(r.Context(), flowLoginCode, id, time.Unix(0, 0)); cerr != nil && !errors.Is(cerr, core.ErrNotFound) {
			s.writeError(w, r, cerr)
			return
		}
		if perr := sys.PutAuthFlow(r.Context(), &store.AuthFlow{IDHash: id, Kind: flowLoginCode, UserID: u.ID, Data: data, ExpiresAt: s.now().Add(loginCodeTTL)}); perr != nil {
			s.writeError(w, r, perr)
			return
		}
		s.notifyAccount(u.Email, "Berth sign-in code: "+code+" / 登录验证码",
			loginCodeMail(code, s.now().Format(mailTimeFormat), s.requestOrigin(r)))
	}
	w.Header().Set("Cache-Control", "no-store")
	noContent(w)
}

func (s *server) loginCodeVerify(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
		Code  string `json:"code"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if len(in.Email) > auth.MaxEmailLen || len(in.Code) > 32 {
		s.writeError(w, r, errBadCode)
		return
	}
	email := auth.NormalizeEmail(in.Email)
	_, known := auth.VerifyDeviceToken(s.d.DeviceKey, auth.DeviceTokenFor(r, s.secure(r)), in.Email, s.now())
	if ok, wait := s.limiter.AllowLogin(r, in.Email, known); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(max(int(wait.Round(time.Second)/time.Second), 1)))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many login attempts; try again later"})
		return
	}
	sys, id := s.d.Store.System(), loginCodeID(email)
	// Consuming first makes every guess serial: a parallel burst finds nothing to try.
	f, err := sys.ConsumeAuthFlow(r.Context(), flowLoginCode, id, s.now())
	var data loginCodeData
	if err == nil && json.Unmarshal(f.Data, &data) != nil {
		err = core.ErrNotFound
	}
	if errors.Is(err, core.ErrNotFound) {
		subtle.ConstantTimeCompare(codeHash(email, in.Code), codeHash(email, "000000"))
		s.writeError(w, r, errBadCode)
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if subtle.ConstantTimeCompare(codeHash(email, strings.TrimSpace(in.Code)), data.Hash) != 1 {
		if data.Attempts+1 < loginCodeMaxMiss {
			data.Attempts++
			f.Data, _ = json.Marshal(data)
			// A conflict means a newer code was sent meanwhile; that one stands.
			if perr := sys.PutAuthFlow(r.Context(), f); perr != nil && !errors.Is(perr, core.ErrConflict) {
				s.writeError(w, r, perr)
				return
			}
		}
		s.writeError(w, r, errBadCode)
		return
	}
	u, err := sys.UserByID(r.Context(), f.UserID)
	if err != nil {
		s.writeError(w, r, errBadCode)
		return
	}
	// A mailbox is one factor, like a password: two-factor still asks for its code.
	if handled, err := s.challengeIfTwoFactor(w, r, u, "email_code"); err != nil {
		s.writeError(w, r, err)
		return
	} else if handled {
		return
	}
	if err := s.startSession(w, r, u); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.limiter.LoginSucceeded(r, in.Email)
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}
