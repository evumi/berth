package config

import (
	"errors"
	"net/http"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
)

// Lookup implements configdoc.Source for the panel's public /v1/config: the token alone selects
// the environment (platform-wide hash lookup), and everything else is read through
// Org(token.OrgID) (rule 2).
func (s *Service) Lookup(r *http.Request, tok string) (string, configdoc.Snapshot, <-chan struct{}, error) {
	ctx := r.Context()
	t, err := s.Store.System().ConfigTokenByHash(ctx, configdoc.HashToken(tok), s.now())
	if errors.Is(err, core.ErrNotFound) {
		return "", configdoc.Snapshot{}, nil, configdoc.ErrUnauthorized
	}
	if err != nil {
		return "", configdoc.Snapshot{}, nil, err
	}
	// Take the channel before reading, so a change between the read and the wait still wakes us.
	ch := s.notify.Wait(t.EnvironmentID)
	os := s.Store.Org(t.OrgID)
	if _, err := env(ctx, os, t.EnvironmentID); errors.Is(err, core.ErrNotFound) {
		return "", configdoc.Snapshot{}, nil, configdoc.ErrUnauthorized
	} else if err != nil {
		return "", configdoc.Snapshot{}, nil, err
	}
	d, err := os.ConfigDocument(ctx, t.EnvironmentID)
	if errors.Is(err, core.ErrNotFound) {
		d, err = empty(t.EnvironmentID), nil
	}
	if err != nil {
		return "", configdoc.Snapshot{}, nil, err
	}
	return t.EnvironmentID, configdoc.Snapshot{Version: d.Version, Digest: d.Digest, Doc: d.Document}, ch, nil
}

// PublicHandler serves /v1/config on the panel (local development and nodes without the
// node-local listener).
func (s *Service) PublicHandler() http.Handler {
	return &configdoc.Handler{Source: s, Limiter: &configdoc.Limiter{}}
}
