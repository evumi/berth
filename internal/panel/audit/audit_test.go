package audit

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

type fake struct{ got []*core.AuditEntry }

func (f *fake) Audit(_ context.Context, e *core.AuditEntry) error {
	f.got = append(f.got, e)
	return nil
}

func TestRecord(t *testing.T) {
	f := &fake{}
	err := Record(context.Background(), f, "usr_1", "variable.set", Target("variable", "var_1"),
		map[string]any{"key": "API_KEY", "value": "hunter2", "Password": "x", "api_token": "y", "env": "env_1"})
	if err != nil {
		t.Fatal(err)
	}
	e := f.got[0]
	if e.Action != "variable.set" || e.Target != "variable:var_1" || e.ActorID != "usr_1" || e.At.IsZero() {
		t.Fatalf("entry %+v", e)
	}
	if strings.Contains(e.Meta, "hunter2") || strings.Contains(e.Meta, "Password") || strings.Contains(e.Meta, "api_token") {
		t.Fatalf("secretish meta kept: %s", e.Meta)
	}
	if e.Meta != `{"env":"env_1","key":"API_KEY"}` {
		t.Fatalf("meta %s", e.Meta)
	}
	_ = Record(context.Background(), f, "", "x", "", nil)
	if f.got[1].Meta != "" {
		t.Fatal("empty meta")
	}
}
