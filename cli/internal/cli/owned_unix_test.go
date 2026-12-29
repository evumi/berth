//go:build unix

package cli

import (
	"os"
	"testing"
)

func TestLinkFilesOfOtherUsersAreIgnored(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root owns the file this compares with")
	}
	other, err := os.Lstat("/etc/passwd")
	if err != nil {
		t.Skip(err)
	}
	own, err := os.Lstat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if ownedByUser(other) || !ownedByUser(own) {
		t.Fatalf("root's file own = %v, temp dir own = %v", ownedByUser(other), ownedByUser(own))
	}
}
