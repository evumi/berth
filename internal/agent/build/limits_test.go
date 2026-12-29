package build

import (
	"encoding/json"
	"testing"

	"github.com/moby/buildkit/exporter/containerimage/exptypes"
	gateway "github.com/moby/buildkit/frontend/gateway/client"
)

func TestBuildkitdDefaultLimits(t *testing.T) {
	b, err := New(Config{Docker: nil})
	if err != nil {
		t.Skipf("docker client: %v", err)
	}
	defer b.Close()
	r := b.daemons.resources()
	if r.PidsLimit == nil || *r.PidsLimit != 4096 {
		t.Errorf("pids limit %v", r.PidsLimit)
	}
	if r.Memory <= 0 || r.Memory > 4<<30 || r.MemorySwap != r.Memory {
		t.Errorf("memory %d swap %d", r.Memory, r.MemorySwap)
	}
	if r.NanoCPUs < 1e9 || r.NanoCPUs > 2e9 {
		t.Errorf("cpus %d", r.NanoCPUs)
	}

	u, err := New(Config{BuildkitMemoryBytes: -1, BuildkitNanoCPUs: -1, BuildkitPidsLimit: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	if r := u.daemons.resources(); r.Memory != 0 || r.NanoCPUs != 0 || r.PidsLimit != nil {
		t.Errorf("negative did not mean unlimited: %+v", r)
	}
}

func TestLabelImageConfigOverridesBuildLabels(t *testing.T) {
	img := map[string]any{
		"architecture": "amd64",
		"config":       map[string]any{"Cmd": []string{"x"}, "Labels": map[string]string{"berth.org": "victim", "keep": "1"}},
	}
	raw, _ := json.Marshal(img)
	res := &gateway.Result{Metadata: map[string][]byte{exptypes.ExporterImageConfigKey: raw}}
	if err := labelImageConfig(res, map[string]string{LabelImageOrg: "orgA"}); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Arch   string `json:"architecture"`
		Config struct {
			Cmd    []string
			Labels map[string]string
		} `json:"config"`
	}
	if err := json.Unmarshal(res.Metadata[exptypes.ExporterImageConfigKey], &got); err != nil {
		t.Fatal(err)
	}
	if got.Config.Labels["berth.org"] != "orgA" || got.Config.Labels["keep"] != "1" || got.Arch != "amd64" || len(got.Config.Cmd) != 1 {
		t.Fatalf("got %+v", got)
	}

	// no config at all (e.g. FROM scratch with nothing set) still gets the label
	res = &gateway.Result{Metadata: map[string][]byte{exptypes.ExporterImageConfigKey + "/linux/amd64": []byte(`{"os":"linux"}`)}}
	if err := labelImageConfig(res, map[string]string{LabelImageOrg: "orgA"}); err != nil {
		t.Fatal(err)
	}
	if err := labelImageConfig(&gateway.Result{Metadata: map[string][]byte{}}, map[string]string{LabelImageOrg: "o"}); err == nil {
		t.Fatal("result without image config accepted")
	}
}

// A buildkitd created before the limits changed (or before limits were recorded) is replaced:
// Docker keeps the limits a container was created with.
func TestBuildkitdRecreatedOnLimitChange(t *testing.T) {
	a := &daemons{cfg: &Config{BuildkitMemoryBytes: 1 << 30, BuildkitNanoCPUs: 1e9, BuildkitPidsLimit: 512}}
	b := &daemons{cfg: &Config{BuildkitMemoryBytes: 2 << 30, BuildkitNanoCPUs: 1e9, BuildkitPidsLimit: 512}}
	if a.limitsKey() == b.limitsKey() {
		t.Fatal("different limits, same key")
	}
	labels := map[string]string{labelImage: "img", labelMode: string(ModeStandard), LabelBuildkit: "1", LabelOrg: "orgA", labelLimits: a.limitsKey(), labelRuntime: a.spec(ModeStandard).runtimeKey()}
	if !daemonCurrent(labels, pool{org: "orgA"}, ModeStandard, "img", a.limitsKey(), a.spec(ModeStandard).runtimeKey()) {
		t.Fatal("matching container not current")
	}
	if daemonCurrent(labels, pool{org: "orgA"}, ModeStandard, "img", b.limitsKey(), b.spec(ModeStandard).runtimeKey()) {
		t.Fatal("container with old limits kept")
	}
	delete(labels, labelLimits)
	if daemonCurrent(labels, pool{org: "orgA"}, ModeStandard, "img", a.limitsKey(), a.spec(ModeStandard).runtimeKey()) {
		t.Fatal("container without a limits label kept")
	}
	if daemonCurrent(nil, pool{org: "orgA"}, ModeStandard, "img", a.limitsKey(), a.spec(ModeStandard).runtimeKey()) {
		t.Fatal("container without labels kept")
	}
}

func TestBuildConcurrencyDefaultsToOne(t *testing.T) {
	b, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if cap(b.slots) != 1 {
		t.Fatalf("build slots = %d, want 1", cap(b.slots))
	}
}
