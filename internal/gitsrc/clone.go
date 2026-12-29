package gitsrc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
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
	"github.com/evumi/berth/internal/buildwire"
)

// BasicAuthUser is the username sent with the token (GitHub App installation tokens and most
// forges accept any username with a token password; GitHub documents this one).
const BasicAuthUser = buildwire.BasicAuthUser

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
	// User is the basic auth username sent with Token. Empty: BasicAuthUser.
	User string

	// FetchRef names a ref on the remote that holds the commit Ref (a 40-hex SHA) names, e.g.
	// refs/pull/7/head or refs/merge-requests/7/head. It is tried when the server refuses to
	// serve an exact SHA. Ignored when Ref is not a commit SHA.
	FetchRef string

	// Subdir is the repository-relative directory to build. Empty = root.
	Subdir string

	// AllowLocal permits file:// URLs. Tests only.
	AllowLocal bool

	// AllowPrivate lets https clones reach private, CGNAT/mesh and ULA addresses (self-hosted
	// forges). Loopback, link-local, metadata and the host's own addresses stay refused.
	AllowPrivate bool
	// AllowPrivateHost is the one host[:port] (port defaults to 443) of URL this clone may reach
	// although it resolves to a private address. Same limits as AllowPrivate; a redirect to any
	// other host gets the strict policy. Empty = none.
	AllowPrivateHost string
	// Dial overrides the address policy entirely. Tests only.
	Dial *netguard.Policy

	// MaxBytes caps fetched bytes (https) and the total size of checked-out files.
	// 0 = DefaultMaxBytes.
	MaxBytes int64

	// Timeout bounds the whole fetch + checkout when ctx has no earlier deadline.
	// 0 = DefaultTimeout.
	Timeout time.Duration
	// StallTimeout cancels a fetch that receives no bytes or sideband progress. 0 = 2m.
	StallTimeout time.Duration

	// TempDir is the parent of the checkout directory. Empty = os.TempDir().
	TempDir string

	// Progress receives untrusted remote sideband output, including carriage-return updates.
	// Callers must redact it before exposing it in logs. Nil disables progress.
	Progress io.Writer
	// Logf receives bounded, token-scrubbed phase and wait notices, serialized per clone.
	Logf func(format string, args ...any)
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
	if len(opts.User) > 255 || strings.ContainsFunc(opts.User, func(r rune) bool { return r == ':' || r < ' ' || r == 0x7f }) {
		return nil, errors.New("gitsrc: invalid basic auth user")
	}
	if err := ValidateFetchRef(opts.FetchRef); err != nil {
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
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline)).Round(time.Millisecond)
	}
	opts.Timeout = timeout
	ctx, obs, cancelCause := observeClone(ctx, opts, u.Scheme == "https")
	defer cancelCause(nil)
	defer obs.close()
	opts.Progress = &observedProgress{o: obs, next: opts.Progress}

	if u.Scheme == "https" {
		installHTTPS()
		ctx = context.WithValue(ctx, budgetKey{}, &budget{left: maxBytes})
		if ctx, err = dialContext(ctx, opts); err != nil {
			return nil, err
		}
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
		user := opts.User
		if user == "" {
			user = BasicAuthUser
		}
		auth = &githttp.BasicAuth{Username: user, Password: opts.Token}
	}
	remoteURL := u.String()
	if u.Scheme == "file" {
		remoteURL = u.Path
	}

	authDescription := "anonymous"
	if opts.Token != "" {
		authDescription = "with token"
	}
	ref := opts.Ref
	if ref == "" {
		ref = "remote HEAD"
	}
	obs.setStage(fmt.Sprintf("fetching ref %q (depth 1, %s)", ref, authDescription), u.Scheme == "https")
	repo, err := fetch(ctx, root, remoteURL, opts.Ref, opts.FetchRef, auth, opts.Progress)
	if err != nil {
		if errors.Is(err, netguard.ErrNotAllowed) || strings.Contains(err.Error(), netguard.ErrNotAllowed.Error()) {
			// the wrapped dial error names the resolved address
			return nil, fmt.Errorf("gitsrc: repository host: %w", netguard.ErrNotAllowed)
		}
		return nil, wrapCtx(ctx, err)
	}
	obs.downloaded()
	if err := ctx.Err(); err != nil {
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
	obs.setStage("checking tree", false)
	if err := checkTree(ctx, repo, commit, maxBytes); err != nil {
		return nil, wrapCtx(ctx, err)
	}

	wt, err := repo.Worktree()
	if err != nil {
		return nil, fmt.Errorf("gitsrc: worktree: %w", err)
	}
	obs.setStage("checking out", false)
	if err := wt.Checkout(&git.CheckoutOptions{Hash: hash, Force: true}); err != nil {
		return nil, fmt.Errorf("gitsrc: checkout: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, wrapCtx(ctx, err)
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

func fetch(ctx context.Context, root, remoteURL, ref, fetchRef string, auth transport.AuthMethod, progress io.Writer) (*git.Repository, error) {
	if IsCommitSHA(ref) {
		return fetchCommit(ctx, root, remoteURL, ref, fetchRef, auth, progress)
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
			Progress:      progress,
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

// initRemote creates an empty repository at root with remoteURL as origin.
func initRemote(root, remoteURL string) (*git.Repository, error) {
	repo, err := git.PlainInit(root, false)
	if err != nil {
		return nil, fmt.Errorf("gitsrc: init: %w", err)
	}
	if _, err := repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{remoteURL}}); err != nil {
		return nil, fmt.Errorf("gitsrc: remote: %w", err)
	}
	return repo, nil
}

func fetchCommit(ctx context.Context, root, remoteURL, sha, fetchRef string, auth transport.AuthMethod, progress io.Writer) (*git.Repository, error) {
	repo, err := initRemote(root, remoteURL)
	if err != nil {
		return nil, err
	}
	err = repo.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "origin",
		RefSpecs:   []config.RefSpec{config.RefSpec(sha + ":" + pinnedRef)},
		Depth:      1,
		Auth:       auth,
		Tags:       git.NoTags,
		Progress:   progress,
	})
	if err == nil || errors.Is(err, git.NoErrAlreadyUpToDate) {
		return repo, nil
	}
	if !errors.Is(err, git.ErrExactSHA1NotSupported) {
		return nil, err
	}
	// The server does not serve arbitrary commits. A pull/merge request head ref holds the
	// commit, and fetching one ref is far cheaper than every branch.
	refspecs := []config.RefSpec{"+refs/heads/*:refs/remotes/origin/*", "+refs/tags/*:refs/tags/*"}
	if fetchRef == "" {
		observation(ctx).log("server does not serve arbitrary commits, fetching all branches and tags")
	} else {
		observation(ctx).log("server does not serve arbitrary commits, fetching %s", fetchRef)
		err = repo.FetchContext(ctx, &git.FetchOptions{
			RemoteName: "origin",
			RefSpecs:   []config.RefSpec{FetchRefSpec(fetchRef)},
			Depth:      1,
			Auth:       auth,
			Tags:       git.NoTags,
			Progress:   progress,
		})
		switch {
		case err == nil || errors.Is(err, git.NoErrAlreadyUpToDate):
			if _, cerr := repo.CommitObject(plumbing.NewHash(sha)); cerr == nil {
				return repo, nil
			}
			// The ref moved past this commit: look for it among the branches too. The depth-1
			// fetch left a shallow boundary at the ref's tip that a full fetch would stop at,
			// so the full fetch starts over in a fresh repository.
			refspecs = append(refspecs, FetchRefSpec(fetchRef))
			if err := os.RemoveAll(root); err != nil {
				return nil, err
			}
			if repo, err = initRemote(root, remoteURL); err != nil {
				return nil, err
			}
		case isRefNotFound(err) && ctx.Err() == nil:
			// the remote has no such ref (anymore); a missing ref must not fail the fallback
		default:
			return nil, err
		}
	}
	err = repo.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "origin",
		RefSpecs:   refspecs,
		Auth:       auth,
		Tags:       git.NoTags,
		Progress:   progress,
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return nil, err
	}
	return repo, nil
}

// pullRefDst is where a pull/merge request head lands locally.
const pullRefDst = "refs/remotes/origin/berth-pull"

// FetchRefSpec is the refspec that fetches the remote ref fetchRef (already validated).
func FetchRefSpec(fetchRef string) config.RefSpec {
	return config.RefSpec("+" + fetchRef + ":" + pullRefDst)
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
	var files int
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
		if entry.Mode != filemode.Symlink {
			// Read only the object header size; avoids zlib-inflating every blob twice during checkout.
			size, err := repo.Storer.EncodedObjectSize(entry.Hash)
			if err != nil {
				return fmt.Errorf("gitsrc: blob %s: %w", name, err)
			}
			total += size
			files++
			if total > maxBytes {
				return fmt.Errorf("%w: checkout is larger than %d bytes", ErrTooLarge, maxBytes)
			}
			continue
		}
		blob, err := repo.BlobObject(entry.Hash)
		if err != nil {
			return fmt.Errorf("gitsrc: blob %s: %w", name, err)
		}
		total += blob.Size
		files++
		if total > maxBytes {
			return fmt.Errorf("%w: checkout is larger than %d bytes", ErrTooLarge, maxBytes)
		}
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
	// Resolve every link against the whole tree: a target that is textually inside the repo
	// can still escape through another link (`l -> .`, `x -> l/l/../../..`).
	observation(ctx).log("checked tree (%d files, %.1f MiB)", files, float64(total)/(1<<20))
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
	if cause := context.Cause(ctx); cause != nil {
		if o := observation(ctx); o != nil {
			o.mu.Lock()
			stage := o.stage
			o.mu.Unlock()
			return fmt.Errorf("gitsrc: %s failed after %s (clone timeout %s): %w", stage, time.Since(o.started).Round(time.Millisecond), o.timeout, cause)
		}
		return cause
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
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(withHostPolicy(ctx, addr), network, addr)
		}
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
				// Do not forward Git credentials across host/subdomain redirects.
				if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
					req.Header.Del("Authorization")
				}
				return nil
			},
		}
		client.InstallProtocol("https", githttp.NewClient(c))
	})
}

type policyKey struct{}

// dialContext carries the clone's address policy, and the one host it may reach on a private
// address, to every dial of the clone (dialControl, withHostPolicy).
func dialContext(ctx context.Context, opts Options) (context.Context, error) {
	pol := netguard.Policy{AllowPrivate: opts.AllowPrivate}
	if opts.Dial != nil {
		pol = *opts.Dial
	}
	ctx = context.WithValue(ctx, policyKey{}, pol)
	if opts.AllowPrivateHost != "" {
		host, ok := normalizeHostPort(opts.AllowPrivateHost)
		if !ok {
			return nil, fmt.Errorf("gitsrc: invalid allowed private host %q", opts.AllowPrivateHost)
		}
		ctx = context.WithValue(ctx, allowPrivateHostKey{}, host)
	}
	return ctx, nil
}

// allowPrivateHostKey carries the normalized host:port that may resolve to a private address.
type allowPrivateHostKey struct{}

// withHostPolicy is applied where the dialer still sees the requested host:port (the Control
// hook only sees the resolved IP). Redirects and connection reuse are covered because every
// new connection is dialled through here with its own target.
func withHostPolicy(ctx context.Context, addr string) context.Context {
	allowed, _ := ctx.Value(allowPrivateHostKey{}).(string)
	if allowed == "" {
		return ctx
	}
	if got, ok := normalizeHostPort(addr); !ok || got != allowed {
		return ctx
	}
	pol, _ := ctx.Value(policyKey{}).(netguard.Policy)
	pol.AllowPrivate = true // loopback, link-local, metadata and the Deny list stay refused
	return context.WithValue(ctx, policyKey{}, pol)
}

// normalizeHostPort lowercases host:port, strips brackets and a trailing dot, and defaults the
// port to 443. It reports false for an empty or unparsable value.
func normalizeHostPort(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		host, port = strings.Trim(s, "[]"), "443"
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" || port == "" || strings.ContainsAny(host, " /@") {
		return "", false
	}
	return net.JoinHostPort(host, port), true
}

// dialControl applies the clone's address policy (netguard) to every connection, including
// redirects. A request without one gets the strict default.
func dialControl(ctx context.Context, network, address string, c syscall.RawConn) error {
	pol, _ := ctx.Value(policyKey{}).(netguard.Policy)
	if err := pol.Control(ctx, network, address, c); err != nil {
		return err
	}
	observation(ctx).log("connecting to %s", address)
	return nil
}

type budgetTransport struct{ next http.RoundTripper }

func (t *budgetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	started := time.Now()
	o := observation(req.Context())
	o.requestStarted()
	trace := &httptrace.ClientTrace{DNSStart: func(info httptrace.DNSStartInfo) { o.log("resolving %s", info.Host) }}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	res, err := t.next.RoundTrip(req)
	if err != nil {
		o.requestFinished()
		return nil, err
	}
	endpoint := "git endpoint"
	for _, name := range []string{"info/refs", "git-upload-pack"} {
		if strings.HasSuffix(req.URL.Path, "/"+name) {
			endpoint = name
		}
	}
	o.log("remote answered %s: %d (%s)", endpoint, res.StatusCode, time.Since(started).Round(time.Millisecond))
	if res.StatusCode == 401 || res.StatusCode == 403 || res.StatusCode == 404 {
		o.log("credentials are invalid or do not grant access to this repository")
	}
	if b, ok := req.Context().Value(budgetKey{}).(*budget); ok {
		res.Body = &limitedBody{rc: res.Body, b: b, observation: o}
	}
	return res, nil
}

type limitedBody struct {
	rc          io.ReadCloser
	b           *budget
	observation *cloneObservation
	finishOnce  sync.Once
}

func (l *limitedBody) Read(p []byte) (int, error) {
	n, err := l.rc.Read(p)
	l.observation.data(n, true)
	if err != nil {
		l.finishOnce.Do(func() { l.observation.requestFinished() })
	}
	if atomic.AddInt64(&l.b.left, -int64(n)) < 0 {
		return n, fmt.Errorf("%w: fetched data exceeds limit", ErrTooLarge)
	}
	return n, err
}

func (l *limitedBody) Close() error {
	l.finishOnce.Do(func() { l.observation.requestFinished() })
	return l.rc.Close()
}
