package cli

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/cli/catalog"
	linkids "github.com/evumi/berth/cli/internal/link"
)

type staticSiteState struct {
	Org         string `json:"org"`
	Project     string `json:"project"`
	Service     string `json:"service"`
	Environment string `json:"environment"`
	URL         string `json:"url"`
	LastID      string `json:"last_deployment_id"`
	LastSHA     string `json:"last_sha256"`
	PendingID   string `json:"pending_deployment_id,omitempty"`
	Input       string `json:"input,omitempty"`
	nextHashes  map[string]string
}

// staticHashes are the files of one live deployment, for the next incremental publish. They
// are a cache in their own file: site.json stays small enough for every CLI version.
type staticHashes struct {
	Deployment string            `json:"deployment_id"`
	Files      map[string]string `json:"files"`
}

const (
	stateName      = ".berth/site.json"
	hashesName     = ".berth/site-hashes.json"
	maxStateBytes  = 64 << 10
	maxHashesBytes = 4 << 20
)

// readStaticHashes returns the file hashes of deployment, or nil when they are missing,
// damaged or of another deployment. The next publish then uploads everything.
func readStaticHashes(root *os.Root, deployment string) map[string]string {
	fi, err := root.Lstat(hashesName)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxHashesBytes {
		return nil
	}
	f, err := root.Open(hashesName)
	if err != nil {
		return nil
	}
	defer f.Close()
	if !sameStaticFile(f, fi) {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(f, maxHashesBytes))
	var h staticHashes
	if err != nil || json.Unmarshal(b, &h) != nil || h.Deployment != deployment {
		return nil
	}
	return h.Files
}

func (h staticHashes) save(root *os.Root) error {
	data, err := json.Marshal(h)
	if err != nil || len(data) >= maxHashesBytes {
		return err
	}
	return replaceBerthFile(root, hashesName, append(data, '\n'))
}

func readStaticState(root *os.Root) (staticSiteState, error) {
	var state staticSiteState
	dir, err := root.Lstat(".berth")
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if !dir.IsDir() {
		return state, errors.New(".berth must be a directory, without symlinks")
	}
	fi, err := root.Lstat(stateName)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxStateBytes {
		return state, errors.New("invalid .berth/site.json file")
	}
	f, err := root.Open(stateName)
	if err != nil {
		return state, err
	}
	defer f.Close()
	if !sameStaticFile(f, fi) {
		return state, errors.New(".berth/site.json changed or is a hardlink")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxStateBytes+1))
	if err != nil {
		return state, err
	}
	if len(b) > maxStateBytes || json.Unmarshal(b, &state) != nil || state.Input != "" && (!filepath.IsLocal(state.Input) || isReservedStaticPath(filepath.ToSlash(state.Input))) {
		return state, errors.New("invalid .berth/site.json")
	}
	return state, nil
}

// Replace the binding atomically. It contains no credentials and is never part of a bundle.
func (st staticSiteState) save(root *os.Root) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return replaceBerthFile(root, stateName, append(data, '\n'))
}

func replaceBerthFile(root *os.Root, target string, data []byte) error {
	if err := root.Mkdir(".berth", 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	name := ".berth/site-" + rand.Text()
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(name)
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return root.Rename(name, target)
}

func siteName(input string) string {
	name := strings.ToLower(filepath.Base(input))
	for _, suffix := range []string{".tar.gz", ".tgz", ".tar", ".zip", ".html", ".htm"} {
		name = strings.TrimSuffix(name, suffix)
	}
	name = regexp.MustCompile("[^a-z0-9]+").ReplaceAllString(name, "-")
	name = strings.Trim(name[:min(len(name), 32)], "-")
	if name == "" {
		return "site"
	}
	return name
}

// A relative build output binds to the working directory so a clean rebuild of
// ./dist keeps the link. An absolute path outside it binds next to the input.
func staticBinding(path string) (*os.Root, staticSiteState, string, error) {
	var state staticSiteState
	input, err := filepath.Abs(path)
	if err != nil {
		return nil, state, "", err
	}
	info, err := os.Lstat(input)
	if err != nil {
		return nil, state, "", err
	}
	base := input
	if !info.IsDir() {
		base = filepath.Dir(input)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, state, "", err
	}
	if rel, err := filepath.Rel(cwd, input); err == nil && filepath.IsLocal(rel) {
		if _, err := os.Lstat(filepath.Join(base, stateName)); errors.Is(err, os.ErrNotExist) {
			base = cwd
		}
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, state, "", err
	}
	state, err = readStaticState(root)
	if err != nil {
		root.Close()
		return nil, state, "", err
	}
	// An incremental patch can establish a binding without ever selecting a
	// complete public build directory. Never infer the whole working tree.
	if path == "" && state.Service != "" && state.Input == "" {
		root.Close()
		return nil, state, "", errors.New("this binding has no full upload path, pass a file or directory explicitly")
	}
	if path == "" && state.Input != "" {
		// Never let a checked-in binding follow links to files outside this project.
		for p := filepath.Clean(state.Input); p != "."; p = filepath.Dir(p) {
			if info, err := root.Lstat(p); err != nil || info.Mode()&os.ModeSymlink != 0 {
				root.Close()
				return nil, state, "", errors.New("saved static input is missing or linked; pass a file or directory explicitly")
			}
		}
		input = filepath.Join(base, state.Input)
	}
	state.Input, err = filepath.Rel(base, input)
	if err != nil {
		root.Close()
		return nil, state, "", err
	}
	return root, state, input, nil
}

func publishCommand(ctx context.Context, args []string, out, errOut io.Writer) error {
	link := readProjectLink()
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() {
		fmt.Fprintln(errOut, "Usage: berth publish [file-or-dir] [flags]\nPublishes a directory, .zip, .tar.gz or file. Reuses .berth/site.json on later runs.")
		fs.PrintDefaults()
	}
	panel := fs.String("panel", os.Getenv("BERTH_PANEL"), "Panel origin URL")
	dir := fs.String("config-dir", os.Getenv("BERTH_CONFIG_DIR"), "Credential directory")
	org := fs.String("org", os.Getenv("BERTH_ORG"), catalog.IDUsage("org"))
	project := fs.String("project", os.Getenv("BERTH_PROJECT"), catalog.IDUsage("project"))
	service := fs.String("service", os.Getenv("BERTH_SERVICE"), catalog.IDUsage("service"))
	env := fs.String("env", os.Getenv("BERTH_ENV"), catalog.IDUsage("env"))
	name := fs.String("name", "", "Name of a new site (default: input basename)")
	var msg string
	fs.StringVar(&msg, "message", "", "Deployment note")
	fs.StringVar(&msg, "m", "", "Deployment note")
	fs.String("artifact-kind", "", "site, doc, slides, data, diagram, gallery or empty for automatic")
	fs.String("title", "", "Artifact title")
	fs.String("description", "", "Artifact description")
	fs.String("tags", "", "Up to ten comma-separated tags")
	fs.Bool("spa", false, "Fall back to index.html")
	fs.Bool("clean-urls", false, "Serve pages without .html")
	fs.Bool("auto-viewer", false, "Preview a single asset")
	autoEvumi := fs.Bool("auto-evumi", false, "Enable automatic Evumi analytics (use =false to disable, needs services:write)")
	fs.Bool("directory-listing", false, "Show directory listings")
	ttl := fs.String("ttl", "", "Lifetime, e.g. 24h or 7d (0 clears it)")
	var base string
	fs.Func("base-deployment-id", "Publish only if this deployment is still live (defaults to the saved version or no live deployment)", func(id string) error {
		if err := catalog.ValidID(id); err != nil {
			return err
		}
		base = id
		return nil
	})
	force := fs.Bool("force", false, "Replace the live version even after another publish")
	noWait := fs.Bool("no-wait", false, "Return the deployment without waiting")
	wait := fs.Bool("wait", true, "Follow deployment logs until live")
	asJSON := fs.Bool("json", false, "Print deployment JSON instead of the live URL")
	var path string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		if path != "" || fs.Arg(0) == "" {
			return errors.New("expected a single file or directory")
		}
		path = fs.Arg(0)
		args = fs.Args()[1:]
	}
	s, err := configStore(*dir)
	if err != nil {
		return err
	}
	s.token = strings.TrimSpace(os.Getenv("BERTH_TOKEN"))
	origin, err := s.resolvePanel(ctx, *panel, &link, errOut)
	if err != nil {
		return err
	}
	root, state, source, err := staticBinding(path)
	if err != nil {
		return err
	}
	defer root.Close()
	// Precedence: flags > BERTH_* env > saved binding (.berth/site.json) > .berth/project.json.
	// The binding is this site; the link is only the directory's usual service.
	if *org == "" {
		*org = state.Org
	}
	if *org == "" {
		*org = link.Org
	}
	if *org == "" {
		return errors.New("--org is required (or set BERTH_ORG)")
	}
	sameOrg := state.Org == *org
	// An explicit create target takes precedence over both a saved binding
	// and BERTH_SERVICE. A service ID and a new site name are ambiguous.
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	if explicit["name"] && explicit["service"] {
		return errors.New("--name creates a new site and cannot be combined with --service")
	}
	createSite := !explicit["service"] && (explicit["project"] || explicit["name"])
	if createSite {
		*service = ""
	}
	if *project == "" && sameOrg && (*service == "" || state.Service == *service) {
		*project = state.Project
	}
	if !createSite && *service == "" && sameOrg && *project == state.Project {
		*service = state.Service
	}
	linked := link.ids().Fill(linkids.IDs{Org: *org, Project: *project, Service: *service})
	if state.Service == "" {
		if *project == "" {
			*project = linked.Project
		}
		if !createSite && *service == "" {
			*service = linked.Service
		}
	}
	sameService := sameOrg && *service != "" && state.Service == *service
	if *env == "" {
		if sameService {
			*env = state.Environment
		} else if !explicit["env"] {
			*env = linked.Env
		}
	}
	for key, value := range map[string]string{"org": *org, "project": *project, "service": *service, "env": *env} {
		if value != "" && catalog.ValidID(value) != nil {
			return fmt.Errorf("invalid --%s ID", key)
		}
	}
	if *service == "" && *project == "" {
		return errors.New("provide --service or --project to create a new static site")
	}
	q := url.Values{"source": {"cli"}}
	if *env != "" {
		q.Set("environment_id", *env)
	}
	if msg != "" {
		q.Set("message", msg)
	}
	if *ttl != "" {
		seconds, err := catalog.StaticTTL(*ttl)
		if err != nil {
			return fmt.Errorf("--ttl: %w", err)
		}
		q.Set("ttl_seconds", strconv.Itoa(seconds))
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "spa":
			q.Set("spa_fallback", f.Value.String())
		case "clean-urls", "auto-viewer", "auto-evumi", "directory-listing", "artifact-kind", "title", "description", "tags":
			q.Set(strings.ReplaceAll(f.Name, "-", "_"), f.Value.String())
		}
	})
	sameTarget := sameService && state.Environment == *env
	var pending string
	switch {
	case base != "" && *force:
		return errors.New("--base-deployment-id and --force cannot be used together")
	case base != "" && *service == "":
		return errors.New("--base-deployment-id requires an existing service")
	case *force:
		q.Set("force", "true")
	default:
		if base == "" && sameTarget {
			base, pending = state.LastID, state.PendingID
			if (base != "" && catalog.ValidID(base) != nil) || (pending != "" && catalog.ValidID(pending) != nil) {
				return errors.New("invalid deployment ID in .berth/site.json")
			}
		}
		// An explicit empty base requires no live deployment, including on first bind.
		q.Set("base_deployment_id", base)
	}
	h := transport()
	var (
		b          []byte
		nextHashes map[string]string
		patched    bool
	)
	// Automatic SHA-256 delta-patch fast path: when republishing a directory to an existing
	// bound site with a confirmed LastID and cached file hashes, send a compact PATCH instead
	// of re-archiving and uploading unchanged files.
	if *service != "" && sameTarget && !*force && base != "" && base == state.LastID {
		plan, useDelta, deltaErr := buildStaticDeltaPlan(ctx, source, readStaticHashes(root, base))
		if deltaErr != nil {
			return deltaErr
		}
		if useDelta {
			patchBody := map[string]any{
				"base_deployment_id": base,
				"source":             "cli",
			}
			if *env != "" {
				patchBody["environment_id"] = *env
			}
			if msg != "" {
				patchBody["message"] = msg
			}
			if *ttl != "" {
				if seconds, err := catalog.StaticTTL(*ttl); err == nil {
					patchBody["ttl_seconds"] = seconds
				}
			}
			fs.Visit(func(f *flag.Flag) {
				switch f.Name {
				case "spa":
					patchBody["spa_fallback"] = f.Value.String() == "true"
				case "clean-urls", "auto-viewer", "auto-evumi", "directory-listing":
					patchBody[strings.ReplaceAll(f.Name, "-", "_")] = f.Value.String() == "true"
				case "artifact-kind", "title", "description":
					patchBody[strings.ReplaceAll(f.Name, "-", "_")] = f.Value.String()
				case "tags":
					var tags []string
					for part := range strings.SplitSeq(f.Value.String(), ",") {
						if t := strings.TrimSpace(part); t != "" {
							tags = append(tags, t)
						}
					}
					patchBody["tags"] = tags
				}
			})
			if len(plan.upsert) > 0 {
				patchBody["upsert"] = plan.upsert
			}
			if len(plan.deletes) > 0 {
				patchBody["delete"] = plan.deletes
			}
			encoded, merr := json.Marshal(patchBody)
			if merr == nil && len(encoded) <= staticPatchLimit {
				fmt.Fprintf(errOut, "Patching %s (%d changed, %d deleted, %d unchanged skipped)…\n", *service, len(plan.upsert), len(plan.deletes), plan.unchanged)
				ph := *h
				ph.Timeout = 10 * time.Minute
				pb, perr := callRaw(ctx, s, origin, &ph, http.MethodPatch, "/orgs/"+*org+"/services/"+*service+"/static-files", encoded)
				if perr == nil {
					b = pb
					nextHashes = plan.nextHashes
					patched = true
				} else if !patchUnsupported(perr) {
					// Our own pending upload went live meanwhile: the full upload below moves
					// to that base.
					pe, ok := errors.AsType[*panelResponseError](perr)
					if !ok || pe.status != http.StatusConflict || pending == "" || pending == base || pe.liveDeploymentID != pending {
						return perr
					}
				}
			}
		}
	}

	if !patched {
		input, err := openStaticInput(ctx, source)
		if err != nil {
			return err
		}
		defer input.Close()
		if *service == "" {
			if *name == "" {
				*name = siteName(source)
			}
			create, _ := catalog.Lookup("service create")
			createArgs := catalog.Args{"org": *org, "project": *project, "name": *name, "kind": "static"}
			// The panel chooses analytics defaults on creation. The upload still
			// starts the requested lifetime from the server's publication time.
			if *ttl != "" && *ttl != "0" {
				createArgs["static-ttl"] = *ttl
			}
			if explicit["auto-evumi"] {
				createArgs["auto-evumi"] = *autoEvumi
				q.Del("auto_evumi")
			}
			// Inference is a creation default. A subsequent deploy-only upload must
			// never change a site's settings or require additional scopes.
			if kind := inferArtifactKind(input.singlePath); kind != "" && !explicit["artifact-kind"] {
				createArgs["static-artifact-kind"] = kind
				if !explicit["auto-viewer"] {
					createArgs["static-auto-viewer"] = true
				}
			}
			for _, key := range []string{"artifact-kind", "title", "description", "tags"} {
				if explicit[key] {
					createArgs["static-"+key] = fs.Lookup(key).Value.String()
					q.Del(strings.ReplaceAll(key, "-", "_"))
				}
			}
			req, err := create.Build(createArgs)
			if err != nil {
				return err
			}
			cb, err := callRaw(ctx, s, origin, h, req.Method, req.URL(), req.Body)
			if err != nil {
				return err
			}
			var created struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(cb, &created) != nil || catalog.ValidID(created.ID) != nil {
				return errors.New("API returned a service without an ID")
			}
			*service = created.ID
			fmt.Fprintf(errOut, "Created static site %s.\n", *service)
			state = staticSiteState{Org: *org, Project: *project, Service: *service, Environment: *env, Input: state.Input}
			if err := state.save(root); err != nil {
				return fmt.Errorf("created %s, could not save .berth/site.json: %w", *service, err)
			}
		}
		b, err = input.publish(ctx, s, origin, h, *org, *service, q, errOut)
		// A deployment-only grant cannot GET deployment status. The panel's
		// guarded write confirms the last live base, or tells us our own pending
		// upload went live. Only retry that exact ID, with the same guard.
		if conflict, ok := errors.AsType[*panelResponseError](err); ok && conflict.status == http.StatusConflict &&
			pending != "" && pending != base && conflict.liveDeploymentID == pending {
			base = pending
			q.Set("base_deployment_id", base)
			b, err = input.publish(ctx, s, origin, h, *org, *service, q, errOut)
		}
		if err != nil {
			return err
		}
		nextHashes = input.fileHashes
	}
	if !sameTarget {
		state = staticSiteState{Input: state.Input}
	}
	state.Org, state.Project, state.Service, state.Environment = *org, *project, *service, *env
	if !*force && state.LastID != base {
		state.LastID, state.LastSHA = base, ""
	}
	state.nextHashes = nextHashes
	return state.finish(ctx, s, origin, h, root, b, *wait && !*noWait, *asJSON, out, errOut)
}

// patchUnsupported: an older panel, or a proxy in front of it, does not know the incremental
// route. The full upload carries the same base deployment, so falling back stays guarded.
func patchUnsupported(err error) bool {
	switch responseStatus(err) {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	}
	return false
}

func inferArtifactKind(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".markdown":
		return "doc"
	case ".csv", ".tsv", ".json":
		return "data"
	case ".svg":
		return "diagram"
	}
	return ""
}

// The binding records an accepted deployment separately from the confirmed
// live one. Fork and sandbox --wait calls follow without rebinding the caller.
func (state staticSiteState) finish(ctx context.Context, s store, origin string, h *http.Client, root *os.Root, b []byte, follow, asJSON bool, out, errOut io.Writer) error {
	var dep struct {
		ID          string `json:"id"`
		Deployment  string `json:"deployment_id"`
		Environment string `json:"environment_id"`
		Status      string `json:"status"`
		URL         string `json:"url"`
		SHA         string `json:"static_bundle_sha256"`
	}
	if json.Unmarshal(b, &dep) != nil {
		return errors.New("invalid deployment response")
	}
	if dep.ID == "" {
		dep.ID = dep.Deployment
	}
	if catalog.ValidID(dep.ID) != nil {
		return errors.New("API returned a deployment without an ID")
	}
	if dep.Environment != "" {
		state.Environment = dep.Environment
	}
	state.URL = dep.URL
	save := func() error {
		if root == nil {
			return nil
		}
		if err := state.save(root); err != nil {
			return fmt.Errorf("deployment %s accepted, could not save .berth/site.json: %w", dep.ID, err)
		}
		return nil
	}
	if !terminalStatus[dep.Status] {
		// Persist acceptance before opening SSE so an interrupted stream
		// never loses the deployment or advances the confirmed live version.
		state.PendingID = dep.ID
		if err := save(); err != nil {
			return err
		}
	}
	started := time.Now()
	if follow && !terminalStatus[dep.Status] {
		fmt.Fprintf(errOut, "Following deployment %s.\n", dep.ID)
		status, msg, err := followDeployment(ctx, s, origin, h, state.Org, dep.ID, errOut, true)
		if err != nil {
			if denied, ok := errors.AsType[*panelResponseError](err); ok && denied.status == http.StatusForbidden && denied.requiredScope == "logs:read" {
				fmt.Fprintf(errOut, "Deployment %s accepted. Unable to follow it without logs:read. Live status is unconfirmed.\n", dep.ID)
				return printJSON(b, out)
			}
			return fmt.Errorf("deployment %s accepted, could not confirm live status: %w", dep.ID, err)
		}
		if status != "live" {
			state.PendingID = ""
			if err := save(); err != nil {
				return err
			}
			return fmt.Errorf("deployment %s ended %s: %s", dep.ID, sanitize(status), sanitize(msg))
		}
		dep.Status = status
		if asJSON {
			var final map[string]json.RawMessage
			if err := json.Unmarshal(b, &final); err != nil {
				return err
			}
			final["status"] = json.RawMessage(`"live"`)
			b, err = json.Marshal(final)
			if err != nil {
				return err
			}
		}
	}
	if terminalStatus[dep.Status] && dep.Status != "live" {
		return fmt.Errorf("deployment %s ended %s", dep.ID, sanitize(dep.Status))
	}
	if dep.Status == "live" {
		state.LastID, state.LastSHA, state.PendingID = dep.ID, dep.SHA, ""
		if err := save(); err != nil {
			return err
		}
		if root != nil && len(state.nextHashes) > 0 {
			// Only a cache: without it the next publish uploads everything.
			_ = staticHashes{Deployment: dep.ID, Files: state.nextHashes}.save(root)
		}
	}
	if asJSON || !follow {
		return printJSON(b, out)
	}
	u, err := url.Parse(dep.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return fmt.Errorf("deployment %s is live but no HTTPS URL was returned", dep.ID)
	}
	if isTerminalWriter(errOut) {
		fmt.Fprintf(errOut, "Live in %s → %s\n", formatElapsed(time.Since(started)), clickableURL(dep.URL))
	}
	_, err = fmt.Fprintln(out, dep.URL)
	return err
}
