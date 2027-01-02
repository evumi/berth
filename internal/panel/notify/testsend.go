package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Test sends: one sample event to one saved channel, right away, so an owner can tell whether
// the channel works after configuring it. A test never touches real state: no Telegram card is
// recorded or edited, and nothing is retried in the background.

// TestInput picks the sample. State applies to alert events (firing by default). Format
// overrides a Telegram channel's format for this send only, so both kinds can be tried.
type TestInput struct {
	Event  string `json:"event"`
	State  string `json:"state,omitempty"`
	Format string `json:"format,omitempty"`
}

// TestResult says how the test went. A delivery failure is a result, not an API error: Error
// is the target's answer with the channel's secrets scrubbed.
type TestResult struct {
	OK bool `json:"ok"`
	// DeliveredAs is "text" or "widget" for Telegram.
	DeliveredAs string `json:"delivered_as,omitempty"`
	// Subscribed is false when the channel does not normally receive this event.
	Subscribed bool `json:"subscribed"`
	// Fallback says why a Telegram widget went out as text: FallbackPrivateOnly (the target is
	// a group or channel) or FallbackRefused (Telegram refused the widget; Detail says why).
	Fallback string `json:"fallback,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Error    string `json:"error,omitempty"`
}

// Fallback reasons of TestResult.
const (
	FallbackPrivateOnly = "private_only"
	FallbackRefused     = "widget_refused"
)

// testTimeout bounds one test send: one attempt, no retries.
const testTimeout = 20 * time.Second

// alertKind reports whether kind is an alert rule event (it has a firing/resolved state).
func alertKind(kind string) bool {
	switch kind {
	case ContainerCrashLoop, ContainerOOM, HealthFailing, HTTPErrors, ServiceCPUHigh, ServiceMemoryHigh, AutoscaleBlocked, AutoscaleAtMax, NodeDiskHigh, NodeUnreachable, NodeFlapping, EdgeNoBackend, WAFBan, UptimeDown,
		OTelErrorRate, OTelP95Latency, OTelDropped, ErrorNew, ErrorSpike,
		StorageMemberOffline, StorageNoQuorum, StorageNoLeader, StorageRepairLost, StorageDiskLow, StorageAmplification,
		MeshControlDown, MeshVersionConflict, MeshCertExpiring, MeshAPIKeyExpiring, MeshUpgradeFailed:
		return true
	}
	return false
}

// TestStates lists the alert states a test can simulate.
var TestStates = []string{StateFiring, StateReminder, StateResolved}

// sampleEvent builds a made-up event of kind in state. It names example objects only and
// carries no tenant data besides the org id.
func sampleEvent(orgID, kind, state string) (Event, error) {
	if !ValidKind(kind) {
		return Event{}, &InputError{"event", "unknown event " + kind}
	}
	e := Event{Kind: kind, OrgID: orgID, Project: "example-project", Service: "example-service", ServiceID: "svc_example", Environment: "production", Test: true}
	if alertKind(kind) {
		if state == "" {
			state = StateFiring
		}
		ok := false
		for _, s := range TestStates {
			ok = ok || s == state
		}
		if !ok {
			return Event{}, &InputError{"state", "state must be one of " + strings.Join(TestStates, ", ")}
		}
		e.State, e.IncidentID, e.RuleID, e.Window = state, "inc_example", "rule_example", 5*time.Minute
	} else if state != "" {
		return Event{}, &InputError{"state", "only alert events have a state"}
	}
	resolved := state == StateResolved
	switch kind {
	case DeploymentLive:
		e.DeploymentID = "dep_example"
	case ReleaseControl, ApprovalRequested:
		e.DeploymentID, e.Phase = "dep_example", ReleaseAwaiting
	case ApprovalApproved:
		e.DeploymentID, e.Phase = "dep_example", ReleaseApproved
	case ApprovalRejected:
		e.DeploymentID, e.Phase = "dep_example", ReleaseRejected
	case DeploymentFailed:
		e.DeploymentID, e.Detail = "dep_example", "Instance ins_example failed its health check: GET /health: 500."
	case CertExpiring:
		e.Hostname, e.Days = "app.example.com", 7
	case GitTokenExpiring:
		e.Connection, e.Provider, e.Hostname, e.Days = "Company GitLab", "gitlab", "gitlab.example.com", 7
		e.Expires = time.Now().UTC().AddDate(0, 0, 7)
	case CertFailed:
		e.Hostname = "app.example.com"
	case NodeOffline:
		e.Node = "node-example"
	case BackupFailed:
		e.Service, e.Detail = "example-db", "pg_dump exited with status 1."
	case PitrLag:
		e.Service, e.Detail = "example-db", "the newest recoverable time is 20m0s old"
	case ContainerCrashLoop:
		e.Count, e.Value, e.Threshold = 6, 6, 5
		if resolved {
			e.Count, e.Value = 0, 0
		}
	case ContainerOOM:
		e.Value, e.Threshold = 2, 1
	case HealthFailing:
		e.Value, e.Threshold = 180, 120
	case HTTPErrors:
		e.Value, e.Threshold = 12.4, 5
		if resolved {
			e.Value = 0.8
		}
	case ServiceCPUHigh, ServiceMemoryHigh:
		e.Value, e.Threshold = 94.2, 90
		if resolved {
			e.Value = 41.5
		}
	case AutoscaleBlocked:
		e.Value, e.Detail = 4, "no node has room for another replica"
		if resolved {
			e.Value, e.Detail = 2, ""
		}
	case AutoscaleAtMax:
		e.Value, e.Threshold, e.Window = 6, 4, 15*time.Minute
		if resolved {
			e.Value = 2
		}
	case NodeDiskHigh:
		e.Node, e.Value, e.Threshold = "node-example", 91.3, 85
		if resolved {
			e.Value = 62
		}
	case NodeUnreachable:
		e.Node, e.Value, e.Window = "node-example", 95, 30*time.Second
	case NodeFlapping:
		e.Node, e.Count, e.Threshold, e.Window = "node-example", 5, 3, 24*time.Hour
		if resolved {
			e.Count = 1
		}
	case EdgeNoBackend:
		e.Node, e.Hostname, e.Value, e.Count, e.Window = "edge-example", "app.example.com", 120, 24, 30*time.Second
	case WAFBan:
		e.Count, e.Value, e.Threshold = 3, 3, 1
		if resolved {
			e.Count, e.Value = 0, 0
		}
	case UptimeDown:
		e.Monitor, e.Hostname, e.Value = "Example homepage", "app.example.com", 3
	case OTelErrorRate:
		e.Value, e.Threshold = 11.5, 5
		if resolved {
			e.Value = 0.6
		}
	case OTelP95Latency:
		e.Value, e.Threshold = 820, 500
		if resolved {
			e.Value = 180
		}
	case OTelDropped:
		e.Value, e.Threshold = 120, 50
		if resolved {
			e.Value = 0
		}
	case ErrorNew:
		e.ErrorIssueID = "err_example"
		e.ErrorType = "PaymentTimeoutError"
		e.ErrorTitle = "stripe charge timed out after 700ms"
		e.ErrorCulprit = "worker/payments.ts:chargeIntent"
		e.ErrorCommitSHA = "a1b2c3d"
		e.Value = 3
		if resolved {
			e.Value = 0
		}
	case ErrorSpike:
		e.ErrorIssueID = "err_example"
		e.ErrorType = "PaymentTimeoutError"
		e.ErrorTitle = "stripe charge timed out after 700ms"
		e.ErrorCulprit = "worker/payments.ts:chargeIntent"
		e.ErrorCommitSHA = "a1b2c3d"
		e.Value, e.Threshold = 84, 50
		if resolved {
			e.Value = 2
		}
	case StorageMemberOffline:
		e.Node = "node-example"
	case StorageNoQuorum:
		e.Value, e.Threshold = 1, 2
		if resolved {
			e.Value = 3
		}
	case StorageRepairLost:
		e.Value = 4
		if resolved {
			e.Value = 0
		}
	case StorageDiskLow:
		e.Node, e.Value, e.Threshold = "node-example", 6.2, 10
		if resolved {
			e.Value = 31
		}
	case StorageAmplification:
		e.Count, e.Value, e.Threshold = 3, 5.8, 50
		if resolved {
			e.Value = 3.1
		}
	case MeshControlDown:
		e.Value, e.Window, e.Detail = 180, 2*time.Minute, "the health check timed out"
	case MeshVersionConflict:
		e.Node, e.Value = "node-example-1, node-example-2", 2
	case MeshCertExpiring:
		e.Hostname, e.Value, e.Days, e.Threshold = "mesh.example.com", 7, 7, 14
		if resolved {
			e.Value, e.Days = 89, 89
		}
	case MeshAPIKeyExpiring:
		e.Value, e.Days, e.Threshold = 7, 7, 14
		if resolved {
			e.Value, e.Days = 89, 89
		}
	case MeshUpgradeFailed:
		e.Node, e.Detail = "node-example", "the new version did not become healthy; the previous one is running again"
	}
	if resolved && meshKind(kind) {
		e.Node, e.Detail = "", ""
	}
	return e, nil
}

// ValidateTestInput checks in without sending anything, so a bad request spends no budget.
func ValidateTestInput(in TestInput) error {
	switch in.Format {
	case "", FormatText, FormatWidget:
	default:
		return &InputError{"format", "format must be text or widget"}
	}
	_, err := sampleEvent("", in.Event, in.State)
	return err
}

// testPrefix marks a test in every channel's title, so nobody mistakes it for an incident.
func testPrefix(lang string) string {
	if lang == "en" {
		return "[Test] "
	}
	return "[测试] "
}

// Test sends a sample event to the org's channel channelID. An unknown channel, or one of
// another org, is core.ErrNotFound.
func (n *Notifier) Test(ctx context.Context, orgID, channelID string, in TestInput) (*TestResult, error) {
	os := n.store.Org(orgID)
	chans, err := os.NotificationChannels(ctx)
	if err != nil {
		return nil, err
	}
	idx := -1
	for i := range chans {
		if chans[i].ID == channelID {
			idx = i
		}
	}
	if idx < 0 {
		return nil, fmt.Errorf("notification channel: %w", core.ErrNotFound)
	}
	c := chans[idx]
	switch in.Format {
	case "":
	case FormatText, FormatWidget:
		if c.Kind != "telegram" && c.Kind != "honk" {
			return nil, &InputError{"format", "only telegram and honk channels have a format"}
		}
		c.Format = in.Format
	default:
		return nil, &InputError{"format", "format must be text or widget"}
	}
	e, err := sampleEvent(orgID, in.Event, in.State)
	if err != nil {
		return nil, err
	}
	lang, err := os.NotifyLanguage(ctx)
	if err != nil {
		return nil, err
	}
	var sec channelSecret
	if len(c.SecretCipher) > 0 {
		pt, err := Open(ctx, n.box, orgID, "notify", c.ID, c.SecretCipher, c.SecretNonce)
		if err != nil {
			return nil, err
		}
		err = json.Unmarshal(pt, &sec)
		clear(pt)
		if err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	title, text := Render(lang, e)
	if n.Template != nil {
		title, text = n.Template(ctx, e, lang, title, text)
	}
	title = testPrefix(lang) + title

	res := &TestResult{Subscribed: subscribed(c, e.Kind)}
	if c.Kind == "telegram" {
		err = n.testTelegram(ctx, c.Target, c.Format, sec, lang, e, title, text, res)
	} else {
		err = n.send(ctx, c, sec, lang, e, title, text)
	}
	if err != nil {
		n.log.Info("notification test failed", "org", orgID, "channel", c.ID, "kind", c.Kind, "err", scrubTestError(err.Error(), sec))
		res.Error = publicTestError(c.Kind, err, sec)
		return res, nil
	}
	res.OK = true
	return res, nil
}

// testTelegram sends e as text or as a widget card, like sendTelegram, without recording or
// editing a card. The card's button is left out: the sample's links lead nowhere.
func (n *Notifier) testTelegram(ctx context.Context, target, format string, sec channelSecret, lang string, e Event, title, text string, res *TestResult) error {
	api := strings.TrimRight(n.cfg.TelegramAPI, "/") + "/bot" + sec.BotToken
	sendText := func() error {
		res.DeliveredAs = FormatText
		_, err := n.tg(ctx, api, "sendMessage", map[string]any{"chat_id": target, "text": title + "\n" + text, "disable_web_page_preview": true})
		return err
	}
	if format != FormatWidget {
		return sendText()
	}
	if !privateChat(target) {
		res.Fallback = FallbackPrivateOnly
		return sendText()
	}
	res.DeliveredAs = FormatWidget
	_, err := n.tg(ctx, api, "sendWidget", map[string]any{"chat_id": target, "html": widgetHTML, "caption": caption(title, text),
		"public_data": widgetFor(lang, e, "").encode()})
	var p permanent
	if err != nil && errors.As(err, &p) {
		// Real deliveries fall back to text the same way.
		res.Fallback, res.Detail = FallbackRefused, scrubTestError(err.Error(), sec)
		return sendText()
	}
	return err
}

// publicTestError words a failed test for the org owner. The target's own answer (an HTTP
// status, a chat platform's code and message, Telegram's description) is kept, scrubbed. A
// network failure becomes a fixed category: the dial error would show the addresses the
// panel's resolver returns for internal names. Email errors describe the operator's mail
// relay, not the tenant's channel, so they stay in the log.
func publicTestError(kind string, err error, sec channelSecret) string {
	if kind == "email" {
		return "the email could not be sent; the panel operator can find the reason in the panel log"
	}
	msg := err.Error()
	var te *tgError
	switch {
	case errors.As(err, &te), strings.Contains(msg, "target answered"), strings.Contains(msg, " answered "):
		return scrubTestError(msg, sec)
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(msg, "timeout"):
		return "the target did not answer in time"
	case strings.Contains(msg, "private or local address"):
		return "the target resolves to a private or local address, which this panel does not send to"
	case strings.Contains(msg, "no such host"):
		return "the target's host name does not resolve"
	case strings.Contains(msg, "connection refused"):
		return "the target refused the connection"
	case strings.Contains(msg, "certificate"), strings.Contains(msg, "tls:"):
		return "the TLS handshake with the target failed"
	case strings.Contains(msg, "invalid target URL"):
		return "the target URL is not valid"
	}
	return "the target could not be reached"
}

// scrubTestError keeps every secret of the channel out of an error shown to the owner.
func scrubTestError(msg string, sec channelSecret) string {
	if sec.BotToken != "" {
		msg = strings.ReplaceAll(msg, sec.BotToken, "***")
	}
	return scrubSecrets(msg, sec)
}
