package build

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

func TestBuildkitRuntimeCapabilitiesAndIdentity(t *testing.T) {
	m := &daemons{cfg: &Config{}}
	standard, rootless := m.spec(ModeStandard), m.spec(ModeRootless)
	if !slices.Equal(standard.capAdd, []string{"SYS_ADMIN", "NET_ADMIN"}) || len(rootless.capAdd) != 0 {
		t.Fatalf("unexpected standard/rootless capabilities: %v / %v", standard.capAdd, rootless.capAdd)
	}
	old := standard
	old.capAdd = []string{"SYS_ADMIN"}
	if standard.runtimeKey() == old.runtimeKey() || standard.runtimeKey() == rootless.runtimeKey() {
		t.Fatal("runtime identity does not distinguish old capabilities or modes")
	}
	labels := map[string]string{labelImage: "image", labelMode: string(ModeStandard), LabelBuildkit: "1", LabelOrg: "org", labelLimits: "limits", labelRuntime: standard.runtimeKey()}
	if !daemonCurrent(labels, pool{org: "org"}, ModeStandard, "image", "limits", standard.runtimeKey()) {
		t.Fatal("matching runtime rejected")
	}
	labels[labelRuntime] = old.runtimeKey()
	if daemonCurrent(labels, pool{org: "org"}, ModeStandard, "image", "limits", standard.runtimeKey()) {
		t.Fatal("old capabilities accepted")
	}
	delete(labels, labelRuntime)
	if daemonCurrent(labels, pool{org: "org"}, ModeStandard, "image", "limits", standard.runtimeKey()) {
		t.Fatal("pre-migration daemon accepted")
	}
}

func TestBuildkitRuntimeChangeRecreatesOnlyIdleDaemonAndKeepsCache(t *testing.T) {
	t.Setenv(buildkitGHCRMirrorsEnv, "")
	for _, active := range []int{0, 1} {
		for _, recorded := range []string{"missing", "old", "current"} {
			t.Run(fmt.Sprintf("active=%d/%s", active, recorded), func(t *testing.T) {
				removed, recreated := false, false
				cfg := &Config{NamePrefix: "berth-test-", BuildkitImage: DefaultBuildkitImage, StartTimeout: time.Nanosecond}
				m := newDaemons(nil, cfg, slog.Default())
				sp := m.spec(ModeStandard)
				key := ""
				if recorded == "current" {
					key = sp.runtimeKey()
				} else if recorded == "old" {
					old := sp
					old.capAdd = []string{"SYS_ADMIN"}
					key = old.runtimeKey()
				}
				cli, err := client.New(client.WithHost("http://docker.test"), client.WithAPIVersion("1.56"), client.WithHTTPClient(&http.Client{Transport: buildRoundTripper(func(r *http.Request) (*http.Response, error) {
					status, body := http.StatusOK, `{}`
					switch {
					case strings.HasSuffix(r.URL.Path, "/info"):
					case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/berth-test-org/json"):
						payload := map[string]any{"Config": map[string]any{"Labels": map[string]string{
							LabelBuildkit: "1", LabelOrg: "org", labelMode: string(ModeStandard), labelImage: sp.image, labelLimits: m.limitsKey(), labelRuntime: key,
						}}, "State": map[string]bool{"Running": true}}
						encoded, _ := json.Marshal(payload)
						body = string(encoded)
					case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/containers/berth-test-org"):
						removed = true
						if r.URL.Query().Get("v") == "1" || r.URL.Query().Get("v") == "true" {
							t.Error("daemon replacement must not remove its volume")
						}
						status = http.StatusNoContent
					case strings.HasSuffix(r.URL.Path, "/volumes/create"):
						var volume struct{ Name string }
						if err := json.NewDecoder(r.Body).Decode(&volume); err != nil || volume.Name != "berth-test-org-state-standard" {
							t.Errorf("replacement must reuse the org's existing standard cache: %+v, %v", volume, err)
						}
						recreated = true
						status, body = http.StatusInternalServerError, `{"message":"test stops after recreate begins"}`
					case strings.HasSuffix(r.URL.Path, "/exec"):
						status, body = http.StatusInternalServerError, `{"message":"test stops at cgroup preparation"}`
					default:
						t.Errorf("unexpected Docker request %s %s", r.Method, r.URL.Path)
						status = http.StatusInternalServerError
					}
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})}))
				if err != nil {
					t.Fatal(err)
				}
				defer cli.Close()
				m.docker = cli
				m.orgs[pool{org: "org"}] = &daemon{active: active}
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if _, err := m.ensureMode(ctx, pool{org: "org"}, ModeStandard, newLineWriter(NewRedactor(nil), nil)); err == nil {
					t.Fatal("fake must stop before connecting")
				}
				if want := active == 0 && recorded != "current"; removed != want || recreated != want {
					t.Fatalf("active=%d runtime=%s removed=%v recreated=%v", active, recorded, removed, recreated)
				}
			})
		}
	}
}

// A build cancelled between starting the daemon and the remount leaves a running daemon with a
// read-only cgroup mount, so a later build must do the remount.
func TestBuildkitRemountsCgroupsOnRunningDaemon(t *testing.T) {
	t.Setenv(buildkitGHCRMirrorsEnv, "")
	cfg := &Config{NamePrefix: "berth-test-", BuildkitImage: DefaultBuildkitImage, StartTimeout: time.Nanosecond}
	m := newDaemons(nil, cfg, slog.Default())
	sp := m.spec(ModeStandard)
	var firstExec string
	cli, err := client.New(client.WithHost("http://docker.test"), client.WithAPIVersion("1.56"), client.WithHTTPClient(&http.Client{Transport: buildRoundTripper(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{}`
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/berth-test-org/json"):
			encoded, _ := json.Marshal(map[string]any{"Config": map[string]any{"Labels": map[string]string{
				LabelBuildkit: "1", LabelOrg: "org", labelMode: string(ModeStandard), labelImage: sp.image, labelLimits: m.limitsKey(), labelRuntime: sp.runtimeKey(),
			}}, "State": map[string]bool{"Running": true}})
			body = string(encoded)
		case strings.HasSuffix(r.URL.Path, "/exec"):
			raw, _ := io.ReadAll(r.Body)
			if firstExec == "" {
				firstExec = string(raw)
			}
			status, body = http.StatusInternalServerError, `{"message":"stop"}`
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	m.docker = cli
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := m.ensureMode(ctx, pool{org: "org"}, ModeStandard, newLineWriter(NewRedactor(nil), nil)); err == nil {
		t.Fatal("fake must stop at the first exec")
	}
	if !strings.Contains(firstExec, "remount,rw") {
		t.Fatalf("first exec on a running daemon = %q, want the cgroup remount", firstExec)
	}
}
