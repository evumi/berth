package store

import "time"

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
	CreatedAt    time.Time         `json:"created_at"`
	Lockfile     string            `json:"-"`
}
