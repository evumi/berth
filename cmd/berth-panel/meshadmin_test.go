package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProgramSHA256(t *testing.T) {
	path := filepath.Join(t.TempDir(), "berth-panel")
	write := func(name, content string, at time.Time) {
		t.Helper()
		if err := os.WriteFile(name, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(name, at, at); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	write(path, "one", at)
	sum := programSHA256(path)
	get := func() string {
		t.Helper()
		s, err := sum()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := get()
	if want, _ := fileSHA256(path); first != want {
		t.Fatalf("%s, want %s", first, want)
	}
	write(path, "two", at) // the same file, size and time: not read again
	if get() != first {
		t.Fatal("hashed again")
	}
	next := path + ".new"
	write(next, "two", at) // an upgrade puts another file there
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	if want, _ := fileSHA256(path); get() != want {
		t.Fatal("a replaced program has the old digest")
	}
	write(path, "six", at.Add(time.Minute))
	if want, _ := fileSHA256(path); get() != want {
		t.Fatal("a changed program has the old digest")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := sum(); err == nil {
		t.Fatal("no error without the program")
	}
}
