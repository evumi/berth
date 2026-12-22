package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// cardEnv is an org with one telegram widget channel (private chat 4242) and one telegram
// text channel aimed at a group, both on the same fake Bot API.
type cardEnv struct {
	f  *fixture
	ft *fakeTelegram
	ch string // the widget channel's id
}

func newCardEnv(t *testing.T, retries int) *cardEnv { return newCardEnvWith(t, retries, nil) }

// newCardEnvWith subscribes the widget channel to events (nil: every event).
func newCardEnvWith(t *testing.T, retries int, events []string) *cardEnv {
	t.Helper()
	f := setup(t, Config{Retries: retries})
	ft := newFakeTelegram(t, nil)
	f.n.cfg.TelegramAPI = ft.srv.URL
	s, err := f.n.Put(context.Background(), f.org, "en", []ChannelInput{
		{Kind: "telegram", BotToken: new("123456:telegram-bot-token-WXYZ"), Target: "4242", Format: FormatWidget, Events: events},
		{Kind: "telegram", BotToken: new("123456:telegram-bot-token-WXYZ"), Target: "-1001234", Format: FormatText},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &cardEnv{f: f, ft: ft, ch: s.Items[0].ID}
}

func (c *cardEnv) send(e Event) ([]string, []map[string]any) {
	c.ft.reset()
	e.OrgID = c.f.org
	c.f.n.Notify(e)
	c.f.n.Wait()
	return c.ft.snapshot()
}

// card is the message id stored for ref, 0 when none.
func (c *cardEnv) card(t *testing.T, ref string) int64 {
	t.Helper()
	m, err := c.f.ms.Org(c.f.org).NotificationMessage(context.Background(), c.ch, ref)
	if err != nil {
		return 0
	}
	return m.MessageID
}

// widgetCalls drops the group's text messages, which every non-card event also produces.
func widgetCalls(calls []string, bodies []map[string]any) ([]string, []map[string]any) {
	var c []string
	var b []map[string]any
	for i := range calls {
		if bodies[i]["chat_id"] == "-1001234" {
			continue
		}
		c, b = append(c, calls[i]), append(b, bodies[i])
	}
	return c, b
}

func num(v any) int64 { f, _ := v.(float64); return int64(f) }

func publicData(t *testing.T, b map[string]any) widgetData {
	t.Helper()
	var d widgetData
	if err := json.Unmarshal([]byte(b["public_data"].(string)), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDeploymentCardEditedInPlace(t *testing.T) {
	c := newCardEnv(t, 1)
	dep := Event{Project: "shop", Service: "web", ServiceID: "svc_1", Environment: "production", DeploymentID: "dep_1"}
	ref := "deployment:dep_1"

	// Start: a quiet "Deploying" card, to the widget chat only (the group gets nothing).
	run := dep
	run.Kind = DeploymentRunning
	calls, bodies := c.send(run)
	if strings.Join(calls, ",") != "sendWidget" || bodies[0]["chat_id"] != "4242" || bodies[0]["disable_notification"] != true {
		t.Fatalf("start: %v %v", calls, bodies)
	}
	if d := publicData(t, bodies[0]); d.T != "run" || d.B != "Deploying" {
		t.Fatalf("start card %+v", d)
	}
	id := c.card(t, ref)
	if id == 0 {
		t.Fatal("card not recorded")
	}

	// A resumed run reporting its start again changes nothing.
	if calls, _ := c.send(run); len(calls) != 0 {
		t.Fatalf("repeated start: %v", calls)
	}

	// Live: the same card is edited, silently; the group still gets its text message.
	live := dep
	live.Kind = DeploymentLive
	calls, bodies = c.send(live)
	wc, wb := widgetCalls(calls, bodies)
	if strings.Join(wc, ",") != "editMessageWidgetData,editMessageCaption" {
		t.Fatalf("live: %v", calls)
	}
	if num(wb[0]["message_id"]) != id || num(wb[1]["message_id"]) != id || !strings.HasPrefix(wb[1]["caption"].(string), "Deployment live: shop / web") {
		t.Fatalf("live edit bodies %v", wb)
	}
	if d := publicData(t, wb[0]); d.T != "ok" || d.B != "Live" {
		t.Fatalf("live card %+v", d)
	}
	if len(calls) != 3 {
		t.Fatalf("group did not get the text message: %v", calls)
	}
}

func TestDeploymentFailureEditsAndPings(t *testing.T) {
	c := newCardEnv(t, 1)
	dep := Event{Project: "shop", Service: "web", ServiceID: "svc_1", Environment: "production", DeploymentID: "dep_2"}
	run := dep
	run.Kind = DeploymentRunning
	c.send(run)
	id := c.card(t, "deployment:dep_2")
	fail := dep
	fail.Kind, fail.Detail = DeploymentFailed, "health check failed"
	calls, bodies := widgetCalls(c.send(fail))
	if strings.Join(calls, ",") != "editMessageWidgetData,editMessageCaption,sendMessage" {
		t.Fatalf("failure: %v", calls)
	}
	if d := publicData(t, bodies[0]); d.T != "bad" || d.R != "health check failed" {
		t.Fatalf("failed card %+v", d)
	}
	reply, _ := bodies[2]["reply_parameters"].(map[string]any)
	if num(reply["message_id"]) != id || bodies[2]["text"] != "Deployment failed: shop / web (production)" {
		t.Fatalf("ping %v", bodies[2])
	}
}

func TestAlertCardLifecycle(t *testing.T) {
	c := newCardEnv(t, 1)
	inc := Event{Kind: HTTPErrors, Project: "shop", Service: "web", ServiceID: "svc_1", Environment: "production", IncidentID: "inc_1", RuleID: "alr_1", Threshold: 5}
	ref := "incident:inc_1"

	firing := inc
	firing.State, firing.Value = StateFiring, 12
	calls, bodies := widgetCalls(c.send(firing))
	if strings.Join(calls, ",") != "sendWidget" || bodies[0]["disable_notification"] != nil {
		t.Fatalf("firing: %v %v", calls, bodies)
	}
	id := c.card(t, ref)

	reminder := inc
	reminder.State, reminder.Value = StateReminder, 14
	calls, bodies = widgetCalls(c.send(reminder))
	if strings.Join(calls, ",") != "editMessageWidgetData,editMessageCaption,sendMessage" {
		t.Fatalf("reminder: %v", calls)
	}
	if d := publicData(t, bodies[0]); d.B != "Still firing" || d.M == nil || d.M.A != "14.0%" {
		t.Fatalf("reminder card %+v", d)
	}

	// Acknowledged, then worse: the card already said "firing", so the chat is pinged as well.
	reopened := firing
	reopened.Value, reopened.Reopens = 15, 1
	calls, bodies = widgetCalls(c.send(reopened))
	if strings.Join(calls, ",") != "editMessageWidgetData,editMessageCaption,sendMessage" {
		t.Fatalf("reopened: %v", calls)
	}
	if d := publicData(t, bodies[0]); d.B != "Firing" || d.M == nil || d.M.A != "15.0%" {
		t.Fatalf("reopened card %+v", d)
	}

	resolved := inc
	resolved.State, resolved.Value = StateResolved, 1
	calls, bodies = widgetCalls(c.send(resolved))
	if strings.Join(calls, ",") != "editMessageWidgetData,editMessageCaption" || num(bodies[0]["message_id"]) != id {
		t.Fatalf("resolved: %v %v", calls, bodies)
	}
	if d := publicData(t, bodies[0]); d.T != "ok" || d.B != "Resolved" {
		t.Fatalf("resolved card %+v", d)
	}
}

// A card that can no longer be edited (deleted, too old) gets replaced by a new one, and the
// new message becomes the one later states edit.
func TestCardGoneSendsNewOne(t *testing.T) {
	c := newCardEnv(t, 3)
	inc := Event{Kind: NodeDiskHigh, Node: "edge-1", IncidentID: "inc_9", Threshold: 85}
	firing := inc
	firing.State, firing.Value = StateFiring, 91
	c.send(firing)
	old := c.card(t, "incident:inc_9")

	c.ft.failNext("editMessageWidgetData", http.StatusBadRequest, "Bad Request: message to edit not found")
	resolved := inc
	resolved.State, resolved.Value = StateResolved, 60
	calls, _ := widgetCalls(c.send(resolved))
	if strings.Join(calls, ",") != "editMessageWidgetData,sendWidget" {
		t.Fatalf("calls %v", calls)
	}
	if now := c.card(t, "incident:inc_9"); now == 0 || now == old {
		t.Fatalf("card id %d (old %d)", now, old)
	}
}

// A transient failure retries the whole edit; an edit that already landed answers "not
// modified", which counts as done instead of sending a second card.
func TestCardEditRetriedAndNotModified(t *testing.T) {
	c := newCardEnv(t, 3)
	dep := Event{Service: "web", DeploymentID: "dep_3"}
	run := dep
	run.Kind = DeploymentRunning
	c.send(run)
	c.ft.failNext("editMessageCaption", http.StatusBadGateway, "Bad Gateway")
	// First attempt: the data edit lands, the caption edit fails transiently. Second attempt:
	// the data edit is "not modified", the caption edit lands.
	c.ft.failNext("editMessageWidgetData", 0, "")
	c.ft.failNext("editMessageWidgetData", http.StatusBadRequest, "Bad Request: message is not modified")
	live := dep
	live.Kind = DeploymentLive
	calls, _ := widgetCalls(c.send(live))
	if strings.Join(calls, ",") != "editMessageWidgetData,editMessageCaption,editMessageWidgetData,editMessageCaption" {
		t.Fatalf("calls %v", calls)
	}
}

// When the finish is delivered before its start notice, the start notice is dropped: no
// "Deploying" card that would never settle.
func TestLateStartNoticeDropped(t *testing.T) {
	c := newCardEnv(t, 1)
	dep := Event{Service: "web", DeploymentID: "dep_4"}
	live := dep
	live.Kind = DeploymentLive
	calls, _ := widgetCalls(c.send(live))
	if strings.Join(calls, ",") != "sendWidget" {
		t.Fatalf("live without a card: %v", calls)
	}
	run := dep
	run.Kind = DeploymentRunning
	if calls, _ := c.send(run); len(calls) != 0 {
		t.Fatalf("late start notice sent: %v", calls)
	}
}

// Cancelling settles an existing card and never sends one of its own.
func TestCancelledOnlySettlesExistingCard(t *testing.T) {
	c := newCardEnv(t, 1)
	cancel := Event{Kind: DeploymentCancelled, Service: "web", DeploymentID: "dep_5"}
	if calls, _ := c.send(cancel); len(calls) != 0 {
		t.Fatalf("cancel without a card: %v", calls)
	}
	run := Event{Kind: DeploymentRunning, Service: "web", DeploymentID: "dep_6"}
	c.send(run)
	cancel.DeploymentID = "dep_6"
	calls, bodies := c.send(cancel)
	if strings.Join(calls, ",") != "editMessageWidgetData,editMessageCaption" {
		t.Fatalf("cancel: %v", calls)
	}
	if d := publicData(t, bodies[0]); d.T != "info" || d.B != "Cancelled" {
		t.Fatalf("cancelled card %+v", d)
	}
}

// Card-only events follow the channel's deployment subscriptions and never reach channels
// that are not widget channels, nor the notification template hook.
func TestCardOnlyEventsScope(t *testing.T) {
	c := newCardEnv(t, 1)
	var templated []string
	c.f.n.Template = func(_ context.Context, e Event, _, title, text string) (string, string) {
		templated = append(templated, e.Kind)
		return title, text
	}
	ctx := context.Background()
	s, _ := c.f.n.Get(ctx, c.f.org)
	in := []ChannelInput{{ID: s.Items[0].ID, Kind: "telegram", Target: "4242", Format: FormatWidget, Events: []string{BackupFailed}},
		{ID: s.Items[1].ID, Kind: "telegram", Target: "-1001234"}}
	if _, err := c.f.n.Put(ctx, c.f.org, "", in); err != nil {
		t.Fatal(err)
	}
	if calls, _ := c.send(Event{Kind: DeploymentRunning, Service: "web", DeploymentID: "dep_7"}); len(calls) != 0 {
		t.Fatalf("unsubscribed start: %v", calls)
	}
	if len(templated) != 0 {
		t.Fatalf("template saw %v", templated)
	}
}

// Cards are recorded per org: another org's notifier state never edits them.
func TestCardRecordsAreOrgScoped(t *testing.T) {
	c := newCardEnv(t, 1)
	c.send(Event{Kind: DeploymentRunning, Service: "web", DeploymentID: "dep_8"})
	other := newOrg(t, c.f.ms, c.f.box)
	if _, err := c.f.ms.Org(other).NotificationMessage(context.Background(), c.ch, "deployment:dep_8"); err == nil {
		t.Fatal("org B reads A's card")
	}
	err := c.f.ms.Org(other).PutNotificationMessage(context.Background(), &store.NotificationMessage{ChannelID: c.ch, Ref: "x", ChatID: "1", MessageID: 1})
	if !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("org B wrote on A's channel: %v", err)
	}
}

// Finding 1: a channel subscribed to one deployment outcome still sees its card settle on the
// other outcome, by an edit only: no new card, no ping, no text.
func TestCardSettlesOnUnsubscribedOutcome(t *testing.T) {
	for _, tc := range []struct {
		sub, outcome, badge string
	}{
		{DeploymentFailed, DeploymentLive, "Live"},
		{DeploymentLive, DeploymentFailed, "Failed"},
	} {
		t.Run(tc.sub, func(t *testing.T) {
			c := newCardEnvWith(t, 1, []string{tc.sub})
			id := "dep_" + tc.sub[len("deployment."):]
			calls, _ := widgetCalls(c.send(Event{Kind: DeploymentRunning, Service: "web", DeploymentID: id}))
			if strings.Join(calls, ",") != "sendWidget" {
				t.Fatalf("start: %v", calls)
			}
			calls, bodies := widgetCalls(c.send(Event{Kind: tc.outcome, Service: "web", DeploymentID: id}))
			if strings.Join(calls, ",") != "editMessageWidgetData,editMessageCaption" {
				t.Fatalf("%s on a %s-only channel: %v", tc.outcome, tc.sub, calls)
			}
			if d := publicData(t, bodies[0]); d.B != tc.badge {
				t.Fatalf("card %+v", d)
			}
			// Without a card, the unsubscribed outcome sends nothing at all.
			if calls, _ := widgetCalls(c.send(Event{Kind: tc.outcome, Service: "web", DeploymentID: id + "_nocard"})); len(calls) != 0 {
				t.Fatalf("unsubscribed outcome without a card: %v", calls)
			}
		})
	}
	// A channel subscribed to no deployment event gets no start card, so nothing to settle.
	c := newCardEnvWith(t, 1, []string{BackupFailed})
	c.send(Event{Kind: DeploymentRunning, Service: "web", DeploymentID: "dep_x"})
	if calls, _ := widgetCalls(c.send(Event{Kind: DeploymentLive, Service: "web", DeploymentID: "dep_x"})); len(calls) != 0 {
		t.Fatalf("backup-only channel: %v", calls)
	}
}

// Finding 2: endings without a regular outcome settle the card, never post or ping, and never
// reach text channels.
func TestInterruptedAndClosedSettleCards(t *testing.T) {
	c := newCardEnv(t, 1)
	c.send(Event{Kind: DeploymentRunning, Project: "shop", Service: "web", Environment: "production", DeploymentID: "dep_int"})
	calls, bodies := c.send(Event{Kind: DeploymentInterrupted, Project: "shop", Service: "web", Environment: "production", DeploymentID: "dep_int"})
	if strings.Join(calls, ",") != "editMessageWidgetData,editMessageCaption" {
		t.Fatalf("interrupted: %v", calls) // no ping, nothing to the group
	}
	if d := publicData(t, bodies[0]); d.T != "bad" || d.B != "Interrupted" || d.R == "" {
		t.Fatalf("interrupted card %+v", d)
	}
	if !strings.HasPrefix(bodies[1]["caption"].(string), "Deployment interrupted: shop / web (production)") {
		t.Fatalf("caption %v", bodies[1]["caption"])
	}
	if calls, _ := c.send(Event{Kind: DeploymentInterrupted, Service: "web", DeploymentID: "dep_nocard"}); len(calls) != 0 {
		t.Fatalf("interrupted without a card: %v", calls)
	}

	// Rule turned off: the incident's card is closed with its names kept.
	inc := Event{Kind: ContainerOOM, Project: "shop", Service: "web", Environment: "production", IncidentID: "inc_off", Value: 2}
	firing := inc
	firing.State = StateFiring
	c.send(firing)
	closed := inc
	closed.State = StateClosed
	calls, bodies = c.send(closed)
	if strings.Join(calls, ",") != "editMessageWidgetData,editMessageCaption" {
		t.Fatalf("closed: %v", calls)
	}
	d := publicData(t, bodies[0])
	if d.T != "info" || d.B != "Closed" || d.H != "shop / web" || d.E != "Out of memory · production" || d.M != nil || len(d.F) != 0 || d.R == "" {
		t.Fatalf("closed card %+v", d)
	}
	if !strings.HasPrefix(bodies[1]["caption"].(string), "Alert closed: Out of memory · shop / web (production)\n") {
		t.Fatalf("caption %v", bodies[1]["caption"])
	}

	// Target removed: only the stored target name is known; it already names the environment.
	gone := Event{Kind: HTTPErrors, Service: "shop / web (production)", IncidentID: "inc_gone", Threshold: 5}
	gf := gone
	gf.State, gf.Value = StateFiring, 9
	c.send(gf)
	gone.State = StateClosed
	calls, bodies = c.send(gone)
	if strings.Join(calls, ",") != "editMessageWidgetData,editMessageCaption" {
		t.Fatalf("gone: %v", calls)
	}
	if d := publicData(t, bodies[0]); d.H != "shop / web (production)" || d.E != "5xx rate" || d.B != "Closed" {
		t.Fatalf("gone card %+v", d)
	}
	if !strings.HasPrefix(bodies[1]["caption"].(string), "Alert closed: 5xx rate · shop / web (production)\n") {
		t.Fatalf("caption %q", bodies[1]["caption"])
	}
	if calls, _ := c.send(Event{Kind: HTTPErrors, Service: "x", IncidentID: "inc_nocard", State: StateClosed}); len(calls) != 0 {
		t.Fatalf("closed without a card: %v", calls)
	}
}

// Closed notices reach neither webhooks nor the notification template.
func TestClosedIsCardOnly(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{Retries: 1})
	h := newHook(t)
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "webhook", URL: new(h.srv.URL + "/hook"), SigningSecret: new("whsec-0123456789abcdef")}}); err != nil {
		t.Fatal(err)
	}
	templated := 0
	f.n.Template = func(_ context.Context, _ Event, _, title, text string) (string, string) {
		templated++
		return title, text
	}
	f.n.Notify(Event{Kind: HTTPErrors, OrgID: f.org, Service: "web", IncidentID: "inc_1", State: StateClosed})
	f.n.Notify(Event{Kind: DeploymentInterrupted, OrgID: f.org, Service: "web", DeploymentID: "dep_1"})
	f.n.Wait()
	if h.count() != 0 || templated != 0 {
		t.Fatalf("webhook %d, template %d", h.count(), templated)
	}
}

// Finding 3: a firing or reminder delivered after the incident settled does not roll the
// card back (nor ping).
func TestLateAlertNoticeDropped(t *testing.T) {
	c := newCardEnv(t, 1)
	inc := Event{Kind: HTTPErrors, Service: "web", IncidentID: "inc_late", Threshold: 5}
	for _, st := range []string{StateFiring, StateResolved} {
		e := inc
		e.State = st
		c.send(e)
	}
	for _, st := range []string{StateReminder, StateFiring} {
		e := inc
		e.State = st
		if calls, _ := c.send(e); len(calls) != 0 {
			t.Fatalf("%s after resolved: %v", st, calls)
		}
	}
}

// Finding 4: a start card that fails to send is not retried (after a timeout it may have been
// delivered already); the finish then posts the card.
func TestStartCardNotRetried(t *testing.T) {
	c := newCardEnv(t, 3)
	c.ft.failNext("sendWidget", http.StatusBadGateway, "Bad Gateway")
	calls, _ := c.send(Event{Kind: DeploymentRunning, Service: "web", DeploymentID: "dep_flaky"})
	if strings.Join(calls, ",") != "sendWidget" {
		t.Fatalf("start: %v", calls)
	}
	if c.card(t, "deployment:dep_flaky") != 0 {
		t.Fatal("a failed start card was recorded")
	}
	calls, _ = widgetCalls(c.send(Event{Kind: DeploymentLive, Service: "web", DeploymentID: "dep_flaky"}))
	if strings.Join(calls, ",") != "sendWidget" || c.card(t, "deployment:dep_flaky") == 0 {
		t.Fatalf("finish: %v", calls)
	}
	// Other events are still retried.
	c.ft.failNext("sendWidget", http.StatusBadGateway, "Bad Gateway")
	calls, _ = widgetCalls(c.send(Event{Kind: DeploymentFailed, Service: "web", DeploymentID: "dep_flaky2"}))
	if strings.Join(calls, ",") != "sendWidget,sendWidget" {
		t.Fatalf("failed: %v", calls)
	}
}
