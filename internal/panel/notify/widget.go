package notify

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// Telegram widgets (Bot API 10.4, core.telegram.org/bots/widgets): an HTML document that the
// Telegram app runs offline in its own QuickJS sandbox inside the message bubble. The code is
// fixed once sent; the state (public_data) is what changes. So Berth ships ONE built-in card
// template and puts each event's fields into public_data as compact JSON. No tenant HTML or
// script ever reaches a widget, and the plain-text title/message (built-in or from the
// notification template hook) stays the caption: it is what push notifications, the chat list
// and apps without widget support show.

//go:embed widget.html
var widgetHTML string

// Format values of a channel.
const (
	FormatText   = "text"
	FormatWidget = "widget"
)

// Telegram's limits for sendWidget.
const (
	widgetDataMax  = 1024 // public_data, bytes of UTF-8
	captionMax     = 1024 // characters after entity parsing (counted as UTF-16 here, the stricter)
	widgetLinkMax  = 256  // openLink
	widgetTextKeep = 280  // runes of Detail kept before the budget trims further
)

// widgetData is the public_data the template reads. Keys are short because the whole
// document must fit 1024 bytes; every string is localized and formatted here, so the
// template only lays things out.
type widgetData struct {
	V int          `json:"v"`
	T string       `json:"t"`           // tone: ok | bad | warn | run (in progress) | info (neutral)
	B string       `json:"b"`           // state, 1-3 words: a status for ok/run/info, a badge for bad/warn
	H string       `json:"h,omitempty"` // title: the affected thing
	E string       `json:"e,omitempty"` // sub line: what it is about · environment
	F [][2]string  `json:"f,omitempty"` // label/value rows
	M *widgetMeter `json:"m,omitempty"` // percentage against a threshold
	R string       `json:"r,omitempty"` // reason, already scrubbed
	U string       `json:"u,omitempty"` // https panel link
	C string       `json:"c,omitempty"` // button label for U
}

type widgetMeter struct {
	P float64 `json:"p"` // where the value sits on the bar, 0-100
	Q float64 `json:"q"` // where the threshold sits on the bar, 0-100
	A string  `json:"a"` // value as text
	B string  `json:"b"` // threshold as text
}

// privateChat reports whether a Telegram target is a user (a positive numeric id): the only
// chats where production Telegram shows widgets. Groups and channels (negative ids, @names)
// get plain text.
func privateChat(target string) bool {
	id, err := strconv.ParseInt(target, 10, 64)
	return err == nil && id > 0
}

// caption is the widget's text: the same title and message a text channel gets, cut to fit.
func caption(title, text string) string {
	return truncUTF16(title+"\n"+text, captionMax)
}

func truncUTF16(s string, max int) string {
	if len(utf16.Encode([]rune(s))) <= max {
		return s
	}
	n := 0
	for i, r := range s {
		w := utf16.RuneLen(r)
		if n+w > max-1 {
			return s[:i] + "…"
		}
		n += w
	}
	return s
}

func truncRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}

type widgetWords struct {
	zh bool
}

func (w widgetWords) pick(zh, en string) string {
	if w.zh {
		return zh
	}
	return en
}

// widgetSubjects names what each event is about, for the card's sub line. The state itself
// is the card's status or badge (one to three words, sentence case).
var widgetSubjects = map[string][2]string{
	DeploymentRunning:     {"部署", "Deployment"},
	DeploymentLive:        {"部署", "Deployment"},
	DeploymentFailed:      {"部署", "Deployment"},
	DeploymentCancelled:   {"部署", "Deployment"},
	DeploymentInterrupted: {"部署", "Deployment"},
	ReleaseControl:        {"生产发布", "Production release"},
	ApprovalRequested:     {"发布审批", "Release approval"},
	ApprovalApproved:      {"发布审批", "Release approval"},
	ApprovalRejected:      {"发布审批", "Release approval"},
	AutoscaleBlocked:      {"自动扩缩容", "Autoscaling"},
	AutoscaleAtMax:        {"自动扩缩容", "Autoscaling"},
	CertExpiring:          {"证书", "Certificate"},
	CertFailed:            {"证书", "Certificate"},
	GitTokenExpiring:      {"Git 令牌", "Git token"},
	NodeOffline:           {"节点", "Node"},
	BackupFailed:          {"备份", "Backup"},
	PitrLag:               {"时间点恢复", "Point-in-time recovery"},
	ContainerCrashLoop:    {"容器反复崩溃", "Crash loop"},
	ContainerOOM:          {"内存不足被终止", "Out of memory"},
	HealthFailing:         {"健康检查", "Health checks"},
	HTTPErrors:            {"5xx 错误率", "5xx rate"},
	ServiceCPUHigh:        {"CPU 使用率", "CPU use"},
	ServiceMemoryHigh:     {"内存使用率", "Memory use"},
	NodeDiskHigh:          {"磁盘使用率", "Disk use"},
	NodeUnreachable:       {"节点失联", "Node unreachable"},
	NodeFlapping:          {"节点连接不稳定", "Node flapping"},
	EdgeNoBackend:         {"入口无可用后端", "Ingress without backend"},
	WAFBan:                {"地址封禁", "Address bans"},
	UptimeDown:            {"可用性监控", "Uptime check"},
	OTelErrorRate:         {"OTel 错误率", "OTel error rate"},
	OTelP95Latency:        {"OTel P95 延迟", "OTel P95 latency"},
	OTelDropped:           {"OTel 遥测丢弃", "OTel dropped"},
	ErrorNew:              {"异常追踪", "Error tracking"},
	ErrorSpike:            {"异常激增", "Error spike"},
	StorageMemberOffline:  {"存储成员", "Storage member"},
	StorageNoQuorum:       {"存储多数派", "Storage quorum"},
	StorageNoLeader:       {"存储 leader", "Storage leader"},
	StorageRepairLost:     {"存储副本", "Storage copies"},
	StorageDiskLow:        {"存储成员磁盘", "Storage member disk"},
	StorageAmplification:  {"存储占用", "Storage use"},
	MeshControlDown:       {"组网控制面", "Mesh control plane"},
	MeshVersionConflict:   {"组网版本冲突", "Mesh version conflict"},
	MeshCertExpiring:      {"组网证书", "Mesh certificate"},
	MeshAPIKeyExpiring:    {"组网 API key", "Mesh API key"},
	MeshUpgradeFailed:     {"组网升级", "Mesh upgrade"},
}

// widgetFor builds the card for e. link is the https panel page for it, or "".
func widgetFor(lang string, e Event, link string) widgetData {
	w := widgetWords{zh: lang != "en"}
	where := e.Service
	if e.Project != "" && e.Service != "" {
		where = e.Project + " / " + e.Service
	}
	env := e.Environment
	if env == "" {
		env = "production"
	}
	subject := e.Kind
	if s, ok := widgetSubjects[e.Kind]; ok {
		subject = w.pick(s[0], s[1])
	}
	d := widgetData{V: 1, T: "bad", B: w.pick("失败", "Failed"), H: where, E: subject + " · " + env}
	row := func(zh, en, v string) { d.F = append(d.F, [2]string{w.pick(zh, en), v}) }
	times := func(n int) string { return w.pick(fmt.Sprintf("%d 次", n), strconv.Itoa(n)) }
	pct := func(v float64) string { return fmt.Sprintf("%.1f%%", v) }
	meter := func() {
		// A 0-100% bar leaves a 12% error rate against a 5% threshold as a sliver; below half,
		// the bar spans twice the larger of the two so a breach looks like one.
		top := 100.0
		if m := max(e.Value, e.Threshold); m > 0 && m < 50 {
			top = 2 * m
		}
		at := func(v float64) float64 { return math.Round(v/top*1000) / 10 }
		d.M = &widgetMeter{P: at(e.Value), Q: at(e.Threshold), A: pct(e.Value), B: w.pick("阈值 ", "Threshold ") + pct(e.Threshold)}
	}
	window := func() { row("统计窗口", "Window", duration(w.zh, e.Window)) }
	hostOnly := func(h string) { d.H, d.E = h, subject }
	// A resolved incident's failure count is usually 0; "0 failed checks" reads as noise.
	counted := func(v float64) bool { return v > 0 || e.State != StateResolved }

	switch e.Kind {
	case DeploymentRunning, DeploymentLive, DeploymentFailed, DeploymentCancelled, DeploymentInterrupted:
		switch e.Kind {
		case DeploymentRunning:
			d.T, d.B = "run", w.pick("部署中", "Deploying")
		case DeploymentLive:
			d.T, d.B = "ok", w.pick("已上线", "Live")
		case DeploymentCancelled:
			d.T, d.B = "info", w.pick("已取消", "Cancelled")
		case DeploymentInterrupted:
			d.B = w.pick("已中断", "Interrupted")
			e.Detail = w.pick("面板在部署过程中重启，这次部署没有完成。", "The panel restarted while this deployment was in progress; it did not finish.")
		}
		if e.DeploymentID != "" {
			row("部署 ID", "Deployment ID", e.DeploymentID)
		}
	case BackupFailed:
	case CertExpiring:
		hostOnly(e.Hostname)
		d.T, d.B = "warn", w.pick(fmt.Sprintf("%d 天后过期", e.Days), fmt.Sprintf("Expires in %d days", e.Days))
	case GitTokenExpiring:
		d.H, d.E = e.Connection, subject+" · "+e.Hostname
		d.T = "warn"
		d.B = w.pick(fmt.Sprintf("%d 天后过期", e.Days), fmt.Sprintf("Expires in %d days", e.Days))
		if e.Phase == PhaseExpired {
			d.T, d.B = "bad", w.pick("已过期", "Expired")
		}
	case CertFailed:
		hostOnly(e.Hostname)
		d.B = w.pick("签发失败", "Not issued")
	case NodeOffline:
		hostOnly(e.Node)
		d.B = w.pick("离线", "Offline")
	case NodeDiskHigh:
		hostOnly(e.Node)
		meter()
		window()
	case NodeUnreachable:
		hostOnly(e.Node)
		if counted(e.Value) {
			row("失联时长", "Away for", span(w.zh, e.Value))
		}
		row("规则阈值", "Threshold", span(w.zh, e.Window.Seconds()))
	case NodeFlapping:
		hostOnly(e.Node)
		row("异常断开", "Drops", times(e.Count)+w.pick("（阈值 ", " (threshold ")+times(int(e.Threshold))+w.pick("）", ")"))
		window()
	case EdgeNoBackend:
		if e.Hostname != "" {
			row("域名", "Host", e.Hostname)
		}
		if e.Node != "" {
			row("入口节点", "Ingress", e.Node)
		}
		if counted(e.Value) {
			row("无后端时长", "No backend for", span(w.zh, e.Value))
		}
		if e.Count > 0 {
			row("503 响应", "503 responses", strconv.Itoa(e.Count))
		}
	case WAFBan:
		if counted(e.Value) {
			row("封禁地址数", "Banned addresses", strconv.Itoa(int(e.Value))+w.pick("（阈值 ", " (threshold ")+strconv.Itoa(int(e.Threshold))+w.pick("）", ")"))
		}
	case ContainerCrashLoop:
		n := e.Count
		if n == 0 {
			n = int(e.Value)
		}
		if counted(float64(n)) {
			row("退出次数", "Exits", times(n)+w.pick("（阈值 ", " (threshold ")+times(int(e.Threshold))+w.pick("）", ")"))
		}
		window()
	case ContainerOOM:
		if counted(e.Value) {
			row("终止次数", "Kills", times(int(e.Value)))
		}
		window()
	case HealthFailing:
		if counted(e.Value) {
			row("持续失败", "Failing for", duration(w.zh, time.Duration(e.Value*float64(time.Second))))
		}
	case HTTPErrors, ServiceCPUHigh, ServiceMemoryHigh, OTelErrorRate:
		meter()
		window()
	case OTelP95Latency:
		if counted(e.Value) {
			row("P95 延迟", "P95 latency", fmt.Sprintf("%.0f ms", e.Value)+w.pick("（阈值 ", " (threshold ")+fmt.Sprintf("%.0f ms", e.Threshold)+w.pick("）", ")"))
		}
		window()
	case OTelDropped:
		if counted(e.Value) {
			row("丢弃计数", "Dropped", times(int(e.Value))+w.pick("（阈值 ", " (threshold ")+times(int(e.Threshold))+w.pick("）", ")"))
		}
		window()
	case ErrorNew:
		if s := formatErrorSummary(e.ErrorType, e.ErrorTitle); s != "" {
			row("异常", "Error", truncRunes(s, 100))
		}
		if e.ErrorCulprit != "" {
			row("位置", "Culprit", truncRunes(cleanNotifyLine(e.ErrorCulprit, 80), 80))
		}
		if sha := shortCommitSHA(e.ErrorCommitSHA); sha != "" {
			row("版本", "Commit", sha)
		}
		if counted(e.Value) {
			row("次数", "Occurrences", times(max(int(e.Value), 1)))
		}
	case ErrorSpike:
		if counted(e.Value) {
			row("异常次数", "Exceptions", times(int(e.Value))+w.pick("（阈值 ", " (threshold ")+times(int(e.Threshold))+w.pick("）", ")"))
		}
		if s := formatErrorSummary(e.ErrorType, e.ErrorTitle); s != "" {
			row("主要异常", "Top error", truncRunes(s, 90))
		}
		if sha := shortCommitSHA(e.ErrorCommitSHA); sha != "" {
			row("版本", "Commit", sha)
		}
		window()
	case StorageMemberOffline, StorageNoQuorum, StorageNoLeader, StorageRepairLost, StorageDiskLow, StorageAmplification:
		d.H, d.E = e.Project, subject
		if e.Node != "" {
			d.E = subject + " · " + e.Node
		}
		switch e.Kind {
		case StorageNoQuorum:
			if counted(e.Value) {
				row("存活成员", "Live members", fmt.Sprintf("%d / %d", int(e.Value), int(e.Threshold)))
			}
		case StorageRepairLost:
			if counted(e.Value) {
				row("无副本对象", "Lost objects", strconv.Itoa(int(e.Value)))
			}
		case StorageDiskLow:
			row("可用空间", "Free", pct(e.Value)+w.pick("（阈值 ", " (threshold ")+pct(e.Threshold)+w.pick("）", ")"))
		case StorageAmplification:
			row("占用 / 对象", "Stored / objects", fmt.Sprintf("%.1f×", e.Value))
		}
		window()
	case MeshControlDown, MeshVersionConflict, MeshCertExpiring, MeshAPIKeyExpiring, MeshUpgradeFailed:
		hostOnly(meshSubject(e))
		switch e.Kind {
		case MeshControlDown:
			if counted(e.Value) {
				row("中断时长", "Down for", span(w.zh, e.Value))
			}
			row("规则阈值", "Threshold", span(w.zh, e.Window.Seconds()))
		case MeshCertExpiring, MeshAPIKeyExpiring:
			if e.Value < 0 {
				row("剩余时间", "Time left", w.pick("已过期", "Expired"))
			} else {
				row("剩余时间", "Time left", daysLeft(w.zh, e.Value))
			}
			row("规则阈值", "Threshold", daysLeft(w.zh, e.Threshold))
		}
		if e.Node != "" {
			row("相关节点", "Nodes", truncRunes(e.Node, 100))
		}
	case UptimeDown:
		d.H, d.E = e.Monitor, subject+" · "+e.Hostname
		if d.H == "" {
			hostOnly(e.Hostname)
		} else if e.Hostname == "" {
			d.E = subject
		}
		if counted(e.Value) {
			row("连续失败", "Failed checks", times(int(e.Value)))
		}
	default:
		d.T, d.B = "info", e.Kind
	}
	switch e.State {
	case StateFiring:
		if e.Kind == ErrorNew && e.ErrorRegressed {
			d.T, d.B = "bad", w.pick("已回归", "Regressed")
		} else {
			d.T, d.B = "bad", w.pick("告警中", "Firing")
		}
	case StateReminder:
		d.T, d.B = "bad", w.pick("仍未恢复", "Still firing")
	case StateResolved:
		d.T, d.B = "ok", w.pick("已恢复", "Resolved")
	case StateClosed:
		// Ended without resolving: the numbers no longer mean anything, the reason does.
		d.T, d.B, d.F, d.M = "info", w.pick("已关闭", "Closed"), nil, nil
		e.Detail = w.pick("规则被停用，或它监控的对象已被移除。", "Its rule was turned off or what it watched was removed.")
		if e.Environment == "" && e.Node == "" && e.Monitor == "" {
			d.E = subject // a removed target's stored name already includes the environment
		}
	}
	if (e.State == StateFiring || e.State == StateReminder) && tone(e) == "warn" {
		d.T = "warn"
	}
	if d.H == "" {
		d.H = e.Kind
	}
	d.R = truncRunes(strings.TrimSpace(e.Detail), widgetTextKeep)
	if link != "" {
		d.U, d.C = link, w.pick("在 Berth 中查看", "Open in Berth")
	}
	if e.Test { // a sample from "Send test" must not pass for an incident
		d.E = w.pick("测试 · ", "Test · ") + d.E
	}
	return d
}

// encode marshals d into at most widgetDataMax bytes.
func (d widgetData) encode() string {
	b, _ := json.Marshal(d.fit(func(d widgetData) int {
		b, _ := json.Marshal(d)
		return len(b)
	}))
	return string(b)
}

// fit returns d trimmed until size(d) is at most widgetDataMax, shedding the least important
// parts first: the reason, then rows from the end, then the link; long names are cut last.
func (d widgetData) fit(size func(widgetData) int) widgetData {
	for size(d) > widgetDataMax {
		switch {
		case utf8.RuneCountInString(d.R) > 80:
			d.R = truncRunes(d.R, utf8.RuneCountInString(d.R)/2)
		case d.R != "":
			d.R = ""
		case len(d.F) > 0:
			d.F = d.F[:len(d.F)-1]
		case d.U != "":
			d.U, d.C = "", ""
		case d.M != nil:
			d.M = nil
		case utf8.RuneCountInString(d.H)+utf8.RuneCountInString(d.E)+utf8.RuneCountInString(d.B) > 60:
			d.H, d.E, d.B = truncRunes(d.H, 40), truncRunes(d.E, 20), truncRunes(d.B, 40)
		default:
			// Cannot happen with the fields above; an empty card still renders the caption.
			return widgetData{V: 1, T: "info"}
		}
	}
	return d
}

// widgetLink is the panel page for e under base, or "" when there is none or the panel has
// no public https URL (Telegram opens only https links, at most 256 characters).
func widgetLink(base string, e Event) string {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(base), "/"))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || e.OrgID == "" {
		return ""
	}
	switch strings.ToLower(u.Hostname()) {
	case "t.me", "telegram.me", "telegram.dog":
		return ""
	}
	p := url.PathEscape
	org := "/o/" + p(e.OrgID)
	var path string
	switch {
	case (e.Kind == ErrorNew || e.Kind == ErrorSpike) && e.ServiceID != "":
		path = org + "/services/" + p(e.ServiceID) + "/otel?tab=errors"
		if e.ErrorIssueID != "" {
			path += "&issue=" + url.QueryEscape(e.ErrorIssueID)
		}
	case e.State != "" && e.Kind == UptimeDown:
		path = org + "/uptime"
	case e.State != "":
		path = org + "/alerts"
	case e.Kind == NodeOffline:
		path = org + "/nodes"
	case e.Kind == GitTokenExpiring:
		path = org + "/settings/git"
	case e.ServiceID == "":
		return ""
	case refFor(e) == "deployment:"+e.DeploymentID && e.DeploymentID != "":
		path = org + "/services/" + p(e.ServiceID) + "/deployments/" + p(e.DeploymentID)
	case e.Kind == BackupFailed || e.Kind == PitrLag:
		path = org + "/services/" + p(e.ServiceID) + "/backups"
	case e.Kind == CertExpiring || e.Kind == CertFailed:
		path = org + "/services/" + p(e.ServiceID) + "/domains"
	default:
		path = org + "/services/" + p(e.ServiceID)
	}
	s := u.Scheme + "://" + u.Host + u.EscapedPath() + path
	if len(s) > widgetLinkMax {
		return ""
	}
	return s
}

func errorTrackingLink(base string, e Event) string {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(base), "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || e.OrgID == "" || e.ServiceID == "" {
		return ""
	}
	p := url.PathEscape
	path := "/o/" + p(e.OrgID) + "/services/" + p(e.ServiceID) + "/otel?tab=errors"
	if e.ErrorIssueID != "" {
		path += "&issue=" + url.QueryEscape(e.ErrorIssueID)
	}
	return u.Scheme + "://" + u.Host + u.EscapedPath() + path
}
