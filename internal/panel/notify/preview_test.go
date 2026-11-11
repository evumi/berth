package notify

import (
	"strings"
	"testing"
)

func TestWidgetPreview(t *testing.T) {
	n := &Notifier{}
	for _, s := range PreviewSamples {
		for _, lang := range []string{"zh", "en"} {
			doc, ok := n.WidgetPreview(s, lang, "light")
			if !ok || !strings.Contains(string(doc), "window.TelegramWidget={publicData:") || !strings.Contains(string(doc), "berthWidgetHeight") {
				t.Fatalf("%s/%s: %v", s, lang, ok)
			}
			// The template itself is unchanged inside the preview.
			if !strings.Contains(string(doc), widgetHTML[strings.Index(widgetHTML, "<style>"):strings.Index(widgetHTML, "</style>")]) {
				t.Fatalf("%s: template altered", s)
			}
			if strings.Contains(string(doc), `"u\":`) || strings.Contains(string(doc), `\"u\"`) {
				t.Fatalf("%s: button without an https panel URL", s)
			}
		}
	}
	n.PanelURL = func() string { return "https://berth.example.com" }
	doc, _ := n.WidgetPreview("failed", "en", "dark")
	if !strings.Contains(string(doc), `https://berth.example.com/o/org_example/services/svc_example/deployments/dep_7f3k2q`) || !strings.Contains(string(doc), "color-scheme:dark!important") {
		t.Fatalf("doc %s", doc)
	}
	for _, bad := range [][3]string{{"nope", "en", "light"}, {"live", "de", "light"}, {"live", "en", "sepia"}} {
		if _, ok := n.WidgetPreview(bad[0], bad[1], bad[2]); ok {
			t.Fatalf("accepted %v", bad)
		}
	}
}
