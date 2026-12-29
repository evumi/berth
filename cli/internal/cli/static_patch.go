package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/evumi/berth/cli/catalog"
	linkids "github.com/evumi/berth/cli/internal/link"
)

const staticPatchLimit = 16 << 20

// Read each local input once, including for a retry after a pending deployment
// goes live. No local path is sent to the panel or exposed to MCP.
func patchFiles(ctx context.Context, pairs []string) ([]catalog.StaticFile, error) {
	files := make([]catalog.StaticFile, 0, len(pairs))
	left := int64(staticPatchLimit)
	for _, pair := range pairs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dest, src, ok := strings.Cut(pair, "=")
		if !ok || src == "" || dest == "." || isReservedStaticPath(dest) {
			return nil, errors.New("--file requires a relative destination path=localfile")
		}
		src = filepath.Clean(src)
		for part := range strings.SplitSeq(filepath.ToSlash(src), "/") {
			if part != "" && part != ".." && isReservedStaticPath(part) {
				return nil, errors.New("--file cannot read a reserved path")
			}
		}
		info, err := os.Lstat(src)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("--file requires a regular file without links or reserved names")
		}
		file, err := os.Open(src)
		if err != nil {
			return nil, err
		}
		if !sameStaticFile(file, info) {
			file.Close()
			return nil, errors.New("--file changed during upload or is a hardlink")
		}
		data, err := io.ReadAll(io.LimitReader(file, left+1))
		file.Close()
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > left {
			return nil, errors.New("static patch exceeds 16 MiB")
		}
		entry := catalog.StaticFile{Path: dest}
		if utf8.Valid(data) && !bytes.Contains(data, []byte{0}) {
			entry.Content = new(string(data))
		} else {
			entry.Encoding = "base64"
			entry.Content = new(base64.StdEncoding.EncodeToString(data))
		}
		left -= int64(len(*entry.Content))
		if left < 0 {
			return nil, errors.New("encoded static patch exceeds 16 MiB")
		}
		files = append(files, entry)
	}
	return files, nil
}

func patchStatic(ctx context.Context, s store, origin string, h *http.Client, fs *flag.FlagSet, in *invocation, link projectLink, out, errOut io.Writer) error {
	root, err := os.OpenRoot(".")
	if err != nil {
		return err
	}
	defer root.Close()
	state, err := readStaticState(root)
	if err != nil {
		return err
	}
	fs.Visit(func(f *flag.Flag) { in.set[f.Name] = true })
	if state.Org == "" && *in.strs["org"] == "" {
		*in.strs["org"] = link.Org
	}
	org, service := *in.strs["org"], *in.strs["service"]
	if org == "" {
		org = state.Org
	}
	if service == "" && org == state.Org {
		service = state.Service
	}
	if service == "" && link.Service != "" {
		return linkids.ExplicitError("berth static patch", "--service (or BERTH_SERVICE)")
	}
	// Without a binding for this service, a link to the same one still names its environment.
	if env := in.strs["env"]; *env == "" && !in.set["env"] && *in.strs["data-file"] == "" && service != "" && (state.Org != org || state.Service != service) {
		*env = link.ids().Fill(linkids.IDs{Org: org, Project: os.Getenv("BERTH_PROJECT"), Service: service}).Env
	}
	args := in.args()
	if len(in.patchFiles) > 0 {
		if in.set["upsert"] || in.set["data-file"] {
			return errors.New("--file cannot be combined with --upsert or --data-file")
		}
		files, err := patchFiles(ctx, in.patchFiles)
		if err != nil {
			return err
		}
		args["upsert"] = files
	}
	args["org"], args["service"] = org, service
	// Build once to respect explicit JSON body values (including an empty base).
	req, err := in.spec.cmd.Build(args)
	if err != nil {
		return err
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(req.Body, &body); err != nil {
		return err
	}
	var settings struct {
		Environment *string `json:"environment_id"`
		Base        *string `json:"base_deployment_id"`
		Force       bool    `json:"force"`
	}
	if err := json.Unmarshal(req.Body, &settings); err != nil {
		return errors.New("invalid patch options")
	}
	if state.Org != org || state.Service != service {
		state = staticSiteState{Org: org, Service: service}
	}
	if settings.Environment != nil {
		if *settings.Environment != state.Environment {
			state = staticSiteState{Org: org, Project: state.Project, Service: service, Environment: *settings.Environment}
		}
	} else if state.Environment != "" {
		body["environment_id"], _ = json.Marshal(state.Environment)
	}
	if state.Environment != "" && catalog.ValidID(state.Environment) != nil {
		return errors.New("invalid environment ID")
	}
	var pending string
	if !settings.Force {
		if settings.Base != nil {
			if state.LastID != *settings.Base {
				state.LastID, state.LastSHA = *settings.Base, ""
			}
		} else {
			pending = state.PendingID
			if (state.LastID != "" && catalog.ValidID(state.LastID) != nil) || (pending != "" && catalog.ValidID(pending) != nil) {
				return errors.New("invalid deployment ID in .berth/site.json")
			}
			// On first use the panel guards the snapshot read at the start of
			// PATCH. If we have only a pending ID, require the panel to confirm
			// that exact ID before using it as the new base.
			if state.LastID != "" || pending != "" {
				body["base_deployment_id"], _ = json.Marshal(state.LastID)
			}
		}
	}
	sendPatch := func() ([]byte, error) {
		b, err := json.Marshal(body)
		if err != nil || len(b) > staticPatchLimit {
			return nil, errors.New("static patch must fit in 16 MiB of JSON")
		}
		return callRaw(ctx, s, origin, h, req.Method, req.URL(), b)
	}
	b, err := sendPatch()
	if conflict, ok := errors.AsType[*panelResponseError](err); ok && conflict.status == http.StatusConflict &&
		pending != "" && pending != state.LastID && conflict.liveDeploymentID == pending {
		state.LastID, state.LastSHA = pending, ""
		body["base_deployment_id"], _ = json.Marshal(pending)
		b, err = sendPatch()
	}
	if err != nil {
		return err
	}
	if in.table {
		var result bytes.Buffer
		if err := state.finish(ctx, s, origin, h, root, b, in.wait && !in.noWait, true, &result, errOut); err != nil {
			return err
		}
		return printTable(result.Bytes(), out)
	}
	return state.finish(ctx, s, origin, h, root, b, in.wait && !in.noWait, in.asJSON, out, errOut)
}
