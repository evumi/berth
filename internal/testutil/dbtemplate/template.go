// Package dbtemplate shares immutable schema bytes, never a live test database.
package dbtemplate

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// Template runs the real migrations once per test process. Every Clone gets a
// private file and reopens it through the normal store, including its durability
// settings. Migration tests should still open an empty database directly.
type Template struct {
	once sync.Once
	data []byte
	err  error
}

func (s *Template) Clone(t *testing.T, initialize func(string) error) string {
	t.Helper()
	return s.CloneTo(t, filepath.Join(t.TempDir(), "berth.db"), initialize)
}

// CloneTo is Clone with a caller-chosen path, for tests whose code under test
// derives other paths from the database location.
func (s *Template) CloneTo(t *testing.T, path string, initialize func(string) error) string {
	t.Helper()
	s.once.Do(func() {
		tmp := filepath.Join(t.TempDir(), "schema.db")
		if s.err = initialize(tmp); s.err == nil {
			s.data, s.err = os.ReadFile(tmp)
		}
	})
	if s.err != nil {
		t.Fatal(s.err)
	}
	if err := os.WriteFile(path, s.data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
