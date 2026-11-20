// Package mailtmpl renders the panel's emails: one branded frame (header, title, content
// blocks, footer) as email-safe HTML plus a plain-text twin. Each email only supplies a title
// and a list of blocks. Every dynamic value goes through html/template, so an org name like
// `<script>` stays text.
package mailtmpl

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"strings"
)

// Kind is the type of a content block.
type Kind string

const (
	KindParagraph Kind = "p"
	KindCode      Kind = "code"
	KindButton    Kind = "button"
	KindMeta      Kind = "meta"
	KindWarning   Kind = "warn"
	KindNote      Kind = "note"
	KindLink      Kind = "link"
)

// Dot is the optional status dot before a title.
type Dot string

const (
	DotNone    Dot = ""
	DotDanger  Dot = "danger"
	DotSuccess Dot = "success"
)

// Row is one key/value line of a meta block; Mono sets the value in a monospace face.
type Row struct {
	Key, Value string
	Mono       bool
}

// Block is one piece of content. Text serves paragraph, code, warning, note and link (the
// URL); Label and URL serve a button; Rows serve meta.
type Block struct {
	Kind      Kind
	Text      string
	Label     string
	URL       string
	Secondary bool
	Rows      []Row
}

// Is reports whether the block has kind k (used by the template).
func (b Block) Is(k string) bool { return string(b.Kind) == k }

func Paragraph(text string) Block { return Block{Kind: KindParagraph, Text: text} }
func Code(text string) Block      { return Block{Kind: KindCode, Text: text} }
func Warning(text string) Block   { return Block{Kind: KindWarning, Text: text} }
func Note(text string) Block      { return Block{Kind: KindNote, Text: text} }
func Link(url string) Block       { return Block{Kind: KindLink, Text: url} }
func Meta(rows ...Row) Block      { return Block{Kind: KindMeta, Rows: rows} }

// Button is a pill link; secondary is the white one with a border.
func Button(label, url string, secondary bool) Block {
	return Block{Kind: KindButton, Label: label, URL: url, Secondary: secondary}
}

// Part is a title and its blocks (the English part of an account email uses this too).
type Part struct {
	Title  string
	Dot    Dot
	Blocks []Block
}

// Message is a whole email. The first Part is the main one; English, when set, follows it
// under a rule in smaller type.
type Message struct {
	Lang    string // "zh" (default) or "en": the document language
	Host    string // panel host shown in the header; empty shows nothing
	Title   string
	Dot     Dot
	Blocks  []Block
	English *Part
	Footer  string
}

// AccountFooter is the footer of account emails, which carry both languages because the
// panel does not know the recipient's.
func AccountFooter(host string) string {
	if host == "" {
		return "这封邮件来自你的 Berth 面板。 This email was sent by your Berth panel."
	}
	return "这封邮件来自 " + host + " 上的 Berth 面板。 This email was sent by the Berth panel at " + host + "."
}

//go:embed mail.html.tmpl
var htmlSrc string

var htmlTmpl = template.Must(template.New("mail").Parse(htmlSrc))

type partView struct {
	English bool
	Title   string
	Dot     string
	Blocks  []Block
}

type view struct {
	Lang, Host, Preheader, Footer string
	Parts                         []partView
}

// Render returns the plain-text and HTML bodies of m.
func Render(m Message) (text, html string, err error) {
	if strings.TrimSpace(m.Title) == "" {
		return "", "", errors.New("mailtmpl: empty title")
	}
	v := view{Lang: "zh-CN", Host: m.Host, Footer: m.Footer, Preheader: preheader(m)}
	if m.Lang == "en" {
		v.Lang = "en"
	}
	v.Parts = append(v.Parts, partView{Title: m.Title, Dot: string(m.Dot), Blocks: m.Blocks})
	if m.English != nil {
		v.Parts = append(v.Parts, partView{English: true, Title: m.English.Title, Dot: string(m.English.Dot), Blocks: m.English.Blocks})
	}
	var b bytes.Buffer
	if err := htmlTmpl.Execute(&b, v); err != nil {
		return "", "", fmt.Errorf("mailtmpl: render html: %w", err)
	}
	return renderText(m), b.String(), nil
}

func preheader(m Message) string {
	for _, b := range m.Blocks {
		if b.Kind == KindParagraph && strings.TrimSpace(b.Text) != "" {
			return b.Text
		}
	}
	return m.Title
}

func renderText(m Message) string {
	var b strings.Builder
	writePart(&b, m.Title, m.Blocks)
	if m.English != nil {
		b.WriteString("\n----\nEnglish\n\n")
		writePart(&b, m.English.Title, m.English.Blocks)
	}
	if m.Footer != "" {
		b.WriteString("\n" + m.Footer + "\n")
	}
	return b.String()
}

func writePart(b *strings.Builder, title string, blocks []Block) {
	b.WriteString(title + "\n")
	lastButton := ""
	for _, bl := range blocks {
		switch bl.Kind {
		case KindButton:
			lastButton = bl.URL
			b.WriteString("\n" + bl.Label + ": " + bl.URL + "\n")
		case KindLink:
			// The button already printed this URL.
			if bl.Text != lastButton {
				b.WriteString("\n" + bl.Text + "\n")
			}
		case KindMeta:
			b.WriteString("\n")
			for _, r := range bl.Rows {
				b.WriteString(r.Key + ": " + r.Value + "\n")
			}
		default:
			b.WriteString("\n" + bl.Text + "\n")
		}
	}
}
