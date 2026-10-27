package gitsrc

import (
	"bytes"
	"context"
	"testing"
)

func TestCloneStreamsRemoteProgressForBranchTagAndCommit(t *testing.T) {
	f := newFixture(t)
	first := f.commit(t, "first", map[string]string{"README": "first"})
	f.commit(t, "second", map[string]string{"README": "second"})
	if _, err := f.repo.CreateTag("v1", first, nil); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"main", "v1", first.String()} {
		t.Run(ref, func(t *testing.T) {
			var progress bytes.Buffer
			co, err := Clone(context.Background(), Options{
				URL: f.url(), Ref: ref, AllowLocal: true, TempDir: t.TempDir(), Progress: &progress,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer co.Close()
			if progress.Len() == 0 {
				t.Fatal("clone/fetch discarded the remote sideband progress")
			}
		})
	}
}
