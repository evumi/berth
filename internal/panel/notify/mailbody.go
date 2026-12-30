package notify

import (
	"context"
	"math"
	"net/url"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/panel/mailtmpl"
)

// shortNumber keeps at most two decimals: a measured 92.3456789 reads as 92.35.
func shortNumber(v float64) string {
	return strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64)
}

// alertDot is the title's status dot: red for failures and firing incidents, green once
// resolved, none for plain information.
func alertDot(e Event) mailtmpl.Dot {
	switch {
	case e.State == StateResolved:
		return mailtmpl.DotSuccess
	case e.State == StateFiring || e.State == StateReminder:
		return mailtmpl.DotDanger
	case e.Kind == DeploymentFailed || e.Kind == CertFailed || e.Kind == BackupFailed:
		return mailtmpl.DotDanger
	}
	return mailtmpl.DotNone
}

// mailMessage builds the alert email in the channel's single language. Values are names and
// ids only, like every other channel's text.
func (n *Notifier) mailMessage(ctx context.Context, lang string, e Event, title, text string) mailtmpl.Message {
	zh := lang != "en"
	t := func(zhs, ens string) string {
		if zh {
			return zhs
		}
		return ens
	}
	var rows []mailtmpl.Row
	add := func(k, v string, mono bool) {
		if v != "" {
			rows = append(rows, mailtmpl.Row{Key: k, Value: v, Mono: mono})
		}
	}
	add(t("项目", "Project"), e.Project, false)
	add(t("服务", "Service"), e.Service, false)
	add(t("环境", "Environment"), e.Environment, false)
	add(t("部署", "Deployment"), e.DeploymentID, true)
	add(t("节点", "Node"), e.Node, false)
	add(t("主机", "Host"), e.Hostname, true)
	if e.State != "" && e.Kind != MeshVersionConflict && e.Kind != MeshUpgradeFailed { // those two measure nothing
		add(t("当前值", "Value"), shortNumber(e.Value), true)
		add(t("阈值", "Threshold"), shortNumber(e.Threshold), true)
	}
	add(t("时间", "Time"), n.cfg.Now().UTC().Format("2006-01-02 15:04 UTC"), false)

	blocks := []mailtmpl.Block{mailtmpl.Paragraph(text), mailtmpl.Meta(rows...)}
	// Reuse the cards' link: only a public https panel, and never for a test sample.
	if n.PanelURL != nil && !e.Test {
		if link := widgetLink(n.PanelURL(), e); link != "" {
			blocks = append(blocks, mailtmpl.Button(t("查看", "View"), link, false))
		}
	}

	var org string
	if o, err := n.store.Org(e.OrgID).Get(ctx); err == nil && o != nil {
		org = strings.TrimSpace(o.Name)
	}
	var footer string
	switch {
	case zh && org != "":
		footer = "你收到这封邮件，是因为 " + org + " 团队把这个地址加成了告警通知渠道。在团队设置的“通知”里可以修改。"
	case zh:
		footer = "你收到这封邮件，是因为这个地址被加成了告警通知渠道。在团队设置的“通知”里可以修改。"
	case org != "":
		footer = "You are receiving this because the " + org + " team added this address as an alert notification channel. You can change it under Notifications in the team settings."
	default:
		footer = "You are receiving this because this address was added as an alert notification channel. You can change it under Notifications in the team settings."
	}
	m := mailtmpl.Message{Lang: "zh", Title: title, Dot: alertDot(e), Blocks: blocks, Footer: footer}
	if !zh {
		m.Lang = "en"
	}
	if n.PanelURL != nil {
		m.Host = panelHost(n.PanelURL())
	}
	return m
}

// panelHost is the host of the panel's public URL, or "" when it is not a valid URL.
func panelHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return u.Host
}
