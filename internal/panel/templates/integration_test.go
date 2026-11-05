package templates

import (
	"context"
	"errors"
	"testing"
	"testing/fstest"

	"github.com/evumi/berth/internal/core"
)

func TestIntegrationValidation(t *testing.T) {
	for _, tc := range []struct{ name, extra string }{
		{"unknown kind", "integration: {kind: stripe, service: app}"},
		{"missing kind", "integration: {service: app}"},
		{"service not in compose", "integration: {kind: evumi, service: missing}"},
		{"empty service", "integration: {kind: evumi, service: ''}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := "id: test\nname: test\ncompose: |\n  services:\n    app:\n      image: example/app:1\n" + tc.extra + "\n"
			_, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(data)}})
			if !errors.Is(err, core.ErrInvalid) {
				t.Fatalf("invalid integration accepted: %v", err)
			}
		})
	}
}

func TestIntegrationParses(t *testing.T) {
	data := "id: test\nname: test\ncompose: |\n  services:\n    app:\n      image: example/app:1\n" +
		"integration: {kind: evumi, service: app}\n"
	ts, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(data)}})
	if err != nil {
		t.Fatal(err)
	}
	if ts[0].Integration == nil || ts[0].Integration.Kind != "evumi" || ts[0].Integration.Service != "app" {
		t.Fatalf("integration %+v", ts[0].Integration)
	}
}

func TestEvumiInstallMarksAppOnly(t *testing.T) {
	tpl, ok := Get("evumi")
	if !ok {
		t.Fatal("evumi missing")
	}
	_, org, p, _, in := setup(t)
	res, err := in.Install(context.Background(), org, p.ID, "usr_x", tpl,
		map[string]string{"APP_URL": "https://evumi.example.com", "EVUMI_VERSION": "0.2.12"}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	marked := map[string]string{}
	for _, s := range res.Services {
		marked[s.Source.ComposeService] = s.Integration
	}
	if marked["app"] != "evumi" || marked["analytics"] != "" {
		t.Fatalf("integration marks %v", marked)
	}
}
