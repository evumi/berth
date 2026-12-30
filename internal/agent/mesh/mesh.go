// Package mesh joins the node to the Headscale tailnet with the local tailscale CLI.
package mesh

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
)

// Executor runs a binary with an argv slice (never a shell). Tests inject a fake: the real
// tailscale on a developer machine belongs to its owner's tailnet.
type Executor interface {
	Run(ctx context.Context, name string, args []string, env []string) (output []byte, err error)
}

// ExecExecutor runs real binaries.
type ExecExecutor struct{}

func (ExecExecutor) Run(ctx context.Context, name string, args []string, env []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	return cmd.CombinedOutput()
}

var (
	tagRE  = regexp.MustCompile(`^tag:[a-z0-9][a-z0-9-]{0,62}$`)
	hostRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

// Joiner runs `tailscale up` against a login server.
type Joiner struct {
	Exec    Executor
	Binary  string // default "tailscale"
	TempDir string // where the auth key file is written; default os.TempDir()

	version atomic.Pointer[string] // of the last status read; Version
}

// Join brings the node into the mesh. The auth key goes through a 0600 file
// (--auth-key=file:<path>) so it never appears in argv or the process list.
func (j *Joiner) Join(ctx context.Context, req *Request) error {
	if err := req.validate(); err != nil {
		return err
	}
	f, err := os.CreateTemp(j.TempDir, "berth-tskey-*")
	if err != nil {
		return fmt.Errorf("write auth key: %w", err)
	}
	keyPath := f.Name()
	defer os.Remove(keyPath)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("write auth key: %w", err)
	}
	if _, err := f.WriteString(req.AuthKey); err != nil {
		f.Close()
		return fmt.Errorf("write auth key: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write auth key: %w", err)
	}

	args := []string{
		"up",
		"--login-server=" + req.LoginServer,
		"--auth-key=file:" + keyPath,
		"--accept-dns=false",
		"--reset",
	}
	if len(req.Tags) > 0 {
		args = append(args, "--advertise-tags="+strings.Join(req.Tags, ","))
	}
	if req.Hostname != "" {
		args = append(args, "--hostname="+req.Hostname)
	}
	out, err := j.exec().Run(ctx, j.bin(), args, nil)
	if err != nil {
		msg := strings.TrimSpace(strings.ReplaceAll(string(out), req.AuthKey, "***"))
		if len(msg) > 500 {
			msg = msg[:500]
		}
		return fmt.Errorf("tailscale up: %w: %s", err, msg)
	}
	return nil
}

func (j *Joiner) bin() string {
	if j.Binary == "" {
		return "tailscale"
	}
	return j.Binary
}

func (j *Joiner) exec() Executor {
	if j.Exec == nil {
		return ExecExecutor{}
	}
	return j.Exec
}

// Request mirrors agentpb.JoinMesh.
type Request struct {
	LoginServer string
	AuthKey     string
	// Tags to advertise. Leave empty when the pre-auth key carries the tags: Headscale rejects
	// advertised tags on a tagged key.
	Tags []string
	// Hostname shown in Headscale; optional, a DNS label.
	Hostname string
}

func (r *Request) validate() error {
	u, err := url.Parse(r.LoginServer)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return errors.New("login server must be an http(s) URL")
	}
	if r.AuthKey == "" || strings.ContainsAny(r.AuthKey, "\r\n") {
		return errors.New("invalid auth key")
	}
	for _, t := range r.Tags {
		if !tagRE.MatchString(t) {
			return fmt.Errorf("invalid tag %q", t)
		}
	}
	if r.Hostname != "" && !hostRE.MatchString(r.Hostname) {
		return fmt.Errorf("invalid hostname %q", r.Hostname)
	}
	return nil
}
