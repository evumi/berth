package docker

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agentpb"
)

// lossyDocker is one container of an engine that may have dropped its network.
type lossyDocker struct {
	mu        sync.Mutex
	state     string
	mode      string
	attached  bool
	labels    map[string]string
	dropAgain bool // the start loses the network again, as a failed one does
	stopFails bool
	calls     []string
	aliases   []string
}

func (d *lossyDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	nets := map[string]any{}
	if d.attached {
		nets[d.mode] = map[string]any{}
	}
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/json"):
		_ = json.NewEncoder(w).Encode([]any{map[string]any{"Id": "c1", "State": d.state, "Labels": d.labels,
			"HostConfig": map[string]any{"NetworkMode": d.mode}, "NetworkSettings": map[string]any{"Networks": nets}}})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/json"):
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "c1",
			"Config":          map[string]any{"Labels": d.labels},
			"HostConfig":      map[string]any{"NetworkMode": d.mode},
			"NetworkSettings": map[string]any{"Networks": nets},
			"State":           map[string]any{"Status": d.state, "Running": d.state == "running", "ExitCode": 128}})
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/connect"):
		var body struct {
			Container      string
			EndpointConfig struct{ Aliases []string }
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		parts := strings.Split(path, "/")
		d.calls = append(d.calls, "connect "+parts[len(parts)-2]+" "+body.Container)
		d.aliases, d.attached = body.EndpointConfig.Aliases, true
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/stop"):
		d.calls = append(d.calls, "stop t="+r.URL.Query().Get("t"))
		if d.stopFails {
			http.Error(w, `{"message":"stuck"}`, http.StatusInternalServerError)
			return
		}
		d.state = "exited"
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/start"):
		d.calls = append(d.calls, path[strings.LastIndex(path, "/")+1:]+" t="+r.URL.Query().Get("t"))
		d.state = "running"
		if d.dropAgain {
			d.attached = false
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func lossyRuntime(t *testing.T, d *lossyDocker, kind engine.Kind) *Runtime {
	t.Helper()
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	return &Runtime{cli: cli, engine: engine.Config{Kind: kind}, log: slog.New(slog.DiscardHandler)}
}

// Docker 29.0 to 29.9: a start that failed at boot costs the container its network, and the
// next start brings it up with loopback only. Recovery must reconnect it under its names.
func TestRecoverContainerReconnectsLostNetwork(t *testing.T) {
	named := map[string]string{LabelInstance: "inst1", LabelNetworkAliases: "db,db.internal"}
	old := map[string]string{LabelInstance: "inst1"}
	unnamed := map[string]string{LabelInstance: "inst1", LabelNetworkAliases: ""}
	for _, tc := range []struct {
		name     string
		d        *lossyDocker
		kind     engine.Kind
		req      *agentpb.RecoverContainer
		outcome  string
		repaired bool
		calls    []string
		aliases  []string
		err      string
	}{
		{name: "exited", d: &lossyDocker{state: "exited", mode: "berth-env1", labels: named}, outcome: RecoverStarted, repaired: true,
			calls: []string{"connect berth-env1 c1", "start t="}, aliases: []string{"db", "db.internal"}},
		{name: "the label wins over the panel's names", d: &lossyDocker{state: "exited", mode: "berth-env1", labels: named},
			req: &agentpb.RecoverContainer{NetworkAliases: []string{"other"}}, outcome: RecoverStarted, repaired: true,
			calls: []string{"connect berth-env1 c1", "start t="}, aliases: []string{"db", "db.internal"}},
		{name: "created before the label", d: &lossyDocker{state: "exited", mode: "berth-env1", labels: old},
			req: &agentpb.RecoverContainer{NetworkAliases: []string{"web"}}, outcome: RecoverStarted, repaired: true,
			calls: []string{"connect berth-env1 c1", "start t="}, aliases: []string{"web"}},
		{name: "names unknown", d: &lossyDocker{state: "exited", mode: "berth-env1", labels: old}, err: "redeploy the service"},
		{name: "a container without names", d: &lossyDocker{state: "exited", mode: "berth-env1", labels: unnamed}, outcome: RecoverStarted, repaired: true,
			calls: []string{"connect berth-env1 c1", "start t="}},
		{name: "running", d: &lossyDocker{state: "running", mode: "berth-env1", labels: named},
			req: &agentpb.RecoverContainer{GraceSeconds: 45}, outcome: RecoverStarted, repaired: true,
			calls: []string{"stop t=45", "connect berth-env1 c1", "start t="}, aliases: []string{"db", "db.internal"}},
		{name: "running, default grace", d: &lossyDocker{state: "running", mode: "berth-env1", labels: named}, outcome: RecoverStarted, repaired: true,
			calls: []string{"stop t=10", "connect berth-env1 c1", "start t="}, aliases: []string{"db", "db.internal"}},
		{name: "running, the stop fails", d: &lossyDocker{state: "running", mode: "berth-env1", labels: named, stopFails: true},
			calls: []string{"stop t=10"}, err: "stop container"}, // still reported as lost
		{name: "running, names unknown", d: &lossyDocker{state: "running", mode: "berth-env1", labels: old}, err: "redeploy the service"},
		{name: "running, inspect only", d: &lossyDocker{state: "running", mode: "berth-env1", labels: named},
			req: &agentpb.RecoverContainer{InspectOnly: true}, outcome: "unhealthy"},
		{name: "lost again at the start", d: &lossyDocker{state: "exited", mode: "berth-env1", labels: named, dropAgain: true},
			calls: []string{"connect berth-env1 c1", "start t="}, aliases: []string{"db", "db.internal"}, err: "without its environment network"},
		{name: "attached", d: &lossyDocker{state: "exited", mode: "berth-env1", attached: true, labels: named}, outcome: RecoverStarted, calls: []string{"start t="}},
		{name: "attached and running", d: &lossyDocker{state: "running", mode: "berth-env1", attached: true, labels: named}, outcome: RecoverRunning},
		{name: "no environment network", d: &lossyDocker{state: "exited", mode: "bridge", labels: old}, outcome: RecoverStarted, calls: []string{"start t="}},
		{name: "podman", d: &lossyDocker{state: "exited", mode: "berth-env1", labels: named}, kind: engine.Podman, outcome: RecoverStarted, calls: []string{"start t="}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := tc.kind
			if kind == "" {
				kind = engine.Docker
			}
			r := lossyRuntime(t, tc.d, kind)
			if tc.req == nil {
				tc.req = &agentpb.RecoverContainer{}
			}
			tc.req.InstanceId, tc.req.ContainerId = "inst1", "c1"
			got, err := r.RecoverContainer(context.Background(), tc.req)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("got %v, %v; want an error with %q", got, err, tc.err)
				}
			} else if err != nil || got.GetOutcome() != tc.outcome || got.GetNetworkRepaired() != tc.repaired {
				t.Fatalf("got %v, %v; want %s repaired=%v", got, err, tc.outcome, tc.repaired)
			}
			if !slices.Equal(tc.d.calls, tc.calls) || !slices.Equal(tc.d.aliases, tc.aliases) {
				t.Fatalf("calls %q aliases %q, want %q %q", tc.d.calls, tc.d.aliases, tc.calls, tc.aliases)
			}
		})
	}
}

func TestListManagedReportsLostNetwork(t *testing.T) {
	for _, tc := range []struct {
		name string
		d    *lossyDocker
		kind engine.Kind
		want bool
	}{
		{"lost", &lossyDocker{state: "running", mode: "berth-env1"}, engine.Docker, true},
		{"attached", &lossyDocker{state: "running", mode: "berth-env1", attached: true}, engine.Docker, false},
		{"other network", &lossyDocker{state: "running", mode: "host"}, engine.Docker, false},
		{"podman", &lossyDocker{state: "running", mode: "berth-env1"}, engine.Podman, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.d.labels = map[string]string{LabelInstance: "inst1"}
			got, err := lossyRuntime(t, tc.d, tc.kind).ListManaged(context.Background())
			if err != nil || len(got) != 1 || got[0].GetNetworkLost() != tc.want {
				t.Fatalf("got %v, %v; want lost=%v", got, err, tc.want)
			}
		})
	}
}
