package mailtmpl

import (
	"strings"
	"testing"
)

func render(t *testing.T, m Message) (text, html string) {
	t.Helper()
	text, html, err := Render(m)
	if err != nil {
		t.Fatal(err)
	}
	return text, html
}

func TestBlockKinds(t *testing.T) {
	tests := []struct {
		name       string
		block      Block
		text, html []string
	}{
		{"paragraph", Paragraph("hello there"), []string{"\nhello there\n"}, []string{"hello there", "font-size:15px"}},
		{"code", Code("482190"), []string{"\n482190\n"}, []string{"482190", "letter-spacing:0.3em", "font-size:32px"}},
		{"button", Button("Accept", "https://p.example/invite#token=abc", false), []string{"Accept: https://p.example/invite#token=abc"}, []string{`href="https://p.example/invite#token=abc"`, ">Accept</a>", "background-color:#1d1d1c"}},
		{"secondary button", Button("Open", "https://p.example/x", true), []string{"Open: https://p.example/x"}, []string{`href="https://p.example/x"`, "background-color:#ffffff"}},
		{"meta", Meta(Row{"时间", "2026-11-20 21:47", false}, Row{"来自", "1.2.3.4", true}), []string{"时间: 2026-11-20 21:47", "来自: 1.2.3.4"}, []string{"时间", "1.2.3.4", "ui-monospace"}},
		{"warning", Warning("careful"), []string{"\ncareful\n"}, []string{"careful", "#fff6e5"}},
		{"note", Note("muted"), []string{"\nmuted\n"}, []string{"muted", "#7a6f6b"}},
		{"link", Link("https://p.example/l"), []string{"\nhttps://p.example/l\n"}, []string{"https://p.example/l", "word-break:break-all"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			text, html := render(t, Message{Title: "T", Blocks: []Block{tc.block}})
			for _, s := range tc.text {
				if !strings.Contains(text, s) {
					t.Errorf("text missing %q in %q", s, text)
				}
			}
			for _, s := range tc.html {
				if !strings.Contains(html, s) {
					t.Errorf("html missing %q", s)
				}
			}
		})
	}
}

func TestLinkAfterButtonNotRepeatedInText(t *testing.T) {
	u := "https://p.example/invite#token=abc"
	text, html := render(t, Message{Title: "T", Blocks: []Block{Button("Go", u, false), Link(u)}})
	if strings.Count(text, u) != 1 {
		t.Errorf("text repeats the url: %q", text)
	}
	if !strings.Contains(html, ">"+u+"</p>") {
		t.Error("html lost the fallback link")
	}
}

func TestEscaping(t *testing.T) {
	hostile := `<script>alert(1)</script>"'&`
	m := Message{
		Host: hostile, Title: hostile, Dot: DotDanger,
		Blocks: []Block{
			Paragraph(hostile), Code(hostile), Warning(hostile), Note(hostile), Link(hostile),
			Meta(Row{hostile, hostile, true}),
			Button(hostile, `javascript:alert(1)`, false),
			Button("x", `https://p.example/"><script>alert(2)</script>`, false),
		},
		English: &Part{Title: hostile, Blocks: []Block{Paragraph(hostile)}},
		Footer:  hostile,
	}
	text, html := render(t, m)
	if strings.Contains(html, "<script") || strings.Contains(html, "javascript:") {
		t.Fatalf("unescaped input in html")
	}
	if !strings.Contains(html, "&lt;script&gt;") {
		t.Error("expected escaped markup")
	}
	if !strings.Contains(text, hostile) {
		t.Error("text must carry the raw value")
	}
}

func TestEnglishPart(t *testing.T) {
	m := Message{Title: "中文标题", Blocks: []Block{Paragraph("中文")}, Footer: "foot"}
	text, html := render(t, m)
	if strings.Contains(text, "----") || strings.Contains(html, ">English<") {
		t.Error("english part rendered without being given")
	}
	m.English = &Part{Title: "English title", Blocks: []Block{Paragraph("body en")}}
	text, html = render(t, m)
	if !strings.Contains(text, "\n----\nEnglish\n\nEnglish title\n") || !strings.Contains(html, ">English<") || !strings.Contains(html, "font-size:16px") {
		t.Errorf("english part missing: %q", text)
	}
	if strings.Index(text, "----") > strings.Index(text, "foot") || strings.Index(text, "body en") > strings.Index(text, "foot") {
		t.Error("footer must come last")
	}
}

func TestStatusDot(t *testing.T) {
	_, none := render(t, Message{Title: "T"})
	if strings.Contains(none, "border-radius:50%") {
		t.Error("dot rendered without being set")
	}
	_, bad := render(t, Message{Title: "T", Dot: DotDanger})
	_, ok := render(t, Message{Title: "T", Dot: DotSuccess})
	if !strings.Contains(bad, "#f54b45") || !strings.Contains(ok, "#00b489") || strings.Contains(ok, "#f54b45") {
		t.Error("dot colors")
	}
}

func TestFrame(t *testing.T) {
	m := Message{Host: "berth.acme.dev", Title: "标题", Blocks: []Block{Paragraph("first sentence")}, Footer: AccountFooter("berth.acme.dev")}
	text, html := render(t, m)
	for _, s := range []string{`lang="zh-CN"`, "berth.acme.dev</td>", "display:none", "first sentence</div>", "max-width:600px", `role="presentation"`, "border-radius:16px", "color-scheme", "#f6f0ec"} {
		if !strings.Contains(html, s) {
			t.Errorf("html missing %q", s)
		}
	}
	if !strings.HasPrefix(text, "标题\n") || !strings.HasSuffix(text, "This email was sent by the Berth panel at berth.acme.dev.\n") {
		t.Errorf("text: %q", text)
	}
	_, html = render(t, Message{Lang: "en", Title: "T"})
	if !strings.Contains(html, `lang="en"`) || strings.Contains(html, "ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:12px;line-height:18px;color:#7a6f6b;\"></td>") {
		t.Error("lang or empty host")
	}
}

func TestAccountFooterWithoutHost(t *testing.T) {
	if f := AccountFooter(""); !strings.Contains(f, "你的 Berth 面板") || !strings.Contains(f, "your Berth panel") {
		t.Error(f)
	}
}

func TestEmptyTitleFails(t *testing.T) {
	if _, _, err := Render(Message{}); err == nil {
		t.Error("want error")
	}
}
