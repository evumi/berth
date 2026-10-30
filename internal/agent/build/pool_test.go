package build

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

func TestPoolNamesNeverCollide(t *testing.T) {
	m := &daemons{cfg: &Config{NamePrefix: "berth-buildkit-"}}
	prod, prev := pool{org: "org1"}, pool{org: "org1", preview: true}
	if m.containerName(prod) != "berth-buildkit-org1" {
		t.Fatalf("production daemon renamed: %s (its cache would go cold)", m.containerName(prod))
	}
	if m.containerName(prev) == m.containerName(prod) || m.volumeName(prev, ModeStandard) == m.volumeName(prod, ModeStandard) {
		t.Fatal("preview shares the production daemon or its state volume")
	}
	// An org id that looks like another org's preview daemon is not a valid id.
	if idRe.MatchString("org1" + previewSuffix) {
		t.Fatal("org ids may contain the preview suffix")
	}
	if got := poolOf(m.labels(prev)); got != prev {
		t.Fatalf("preview labels read back as %+v", got)
	}
	if got := poolOf(m.labels(prod)); got != prod {
		t.Fatalf("production labels read back as %+v", got)
	}
	labels := m.labels(prod)
	labels[labelImage], labels[labelMode], labels[labelLimits], labels[labelRuntime] = "img", string(ModeStandard), "l", "r"
	if !daemonCurrent(labels, prod, ModeStandard, "img", "l", "r") || daemonCurrent(labels, prev, ModeStandard, "img", "l", "r") {
		t.Fatal("pool label not part of the daemon identity")
	}
}

func TestRailpackCacheKeyScopesPreviews(t *testing.T) {
	if got := railpackCacheKey("org1", "prj1", ""); got != "org1-prj1" {
		t.Fatalf("production key changed: %s", got)
	}
	a, b := railpackCacheKey("org1", "prj1", "envA"), railpackCacheKey("org1", "prj1", "envB")
	if a == "org1-prj1" || a == b {
		t.Fatalf("preview keys not scoped: %s %s", a, b)
	}
}

func TestPreviewEnv(t *testing.T) {
	if previewEnv(&agentpb.Build{EnvironmentId: "env1"}) != "" {
		t.Fatal("production build scoped to an environment")
	}
	if previewEnv(&agentpb.Build{Preview: true, EnvironmentId: "env1"}) != "env1" {
		t.Fatal("preview build not scoped")
	}
}

// A preview build creates its own daemon, state volume and bth- network, labelled as the
// org's preview pool; nothing of the production daemon is touched.
func TestPreviewPoolCreatesSeparateDaemon(t *testing.T) {
	t.Setenv(buildkitGHCRMirrorsEnv, "")
	var mu sync.Mutex
	var volumes, networks, containers []string
	var netLabels, ctrLabels map[string]string
	var bridge string
	cfg := &Config{NamePrefix: "berth-test-", BuildkitImage: DefaultBuildkitImage, StartTimeout: time.Nanosecond}
	cli, err := client.New(client.WithHost("http://docker.test"), client.WithAPIVersion("1.56"), client.WithHTTPClient(&http.Client{Transport: buildRoundTripper(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		status, body := http.StatusOK, `{}`
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/info"):
		case strings.Contains(p, "berth-test-org/") || strings.HasSuffix(p, "berth-test-org"):
			t.Errorf("preview build touched the production daemon: %s %s", r.Method, p)
			status = http.StatusInternalServerError
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/containers/berth-test-org.preview/json"),
			r.Method == http.MethodGet && strings.HasSuffix(p, "/networks/berth-test-org.preview"):
			status, body = http.StatusNotFound, `{"message":"not found"}`
		case strings.HasSuffix(p, "/volumes/create"):
			var v struct{ Name string }
			_ = json.NewDecoder(r.Body).Decode(&v)
			volumes = append(volumes, v.Name)
		case strings.HasSuffix(p, "/networks/create"):
			var n struct {
				Name    string
				Labels  map[string]string
				Options map[string]string
			}
			_ = json.NewDecoder(r.Body).Decode(&n)
			networks, netLabels, bridge = append(networks, n.Name), n.Labels, n.Options[bridgeNameOption]
			body = `{"Id":"n1"}`
		case strings.Contains(p, "/images/") && strings.HasSuffix(p, "/json"):
			body = `{"Id":"sha256:1"}`
		case strings.HasSuffix(p, "/containers/create"):
			var c struct{ Labels map[string]string }
			_ = json.NewDecoder(r.Body).Decode(&c)
			containers, ctrLabels = append(containers, r.URL.Query().Get("name")), c.Labels
			body = `{"Id":"c1"}`
		case strings.HasSuffix(p, "/containers/berth-test-org.preview/start"):
			status = http.StatusNoContent
		case strings.HasSuffix(p, "/exec"):
			status, body = http.StatusInternalServerError, `{"message":"test stops at cgroup preparation"}`
		default:
			t.Errorf("unexpected Docker request %s %s", r.Method, p)
			status = http.StatusInternalServerError
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	m := newDaemons(cli, cfg, slog.Default())
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := m.ensureMode(ctx, pool{org: "org", preview: true}, ModeStandard, newLineWriter(NewRedactor(nil), nil)); err == nil {
		t.Fatal("fake must stop before connecting")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(volumes) != 1 || volumes[0] != "berth-test-org.preview-state-standard" {
		t.Fatalf("volumes %v", volumes)
	}
	if len(networks) != 1 || networks[0] != "berth-test-org.preview" || !strings.HasPrefix(bridge, docker.BridgePrefix) {
		t.Fatalf("networks %v bridge %q: the isolation chain must cover the preview daemon", networks, bridge)
	}
	if len(containers) != 1 || containers[0] != "berth-test-org.preview" {
		t.Fatalf("containers %v", containers)
	}
	for _, l := range []map[string]string{netLabels, ctrLabels} {
		if l[labelPool] != "preview" || l[LabelOrg] != "org" || l[LabelBuildkit] != "1" {
			t.Fatalf("labels %v", l)
		}
	}
}

// The idle reaper stops both of an org's daemons, and only daemons whose name matches their
// labels.
func TestReapStopsPreviewDaemon(t *testing.T) {
	var mu sync.Mutex
	stopped := map[string]bool{}
	started := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	cli, err := client.New(client.WithHost("http://docker.test"), client.WithAPIVersion("1.56"), client.WithHTTPClient(&http.Client{Transport: buildRoundTripper(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		status, body := http.StatusOK, `{}`
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/containers/json"):
			body = `[` +
				`{"Id":"prod","Names":["/berth-test-org"],"Labels":{"berth.buildkit":"1","berth.org":"org"}},` +
				`{"Id":"prev","Names":["/berth-test-org.preview"],"Labels":{"berth.buildkit":"1","berth.org":"org","berth.buildkit.pool":"preview"}},` +
				`{"Id":"forged","Names":["/berth-test-other"],"Labels":{"berth.buildkit":"1","berth.org":"org","berth.buildkit.pool":"preview"}}]`
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/json"):
			body = `{"State":{"Running":true,"StartedAt":"` + started + `"}}`
		case strings.HasSuffix(p, "/stop"):
			stopped[strings.Split(strings.TrimPrefix(p, "/v1.56/containers/"), "/")[0]] = true
			status = http.StatusNoContent
		default:
			t.Errorf("unexpected Docker request %s %s", r.Method, p)
			status = http.StatusInternalServerError
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	m := newDaemons(cli, &Config{NamePrefix: "berth-test-", IdleTimeout: time.Minute}, slog.Default())
	m.reap(context.Background())
	mu.Lock()
	defer mu.Unlock()
	if !stopped["prod"] || !stopped["prev"] || stopped["forged"] || len(stopped) != 2 {
		t.Fatalf("stopped %v", stopped)
	}
}
