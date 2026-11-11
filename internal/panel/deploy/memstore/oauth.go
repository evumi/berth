package memstore

import (
	"context"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// The deploy tests never sign in with OAuth; grants are always "not found".

var errNoOAuth = fmt.Errorf("memstore keeps no oauth grants: %w", core.ErrNotFound)

func (s *system) CreateOAuthGrant(context.Context, *store.OAuthGrant) error { return errNoOAuth }
func (s *system) OAuthGrant(context.Context, string) (*store.OAuthGrant, error) {
	return nil, errNoOAuth
}
func (s *system) OAuthGrants(context.Context, string) ([]store.OAuthGrant, error) {
	return []store.OAuthGrant{}, nil
}
func (s *system) RevokeOAuthGrant(context.Context, string, string, time.Time) error {
	return errNoOAuth
}
func (s *system) RevokeUserOAuthGrants(context.Context, string, time.Time) error { return nil }
func (s *system) TouchOAuthGrant(context.Context, string, time.Time) error       { return errNoOAuth }
func (s *system) CreateOAuthTokens(context.Context, ...*store.OAuthToken) error  { return errNoOAuth }
func (s *system) OAuthToken(context.Context, []byte, time.Time) (*store.OAuthToken, error) {
	return nil, errNoOAuth
}
func (s *system) RotateOAuthRefresh(context.Context, []byte, time.Time, ...*store.OAuthToken) error {
	return errNoOAuth
}
func (s *system) DeleteOAuthToken(context.Context, []byte) error { return nil }
func (s *system) PurgeOAuthTokens(context.Context, time.Time) (int64, error) {
	return 0, nil
}
func (s *system) CreateOAuthClient(context.Context, *store.OAuthClient, int) error { return errNoOAuth }
func (s *system) OAuthClient(context.Context, string) (*store.OAuthClient, error) {
	return nil, errNoOAuth
}
func (s *system) TouchOAuthClient(context.Context, string, time.Time) error { return errNoOAuth }
func (s *system) PurgeOAuthClients(context.Context, time.Time) (int64, error) {
	return 0, nil
}
