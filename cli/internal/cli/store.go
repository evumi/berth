package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	"golang.org/x/oauth2"
)

type credentials struct {
	Panel string        `json:"panel"`
	Token *oauth2.Token `json:"token"`
}

type store struct{ dir string }

func (s store) path(panel string) string {
	return filepath.Join(s.dir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(panel))))
}

// An OS lock covers the entire read/refresh/write transaction. Refresh-token reuse revokes
// the server grant, so independent CLI processes must never rotate the same token.
func (s store) lock(ctx context.Context, panel string) (func(), error) {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return nil, err
	}
	if err := privateDir(s.dir); err != nil {
		return nil, err
	}
	path := s.path(panel) + ".lock"
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	f.Close()
	l := flock.New(path)
	ok, err := l.TryLockContext(ctx, 50*time.Millisecond)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("credential lock canceled")
	}
	return func() { _ = l.Unlock(); _ = l.Close() }, nil
}

func (s store) read(panel string) (*credentials, error) {
	b, err := os.ReadFile(s.path(panel))
	if errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("not signed in; run berth login --panel <URL>")
	}
	if err != nil {
		return nil, err
	}
	b, err = unseal(b)
	if err != nil {
		return nil, errors.New("cannot decrypt credentials; use berth logout --local to reset")
	}
	var c credentials
	if json.Unmarshal(b, &c) != nil || c.Panel != panel || c.Token == nil || c.Token.AccessToken == "" {
		return nil, errors.New("invalid credentials; use berth logout --local to reset")
	}
	return &c, nil
}

func (s store) save(c *credentials) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	b, err = seal(b)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.dir, ".credentials-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), s.path(c.Panel))
}
