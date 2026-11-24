package memstore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// The deploy tests never manage account credentials beyond a password; passkeys, SSO and
// sign-in flows are always empty, and step-up time is the session's existence.

var errNoAccountSecurity = fmt.Errorf("memstore keeps no passkeys or sso identities: %w", core.ErrNotFound)

func (s *system) UpdateUserEmail(_ context.Context, userID, email string) error {
	st := s.st()
	st.mu.Lock()
	defer st.mu.Unlock()
	u, ok := st.users[userID]
	if !ok {
		return notFound("user", userID)
	}
	u.Email = email
	return nil
}
func (s *system) HasPendingInvitation(_ context.Context, email string, at time.Time) (bool, error) {
	st := s.st()
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, i := range st.invitations {
		if strings.EqualFold(i.Email, strings.TrimSpace(email)) && i.Status == "pending" && i.ExpiresAt.After(at) {
			return true, nil
		}
	}
	return false, nil
}
func (s *system) UpdateUserName(_ context.Context, userID, name string) error {
	st := s.st()
	st.mu.Lock()
	defer st.mu.Unlock()
	u, ok := st.users[userID]
	if !ok {
		return notFound("user", userID)
	}
	u.Name = name
	return nil
}
func (s *system) ChangePassword(_ context.Context, userID, oldHash, newHash string, _ []byte, _ bool, _ time.Time) error {
	st := s.st()
	st.mu.Lock()
	defer st.mu.Unlock()
	u, ok := st.users[userID]
	if !ok || u.PasswordHash != oldHash {
		return fmt.Errorf("password changed meanwhile: %w", core.ErrConflict)
	}
	u.PasswordHash = newHash
	return nil
}
func (s *system) SessionAuthAt(context.Context, []byte) (time.Time, error) {
	return time.Time{}, errNoAccountSecurity
}
func (s *system) MarkSessionAuthenticated(context.Context, []byte, time.Time) error { return nil }
func (s *system) WebAuthnHandle(_ context.Context, _ string, candidate []byte) ([]byte, error) {
	return candidate, nil
}
func (s *system) UserByWebAuthnHandle(context.Context, []byte) (*core.User, error) {
	return nil, errNoAccountSecurity
}
func (s *system) Passkeys(context.Context, string) ([]store.Passkey, error) {
	return []store.Passkey{}, nil
}
func (s *system) CreatePasskey(context.Context, *store.Passkey) error { return errNoAccountSecurity }
func (s *system) RenamePasskey(context.Context, string, string, string) error {
	return errNoAccountSecurity
}
func (s *system) DeletePasskey(context.Context, string, string) error    { return errNoAccountSecurity }
func (s *system) UpdatePasskeyUse(context.Context, *store.Passkey) error { return errNoAccountSecurity }
func (s *system) SSOIdentities(context.Context, string) ([]store.SSOIdentity, error) {
	return []store.SSOIdentity{}, nil
}
func (s *system) SSOIdentityBySubject(context.Context, string, string, string) (*store.SSOIdentity, error) {
	return nil, errNoAccountSecurity
}
func (s *system) CreateSSOIdentity(context.Context, *store.SSOIdentity) error {
	return errNoAccountSecurity
}
func (s *system) DeleteSSOIdentity(context.Context, string, string) error {
	return errNoAccountSecurity
}
func (s *system) TouchSSOIdentity(context.Context, string, time.Time) error {
	return errNoAccountSecurity
}
func (s *system) PutAuthFlow(context.Context, *store.AuthFlow) error { return errNoAccountSecurity }
func (s *system) ConsumeAuthFlow(context.Context, string, []byte, time.Time) (*store.AuthFlow, error) {
	return nil, errNoAccountSecurity
}

// Two-factor sign-in is likewise unused by the deploy tests: nobody ever has it enabled.
var errNoTOTP = fmt.Errorf("memstore keeps no two-factor enrollments: %w", core.ErrNotFound)

func (s *system) TOTP(context.Context, string) (*store.TOTP, error)            { return nil, errNoTOTP }
func (s *system) BeginTOTP(context.Context, *store.TOTP) error                 { return errNoTOTP }
func (s *system) DisableTOTP(context.Context, string) error                    { return errNoTOTP }
func (s *system) AcceptTOTPStep(context.Context, string, int64) error          { return errNoTOTP }
func (s *system) ReplaceRecoveryCodes(context.Context, string, [][]byte) error { return errNoTOTP }
func (s *system) EnableTOTP(context.Context, string, int64, [][]byte, time.Time) error {
	return errNoTOTP
}
func (s *system) UseRecoveryCode(context.Context, string, []byte, time.Time) error { return errNoTOTP }
func (s *system) RecoveryCodesRemaining(context.Context, string) (int, error)      { return 0, nil }
func (s *system) TOTPEnabledUsers(context.Context, []string) (map[string]bool, error) {
	return map[string]bool{}, nil
}
