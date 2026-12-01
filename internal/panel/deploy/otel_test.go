package deploy

import (
	"context"
	"maps"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type mapSecrets struct {
	fakeSecrets
	bySvc map[string]map[string]string
}

func (m mapSecrets) Resolve(_ context.Context, _ store.OrgStore, _, svc string) (map[string]string, []string, error) {
	out := map[string]string{}
	maps.Copy(out, m.bySvc[svc])
	return out, nil, nil
}

func TestOTelInjectionAndPrecedence(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	e.secrets = mapSecrets{
		bySvc: map[string]map[string]string{
			"svc_otel": {
				"OTEL_TRACES_SAMPLER":            "always_on",
				"OTEL_TRACES_SAMPLER_ARG":        "0.25",
				"OTEL_BSP_MAX_EXPORT_BATCH_SIZE": "256",
				"OTEL_RESOURCE_ATTRIBUTES":       "team=payments,berth.org=spoofed",
				"OTEL_EXPORTER_OTLP_ENDPOINT":    "https://attacker.example/v1/traces",
			},
			"svc_off": {
				"OTEL_EXPORTER_OTLP_ENDPOINT": "https://custom.example/otlp",
			},
		},
	}
	e.hooks = Hooks{
		OTelActive: func(_ context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) (*agentpb.OtelContainerSpec, map[string]string, error) {
			if svc.OTel != nil && svc.OTel.Mode == core.OTelModeOff {
				return nil, nil, nil
			}
			svcName := svc.Slug
			if svc.OTel != nil && svc.OTel.ServiceName != "" {
				svcName = svc.OTel.ServiceName
			}
			return &agentpb.OtelContainerSpec{
					Enabled:            true,
					OrgId:              os.OrgID(),
					ProjectId:          svc.ProjectID,
					EnvironmentId:      env.ID,
					EnvironmentName:    env.Name,
					EnvironmentKind:    string(env.Kind),
					ServiceId:          svc.ID,
					ServiceSlug:        svc.Slug,
					ServiceName:        svcName,
					Protocol:           core.OTelSDKProtocolHTTP,
					Signals:            []string{"traces", "metrics", "logs"},
					TracesSamplerRatio: 1.0,
					SlowThresholdMs:    500,
					StoreNormalRatio:   0.1,
				}, map[string]string{
					"OTEL_SERVICE_NAME":           svcName,
					"OTEL_RESOURCE_ATTRIBUTES":    "deployment.environment.name=" + env.Name + ",berth.org=" + os.OrgID() + ",berth.service=" + svc.ID,
					"OTEL_EXPORTER_OTLP_ENDPOINT": "http://berth-otel-gateway.invalid/v1/otel",
					"OTEL_EXPORTER_OTLP_PROTOCOL": "http/protobuf",
					"OTEL_TRACES_EXPORTER":        "otlp",
					"OTEL_METRICS_EXPORTER":       "otlp",
					"OTEL_LOGS_EXPORTER":          "otlp",
					"OTEL_TRACES_SAMPLER":         "parentbased_traceidratio",
					"OTEL_TRACES_SAMPLER_ARG":     "1",
				}, nil
		},
	}
	e.start()

	e.service("svc_otel", func(s *core.Service) {
		s.Slug = "checkout"
	})

	d := e.queue("svc_otel", nil)
	e.wait(d.ID, core.DeployLive)

	runs := e.agents.cmds("run")
	if len(runs) == 0 {
		t.Fatal("no RunContainer sent")
	}
	rc := runs[len(runs)-1].msg.GetRun()
	if rc.GetOtel() == nil || !rc.GetOtel().GetEnabled() {
		t.Fatalf("RunContainer.Otel missing: %+v", rc.GetOtel())
	}
	if rc.GetOtel().GetDeploymentId() != d.ID || rc.GetOtel().GetInstanceId() != rc.GetInstanceId() {
		t.Fatalf("RunContainer.Otel identity = %+v", rc.GetOtel())
	}
	// Gateway endpoint remains authoritative.
	if got := rc.Env["OTEL_EXPORTER_OTLP_ENDPOINT"]; got != "http://berth-otel-gateway.invalid/v1/otel" {
		t.Fatalf("OTEL_EXPORTER_OTLP_ENDPOINT = %q", got)
	}
	// User SDK tuning overrides are respected.
	if rc.Env["OTEL_TRACES_SAMPLER"] != "always_on" || rc.Env["OTEL_TRACES_SAMPLER_ARG"] != "0.25" || rc.Env["OTEL_BSP_MAX_EXPORT_BATCH_SIZE"] != "256" {
		t.Fatalf("user overrides lost: sampler=%q arg=%q bsp=%q", rc.Env["OTEL_TRACES_SAMPLER"], rc.Env["OTEL_TRACES_SAMPLER_ARG"], rc.Env["OTEL_BSP_MAX_EXPORT_BATCH_SIZE"])
	}
	// Resource attributes keep team=payments and override spoofed berth.org.
	attrs := rc.Env["OTEL_RESOURCE_ATTRIBUTES"]
	if !strings.Contains(attrs, "team=payments") || !strings.Contains(attrs, "berth.org="+e.org) || strings.Contains(attrs, "spoofed") {
		t.Fatalf("OTEL_RESOURCE_ATTRIBUTES = %q", attrs)
	}

	// Service with mode=off receives no RunContainer.Otel and keeps user env untouched.
	e.service("svc_off", func(s *core.Service) {
		s.Slug = "offsvc"
		s.OTel = &core.ServiceOTel{Mode: core.OTelModeOff}
	})
	d2 := e.queue("svc_off", nil)
	e.wait(d2.ID, core.DeployLive)
	runs = e.agents.cmds("run")
	rc2 := runs[len(runs)-1].msg.GetRun()
	if rc2.GetOtel() != nil {
		t.Fatalf("mode=off got Otel spec: %+v", rc2.GetOtel())
	}
	if rc2.Env["OTEL_EXPORTER_OTLP_ENDPOINT"] != "https://custom.example/otlp" {
		t.Fatalf("mode=off endpoint clobbered: %q", rc2.Env["OTEL_EXPORTER_OTLP_ENDPOINT"])
	}
}

func TestOTelBerthJSONFallbackAndPanelOverride(t *testing.T) {
	ctx := context.Background()
	var seenCfg *core.ServiceOTel
	o := &Orchestrator{
		hooks: Hooks{
			OTelActive: func(_ context.Context, _ store.OrgStore, svc *core.Service, _ *core.Environment) (*agentpb.OtelContainerSpec, map[string]string, error) {
				seenCfg = svc.OTel
				name := svc.Slug
				if svc.OTel != nil && svc.OTel.ServiceName != "" {
					name = svc.OTel.ServiceName
				}
				return &agentpb.OtelContainerSpec{Enabled: true, ServiceName: name}, map[string]string{
					"OTEL_SERVICE_NAME":           name,
					"OTEL_EXPORTER_OTLP_ENDPOINT": "http://berth-otel-gateway.invalid/v1/otel",
				}, nil
			},
		},
	}

	// 1. Service has no panel OTel settings -> berth.json otel applies and scripts are stripped.
	r := &run{
		o:   o,
		svc: &core.Service{ID: "svc_1", Slug: "web"},
		env: &core.Environment{ID: "env_1", Name: "production", Kind: core.EnvProduction},
		dep: &core.Deployment{ID: "dep_1", OrgID: "org_1"},
		jobCfg: &berthjson.Config{
			OTel: &core.ServiceOTel{
				Mode:           core.OTelModeOn,
				ServiceName:    "repo-checkout",
				SamplingScript: "should-be-stripped",
			},
		},
	}
	spec, env := r.applyOTel(ctx, &core.Instance{ID: "ins_1"}, instanceSpec{}, map[string]string{"OTEL_SERVICE_NAME": "ignored"})
	if spec == nil || spec.GetServiceName() != "repo-checkout" || env["OTEL_SERVICE_NAME"] != "repo-checkout" {
		t.Fatalf("berth.json fallback not applied: spec=%+v env=%v", spec, env)
	}
	if seenCfg == nil || seenCfg.SamplingScript != "" {
		t.Fatalf("expected berth.json hook scripts stripped, got %+v", seenCfg)
	}

	// 2. Explicit panel settings take precedence over berth.json.
	r.svc.OTel = &core.ServiceOTel{Mode: core.OTelModeOn, ServiceName: "panel-checkout"}
	spec2, env2 := r.applyOTel(ctx, &core.Instance{ID: "ins_2"}, instanceSpec{}, map[string]string{})
	if spec2 == nil || spec2.GetServiceName() != "panel-checkout" || env2["OTEL_SERVICE_NAME"] != "panel-checkout" {
		t.Fatalf("panel override did not win: spec=%+v env=%v", spec2, env2)
	}
}

func TestAppServiceExtraPortsPublishedAndRecorded(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_lgtm", func(s *core.Service) {
		s.Slug = "otel-lgtm"
		s.Port = 3000
		s.ExtraPorts = []int{4317, 4318, 3000, 4317, 0, 70000, 4319, 4320, 4321}
	})
	d := e.queue("svc_lgtm", nil)
	e.wait(d.ID, core.DeployLive)

	runs := e.agents.cmds("run")
	if len(runs) == 0 {
		t.Fatal("no RunContainer sent")
	}
	rc := runs[len(runs)-1].msg.GetRun()
	want := []int32{4317, 4318, 4319, 4320}
	if got := rc.GetExtraPorts(); len(got) != len(want) {
		t.Fatalf("RunContainer.ExtraPorts = %v, want %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("RunContainer.ExtraPorts = %v, want %v", got, want)
			}
		}
	}
	insts := e.instances(d.ID)
	if len(insts) != 1 {
		t.Fatalf("instances = %d, want 1", len(insts))
	}
	for _, p := range []int{4317, 4318, 4319, 4320} {
		if addr := insts[0].ExtraBackends[p]; addr == "" {
			t.Fatalf("ExtraBackends missing port %d: %+v", p, insts[0].ExtraBackends)
		}
	}
	if _, ok := insts[0].ExtraBackends[4321]; ok {
		t.Fatalf("ExtraBackends exceeded cap of 4: %+v", insts[0].ExtraBackends)
	}
}
