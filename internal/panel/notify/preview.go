package notify

import (
	"encoding/json"
	"strings"
	"time"
)

// Widget previews for the settings page: the real template fed by widgetFor with a sample
// event, so the example a user picks from is exactly what Telegram receives. The document
// stands in for TelegramWidget (no requests, links do nothing) and reports its height to the
// embedding page. It carries no tenant data.

// PreviewSamples lists the sample states, in the order the settings page offers them.
var PreviewSamples = []string{"deploying", "live", "failed", "firing", "resolved"}

// PreviewCSP is the preview document's own policy: inline code only, no network, an opaque
// origin (sandbox), embeddable by the panel itself.
const PreviewCSP = "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'self'; sandbox allow-scripts"

func previewEvent(sample string) (Event, bool) {
	dep := Event{OrgID: "org_example", Project: "shop", Service: "api", ServiceID: "svc_example", Environment: "production", DeploymentID: "dep_7f3k2q"}
	alert := Event{Kind: HTTPErrors, OrgID: "org_example", Project: "shop", Service: "api", ServiceID: "svc_example", Environment: "production",
		IncidentID: "inc_example", Threshold: 5, Window: 5 * time.Minute}
	switch sample {
	case "deploying":
		dep.Kind = DeploymentRunning
	case "live":
		dep.Kind = DeploymentLive
	case "failed":
		dep.Kind, dep.Detail = DeploymentFailed, "Instance ins_1 failed its health check: GET /health: 500."
	case "firing":
		alert.State, alert.Value = StateFiring, 12.4
		return alert, true
	case "resolved":
		alert.State, alert.Value = StateResolved, 0.8
		return alert, true
	default:
		return Event{}, false
	}
	return dep, true
}

// WidgetPreview renders sample (one of PreviewSamples) in lang ("zh" or "en") and scheme
// ("light" or "dark"). The button shows only when the panel would show it: an https panel URL.
func (n *Notifier) WidgetPreview(sample, lang, scheme string) ([]byte, bool) {
	e, ok := previewEvent(sample)
	if !ok || (lang != "zh" && lang != "en") || (scheme != "light" && scheme != "dark") {
		return nil, false
	}
	var link string
	if n.PanelURL != nil {
		link = widgetLink(n.PanelURL(), e)
	}
	data, _ := json.Marshal(widgetFor(lang, e, link).encode()) // escapes <, > and &: safe inside <script>
	head := "<style>html{color-scheme:" + scheme + "!important}</style><script>window.TelegramWidget={publicData:" + string(data) +
		",onEvent:function(){},offEvent:function(){},ready:function(){},openLink:function(){}};</script>"
	tail := "<script>(function(){function h(){parent.postMessage({berthWidgetHeight:document.documentElement.scrollHeight},'*')}" +
		"h();if(window.ResizeObserver)new ResizeObserver(h).observe(document.body)})();</script>"
	doc := strings.Replace(widgetHTML, "<head>", "<head>"+head, 1)
	doc = strings.Replace(doc, "</body>", tail+"</body>", 1)
	return []byte(doc), true
}
