package store

import "testing"

func TestKeepsLockfile(t *testing.T) {
	app := func(pkg, lock, src string) *WorkerDocument {
		files := []WorkerFile{{Path: "package.json", Content: pkg}, {Path: "src/index.ts", Content: src}}
		if lock != "" {
			files = append(files, WorkerFile{Path: "bun.lock", Content: lock})
		}
		return &WorkerDocument{Mode: WorkerModeApp, Files: files, Dependencies: map[string]string{}}
	}
	inline := &WorkerDocument{Mode: WorkerModeInline, Dependencies: map[string]string{"zod": "3"}}
	cases := []struct {
		name      string
		cur, next *WorkerDocument
		want      bool
	}{
		{"first save", nil, app("{}", "l", "a"), false},
		{"app source edit", app("{}", "l", "a"), app("{}", "l", "b"), true},
		{"app package.json edit", app("{}", "l", "a"), app(`{"x":1}`, "l", "a"), false},
		{"app bun.lock edit", app("{}", "l", "a"), app("{}", "m", "a"), false},
		{"app bun.lock removed", app("{}", "l", "a"), app("{}", "", "a"), false},
		{"inline same dependencies", inline, &WorkerDocument{Mode: WorkerModeInline, Dependencies: map[string]string{"zod": "3"}}, true},
		{"inline new dependency", inline, &WorkerDocument{Mode: WorkerModeInline, Dependencies: map[string]string{"zod": "4"}}, false},
		{"mode change", inline, app("{}", "l", "a"), false},
	}
	for _, tc := range cases {
		if got := KeepsLockfile(tc.cur, tc.next); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}
