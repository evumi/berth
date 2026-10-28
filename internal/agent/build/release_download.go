package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const githubReleaseMirrorEnv = "BERTH_GITHUB_RELEASE_MIRROR"
const miseStallTimeout = time.Minute

var errMiseStalled = errors.New("mise download stalled")

// The source is fixed here, never a repository URL or a tenant build variable. A mirror
// receives only this public artifact URL, with no GitHub installation credentials.
func miseReleaseURL(arch, mirror string) (asset, downloadURL string, err error) {
	platform, ok := map[string]string{"amd64": "x64", "arm64": "arm64"}[arch]
	if !ok {
		return "", "", fmt.Errorf("no pinned mise build for architecture %q", arch)
	}
	asset = fmt.Sprintf("mise-v%s-linux-%s-musl.tar.gz", pinnedMiseVersion, platform)
	official := fmt.Sprintf("https://github.com/jdx/mise/releases/download/v%s/%s", pinnedMiseVersion, asset)
	mirror = strings.TrimSpace(mirror)
	if mirror == "" {
		return asset, official, nil
	}
	u, parseErr := url.Parse(mirror)
	valid := parseErr == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.Opaque == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" &&
		!strings.ContainsAny(mirror, "\\#\r\n\t") && !strings.Contains(u.Path, "\\")
	if valid {
		if port := u.Port(); port != "" {
			n, e := strconv.Atoi(port)
			valid = e == nil && n > 0 && n <= 65535
		} else if strings.HasSuffix(u.Host, ":") {
			valid = false
		}
		for _, part := range strings.Split(u.Path, "/") {
			if part == "." || part == ".." {
				valid = false
			}
		}
	}
	if !valid {
		// Do not quote the value or Parse's error: either can contain accidental credentials.
		return "", "", fmt.Errorf("%s must be an HTTPS mirror prefix without credentials, query, fragment, or dot path segments; set an HTTPS mirror prefix or unset it to use GitHub directly", githubReleaseMirrorEnv)
	}
	// JoinPath/path.Join would corrupt the embedded official URL's https:// separator.
	return asset, strings.TrimRight(mirror, "/") + "/" + official, nil
}

var errReleaseRedirect = errors.New("public release redirect must use HTTPS without credentials")

func releaseHTTPClient(transport http.RoundTripper) *http.Client {
	return &http.Client{
		// nil retains DefaultTransport, including the agent's standard HTTPS_PROXY/NO_PROXY.
		Transport: transport,
		// No shared CookieJar or GitHub-authenticated client is used for public releases.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" || req.URL.Hostname() == "" || req.URL.User != nil {
				return errReleaseRedirect
			}
			if len(via) >= 10 {
				return errors.New("too many public release redirects")
			}
			for _, key := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Cookie2", "Referer"} {
				req.Header.Del(key)
			}
			return nil
		},
	}
}

// Keep cancellation discoverable with errors.Is, without printing a url.Error's URL or
// a transport error that can contain a proxy password or a signed release query string.
type releaseRequestError struct{ cause error }

func (e *releaseRequestError) Error() string {
	switch {
	case errors.Is(e.cause, errMiseStalled):
		return "mise download received no data for 60s; check node access to github.com or " + githubReleaseMirrorEnv
	case errors.Is(e.cause, context.Canceled):
		return "public release request canceled"
	case errors.Is(e.cause, context.DeadlineExceeded):
		return "public release request timed out; check network access or " + githubReleaseMirrorEnv
	case errors.Is(e.cause, errReleaseRedirect):
		return errReleaseRedirect.Error()
	default:
		var nerr net.Error
		if errors.As(e.cause, &nerr) && nerr.Timeout() {
			return "public release request timed out; check network access or " + githubReleaseMirrorEnv
		}
		return "public release request failed; check network access, HTTPS_PROXY, or " + githubReleaseMirrorEnv
	}
}

// Do not expose the unsanitized URL through Unwrap/errors.As.
func (e *releaseRequestError) Is(target error) bool { return errors.Is(e.cause, target) }

func downloadMiseRelease(ctx context.Context, out *lineWriter, client *http.Client, downloadURL, dir, bin string, art miseArtifact) error {
	return downloadMiseReleaseWithStall(ctx, out, client, downloadURL, dir, bin, art, miseStallTimeout)
}

func downloadMiseReleaseWithStall(ctx context.Context, out *lineWriter, client *http.Client, downloadURL, dir, bin string, art miseArtifact, stall time.Duration) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	activity := &downloadActivity{}
	activity.last.Store(time.Now().UnixNano())
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(max(time.Millisecond, min(time.Second, stall/4)))
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case now := <-tick.C:
				if now.Sub(time.Unix(0, activity.last.Load())) >= stall {
					cancel(errMiseStalled)
					return
				}
			}
		}
	}()
	var stopOnce sync.Once
	stopWatch := func() { stopOnce.Do(func() { close(stop) }); <-stopped }
	defer stopWatch()
	requestError := func(err error) error {
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		return &releaseRequestError{cause: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return requestError(err)
	}
	res, err := client.Do(req)
	if err != nil {
		return requestError(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("download mise: HTTP %d %s; check %s or unset it to use GitHub directly", res.StatusCode, http.StatusText(res.StatusCode), githubReleaseMirrorEnv)
	}
	tmpArchive, err := os.CreateTemp(dir, ".mise-archive-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmpArchive.Name())
	defer tmpArchive.Close()
	h := sha256.New()
	progress := &downloadProgress{out: out, total: res.ContentLength, started: time.Now(), last: time.Now()}
	if res.ContentLength > 0 {
		out.Line(fmt.Sprintf("mise: download size %.1f MiB", float64(res.ContentLength)/(1<<20)))
	}
	if _, err := io.Copy(io.MultiWriter(activity, tmpArchive, h, progress), io.LimitReader(res.Body, 512<<20)); err != nil {
		return requestError(err)
	}
	stopWatch() // checksum/extraction are local work, not a stalled remote download
	// A canceled transport can finish with EOF instead of a read error.
	if cause := context.Cause(ctx); cause != nil {
		return requestError(cause)
	}
	progress.report()
	if got := hex.EncodeToString(h.Sum(nil)); got != art.archiveSHA256 {
		return fmt.Errorf("download mise: checksum mismatch; check %s or unset it to use GitHub directly", githubReleaseMirrorEnv)
	}
	if _, err := tmpArchive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return extractMise(tmpArchive, dir, bin, art.binarySHA256)
}

type downloadActivity struct{ last atomic.Int64 }

func (a *downloadActivity) Write(p []byte) (int, error) {
	if len(p) > 0 {
		a.last.Store(time.Now().UnixNano())
	}
	return len(p), nil
}
