package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agent/otelplugin"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

type fakeConfig struct {
	mu      sync.Mutex
	applied []*agentpb.SetConfig
	nets    []string
	urls    map[string]string
	fail    error
}

func (f *fakeConfig) Apply(_ context.Context, req *agentpb.SetConfig) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.applied = append(f.applied, req)
	return nil
}

func (f *fakeConfig) Network(_ context.Context, name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nets = append(f.nets, name)
	return f.urls[name]
}

func (f *fakeConfig) Status() *agentpb.ConfigStatus {
	return &agentpb.ConfigStatus{Running: true, Port: 7300}
}

// recRuntime records the RunContainer requests that reach the runtime.
type recRuntime struct {
	*fakeRuntime
	mu   sync.Mutex
	runs []*agentpb.RunContainer
}

func (r *recRuntime) RunContainer(ctx context.Context, req *agentpb.RunContainer) (*agentpb.RunContainerResult, error) {
	r.mu.Lock()
	r.runs = append(r.runs, req)
	r.mu.Unlock()
	return r.fakeRuntime.RunContainer(ctx, req)
}

func TestDispatcherConfig(t *testing.T) {
	s := newSink()
	rt := &recRuntime{fakeRuntime: &fakeRuntime{}}
	d := newTestDispatcher(t, rt.fakeRuntime, s)
	d.rt = rt
	ctx := context.Background()

	// no config server: SetConfig is refused, RunContainer untouched
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "c0", Cmd: &agentpb.PanelMessage_Config{Config: &agentpb.SetConfig{Prune: true}}})
	if r := s.nextResult(t, "c0"); r.GetOk() {
		t.Fatal("SetConfig accepted without a config server")
	}

	fc := &fakeConfig{urls: map[string]string{"berth-env_a": "http://172.20.0.1:7300"}}
	d.config = fc
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "c1", Cmd: &agentpb.PanelMessage_Config{Config: &agentpb.SetConfig{Prune: true}}})
	if r := s.nextResult(t, "c1"); !r.GetOk() || len(fc.applied) != 1 {
		t.Fatalf("SetConfig: %v", r)
	}
	fc.fail = errors.New("bad digest")
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "c2", Cmd: &agentpb.PanelMessage_Config{Config: &agentpb.SetConfig{}}})
	if r := s.nextResult(t, "c2"); r.GetOk() || r.GetError() == "" {
		t.Fatalf("refused SetConfig: %v", r)
	}

	// EnsureNetwork opens the network's listener
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "n1", Cmd: &agentpb.PanelMessage_Network{Network: &agentpb.EnsureNetwork{Name: "berth-env_a"}}})
	s.nextResult(t, "n1")
	if len(fc.nets) != 1 || fc.nets[0] != "berth-env_a" {
		t.Fatalf("network hook: %v", fc.nets)
	}

	run := func(id, network string, gateway bool) *agentpb.RunContainer {
		req := &agentpb.RunContainer{InstanceId: id, Image: "nginx", Name: "berth-x-" + id, Network: network, ConfigGateway: gateway,
			Env: map[string]string{"BERTH_CONFIG_URL": "https://panel.example.com", "BERTH_CONFIG_TOKEN": "bcfg_x"}}
		d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_Run{Run: req}})
		if r := s.nextResult(t, id); !r.GetOk() {
			t.Fatalf("run %s: %v", id, r)
		}
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.runs[len(rt.runs)-1]
	}
	// the panel asked for the gateway and this node serves the network: the node-local URL
	if got := run("i1", "berth-env_a", true); got.GetEnv()["BERTH_CONFIG_URL"] != "http://172.20.0.1:7300" || got.GetEnv()["BERTH_CONFIG_TOKEN"] != "bcfg_x" {
		t.Fatalf("gateway url: %v", got.GetEnv())
	}
	// not served here (listen failed): the panel's URL stays
	if got := run("i2", "berth-env_b", true); got.GetEnv()["BERTH_CONFIG_URL"] != "https://panel.example.com" {
		t.Fatalf("fallback: %v", got.GetEnv())
	}
	// the panel did not ask (an older panel): untouched
	if got := run("i3", "berth-env_a", false); got.GetEnv()["BERTH_CONFIG_URL"] != "https://panel.example.com" {
		t.Fatalf("no gateway flag: %v", got.GetEnv())
	}
}

// kvConfig is a config server that also runs the KV proxy.
type kvConfig struct {
	*fakeConfig
	kv map[string]string
}

func (k *kvConfig) KVURL(network string) string { return k.kv[network] }

func TestDispatcherKVURL(t *testing.T) {
	s := newSink()
	rt := &recRuntime{fakeRuntime: &fakeRuntime{}}
	d := newTestDispatcher(t, rt.fakeRuntime, s)
	d.rt = rt
	ctx := context.Background()
	const placeholder = "redis://env-x:p%40ss@kv.berth.invalid:6379/0"
	run := func(id, network string, gateway bool) *agentpb.RunContainer {
		req := &agentpb.RunContainer{InstanceId: id, Image: "nginx", Name: "berth-x-" + id, Network: network, KvGateway: gateway,
			Env: map[string]string{"BERTH_KV_URL": placeholder, "BERTH_KV_PREFIX": "e:env_a:"}}
		d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_Run{Run: req}})
		if r := s.nextResult(t, id); !r.GetOk() {
			t.Fatalf("run %s: %v", id, r)
		}
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.runs[len(rt.runs)-1]
	}
	// a config server without the KV proxy: the placeholder stays
	d.config = &fakeConfig{}
	if got := run("k0", "berth-env_a", true); got.GetEnv()["BERTH_KV_URL"] != placeholder {
		t.Fatalf("without the proxy: %v", got.GetEnv())
	}
	d.config = &kvConfig{fakeConfig: &fakeConfig{}, kv: map[string]string{"berth-env_a": "172.20.0.1:7301"}}
	got := run("k1", "berth-env_a", true)
	if got.GetEnv()["BERTH_KV_URL"] != "redis://env-x:p%40ss@172.20.0.1:7301/0" || got.GetEnv()["BERTH_KV_PREFIX"] != "e:env_a:" {
		t.Fatalf("gateway url: %v", got.GetEnv())
	}
	if got := run("k2", "berth-env_b", true); got.GetEnv()["BERTH_KV_URL"] != placeholder {
		t.Fatalf("network not served: %v", got.GetEnv())
	}
	if got := run("k3", "berth-env_a", false); got.GetEnv()["BERTH_KV_URL"] != placeholder {
		t.Fatalf("no kv_gateway flag: %v", got.GetEnv())
	}
}

// kvReadConfig is a config server whose KV proxy and read endpoint listen on some networks.
type kvReadConfig struct {
	*kvConfig
	read map[string]string
}

func (k *kvReadConfig) KVReadURL(network string) string { return k.read[network] }

// BERTH_KV_READ_URL names this node's read port, or disappears (the app falls back to
// BERTH_KV_URL) when the node serves none; the panel's placeholder host never reaches an app.
func TestDispatcherKVReadURL(t *testing.T) {
	s := newSink()
	rt := &recRuntime{fakeRuntime: &fakeRuntime{}}
	d := newTestDispatcher(t, rt.fakeRuntime, s)
	d.rt = rt
	ctx := context.Background()
	const kvPlaceholder = "redis://env-x:p%40ss@kv.berth.invalid:6379/0"
	const readPlaceholder = "redis://env-x:p%40ss@kv-read.berth.invalid:6379/0"
	run := func(id, network string, read bool) *agentpb.RunContainer {
		req := &agentpb.RunContainer{InstanceId: id, Image: "nginx", Name: "berth-x-" + id, Network: network, KvGateway: true, KvReadGateway: read,
			Env: map[string]string{"BERTH_KV_URL": kvPlaceholder, "BERTH_KV_READ_URL": readPlaceholder}}
		d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_Run{Run: req}})
		if r := s.nextResult(t, id); !r.GetOk() {
			t.Fatalf("run %s: %v", id, r)
		}
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.runs[len(rt.runs)-1]
	}
	d.config = &kvReadConfig{kvConfig: &kvConfig{fakeConfig: &fakeConfig{}, kv: map[string]string{"berth-env_a": "172.20.0.1:7301"}},
		read: map[string]string{"berth-env_a": "172.20.0.1:7302"}}
	got := run("r1", "berth-env_a", true)
	if got.GetEnv()["BERTH_KV_READ_URL"] != "redis://env-x:p%40ss@172.20.0.1:7302/0" || got.GetEnv()["BERTH_KV_URL"] != "redis://env-x:p%40ss@172.20.0.1:7301/0" {
		t.Fatalf("both URLs: %v", got.GetEnv())
	}
	// A network the read port does not serve (or an agent run with --kv-read-port off): no read variable.
	if got := run("r2", "berth-env_b", true); got.GetEnv()["BERTH_KV_READ_URL"] != "" {
		t.Fatalf("read URL without a read port: %v", got.GetEnv())
	}
	d.config = &kvConfig{fakeConfig: &fakeConfig{}, kv: map[string]string{"berth-env_a": "172.20.0.1:7301"}}
	got = run("r3", "berth-env_a", true)
	if _, ok := got.GetEnv()["BERTH_KV_READ_URL"]; ok || got.GetEnv()["BERTH_KV_URL"] != "redis://env-x:p%40ss@172.20.0.1:7301/0" {
		t.Fatalf("a config server without a read endpoint: %v", got.GetEnv())
	}
	// The panel did not ask: untouched (an older panel never sets the flag).
	d.config = &kvReadConfig{kvConfig: &kvConfig{fakeConfig: &fakeConfig{}, kv: map[string]string{"berth-env_a": "172.20.0.1:7301"}},
		read: map[string]string{"berth-env_a": "172.20.0.1:7302"}}
	if got := run("r4", "berth-env_a", false); got.GetEnv()["BERTH_KV_READ_URL"] != readPlaceholder {
		t.Fatalf("no read flag: %v", got.GetEnv())
	}
}

func TestPreviewD2URLUsesLocalConfigGateway(t *testing.T) {
	d := &dispatcher{config: &fakeConfig{urls: map[string]string{"berth-preview": "http://172.20.0.1:7300"}}}
	req := &agentpb.RunContainer{ConfigGateway: true, Network: "berth-preview", Env: map[string]string{"LIBSQL_URL": "http://berth-d2-gateway.invalid/v1/d2", "LIBSQL_AUTH_TOKEN": "scope-jwt"}}
	got := d.withConfigURL(context.Background(), req)
	if got.Env["LIBSQL_URL"] != "http://172.20.0.1:7300/v1/d2" || got.Env["LIBSQL_AUTH_TOKEN"] != "scope-jwt" {
		t.Fatal("D2 gateway variables incorrect")
	}
	if req.Env["LIBSQL_URL"] != "http://berth-d2-gateway.invalid/v1/d2" {
		t.Fatal("dispatch input mutated")
	}
}

// The KV read endpoint defaults to 7302 and follows the KV proxy: with the proxy (or the config
// listener) off there is no read port either.
func TestKVReadPortDefaults(t *testing.T) {
	for _, tt := range []struct {
		name                         string
		config, kv, read             int
		wantConfig, wantKV, wantRead int
	}{
		{"defaults", 0, 0, 0, 7300, 7301, 7302},
		{"own port", 0, 0, 9000, 7300, 7301, 9000},
		{"read off", 0, 0, -1, 7300, 7301, -1},
		{"kv proxy off", 0, -1, 0, 7300, -1, -1},
		{"config listener off", -1, 0, 0, -1, -1, -1},
	} {
		c := Config{ConfigPort: tt.config, KVPort: tt.kv, KVReadPort: tt.read}
		c.defaults()
		if c.ConfigPort != tt.wantConfig || c.KVPort != tt.wantKV || c.KVReadPort != tt.wantRead {
			t.Errorf("%s: ports %d %d %d, want %d %d %d", tt.name, c.ConfigPort, c.KVPort, c.KVReadPort, tt.wantConfig, tt.wantKV, tt.wantRead)
		}
	}
}

type lazyOtelConfig struct {
	*fakeConfig
	plannedHTTP map[string]string
	plannedGRPC map[string]string
}

func (l *lazyOtelConfig) PlannedOtelEndpoints(_ context.Context, network string) (string, string) {
	return l.plannedHTTP[network], l.plannedGRPC[network]
}

func (l *lazyOtelConfig) OtelGRPCURL(string) string { return "" }

func TestDispatcherOtelEnvUsesPlannedEndpointsOnLazyBridge(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "otel-plugin.json"), []byte(`{"enabled":true,"version":"test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	otelMgr := otelplugin.New(ctx, otelplugin.Config{DataDir: dir, Version: "test", NodeID: "nod_pod"})
	defer otelMgr.Close()

	s := newSink()
	rt := &recRuntime{fakeRuntime: &fakeRuntime{}}
	d := newTestDispatcher(t, rt.fakeRuntime, s)
	d.rt = rt
	d.otel = otelMgr
	lc := &lazyOtelConfig{
		fakeConfig:  &fakeConfig{urls: map[string]string{}}, // Network() returns "" before container #1 brings up netavark bridge
		plannedHTTP: map[string]string{"berth-env_lazy": "http://10.89.9.1:7300"},
		plannedGRPC: map[string]string{"berth-env_lazy": "10.89.9.1:7303"},
	}
	d.config = lc

	req := &agentpb.RunContainer{
		InstanceId: "inst_first",
		Image:      "busybox",
		Name:       "berth-first-inst",
		Network:    "berth-env_lazy",
		Env: map[string]string{
			"OTEL_EXPORTER_OTLP_ENDPOINT": "http://berth-otel-gateway.invalid:7303",
			"OTEL_EXPORTER_OTLP_PROTOCOL": core.OTelSDKProtocolGRPC,
		},
		Otel: &agentpb.OtelContainerSpec{
			Enabled:       true,
			OrgId:         "org_1",
			ProjectId:     "prj_1",
			EnvironmentId: "env_lazy",
			ServiceId:     "svc_1",
			ServiceName:   "backend-worker",
			DeploymentId:  "dep_1",
			InstanceId:    "inst_first",
			Protocol:      core.OTelSDKProtocolGRPC,
		},
	}
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "r-lazy", Cmd: &agentpb.PanelMessage_Run{Run: req}})
	if res := s.nextResult(t, "r-lazy"); !res.GetOk() {
		t.Fatalf("run failed: %v", res)
	}
	rt.mu.Lock()
	got := rt.runs[len(rt.runs)-1]
	rt.mu.Unlock()
	if got.GetEnv()["OTEL_EXPORTER_OTLP_ENDPOINT"] != "http://10.89.9.1:7303" {
		t.Fatalf("OTEL_EXPORTER_OTLP_ENDPOINT = %q, want http://10.89.9.1:7303", got.GetEnv()["OTEL_EXPORTER_OTLP_ENDPOINT"])
	}
	if hdr := got.GetEnv()["OTEL_EXPORTER_OTLP_HEADERS"]; !strings.HasPrefix(hdr, "authorization=Bearer botel_") {
		t.Fatalf("OTEL_EXPORTER_OTLP_HEADERS = %q, want botel_ bearer token", hdr)
	}
	if !otelMgr.HasInstance("inst_first") {
		t.Fatal("expected instance registered in otel manager")
	}
	// Network() must be called before RunContainer AND again immediately after RunContainer succeeds
	// so the node binds the freshly-created netavark bridge gateway right away.
	lc.mu.Lock()
	netCalls := len(lc.nets)
	lc.mu.Unlock()
	if netCalls < 2 {
		t.Fatalf("config.Network called %d times, want >= 2 (pre-run + post-run bind)", netCalls)
	}
}

type lazyAllConfig struct {
	*fakeConfig
	plannedGW     map[string]string
	plannedConfig map[string]string
	plannedKV     map[string]string
	plannedKVRead map[string]string
}

func (l *lazyAllConfig) KVURL(string) string     { return "" }
func (l *lazyAllConfig) KVReadURL(string) string { return "" }
func (l *lazyAllConfig) Gateway(string) string   { return "" }
func (l *lazyAllConfig) PlannedGateway(_ context.Context, network string) string {
	return l.plannedGW[network]
}
func (l *lazyAllConfig) PlannedConfigURL(_ context.Context, network string) string {
	return l.plannedConfig[network]
}
func (l *lazyAllConfig) PlannedKVEndpoints(_ context.Context, network string) (string, string) {
	return l.plannedKV[network], l.plannedKVRead[network]
}

// On Podman (netavark), the bridge interface appears only once container #1 starts. Container #1
// must still receive real gateway URLs for BERTH_CONFIG_URL, LIBSQL_URL, BERTH_KV_URL,
// BERTH_KV_READ_URL, and shared preview DB/S3 hosts instead of unresolvable placeholder hosts.
func TestDispatcherKVAndConfigUsePlannedEndpointsOnLazyBridge(t *testing.T) {
	ctx := context.Background()
	s := newSink()
	rt := &recRuntime{fakeRuntime: &fakeRuntime{}}
	d := newTestDispatcher(t, rt.fakeRuntime, s)
	d.rt = rt
	d.config = &lazyAllConfig{
		fakeConfig:    &fakeConfig{urls: map[string]string{}},
		plannedGW:     map[string]string{"berth-env_pod": "10.89.4.1"},
		plannedConfig: map[string]string{"berth-env_pod": "http://10.89.4.1:7300"},
		plannedKV:     map[string]string{"berth-env_pod": "10.89.4.1:7301"},
		plannedKVRead: map[string]string{"berth-env_pod": "10.89.4.1:7302"},
	}

	req := &agentpb.RunContainer{
		InstanceId:    "inst_pod1",
		Image:         "busybox",
		Name:          "berth-pod1",
		Network:       "berth-env_pod",
		ConfigGateway: true,
		KvGateway:     true,
		KvReadGateway: true,
		DatabaseHosts: []string{"pg-shared.env-abc.berth.internal"},
		Env: map[string]string{
			"BERTH_CONFIG_URL":  "https://panel.example.com",
			"LIBSQL_URL":        "http://berth-d2-gateway.invalid/v1/d2",
			"BERTH_KV_URL":      "redis://env-x:secret@kv.berth.invalid:6379/0",
			"BERTH_KV_READ_URL": "redis://env-x:secret@kv-read.berth.invalid:6379/0",
		},
	}
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "r-pod1", Cmd: &agentpb.PanelMessage_Run{Run: req}})
	if res := s.nextResult(t, "r-pod1"); !res.GetOk() {
		t.Fatalf("run failed: %v", res)
	}
	rt.mu.Lock()
	got := rt.runs[len(rt.runs)-1]
	rt.mu.Unlock()
	if got.GetEnv()["BERTH_CONFIG_URL"] != "http://10.89.4.1:7300" {
		t.Fatalf("BERTH_CONFIG_URL = %q", got.GetEnv()["BERTH_CONFIG_URL"])
	}
	if got.GetEnv()["LIBSQL_URL"] != "http://10.89.4.1:7300/v1/d2" {
		t.Fatalf("LIBSQL_URL = %q", got.GetEnv()["LIBSQL_URL"])
	}
	if got.GetEnv()["BERTH_KV_URL"] != "redis://env-x:secret@10.89.4.1:7301/0" {
		t.Fatalf("BERTH_KV_URL = %q", got.GetEnv()["BERTH_KV_URL"])
	}
	if got.GetEnv()["BERTH_KV_READ_URL"] != "redis://env-x:secret@10.89.4.1:7302/0" {
		t.Fatalf("BERTH_KV_READ_URL = %q", got.GetEnv()["BERTH_KV_READ_URL"])
	}
	if len(got.GetDatabaseHosts()) != 1 || got.GetDatabaseHosts()[0] != "pg-shared.env-abc.berth.internal:10.89.4.1" {
		t.Fatalf("DatabaseHosts = %v", got.GetDatabaseHosts())
	}
}
