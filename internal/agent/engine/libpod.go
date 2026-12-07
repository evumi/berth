package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Podman's Docker-compatible API (6.2) cannot select an OCI runtime for a new container and
// hides two facts the agent needs: the runtime a container really runs with and whether a user
// stopped it. Gaps only, never a second way to manage containers.

// DefaultPodmanSandboxSocket is the second Podman API service the installer runs with runsc as
// its default runtime (berth-podman-runsc.service): containers created through it run under
// gVisor and are otherwise ordinary containers of the same rootful Podman.
const DefaultPodmanSandboxSocket = "unix:///run/berth/podman-runsc.sock"

// EnvSandboxSocket overrides DefaultPodmanSandboxSocket.
const EnvSandboxSocket = "BERTH_RUNSC_SOCKET"

// SandboxHost is the endpoint of Podman's runsc API service; "" on Docker, which selects the
// runtime per container.
func (c Config) SandboxHost() string {
	if c.EngineKind() != Podman {
		return ""
	}
	s := strings.TrimSpace(os.Getenv(EnvSandboxSocket))
	if s == "" {
		s = DefaultPodmanSandboxSocket
	}
	if strings.HasPrefix(s, "/") {
		s = "unix://" + s
	}
	return s
}

// Libpod is a minimal client of Podman's native API on a unix socket.
type Libpod struct {
	hc *http.Client
}

// NewLibpod returns a client for host (unix:///path or an absolute path); nil for anything else.
func NewLibpod(host string) *Libpod {
	p, ok := strings.CutPrefix(host, "unix://")
	if !ok && !strings.HasPrefix(host, "/") {
		return nil
	}
	if !ok {
		p = host
	}
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", p)
	}
	return &Libpod{hc: &http.Client{Transport: &http.Transport{DialContext: dial}, Timeout: 30 * time.Second}}
}

// LibpodContainer is the part of a libpod container inspect the agent reads.
type LibpodContainer struct {
	OCIRuntime string `json:"OCIRuntime"`
	State      struct {
		StoppedByUser bool `json:"StoppedByUser"`
	} `json:"State"`
}

// RuntimeName is the runtime's name: Podman records the configured path for some runtimes.
func (c LibpodContainer) RuntimeName() string { return path.Base(c.OCIRuntime) }

// Inspect reads one container.
func (l *Libpod) Inspect(ctx context.Context, id string) (LibpodContainer, error) {
	var out LibpodContainer
	err := l.get(ctx, "/containers/"+url.PathEscape(id)+"/json", &out)
	return out, err
}

// DefaultRuntime is the OCI runtime the service creates containers with.
func (l *Libpod) DefaultRuntime(ctx context.Context) (string, error) {
	var out struct {
		Host struct {
			OCIRuntime struct {
				Name string `json:"name"`
				Path string `json:"path"`
			} `json:"ociRuntime"`
		} `json:"host"`
	}
	if err := l.get(ctx, "/info", &out); err != nil {
		return "", err
	}
	if p := out.Host.OCIRuntime.Path; p != "" {
		return path.Base(p), nil
	}
	return out.Host.OCIRuntime.Name, nil
}

// get calls a libpod route; v4.0.0 is the oldest prefix every Podman 6 serves.
func (l *Libpod) get(ctx context.Context, route string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://d/v4.0.0/libpod"+route, nil)
	if err != nil {
		return err
	}
	res, err := l.hc.Do(req)
	if err != nil {
		return fmt.Errorf("libpod %s: %w", route, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("libpod %s: %s: %s", route, res.Status, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(v)
}

// Checkpoint exports a running Podman container's CRIU/gVisor checkpoint archive to exportPath.
func (l *Libpod) Checkpoint(ctx context.Context, containerID, exportPath string, keepRunning bool) error {
	q := url.Values{}
	q.Set("export", "true")
	q.Set("tcpEstablished", "false")
	if keepRunning {
		q.Set("leaveRunning", "true")
	}
	route := "/containers/" + url.PathEscape(containerID) + "/checkpoint?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://d/v4.0.0/libpod"+route, nil)
	if err != nil {
		return err
	}
	hc := &http.Client{Transport: l.hc.Transport, Timeout: 5 * time.Minute}
	res, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("libpod checkpoint: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("libpod checkpoint: %s: %s", res.Status, strings.TrimSpace(string(b)))
	}
	f, err := os.OpenFile(exportPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create checkpoint archive: %w", err)
	}
	n, err := io.Copy(f, io.LimitReader(res.Body, core.MaxSandboxCheckpointBytes+1))
	if err != nil {
		_ = f.Close()
		_ = os.Remove(exportPath)
		return fmt.Errorf("write checkpoint archive: %w", err)
	}
	if n > core.MaxSandboxCheckpointBytes {
		_ = f.Close()
		_ = os.Remove(exportPath)
		return fmt.Errorf("checkpoint archive exceeds maximum allowed size of %d bytes", core.MaxSandboxCheckpointBytes)
	}
	return f.Close()
}

// Restore imports a checkpoint archive from archivePath and starts the restored container.
func (l *Libpod) Restore(ctx context.Context, archivePath, newName string) (string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", fmt.Errorf("open checkpoint archive: %w", err)
	}
	defer f.Close()
	q := url.Values{}
	q.Set("import", "true")
	if newName != "" {
		q.Set("name", newName)
	}
	route := "/containers/restore?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://d/v4.0.0/libpod"+route, f)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-tar")
	hc := &http.Client{Transport: l.hc.Transport, Timeout: 5 * time.Minute}
	res, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("libpod restore: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return "", fmt.Errorf("libpod restore: %s: %s", res.Status, strings.TrimSpace(string(b)))
	}
	var out struct {
		ID string `json:"Id"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("libpod restore decode: %w", err)
	}
	return out.ID, nil
}
