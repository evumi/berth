package templates

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/workerbundle"
)

// Snapshot is a template's source at one commit: the files an app starts from.
type Snapshot struct {
	Commit string
	Files  map[string]string
}

// Fetcher downloads a Git template's source once, when it is installed. After that the app
// lives in the panel and the repository is not consulted again.
type Fetcher interface {
	Fetch(ctx context.Context, orgID, repo, branch, subdir string) (*Snapshot, error)
}

// TokenSource is the panel's clone token policy (deploy.GitTokenSource): the operator's scoped
// token, or none. A template repository gets the token a service with that URL in the
// installing org would get.
type TokenSource interface {
	GitToken(ctx context.Context, svc *core.Service) (string, error)
}

// FetchError means a template's source could not be fetched or is not usable as an app.
type FetchError struct{ Msg string }

func (e *FetchError) Error() string { return e.Msg }

const (
	maxTarball = 16 << 20
	// Bounds the decompressed stream, so a small archive cannot make the panel inflate gigabytes.
	maxUnpacked  = 64 << 20
	fetchTimeout = 30 * time.Second
	// A push to a template branch may stay unseen this long.
	githubFetchCacheTTL = 5 * time.Minute
	maxGitHubCacheItems = 64
	// Bounds the source text kept in memory; one app is at most workerbundle.MaxAppSourceBytes.
	maxGitHubCacheBytes = 32 << 20
)

var (
	githubName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	commitSHA  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// GitHub fetches templates from github.com as a tarball (no git, no shell). API is for tests;
// empty means GitHub's.
type GitHub struct {
	Client *http.Client
	API    string
	Tokens TokenSource      // may be nil: anonymous
	Now    func() time.Time // optional clock override for tests

	mu          sync.Mutex
	branchCache map[githubBranchKey]githubBranchEntry
	snapCache   map[githubSnapKey]githubSnapEntry
}

type githubBranchKey struct {
	api        string
	tokenScope string
	owner      string
	name       string
	branch     string
}

type githubBranchEntry struct {
	sha       string
	etag      string
	expiresAt time.Time
}

type githubSnapKey struct {
	api        string
	tokenScope string
	owner      string
	name       string
	sha        string
	subdir     string
}

type githubSnapEntry struct {
	files     map[string]string
	bytes     int
	expiresAt time.Time
}

// cacheSnapshot keeps files within the item and byte budgets, dropping expired snapshots
// first and then those closest to expiry. The caller holds g.mu.
func (g *GitHub) cacheSnapshot(key githubSnapKey, files map[string]string, now time.Time) {
	e := githubSnapEntry{files: maps.Clone(files), expiresAt: now.Add(githubFetchCacheTTL)}
	for name, content := range files {
		e.bytes += len(name) + len(content)
	}
	if g.snapCache == nil {
		g.snapCache = map[githubSnapKey]githubSnapEntry{}
	}
	delete(g.snapCache, key)
	g.dropExpired(now)
	total := e.bytes
	for _, v := range g.snapCache {
		total += v.bytes
	}
	for len(g.snapCache) > 0 && (total > maxGitHubCacheBytes || len(g.snapCache) >= maxGitHubCacheItems) {
		var oldest githubSnapKey
		var at time.Time
		for k, v := range g.snapCache {
			if at.IsZero() || v.expiresAt.Before(at) {
				oldest, at = k, v.expiresAt
			}
		}
		total -= g.snapCache[oldest].bytes
		delete(g.snapCache, oldest)
	}
	if total <= maxGitHubCacheBytes {
		g.snapCache[key] = e
	}
}

func (g *GitHub) dropExpired(now time.Time) {
	maps.DeleteFunc(g.snapCache, func(_ githubSnapKey, v githubSnapEntry) bool { return !now.Before(v.expiresAt) })
}

func (g *GitHub) now() time.Time {
	if g.Now != nil {
		return g.Now().UTC()
	}
	return time.Now().UTC()
}

func tokenCacheScope(token string) string {
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (g *GitHub) Fetch(ctx context.Context, orgID, repo, branch, subdir string) (*Snapshot, error) {
	owner, name, ok := githubRepo(repo)
	if !ok {
		return nil, &FetchError{"template repository must be https://github.com/{owner}/{repo}"}
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	api := g.API
	if api == "" {
		api = "https://api.github.com"
	}
	token := ""
	if g.Tokens != nil {
		var err error
		if token, err = g.Tokens.GitToken(ctx, &core.Service{OrgID: orgID, Source: core.Source{Type: core.SourceWorker, RepoURL: repo}}); err != nil {
			return nil, &FetchError{"could not get access to the template repository"}
		}
	}
	tokenScope := tokenCacheScope(token)
	now := g.now()
	bKey := githubBranchKey{api: api, tokenScope: tokenScope, owner: owner, name: name, branch: branch}

	g.mu.Lock()
	g.dropExpired(now)
	cached, ok := g.branchCache[bKey]
	g.mu.Unlock()
	sha := cached.sha

	// An expired commit counts only when GitHub confirms its ETag; without one it is read again.
	if !ok || !now.Before(cached.expiresAt) {
		// Pin the branch to a commit first, so the files and the recorded commit agree.
		ref := make([]string, 0, 4)
		for seg := range strings.SplitSeq(branch, "/") {
			ref = append(ref, url.PathEscape(seg))
		}
		commitURL := api + "/repos/" + owner + "/" + name + "/commits/" + strings.Join(ref, "/")
		body, etag, notMod, err := g.getConditional(ctx, commitURL, "application/vnd.github.sha", token, cached.etag, 256)
		if err != nil {
			return nil, err
		}
		if notMod {
			if etag == "" {
				etag = cached.etag
			}
		} else {
			sha = strings.TrimSpace(string(body))
			if !commitSHA.MatchString(sha) {
				return nil, &FetchError{"GitHub did not return a commit for the template branch"}
			}
		}
		g.mu.Lock()
		if g.branchCache == nil {
			g.branchCache = map[githubBranchKey]githubBranchEntry{}
		}
		if len(g.branchCache) >= maxGitHubCacheItems {
			for k, v := range g.branchCache {
				if !now.Before(v.expiresAt) {
					delete(g.branchCache, k)
				}
			}
			if len(g.branchCache) >= maxGitHubCacheItems {
				clear(g.branchCache)
			}
		}
		g.branchCache[bKey] = githubBranchEntry{sha: sha, etag: etag, expiresAt: now.Add(githubFetchCacheTTL)}
		g.mu.Unlock()
	}

	sKey := githubSnapKey{api: api, tokenScope: tokenScope, owner: owner, name: name, sha: sha, subdir: subdir}
	g.mu.Lock()
	if sEntry, ok := g.snapCache[sKey]; ok && now.Before(sEntry.expiresAt) {
		cloned := maps.Clone(sEntry.files)
		g.mu.Unlock()
		return &Snapshot{Commit: sha, Files: cloned}, nil
	}
	g.mu.Unlock()

	// GitHub redirects to a short-lived codeload URL; the client drops Authorization on the way.
	resp, err := g.open(ctx, api+"/repos/"+owner+"/"+name+"/tarball/"+sha, "", token, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	files, err := untar(resp.Body, subdir)
	if err != nil {
		return nil, err
	}
	if err := workerbundle.ValidateApp(files); err != nil {
		return nil, &FetchError{"template source cannot be copied: " + strings.TrimPrefix(err.Error(), "worker: ")}
	}
	g.mu.Lock()
	g.cacheSnapshot(sKey, files, now)
	g.mu.Unlock()
	return &Snapshot{Commit: sha, Files: files}, nil
}

func githubRepo(repo string) (owner, name string, ok bool) {
	u, err := url.Parse(repo)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", false
	}
	parts := strings.Split(strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git"), "/")
	if len(parts) != 2 || !githubName.MatchString(parts[0]) || !githubName.MatchString(parts[1]) || parts[1] == "." || parts[1] == ".." {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func (g *GitHub) open(ctx context.Context, u, accept, token, ifNoneMatch string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, &FetchError{"could not fetch the template source"}
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	req.Header.Set("User-Agent", "berth-panel")
	c := g.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, &FetchError{"timed out fetching the template source from GitHub"}
		}
		return nil, &FetchError{"could not reach GitHub to fetch the template source"}
	}
	if resp.StatusCode != http.StatusOK && !(ifNoneMatch != "" && resp.StatusCode == http.StatusNotModified) {
		resp.Body.Close()
		msg := fmt.Sprintf("GitHub answered %d when fetching the template source", resp.StatusCode)
		if resp.StatusCode == http.StatusNotFound && token == "" {
			msg += "; a private template repository needs the panel's git token (BERTH_GIT_TOKEN with --git-token-hosts github.com)"
		}
		return nil, &FetchError{msg}
	}
	return resp, nil
}

func (g *GitHub) getConditional(ctx context.Context, u, accept, token, ifNoneMatch string, limit int64) (body []byte, etag string, notModified bool, err error) {
	resp, err := g.open(ctx, u, accept, token, ifNoneMatch)
	if err != nil {
		return nil, "", false, err
	}
	defer resp.Body.Close()
	etag = resp.Header.Get("ETag")
	if resp.StatusCode == http.StatusNotModified {
		return nil, etag, true, nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, "", false, &FetchError{"could not read GitHub's answer"}
	}
	return b, etag, false, nil
}

type limitedReader struct {
	r    io.Reader
	left int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.left <= 0 {
		return 0, errTooLarge
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	return n, err
}

var errTooLarge = errors.New("too large")

// untar reads a GitHub tarball: regular files only (links are dropped), the top-level
// "{repo}-{sha}/" directory stripped, and only files under subdir, relative to it.
func untar(r io.Reader, subdir string) (map[string]string, error) {
	compressed := &limitedReader{r: r, left: maxTarball}
	zr, err := gzip.NewReader(compressed)
	if err != nil {
		return nil, unpackError(compressed, err)
	}
	defer zr.Close()
	tr := tar.NewReader(&limitedReader{r: zr, left: maxUnpacked})
	prefix := ""
	if subdir != "" {
		prefix = subdir + "/"
	}
	files := map[string]string{}
	total := 0
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, unpackError(compressed, err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name := strings.TrimPrefix(h.Name, "./")
		if i := strings.IndexByte(name, '/'); i >= 0 {
			name = name[i+1:]
		} else {
			continue
		}
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		name = strings.TrimPrefix(name, prefix)
		if name == "" || path.Clean(name) != name {
			return nil, &FetchError{fmt.Sprintf("template source has an invalid file path %q", name)}
		}
		if h.Size > workerbundle.MaxAppFileBytes {
			return nil, &FetchError{fmt.Sprintf("template file %s is larger than 1 MiB", name)}
		}
		if len(files) >= workerbundle.MaxAppFiles {
			return nil, &FetchError{fmt.Sprintf("template source has more than %d files", workerbundle.MaxAppFiles)}
		}
		b, err := io.ReadAll(io.LimitReader(tr, workerbundle.MaxAppFileBytes+1))
		if err != nil {
			return nil, unpackError(compressed, err)
		}
		total += len(name) + len(b)
		if total > workerbundle.MaxAppSourceBytes {
			return nil, &FetchError{"template source is larger than 8 MiB"}
		}
		files[name] = string(b)
	}
	if len(files) == 0 {
		return nil, &FetchError{"template source has no files"}
	}
	return files, nil
}

func unpackError(compressed *limitedReader, err error) error {
	if errors.Is(err, errTooLarge) || compressed.left <= 0 {
		return &FetchError{"template source archive is too large"}
	}
	return &FetchError{"could not unpack the template source"}
}
