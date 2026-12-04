package gen

import (
	"cmp"
	"context"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultReleasePlaceholder is kept only when no release tag is available at build time.
const DefaultReleasePlaceholder = "vX.Y.Z"

// releaseTagRE matches scripts/ci/publish-r2.py: strict SemVer 2.0.0 release tags with no
// leading zeros on numeric components, no empty/malformed prerelease identifiers, and no build metadata.
var releaseTagRE = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?$`)

type semverTag struct {
	raw   string
	major uint64
	minor uint64
	patch uint64
	pre   []string
}

func parseSemverTag(v string) (semverTag, bool) {
	v = strings.TrimSpace(v)
	if v == "" || v == "v0.0.0-ci" || v == DefaultReleasePlaceholder {
		return semverTag{}, false
	}
	m := releaseTagRE.FindStringSubmatch(v)
	if m == nil {
		return semverTag{}, false
	}
	major, err1 := strconv.ParseUint(m[1], 10, 64)
	minor, err2 := strconv.ParseUint(m[2], 10, 64)
	patch, err3 := strconv.ParseUint(m[3], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return semverTag{}, false
	}
	var pre []string
	if _, preStr, ok := strings.Cut(v, "-"); ok {
		pre = strings.Split(preStr, ".")
	}
	return semverTag{raw: v, major: major, minor: minor, patch: patch, pre: pre}, true
}

func isASCIIUint(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// compareSemverTags orders two valid SemVer 2.0.0 tags according to §11 precedence rules.
func compareSemverTags(a, b semverTag) int {
	if c := cmp.Compare(a.major, b.major); c != 0 {
		return c
	}
	if c := cmp.Compare(a.minor, b.minor); c != 0 {
		return c
	}
	if c := cmp.Compare(a.patch, b.patch); c != 0 {
		return c
	}
	if len(a.pre) == 0 && len(b.pre) == 0 {
		return 0
	}
	if len(a.pre) == 0 {
		return 1
	}
	if len(b.pre) == 0 {
		return -1
	}
	for i := range min(len(a.pre), len(b.pre)) {
		ai, bi := a.pre[i], b.pre[i]
		if ai == bi {
			continue
		}
		aNum, bNum := isASCIIUint(ai), isASCIIUint(bi)
		switch {
		case aNum && bNum:
			// Leading zeros are forbidden by releaseTagRE, so length then lexicographic order is exact.
			if c := cmp.Compare(len(ai), len(bi)); c != 0 {
				return c
			}
			return strings.Compare(ai, bi)
		case aNum:
			return -1
		case bNum:
			return 1
		default:
			return strings.Compare(ai, bi)
		}
	}
	return cmp.Compare(len(a.pre), len(b.pre))
}

// selectLatestReleaseTag returns the highest valid SemVer 2.0.0 stable tag in tags, or the highest
// valid prerelease tag when no stable tag exists.
func selectLatestReleaseTag(tags []string) string {
	var bestStable, bestPre semverTag
	var hasStable, hasPre bool
	for _, raw := range tags {
		sv, ok := parseSemverTag(raw)
		if !ok {
			continue
		}
		if len(sv.pre) == 0 {
			if !hasStable || compareSemverTags(sv, bestStable) > 0 {
				bestStable, hasStable = sv, true
			}
		} else {
			if !hasPre || compareSemverTags(sv, bestPre) > 0 {
				bestPre, hasPre = sv, true
			}
		}
	}
	if hasStable {
		return bestStable.raw
	}
	if hasPre {
		return bestPre.raw
	}
	return ""
}

// ValidReleaseTag reports whether v is a real semver release tag (excluding dummy CI placeholders).
func ValidReleaseTag(v string) bool {
	_, ok := parseSemverTag(v)
	return ok
}

// ResolveReleaseVersion returns the release tag to embed in generated docs:
// explicit flag -> BERTH_RELEASE_VERSION -> VERSION -> latest stable git tag -> vX.Y.Z.
func ResolveReleaseVersion(explicit string) string {
	for _, cand := range []string{
		explicit,
		os.Getenv("BERTH_RELEASE_VERSION"),
		os.Getenv("VERSION"),
	} {
		if ValidReleaseTag(cand) {
			return strings.TrimSpace(cand)
		}
	}
	if tag := latestGitReleaseTag(); ValidReleaseTag(tag) {
		return tag
	}
	return DefaultReleasePlaceholder
}

// latestGitReleaseTag returns the highest semver v* git tag in the repository, preferring stable
// tags (no prerelease suffix) over prereleases when both exist.
func latestGitReleaseTag() string {
	return latestGitReleaseTagInDir("")
}

func latestGitReleaseTagInDir(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "tag", "--list", "v*")
	if dir != "" {
		cmd.Dir = dir
	}
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_CONFIG_GLOBAL=") || strings.HasPrefix(kv, "GIT_CONFIG_NOSYSTEM=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return selectLatestReleaseTag(strings.Split(string(out), "\n"))
}

// applyReleaseVersion substitutes placeholder release tags in generated Markdown when version is
// a real semver release tag.
func applyReleaseVersion(md, version string) string {
	if !ValidReleaseTag(version) {
		return md
	}
	out := strings.ReplaceAll(md, DefaultReleasePlaceholder, version)
	out = strings.ReplaceAll(out, "https://releases.evumi.dev/berth/<tag>/", "https://releases.evumi.dev/berth/"+version+"/")
	return out
}
