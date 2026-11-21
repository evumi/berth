// Package gitsrc fetches a git repository at a ref into a temporary directory for a build.
//
// Only https remotes are accepted (file:// with Options.AllowLocal, for tests). The token is
// sent as HTTP basic auth and never appears in a URL, a log line, or an error.
package gitsrc

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"strings"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/core"
)

// ErrInvalidURL is returned for a repository URL Berth refuses to clone.
var ErrInvalidURL = errors.New("gitsrc: invalid repository url")

// ErrInvalidRef is returned for a ref that cannot be a branch, tag or commit.
var ErrInvalidRef = errors.New("gitsrc: invalid ref")

// ErrPathEscape is returned when a subdir, file path or symlink points outside the repository.
var ErrPathEscape = errors.New("gitsrc: path escapes the repository")

// ErrTooLarge is returned when the fetched data or the checkout exceeds the size limit.
var ErrTooLarge = errors.New("gitsrc: repository exceeds size limit")

// ValidateURL accepts https URLs without credentials, query or fragment. file:// URLs are
// accepted only when allowLocal is set.
func ValidateURL(raw string, allowLocal bool) (*url.URL, error) {
	if raw == "" {
		return nil, fmt.Errorf("%w: empty", ErrInvalidURL)
	}
	if strings.ContainsAny(raw, " \t\r\n\x00") {
		return nil, fmt.Errorf("%w: contains whitespace or control characters", ErrInvalidURL)
	}
	u, err := url.Parse(raw)
	if err != nil {
		// url.Parse errors echo the input, which may carry credentials.
		return nil, fmt.Errorf("%w: unparseable", ErrInvalidURL)
	}
	switch u.Scheme {
	case "https":
		if u.User != nil {
			return nil, fmt.Errorf("%w: credentials in URL are not allowed, pass a token", ErrInvalidURL)
		}
		if u.Host == "" || u.Hostname() == "" {
			return nil, fmt.Errorf("%w: missing host", ErrInvalidURL)
		}
		if u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
			return nil, fmt.Errorf("%w: query, fragment and opaque URLs are not allowed", ErrInvalidURL)
		}
		if strings.HasPrefix(u.Hostname(), "-") {
			return nil, fmt.Errorf("%w: bad host", ErrInvalidURL)
		}
		return u, nil
	case "file":
		if !allowLocal {
			return nil, fmt.Errorf("%w: scheme %q is not allowed", ErrInvalidURL, u.Scheme)
		}
		if u.Host != "" || u.User != nil || !filepath.IsAbs(u.Path) {
			return nil, fmt.Errorf("%w: file URLs must be file:///absolute/path", ErrInvalidURL)
		}
		return u, nil
	default:
		return nil, fmt.Errorf("%w: scheme %q is not allowed, use https", ErrInvalidURL, u.Scheme)
	}
}

// IsCommitSHA reports whether ref looks like a full 40-hex commit id.
func IsCommitSHA(ref string) bool { return core.IsCommitSHA(ref) }

// ValidateRef rejects refs git itself would reject, plus anything starting with '-'.
func ValidateRef(ref string) error {
	if ref == "" || IsCommitSHA(ref) {
		return nil
	}
	if len(ref) > 255 || strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "/") ||
		strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".lock") || strings.HasSuffix(ref, ".") ||
		strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.Contains(ref, "//") {
		return fmt.Errorf("%w: %q", ErrInvalidRef, ref)
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return fmt.Errorf("%w: %q", ErrInvalidRef, ref)
		}
	}
	return nil
}

// ValidateFetchRef checks a remote ref used to fetch a pull/merge request head. Empty is fine.
// It is stricter than ValidateRef: a full ref name only, no refspec syntax.
func ValidateFetchRef(ref string) error {
	if ref == "" {
		return nil
	}
	if !strings.HasPrefix(ref, "refs/") || strings.ContainsAny(ref, ":*") {
		return fmt.Errorf("%w: fetch ref %q", ErrInvalidRef, ref)
	}
	if err := ValidateRef(ref); err != nil {
		return fmt.Errorf("%w: fetch ref %q", ErrInvalidRef, ref)
	}
	return nil
}

// CleanRelPath validates a repository-relative path (a subdir or a Dockerfile path) and returns
// it cleaned, slash-separated, without a leading "./". "" and "." mean the repository root.
// Absolute paths and paths that climb out of the root are rejected.
func CleanRelPath(p string) (string, error) {
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("%w: %q", ErrPathEscape, p)
	}
	p = strings.ReplaceAll(p, "\\", "/")
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: %q is absolute", ErrPathEscape, p)
	}
	c := path.Clean("/" + p)
	// Clean("/"+p) can never climb above "/", so compare against the unrooted form to catch "..".
	if rel := path.Clean(p); rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%w: %q", ErrPathEscape, p)
	}
	c = strings.TrimPrefix(c, "/")
	if c == "" {
		c = "."
	}
	return c, nil
}

// JoinWithin joins a repository-relative path onto root, rejecting traversal and any symlink
// along the way that resolves outside root. root must be an absolute, symlink-free path.
func JoinWithin(root, rel string) (string, error) {
	clean, err := CleanRelPath(rel)
	if err != nil {
		return "", err
	}
	joined := filepath.Join(root, filepath.FromSlash(clean))
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", fmt.Errorf("gitsrc: resolve %q: %w", clean, scrubPathErr(err, root))
	}
	if !within(root, resolved) {
		return "", fmt.Errorf("%w: %q", ErrPathEscape, clean)
	}
	return resolved, nil
}

func within(root, p string) bool {
	r, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return r == "." || (r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)))
}

// scrubPathErr drops the temp-dir prefix from path errors so messages stay short and stable.
func scrubPathErr(err error, root string) error {
	return errors.New(strings.ReplaceAll(err.Error(), root+string(filepath.Separator), ""))
}

// Scrub removes token, its URL-encoded and base64 forms, and the basic-auth header value built
// from it, from s.
func Scrub(s, token string) string {
	if token == "" {
		return s
	}
	for _, f := range secretForms(token) {
		s = strings.ReplaceAll(s, f, "***")
	}
	return s
}

func secretForms(token string) []string {
	basic := BasicAuthUser + ":" + token
	forms := []string{
		base64.StdEncoding.EncodeToString([]byte(basic)),
		base64.StdEncoding.EncodeToString([]byte(token)),
		base64.RawStdEncoding.EncodeToString([]byte(token)),
		base64.URLEncoding.EncodeToString([]byte(token)),
		base64.RawURLEncoding.EncodeToString([]byte(token)),
		url.QueryEscape(token),
		url.PathEscape(token),
		token,
	}
	return forms
}

// scrubErr returns an error whose message has the token removed. It keeps errors.Is matching
// for the sentinel errors of this package and for context cancellation, but does not expose
// the original (unscrubbed) error through Unwrap.
func scrubErr(err error, token string) error {
	if err == nil {
		return nil
	}
	return &scrubbedError{msg: Scrub(err.Error(), token), cause: err}
}

type scrubbedError struct {
	msg   string
	cause error
}

func (e *scrubbedError) Error() string { return e.msg }

func (e *scrubbedError) Is(target error) bool {
	switch target {
	case ErrInvalidURL, ErrInvalidRef, ErrPathEscape, ErrTooLarge, ErrStalled, netguard.ErrNotAllowed, errContextCanceled, errDeadline:
		return errors.Is(e.cause, target)
	}
	return false
}
