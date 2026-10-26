package databases

import (
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestHealthProbe(t *testing.T) {
	db := func(kind string) *core.Service {
		return &core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: kind}}
	}
	tests := []struct {
		name         string
		svc          *core.Service
		probe, pwEnv string
	}{
		{"postgres", db("postgres"), "postgres", ""},
		{"mysql", db("mysql"), "mysql", ""},
		{"mongodb", db("mongodb"), "mongodb", ""},
		{"redis authenticates", db("redis"), "redis", "REDIS_PASSWORD"},
		{"engine without a probe", db("libsql"), "", ""},
		{"image service", &core.Service{Source: core.Source{Type: core.SourceImage, DatabaseKind: "postgres"}}, "", ""},
		{"nil", nil, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probe, pwEnv := HealthProbe(tt.svc)
			if probe != tt.probe || pwEnv != tt.pwEnv {
				t.Fatalf("got %q %q", probe, pwEnv)
			}
		})
	}
	// the variable the probe reads is the one the database service is created with
	if _, ok := ServiceVariables("redis", Generate("redis"))["REDIS_PASSWORD"]; !ok {
		t.Fatal("redis service has no REDIS_PASSWORD")
	}
}
