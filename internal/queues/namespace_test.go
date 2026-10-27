package queues

import (
	"testing"
	"time"
)

func TestGenerationNamespace(t *testing.T) {
	env := "env_pr1"
	ns := "e-g:" + env + ":abcdefghijklmnopqrst:"
	d := Def{Env: env, Name: "emails", Namespace: ns}
	if d.Base() != ns+"q:emails:" || d.DayKey(time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)) != ns+"qday:20261027" {
		t.Fatal("queue generation lost")
	}
	for _, p := range []string{Prefix(env), ns} {
		if !ValidPrefix(env, p) {
			t.Fatalf("rejected %q", p)
		}
	}
	for _, p := range []string{"e-g:other:abcdefghijklmnopqrst:", "e-g:" + env + ":*:", "e-g:" + env + ":abcdefghijklmnopqrs*:"} {
		if ValidPrefix(env, p) {
			t.Fatalf("accepted %q", p)
		}
	}
}
