package auth

import (
	"errors"
	"time"
)

// StepUpWindow is how recent a sign-in or re-authentication must be before a session may
// change the account's credentials (email, password, passkeys, SSO bindings).
const StepUpWindow = 10 * time.Minute

// ErrReauthRequired asks the client to re-authenticate (password or passkey) and retry.
var ErrReauthRequired = errors.New("recent authentication required")

// RecentlyAuthenticated reports whether authAt is within StepUpWindow of now. A time in the
// future beyond clock skew is not trusted.
func RecentlyAuthenticated(authAt, now time.Time) bool {
	if authAt.IsZero() || authAt.After(now.Add(time.Minute)) {
		return false
	}
	return now.Sub(authAt) <= StepUpWindow
}
