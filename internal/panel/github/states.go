package github

import (
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"sync"
	"time"
)

// States of the browser round trips through GitHub (create the app, install it, authorize the
// user). Each is 256 random bits, kept only in this process, bound to the user and the session
// that started the flow, valid for a short time and accepted once. A panel restart forgets
// them; the user then starts the flow again.

// StateKind names the flow a state belongs to; a state of one flow is never accepted by another.
type StateKind string

const (
	StateManifest StateKind = "manifest"
	StateInstall  StateKind = "install"
	StateOAuth    StateKind = "oauth"
)

// State lifetimes. GitHub's manifest code itself lives an hour; picking repositories or naming
// the app should not take half of that.
var stateTTL = map[StateKind]time.Duration{
	StateManifest: 30 * time.Minute,
	StateInstall:  30 * time.Minute,
	StateOAuth:    10 * time.Minute,
}

// maxStates bounds memory: issuing past it drops the oldest pending states.
const maxStates = 4096

// ErrState wraps every rejection of a state (unknown, expired, used, another user or session,
// another flow). The API maps it to 422 field "state".
var ErrState = errors.New("the GitHub link is invalid, expired or already used; start again from Berth")

// Pending is what a state remembers about the flow that issued it.
type Pending struct {
	Kind    StateKind
	UserID  string
	Session []byte // hash of the session cookie (auth.SessionHashFrom)
	OrgID   string // the Berth org the flow returns to (and connects, for install and oauth)
	// ReturnTo is a panel path validated by the caller before it was stored.
	ReturnTo       string
	InstallationID int64 // oauth: the installation being verified
	Manifest       *ManifestRequest
	// Form is what the browser posts to GitHub (manifest flow).
	Form   *ManifestStart
	Issued time.Time
}

type stateStore struct {
	mu  sync.Mutex
	now func() time.Time
	m   map[string]Pending
}

func newStateStore(now func() time.Time) *stateStore {
	if now == nil {
		now = time.Now
	}
	return &stateStore{now: now, m: map[string]Pending{}}
}

// issue stores p and returns its state.
func (s *stateStore) issue(p Pending) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	tok := base64.RawURLEncoding.EncodeToString(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	p.Issued = now
	p.Session = append([]byte(nil), p.Session...)
	s.pruneLocked(now)
	for len(s.m) >= maxStates {
		var oldest string
		var at time.Time
		for k, v := range s.m {
			if oldest == "" || v.Issued.Before(at) {
				oldest, at = k, v.Issued
			}
		}
		delete(s.m, oldest)
	}
	s.m[tok] = p
	return tok
}

func (s *stateStore) pruneLocked(now time.Time) {
	for k, v := range s.m {
		if now.Sub(v.Issued) > stateTTL[v.Kind] {
			delete(s.m, k)
		}
	}
}

// consume returns the pending flow of tok when it is of kind, unexpired and was issued to the
// same user and session, and forgets it. A state presented by another user or session stays
// valid for its owner (it is not consumed), but is refused.
func (s *stateStore) consume(tok string, kind StateKind, userID string, session []byte) (Pending, error) {
	if tok == "" || len(tok) > 128 {
		return Pending{}, ErrState
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	p, ok := s.m[tok]
	if !ok {
		return Pending{}, ErrState
	}
	if now.Sub(p.Issued) > stateTTL[p.Kind] || p.Issued.After(now.Add(time.Minute)) {
		delete(s.m, tok)
		return Pending{}, ErrState
	}
	if p.Kind != kind || !hmac.Equal([]byte(p.UserID), []byte(userID)) || len(session) == 0 || !hmac.Equal(p.Session, session) {
		return Pending{}, ErrState
	}
	delete(s.m, tok)
	return p, nil
}

// peek returns the pending flow of tok without consuming it, only to its own user and session.
func (s *stateStore) peek(tok, userID string, session []byte) (Pending, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.m[tok]
	if !ok || len(session) == 0 || !hmac.Equal([]byte(p.UserID), []byte(userID)) || !hmac.Equal(p.Session, session) ||
		s.now().Sub(p.Issued) > stateTTL[p.Kind] {
		return Pending{}, false
	}
	return p, true
}
