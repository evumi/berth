package store

import (
	"maps"
	"time"
)

const WorkerHistoryLimit = 5

const (
	WorkerModeInline = "inline"
	WorkerModeGit    = "git"
	// WorkerModeApp keeps a whole framework project in the panel (copied from a template), editable
	// like inline files and built from berth.json like a Git Worker.
	WorkerModeApp = "app"
)

type WorkerFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// WorkerDocument is an immutable source snapshot. The draft points to one revision;
// publishing pins that revision, so later editor saves cannot change queued builds.
type WorkerDocument struct {
	OrgID        string            `json:"org_id"`
	ProjectID    string            `json:"project_id"`
	ServiceID    string            `json:"service_id"`
	Revision     string            `json:"revision"`
	Files        []WorkerFile      `json:"files"`
	Dependencies map[string]string `json:"dependencies"`
	Database     string            `json:"database"`
	// Mode is WorkerModeInline (editor files), WorkerModeGit (built from the service's repository;
	// Files and Dependencies are empty and the editor is read-only) or WorkerModeApp (a whole
	// project in Files, dependencies in its package.json).
	Mode      string    `json:"mode,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Lockfile  string    `json:"-"`
}

// KeepsLockfile reports whether next resolves to the same packages as cur, so a save may carry
// cur's pinned lockfile forward. An app declares them in package.json and its seed bun.lock.
func KeepsLockfile(cur, next *WorkerDocument) bool {
	if cur == nil || cur.Mode != next.Mode || !maps.Equal(cur.Dependencies, next.Dependencies) {
		return false
	}
	if next.Mode != WorkerModeApp {
		return true
	}
	for _, name := range []string{"package.json", "bun.lock"} {
		a, aok := fileContent(cur, name)
		b, bok := fileContent(next, name)
		if a != b || aok != bok {
			return false
		}
	}
	return true
}

func fileContent(d *WorkerDocument, name string) (string, bool) {
	for _, f := range d.Files {
		if f.Path == name {
			return f.Content, true
		}
	}
	return "", false
}
