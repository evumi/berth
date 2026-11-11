//go:build telegramlive

package notify

// A manual check against the real Bot API, never part of `make test`:
//
//	BERTH_TG_TEST_TOKEN=<bot token> BERTH_TG_TEST_CHAT=<your numeric user id> \
//	  GOTOOLCHAIN=auto go test -tags telegramlive -run TestLiveTelegramCards -v ./internal/panel/notify/
//
// Send /start to the bot first. Watch the chat: one deployment card goes Deploying → Live
// silently, a second one Deploying → Failed with a reply ping, an alert card goes
// Firing → Still firing (ping) → Resolved, and a second alert card Firing → Closed. BERTH_TG_TEST_PAUSE (default 4s) spaces the steps.

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestLiveTelegramCards(t *testing.T) {
	token, chat := os.Getenv("BERTH_TG_TEST_TOKEN"), os.Getenv("BERTH_TG_TEST_CHAT")
	if token == "" || chat == "" {
		t.Skip("set BERTH_TG_TEST_TOKEN and BERTH_TG_TEST_CHAT")
	}
	pause := 4 * time.Second
	if d, err := time.ParseDuration(os.Getenv("BERTH_TG_TEST_PAUSE")); err == nil {
		pause = d
	}
	f := setup(t, Config{Retries: 2})
	f.n.PanelURL = func() string { return "https://berth.example.com" }
	ctx := context.Background()
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "telegram", BotToken: &token, Target: chat, Format: FormatWidget}}); err != nil {
		t.Fatal(err)
	}
	step := func(name string, e Event) {
		t.Helper()
		e.OrgID = f.org
		if err := f.n.deliver(ctx, e); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Logf("%s: sent", name)
		time.Sleep(pause)
	}
	run := time.Now().Format("150405")
	dep := Event{Project: "shop", Service: "web", ServiceID: "svc_live", Environment: "production", DeploymentID: "dep_live" + run}
	with := func(kind, detail string) Event { e := dep; e.Kind, e.Detail = kind, detail; return e }
	step("deploying", with(DeploymentRunning, ""))
	step("live (silent edit)", with(DeploymentLive, ""))
	dep.DeploymentID += "b"
	step("deploying #2", with(DeploymentRunning, ""))
	step("failed (edit + ping)", with(DeploymentFailed, "Instance ins_1 failed its health check: GET /health: 500."))
	inc := Event{Kind: HTTPErrors, Project: "shop", Service: "web", ServiceID: "svc_live", Environment: "production",
		IncidentID: "inc_live" + run, Threshold: 5, Window: 5 * time.Minute}
	for _, s := range []struct {
		name, state string
		v           float64
	}{{"firing", StateFiring, 12.4}, {"still firing (edit + ping)", StateReminder, 14.1}, {"resolved (silent edit)", StateResolved, 0.8}} {
		e := inc
		e.State, e.Value = s.state, s.v
		step(s.name, e)
	}
	inc.IncidentID += "b"
	inc.State, inc.Value = StateFiring, 9.2
	step("firing #2", inc)
	inc.State = StateClosed
	step("closed: rule turned off (silent edit)", inc)
}
