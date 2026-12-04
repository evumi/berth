package gen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestValidReleaseTagStrictSemVer(t *testing.T) {
	valid := []string{
		"v0.0.0",
		"v0.3.3",
		"v1.2.3",
		"v10.20.30",
		"v0.2.2-rc.1",
		"v1.0.0-alpha.0",
		"v1.0.0-0a",
		"v1.0.0-rc.1-beta.2",
		" v0.4.0 ",
	}
	for _, tag := range valid {
		if !ValidReleaseTag(tag) {
			t.Errorf("ValidReleaseTag(%q) = false, want true", tag)
		}
	}

	invalid := []string{
		"",
		"dev",
		"vX.Y.Z",
		"v0.0.0-ci",
		"0.3.3",
		"v01.02.03",
		"v0.01.0",
		"v0.0.01",
		"v0.3.3-01",
		"v0.3.3-rc.01",
		"v0.3.3-",
		"v0.3.3-.",
		"v0.3.3-..",
		"v0.3.3-rc..1",
		"v0.3.3-rc.1.",
		"v0.3.3+build.1",
		"v0.3.3-rc.1+meta",
		"vpatch",
		"vminor",
		"vmajor",
		"vprerelease",
		"vfrom-git",
	}
	for _, tag := range invalid {
		if ValidReleaseTag(tag) {
			t.Errorf("ValidReleaseTag(%q) = true, want false", tag)
		}
	}
}

func TestSelectLatestReleaseTagSemVerOrdering(t *testing.T) {
	cases := []struct {
		name string
		tags []string
		want string
	}{
		{
			name: "stable beats prerelease of same version",
			tags: []string{"v0.2.2-rc.3", "v0.2.2-rc.2", "v0.2.2-rc.1", "v0.2.2"},
			want: "v0.2.2",
		},
		{
			name: "prerelease numeric ordering",
			tags: []string{"v0.2.2-alpha.2", "v0.2.2-alpha.10", "v0.2.2-rc.2", "v0.2.2-rc.3"},
			want: "v0.2.2-rc.3",
		},
		{
			name: "alpha.10 beats alpha.2",
			tags: []string{"v0.2.2-alpha.2", "v0.2.2-alpha.10"},
			want: "v0.2.2-alpha.10",
		},
		{
			name: "alphanumeric prerelease beats numeric",
			tags: []string{"v1.0.0-1", "v1.0.0-alpha"},
			want: "v1.0.0-alpha",
		},
		{
			name: "more prerelease identifiers beats fewer",
			tags: []string{"v1.0.0-alpha", "v1.0.0-alpha.1"},
			want: "v1.0.0-alpha.1",
		},
		{
			name: "stable preferred over newer prerelease",
			tags: []string{"v0.2.2", "v0.3.0-rc.1", "v0.1.9"},
			want: "v0.2.2",
		},
		{
			name: "highest major minor patch among stables",
			tags: []string{"v0.9.9", "v0.10.0", "v0.2.100"},
			want: "v0.10.0",
		},
		{
			name: "malformed tags ignored",
			tags: []string{"v01.02.03", "v0.3.3-..", "v0.3.3-", "v9.9.9+meta", "v0.0.0-ci", "v0.2.0"},
			want: "v0.2.0",
		},
		{
			name: "only malformed tags",
			tags: []string{"v01.02.03", "v0.3.3-..", "vpatch"},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := selectLatestReleaseTag(tc.tags); got != tc.want {
				t.Fatalf("selectLatestReleaseTag(%v) = %q, want %q", tc.tags, got, tc.want)
			}
		})
	}
}

func TestLatestGitReleaseTagInDirUsesSemVer(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	runGit("init")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")

	// Only prereleases + malformed tags (valid git ref names, invalid SemVer): must choose
	// v0.2.2-rc.3 > v0.2.2-alpha.10 > v0.2.2-alpha.2.
	for _, tag := range []string{"v0.2.2-alpha.2", "v0.2.2-alpha.10", "v0.2.2-rc.2", "v0.2.2-rc.3", "v01.02.03", "v0.3.3-", "v0.3.3-01", "v0.3.3+meta", "vpatch", "v0.0.0-ci"} {
		runGit("tag", tag)
	}
	if got := latestGitReleaseTagInDir(dir); got != "v0.2.2-rc.3" {
		t.Fatalf("prerelease-only repo: got %q, want v0.2.2-rc.3", got)
	}

	// Adding stable v0.2.2 must beat all v0.2.2-rc.* tags.
	runGit("tag", "v0.2.2")
	if got := latestGitReleaseTagInDir(dir); got != "v0.2.2" {
		t.Fatalf("with stable v0.2.2: got %q, want v0.2.2", got)
	}
}
