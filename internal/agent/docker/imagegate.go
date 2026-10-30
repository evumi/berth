package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/distribution/reference"

	"github.com/evumi/berth/internal/agentpb"
)

// Images in the node's store are shared by every project of every org on the node. A registry
// image that project A pulled with its own credentials must not satisfy project B (of the same
// org or another) just because it is cached, so the agent records, per image id, who obtained
// it from a registry: a project that pulled it with its credentials, or "anyone" when an
// anonymous pull succeeded. Before B's container is created from an image B has not obtained
// itself, the agent pulls it again with B's credentials (or anonymously); a failed pull refuses
// the run. Entries recorded per org by older agents ("org:<id>") no longer satisfy a project:
// the next run pulls once with the project's own credentials. The registry is asked every
// time (a pull resolves the manifest even when the layers are cached), so the check is the
// registry's own access control. berth/ images are never pulled and stay governed by the
// berth.org label check.

const principalAnyone = "*"

// maxLedgerImages bounds the ledger file; the oldest entries go first (they only cost a pull).
const maxLedgerImages = 4096

// hexRefRe matches what Docker resolves as an image id: sha256:<hex> or a bare hex prefix.
var hexRefRe = regexp.MustCompile(`^(?i:sha256:)?[0-9a-fA-F]+$`)

// checkImageRef refuses references Docker would resolve as an image id (sha256:<hex>, or a
// bare hex id prefix): an id names whatever is in the node's store, whoever put it there.
// Digests are accepted only as name@sha256:<64 hex>.
func checkImageRef(image string) error {
	if image == "" || hexRefRe.MatchString(image) {
		return invalid("image %q: image ids are not accepted, use name:tag or name@sha256:digest", image)
	}
	n, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return invalid("image %q: %v", image, err)
	}
	if c, ok := n.(reference.Canonical); ok && c.Digest().Algorithm().String() != "sha256" {
		return invalid("image %q: only sha256 digests are accepted", image)
	}
	return nil
}

// PullLedger records which principals obtained which image ids from a registry. It is shared
// by every Runtime of an agent (the backend IP switch creates a new one) and persisted so a
// restart does not force every image to be pulled again.
type PullLedger struct {
	path string
	log  *slog.Logger

	locks keyedMutex // per normalized image name: check, pull and create are one step

	mu sync.Mutex
	m  map[string]*ledgerEntry
}

type ledgerEntry struct {
	Principals []string  `json:"principals"`
	At         time.Time `json:"at"`
}

// NewPullLedger loads path (missing or unreadable means empty). An empty path keeps the ledger
// in memory only.
func NewPullLedger(path string, log *slog.Logger) *PullLedger {
	if log == nil {
		log = slog.Default()
	}
	l := &PullLedger{path: path, log: log, m: map[string]*ledgerEntry{}}
	if path == "" {
		return l
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Warn("image pull ledger unreadable; every registry image will be pulled again", "err", err)
		}
		return l
	}
	if err := json.Unmarshal(b, &l.m); err != nil {
		log.Warn("image pull ledger corrupt; every registry image will be pulled again", "err", err)
		l.m = map[string]*ledgerEntry{}
	}
	return l
}

// LabelProject is the project label the panel sets on containers.
const LabelProject = "berth.project"

// imageOwner is who asks to run an image: the container's org and project labels.
type imageOwner struct{ org, project string }

func ownerOf(labels map[string]string) imageOwner {
	return imageOwner{org: labels[LabelOrg], project: labels[LabelProject]}
}

// principal names the owner in the ledger; "" when nobody may reuse its pulls.
func (o imageOwner) principal() string {
	switch {
	case o.org == "" || strings.Contains(o.org, "/") || strings.Contains(o.project, "/"):
		return ""
	case o.project == "":
		return "" // missing project labels must never reuse legacy private pulls
	default:
		return "project:" + o.org + "/" + o.project
	}
}

func principalFor(o imageOwner, auth *agentpb.RegistryAuth) string {
	if auth == nil || (auth.GetUsername() == "" && auth.GetPassword() == "") {
		return principalAnyone
	}
	return o.principal() // credentials without an org: nobody may reuse the pull
}

// allowed reports whether o may use image id without pulling it again.
func (l *PullLedger) allowed(id string, o imageOwner) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.m[id]
	if e == nil {
		return false
	}
	want := o.principal()
	for _, p := range e.Principals {
		if p == principalAnyone || (want != "" && p == want) {
			return true
		}
	}
	return false
}

func (l *PullLedger) record(id, principal string) {
	if id == "" || principal == "" {
		return
	}
	l.mu.Lock()
	e := l.m[id]
	if e == nil {
		e = &ledgerEntry{}
		l.m[id] = e
	}
	e.At = time.Now().UTC()
	have := false
	for _, p := range e.Principals {
		have = have || p == principal
	}
	if !have {
		e.Principals = append(e.Principals, principal)
		sort.Strings(e.Principals)
	}
	if len(l.m) > maxLedgerImages {
		ids := make([]string, 0, len(l.m))
		for k := range l.m {
			ids = append(ids, k)
		}
		sort.Slice(ids, func(i, j int) bool { return l.m[ids[i]].At.Before(l.m[ids[j]].At) })
		for _, k := range ids[:len(l.m)-maxLedgerImages] {
			delete(l.m, k)
		}
	}
	var b []byte
	var err error
	if l.path != "" {
		b, err = json.Marshal(l.m)
	}
	l.mu.Unlock()
	if l.path == "" {
		return
	}
	if err == nil {
		err = writeFileAtomic(l.path, b)
	}
	if err != nil {
		l.log.Warn("persist image pull ledger", "err", err)
	}
}

func writeFileAtomic(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".image-pulls-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// lockImage serializes check-pull-create for one image name, so another org's pull cannot
// move the tag between the check and the container create.
func (l *PullLedger) lockImage(image string) func() {
	key := image
	if n, err := reference.ParseNormalizedNamed(image); err == nil {
		key = reference.TagNameOnly(n).String()
	}
	return l.locks.lock(key)
}

// imageStore is the slice of the Docker API the gate needs.
type imageStore interface {
	inspectImage(ctx context.Context, image string) (id string, labels map[string]string, found bool, err error)
	pullImage(ctx context.Context, image string, auth *agentpb.RegistryAuth) error
}

// admitImage makes sure owner may create a container from image and returns the image labels
// for the org label check. The caller holds lockImage(image).
func admitImage(ctx context.Context, st imageStore, l *PullLedger, image string, owner imageOwner, auth *agentpb.RegistryAuth) (map[string]string, error) {
	if err := checkImageRef(image); err != nil {
		return nil, err
	}
	id, labels, found, err := st.inspectImage(ctx, image)
	if err != nil {
		return nil, err
	}
	if isLocalBuild(image) {
		if !found {
			return nil, fmt.Errorf("image %s is not on this node", image)
		}
		return labels, nil
	}
	if found && l.allowed(id, owner) {
		return labels, nil
	}
	// Not obtained by this project (or by an anonymous pull): ask the registry with this
	// project's credentials. A cached copy is never a substitute.
	if err := st.pullImage(ctx, image, auth); err != nil {
		return nil, err
	}
	id, labels, found, err = st.inspectImage(ctx, image)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("image %s is missing after pull", image)
	}
	l.record(id, principalFor(owner, auth))
	return labels, nil
}

// cliImages adapts the moby client to imageStore.
type cliImages struct{ r *Runtime }

func (c cliImages) inspectImage(ctx context.Context, image string) (string, map[string]string, bool, error) {
	ins, err := c.r.cli.ImageInspect(ctx, image)
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return "", nil, false, nil
		}
		return "", nil, false, fmt.Errorf("inspect image: %w", err)
	}
	var labels map[string]string
	if ins.Config != nil {
		labels = ins.Config.Labels
	}
	return ins.ID, labels, true, nil
}

func (c cliImages) pullImage(ctx context.Context, image string, auth *agentpb.RegistryAuth) error {
	return c.r.pull(ctx, image, auth)
}
