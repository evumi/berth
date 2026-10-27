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
	s.once.Do(func() {
		path := filepath.Join(t.TempDir(), "schema.db")
		if s.err = initialize(path); s.err == nil {
			s.data, s.err = os.ReadFile(path)
		}
	})
	if s.err != nil {
		t.Fatal(s.err)
	}
	path := filepath.Join(t.TempDir(), "berth.db")
	if err := os.WriteFile(path, s.data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
