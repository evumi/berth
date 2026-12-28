package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"golang.org/x/oauth2"
)

type credentials struct {
	Panel string        `json:"panel"`
	Token *oauth2.Token `json:"token"`
	// GrantID names the panel grant behind Token, so a login replacing this sign-in can tell
	// whether another login switched it meanwhile. Empty in credentials saved before it existed.
	GrantID string `json:"grant_id,omitempty"`
	// Persisted OAuth endpoints (validated against Panel origin) avoid an extra OIDC discovery
	// round-trip on every refresh or logout.
	TokenEndpoint      string `json:"token_endpoint,omitempty"`
	RevocationEndpoint string `json:"revocation_endpoint,omitempty"`
}

type store struct {
	dir string
	// token overrides saved OAuth credentials when set (BERTH_TOKEN for headless CI).
	token string
}

func (s store) path(panel string) string {
	return filepath.Join(s.dir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(panel))))
}

var (
	errNoSavedPanel   = errors.New("no saved panel; run berth login --panel <URL>")
	errMultiplePanels = errors.New("multiple saved panels; run berth panel list, then berth panel use <URL> once to save a default")
)

func (s store) savedPanel() (string, error) {
	panels, err := s.savedPanels()
	if err != nil {
		return "", err
	}
	switch len(panels) {
	case 0:
		return "", errNoSavedPanel
	case 1:
		return panels[0], nil
	default:
		return "", errMultiplePanels
	}
}

func (s store) savedPanels() ([]string, error) {
	if err := privateDir(s.dir); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	entries, err := os.ReadDir(s.dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var panels []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		hash, err := hex.DecodeString(strings.TrimSuffix(name, ".json"))
		if err != nil || len(hash) != sha256.Size {
			continue
		}
		path := filepath.Join(s.dir, name)
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		b, err = unseal(b)
		var c credentials
		if err != nil || json.Unmarshal(b, &c) != nil {
			return nil, errors.New("cannot read saved panel; use --panel <URL> with berth logout --local to reset credentials")
		}
		panel, err := normalizePanel(c.Panel)
		if err != nil || panel != c.Panel || s.path(panel) != path || c.Token == nil || c.Token.AccessToken == "" {
			return nil, errors.New("invalid saved panel; use --panel <URL> with berth logout --local to reset credentials")
		}
		panels = append(panels, panel)
	}
	sort.Strings(panels)
	return panels, nil
}

// An OS lock covers the entire read/refresh/write transaction. Refresh-token reuse revokes
// the server grant, so independent CLI processes must never rotate the same token.
func (s store) lock(ctx context.Context, panel string) (func(), error) {
	return s.lockFile(ctx, s.path(panel)+".lock")
}

func (s store) lockFile(ctx context.Context, path string) (func(), error) {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return nil, err
	}
	if err := privateDir(s.dir); err != nil {
		return nil, err
	}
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
	if err := s.writeFile(s.path(c.Panel), b); err != nil {
		return err
	}
	updateTokenCache(s, c.Panel, c.Token)
	return nil
}

func (s store) writeFile(path string, b []byte) error {
	f, err := os.CreateTemp(s.dir, ".berth-*")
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
	return os.Rename(f.Name(), path)
}
