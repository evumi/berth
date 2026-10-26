package gitsrc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"

	"github.com/evumi/berth/internal/agent/netguard"
)

// BasicAuthUser is the username sent with the token (GitHub App installation tokens and most
// forges accept any username with a token password; GitHub documents this one).
const BasicAuthUser = "x-access-token"

const (
	// DefaultMaxBytes caps both the fetched pack data and the checked-out tree.
	DefaultMaxBytes int64 = 2 << 30
	// DefaultTimeout applies when the caller's context has no deadline.
	DefaultTimeout = 10 * time.Minute
)

var (
	errContextCanceled = context.Canceled
	errDeadline        = context.DeadlineExceeded
)

// Options describes one checkout.
type Options struct {
	URL   string
	Ref   string // branch, tag, full ref name, or 40-hex commit; empty = remote HEAD
	Token string // optional; HTTP basic auth password

	// Subdir is the repository-relative directory to build. Empty = root.
	Subdir string

	// AllowLocal permits file:// URLs. Tests only.
	AllowLocal bool

	// AllowPrivate lets https clones reach private, CGNAT/mesh and ULA addresses (self-hosted
	// forges). Loopback, link-local, metadata and the host's own addresses stay refused.
	AllowPrivate bool
	// Dial overrides the address policy entirely. Tests only.
	Dial *netguard.Policy

	// MaxBytes caps fetched bytes (https) and the total size of checked-out files.
	// 0 = DefaultMaxBytes.
	MaxBytes int64

	// Timeout bounds the whole fetch + checkout when ctx has no earlier deadline.
	// 0 = DefaultTimeout.
	Timeout time.Duration

	// TempDir is the parent of the checkout directory. Empty = os.TempDir().
	TempDir string
}

// Checkout is a fetched repository on disk. Close removes it.
type Checkout struct {
	// Root is the repository root (absolute, symlink-free).
	Root string
	// Dir is Root joined with the validated Subdir.
	Dir string
	// CommitSHA is the full commit id that was checked out.
	CommitSHA string
	// CommitMessage is the first line of the commit message.
	CommitMessage string

	parent string
}

// Close removes the checkout from disk.
func (c *Checkout) Close() error {
	if c == nil || c.parent == "" {
		return nil
	}
	return os.RemoveAll(c.parent)
}

// Clone fetches opts.URL at opts.Ref into a fresh temporary directory. Errors never contain
// the token.
func Clone(ctx context.Context, opts Options) (*Checkout, error) {
	co, err := clone(ctx, opts)
	if err != nil {
		return nil, scrubErr(err, opts.Token)
	}
	return co, nil
}

func clone(ctx context.Context, opts Options) (_ *Checkout, retErr error) {
	u, err := ValidateURL(opts.URL, opts.AllowLocal)
	if err != nil {
		return nil, err
	}
	if err := ValidateRef(opts.Ref); err != nil {
		return nil, err
	}
	subdir, err := CleanRelPath(opts.Subdir)
	if err != nil {
		return nil, err
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if u.Scheme == "https" {
		installHTTPS()
		ctx = context.WithValue(ctx, budgetKey{}, &budget{left: maxBytes})
		pol := netguard.Policy{AllowPrivate: opts.AllowPrivate}
		if opts.Dial != nil {
			pol = *opts.Dial
		}
		ctx = context.WithValue(ctx, policyKey{}, pol)
	}

	parent, err := os.MkdirTemp(opts.TempDir, "berth-src-")
	if err != nil {
		return nil, fmt.Errorf("gitsrc: temp dir: %w", err)
	}
	defer func() {
		if retErr != nil {
			_ = os.RemoveAll(parent)
		}
	}()
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, fmt.Errorf("gitsrc: temp dir: %w", err)
	}
	root := filepath.Join(parent, "src")

	var auth transport.AuthMethod
	if opts.Token != "" {
		auth = &githttp.BasicAuth{Username: BasicAuthUser, Password: opts.Token}
	}
	remoteURL := u.String()
	if u.Scheme == "file" {
		remoteURL = u.Path
	}

	repo, err := fetch(ctx, root, remoteURL, opts.Ref, auth)
	if err != nil {
		if errors.Is(err, netguard.ErrNotAllowed) || strings.Contains(err.Error(), netguard.ErrNotAllowed.Error()) {
			// the wrapped dial error names the resolved address
			return nil, fmt.Errorf("gitsrc: repository host: %w", netguard.ErrNotAllowed)
		}
		return nil, wrapCtx(ctx, err)
	}

	hash, err := resolve(repo, opts.Ref)
	if err != nil {
		return nil, err
	}
	commit, err := repo.CommitObject(hash)
	if err != nil {
		return nil, fmt.Errorf("gitsrc: commit %s: %w", hash, err)
	}
	if err := checkTree(ctx, repo, commit, maxBytes); err != nil {
		return nil, wrapCtx(ctx, err)
	}

	wt, err := repo.Worktree()
	if err != nil {
		return nil, fmt.Errorf("gitsrc: worktree: %w", err)
	}
	if err := wt.Checkout(&git.CheckoutOptions{Hash: hash, Force: true}); err != nil {
		return nil, fmt.Errorf("gitsrc: checkout: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	dir, err := JoinWithin(root, subdir)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("gitsrc: subdir %q is not a directory in the repository", subdir)
	}

	return &Checkout{
		Root:          root,
		Dir:           dir,
		CommitSHA:     hash.String(),
		CommitMessage: firstLine(commit.Message),
		parent:        parent,
	}, nil
}

func fetch(ctx context.Context, root, remoteURL, ref string, auth transport.AuthMethod) (*git.Repository, error) {
	if IsCommitSHA(ref) {
		return fetchCommit(ctx, root, remoteURL, ref, auth)
	}
	cloneOpts := func(name plumbing.ReferenceName) *git.CloneOptions {
		return &git.CloneOptions{
			URL:           remoteURL,
			Auth:          auth,
			ReferenceName: name,
			SingleBranch:  true,
			Depth:         1,
			NoCheckout:    true,
			Tags:          git.NoTags,
		}
	}
	switch {
	case ref == "":
		return git.PlainCloneContext(ctx, root, false, cloneOpts(""))
	case strings.HasPrefix(ref, "refs/"):
		return git.PlainCloneContext(ctx, root, false, cloneOpts(plumbing.ReferenceName(ref)))
	}
	repo, err := git.PlainCloneContext(ctx, root, false, cloneOpts(plumbing.NewBranchReferenceName(ref)))
	if err == nil || !isRefNotFound(err) {
		return repo, err
	}
	if err := os.RemoveAll(root); err != nil {
		return nil, err
	}
	repo, err = git.PlainCloneContext(ctx, root, false, cloneOpts(plumbing.NewTagReferenceName(ref)))
	if err != nil && isRefNotFound(err) {
		return nil, fmt.Errorf("%w: no branch or tag %q", ErrInvalidRef, ref)
	}
	return repo, err
}

func isRefNotFound(err error) bool {
	return errors.Is(err, plumbing.ErrReferenceNotFound) ||
		strings.Contains(err.Error(), "couldn't find remote ref")
}

const pinnedRef = "refs/heads/berth-checkout"

func fetchCommit(ctx context.Context, root, remoteURL, sha string, auth transport.AuthMethod) (*git.Repository, error) {
	repo, err := git.PlainInit(root, false)
	if err != nil {
		return nil, fmt.Errorf("gitsrc: init: %w", err)
	}
	if _, err := repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{remoteURL}}); err != nil {
		return nil, fmt.Errorf("gitsrc: remote: %w", err)
	}
	err = repo.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "origin",
		RefSpecs:   []config.RefSpec{config.RefSpec(sha + ":" + pinnedRef)},
		Depth:      1,
		Auth:       auth,
		Tags:       git.NoTags,
	})
	if err == nil || errors.Is(err, git.NoErrAlreadyUpToDate) {
		return repo, nil
	}
	if !errors.Is(err, git.ErrExactSHA1NotSupported) {
		return nil, err
	}
	// The server does not serve arbitrary commits: fetch everything and look for it.
	err = repo.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "origin",
		RefSpecs:   []config.RefSpec{"+refs/heads/*:refs/remotes/origin/*", "+refs/tags/*:refs/tags/*"},
		Auth:       auth,
		Tags:       git.NoTags,
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return nil, err
	}
	return repo, nil
}

func resolve(repo *git.Repository, ref string) (plumbing.Hash, error) {
	if IsCommitSHA(ref) {
		h := plumbing.NewHash(ref)
		if _, err := repo.CommitObject(h); err != nil {
			return plumbing.ZeroHash, fmt.Errorf("%w: commit %s not found", ErrInvalidRef, ref)
		}
		return h, nil
	}
	head, err := repo.Head()
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("gitsrc: head: %w", err)
	}
	h := head.Hash()
	// A tag may point to an annotated tag object instead of a commit.
	if tag, err := repo.TagObject(h); err == nil {
		c, err := tag.Commit()
		if err != nil {
			return plumbing.ZeroHash, fmt.Errorf("%w: tag %q does not point to a commit", ErrInvalidRef, ref)
		}
		h = c.Hash
	}
	return h, nil
}

// checkTree enforces the size limit and rejects symlinks that point outside the repository
// before anything is written to the worktree. Builders on the host (Railpack planning) read
// files from the checkout, so an escaping symlink could expose host files.
func checkTree(ctx context.Context, repo *git.Repository, commit *object.Commit, maxBytes int64) error {
	tree, err := commit.Tree()
	if err != nil {
		return fmt.Errorf("gitsrc: tree: %w", err)
	}
	var total int64
	links := map[string]string{}
	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	for n := 0; ; n++ {
		if n%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		name, entry, err := walker.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("gitsrc: walk tree: %w", err)
		}
		switch entry.Mode {
		case filemode.Dir, filemode.Submodule:
			continue
		}
		blob, err := repo.BlobObject(entry.Hash)
		if err != nil {
			return fmt.Errorf("gitsrc: blob %s: %w", name, err)
		}
		total += blob.Size
		if total > maxBytes {
			return fmt.Errorf("%w: checkout is larger than %d bytes", ErrTooLarge, maxBytes)
		}
		if entry.Mode == filemode.Symlink {
			if blob.Size > maxSymlinkTarget || len(links) >= maxSymlinks {
				return fmt.Errorf("%w: symlink %q", ErrPathEscape, name)
			}
			r, err := blob.Reader()
			if err != nil {
				return fmt.Errorf("gitsrc: symlink %s: %w", name, err)
			}
			target, err := io.ReadAll(r)
			_ = r.Close()
			if err != nil {
				return fmt.Errorf("gitsrc: symlink %s: %w", name, err)
			}
			links[name] = string(target)
		}
	}
	// Resolve every link against the whole tree: a target that is textually inside the repo
	// can still escape through another link (`l -> .`, `x -> l/l/../../..`).
	return checkSymlinks(ctx, links)
}

func firstLine(msg string) string {
	msg = strings.TrimLeft(msg, "\r\n")
	if i := strings.IndexAny(msg, "\r\n"); i >= 0 {
		msg = msg[:i]
	}
	return strings.TrimSpace(msg)
}

func wrapCtx(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		return fmt.Errorf("%w: %v", ctxErr, err)
	}
	return err
}

// ---- https transport with a byte budget and a dialer that refuses local addresses ----

type budgetKey struct{}

type budget struct{ left int64 }

var installOnce sync.Once

// installHTTPS replaces go-git's process-wide https transport. Berth's agent clones only
// through this package, so the global swap is acceptable.
func installHTTPS() {
	installOnce.Do(func() {
		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, ControlContext: dialControl}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.DialContext = dialer.DialContext
		tr.Proxy = nil // a proxy would bypass the address check
		c := &http.Client{
			Transport: &budgetTransport{next: tr},
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if req.URL.Scheme != "https" {
					return fmt.Errorf("redirect to a non-https URL refused")
				}
				if len(via) >= 5 {
					return fmt.Errorf("too many redirects")
				}
				return nil
			},
		}
		client.InstallProtocol("https", githttp.NewClient(c))
	})
}

type policyKey struct{}

// dialControl applies the clone's address policy (netguard) to every connection, including
// redirects. A request without one gets the strict default.
func dialControl(ctx context.Context, network, address string, c syscall.RawConn) error {
	pol, _ := ctx.Value(policyKey{}).(netguard.Policy)
	return pol.Control(ctx, network, address, c)
}

type budgetTransport struct{ next http.RoundTripper }

func (t *budgetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if b, ok := req.Context().Value(budgetKey{}).(*budget); ok {
		res.Body = &limitedBody{rc: res.Body, b: b}
	}
	return res, nil
}

type limitedBody struct {
	rc io.ReadCloser
	b  *budget
}

func (l *limitedBody) Read(p []byte) (int, error) {
	n, err := l.rc.Read(p)
	if atomic.AddInt64(&l.b.left, -int64(n)) < 0 {
		return n, fmt.Errorf("%w: fetched data exceeds limit", ErrTooLarge)
	}
	return n, err
}

func (l *limitedBody) Close() error { return l.rc.Close() }
