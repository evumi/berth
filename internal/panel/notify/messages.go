package notify

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Event kinds. Channels subscribe to a subset; an empty subscription means all.
const (
	DeploymentFailed   = "deployment.failed"
	DeploymentLive     = "deployment.live"
	ContainerCrashLoop = "container.crash_loop"
	CertExpiring       = "certificate.expiring"
	CertFailed         = "certificate.failed"
	NodeOffline        = "node.offline"
	BackupFailed       = "backup.failed"
	// PitrLag: a database's point-in-time recovery archive lags, is not reporting, or has a gap
	// (internal/panel/backups). Sent when it starts (State firing) and when it clears
	// (resolved); Detail says what.
	PitrLag = "database.pitr_lag"
	// GitTokenExpiring: the access token of a GitLab or Gitea connection expires soon or has
	// expired (internal/panel/gitconn). Event.Days says how soon; Phase is PhaseExpired once past.
	GitTokenExpiring = "git.token_expiring"
	// ReleaseControl: a production release met its project's release policy. Event.Phase says
	// how (ReleasePhases).
	ReleaseControl = "deployment.release_control"
	// Alert rules (internal/panel/alerts). ContainerCrashLoop above is one of them too. Each
	// is sent when the incident starts and when it resolves (Event.State).
	ContainerOOM      = "container.oom"
	HealthFailing     = "service.health_failing"
	HTTPErrors        = "service.http_errors"
	ServiceCPUHigh    = "service.cpu_high"
	ServiceMemoryHigh = "service.memory_high"
	NodeDiskHigh      = "node.disk_high"
	UptimeDown        = "uptime.down"
)

// Alert states of Event.State.
const (
	StateFiring   = "firing"
	StateResolved = "resolved"
	StateReminder = "reminder"
	// StateClosed: the incident ended without resolving (rule turned off, target removed).
	// Card-only (telegram.go): it settles Telegram widget cards and reaches nothing else.
	StateClosed = "closed"
)

// Kinds lists every event kind.
var Kinds = []string{DeploymentFailed, DeploymentLive, ReleaseControl, ContainerCrashLoop, CertExpiring, CertFailed, NodeOffline, BackupFailed, GitTokenExpiring,
	ContainerOOM, HealthFailing, HTTPErrors, ServiceCPUHigh, ServiceMemoryHigh, NodeDiskHigh, UptimeDown, PitrLag}

// ValidKind reports whether k is an event kind.
func ValidKind(k string) bool {
	return slices.Contains(Kinds, k)
}

// Event is one notification. Every field is a name, id or a sentence that never contains a
// variable value (Detail comes from deployment errors and backup errors, which are redacted
// before they are stored).
type Event struct {
	Kind         string
	OrgID        string
	Project      string
	Service      string
	ServiceID    string
	Environment  string
	DeploymentID string
	Node         string
	Hostname     string
	Days         int    // certificate.expiring, git.token_expiring
	Count        int    // container.crash_loop: exits in the window
	Detail       string // reason, already scrubbed
	// Alerts: the incident's state, the observed value against the rule's threshold over its
	// window, and for uptime.down the monitor's name (Hostname is its URL's host).
	State      string
	Value      float64
	Threshold  float64
	Window     time.Duration
	Monitor    string
	IncidentID string
	RuleID     string
	// Phase of a ReleaseControl event: awaiting (held for approval), approved, rejected,
	// expired (nobody decided in time), override (an owner released past the policy; Detail
	// is their reason) or frozen (a push was not deployed because of a freeze).
	Phase string
	// git.token_expiring: the connection's display name, provider ("gitlab", "gitea"), the token's
	// expiry (Hostname is the instance's host) and, when the panel URL is public, the page that
	// replaces the token. Never the token itself.
	Connection string
	Provider   string
	Expires    time.Time
	Link       string
	// Test marks a sample sent from the settings page (testsend.go).
	Test bool
}

// Render returns a title and a plain-language text in lang ("zh" or "en").
func Render(lang string, e Event) (title, text string) {
	zh := lang != "en"
	where := e.Service
	if e.Project != "" && e.Service != "" {
		where = e.Project + " / " + e.Service
	}
	env := e.Environment
	if env == "" {
		env = "production"
	}
	if e.State == StateClosed {
		return renderClosed(zh, e, where, env)
	}
	switch e.Kind {
	case DeploymentFailed:
		if zh {
			title = fmt.Sprintf("部署失败：%s（%s）", where, env)
			text = fmt.Sprintf("服务 %s 在 %s 环境的部署 %s 失败了，线上运行的旧版本没有受到影响。", where, env, e.DeploymentID)
		} else {
			title = fmt.Sprintf("Deployment failed: %s (%s)", where, env)
			text = fmt.Sprintf("Deployment %s of %s in %s failed. The version that was running is unchanged.", e.DeploymentID, where, env)
		}
	case DeploymentLive:
		if zh {
			title = fmt.Sprintf("部署成功：%s（%s）", where, env)
			text = fmt.Sprintf("服务 %s 在 %s 环境的部署 %s 已上线。", where, env, e.DeploymentID)
		} else {
			title = fmt.Sprintf("Deployment live: %s (%s)", where, env)
			text = fmt.Sprintf("Deployment %s of %s in %s is live.", e.DeploymentID, where, env)
		}
	case ReleaseControl:
		title, text = renderRelease(zh, e, where, env)
	case DeploymentRunning:
		if zh {
			title = fmt.Sprintf("部署中：%s（%s）", where, env)
			text = fmt.Sprintf("服务 %s 在 %s 环境的部署 %s 已开始。", where, env, e.DeploymentID)
		} else {
			title = fmt.Sprintf("Deploying: %s (%s)", where, env)
			text = fmt.Sprintf("Deployment %s of %s in %s started.", e.DeploymentID, where, env)
		}
	case DeploymentInterrupted:
		if zh {
			title = fmt.Sprintf("部署已中断：%s（%s）", where, env)
			text = fmt.Sprintf("服务 %s 在 %s 环境的部署 %s 因面板重启而中断，没有完成。", where, env, e.DeploymentID)
		} else {
			title = fmt.Sprintf("Deployment interrupted: %s (%s)", where, env)
			text = fmt.Sprintf("Deployment %s of %s in %s was interrupted by a panel restart and did not finish.", e.DeploymentID, where, env)
		}
	case DeploymentCancelled:
		if zh {
			title = fmt.Sprintf("部署已取消：%s（%s）", where, env)
			text = fmt.Sprintf("服务 %s 在 %s 环境的部署 %s 已取消，线上运行的版本没有变化。", where, env, e.DeploymentID)
		} else {
			title = fmt.Sprintf("Deployment cancelled: %s (%s)", where, env)
			text = fmt.Sprintf("Deployment %s of %s in %s was cancelled. The version that was running is unchanged.", e.DeploymentID, where, env)
		}
	case CertExpiring:
		if zh {
			title = "证书即将过期：" + e.Hostname
			text = fmt.Sprintf("域名 %s 的证书将在 %d 天后过期，自动续期尚未成功。", e.Hostname, e.Days)
		} else {
			title = "Certificate expiring: " + e.Hostname
			text = fmt.Sprintf("The certificate for %s expires in %d days and has not been renewed yet.", e.Hostname, e.Days)
		}
	case CertFailed:
		if zh {
			title = "证书签发失败：" + e.Hostname
			text = fmt.Sprintf("域名 %s 的证书签发失败，请检查 DNS 是否指向本平台。", e.Hostname)
		} else {
			title = "Certificate failed: " + e.Hostname
			text = fmt.Sprintf("The certificate for %s could not be issued. Check that its DNS points to this platform.", e.Hostname)
		}
	case GitTokenExpiring:
		title, text = renderGitToken(zh, e)
	case NodeOffline:
		if zh {
			title = "节点离线：" + e.Node
			text = fmt.Sprintf("节点 %s 已离线，运行在上面的服务可能无法访问。", e.Node)
		} else {
			title = "Node offline: " + e.Node
			text = fmt.Sprintf("Node %s went offline. Services running on it may be unavailable.", e.Node)
		}
	case BackupFailed:
		if zh {
			title = fmt.Sprintf("备份失败：%s（%s）", where, env)
			text = fmt.Sprintf("数据库 %s 在 %s 环境的备份失败了。", where, env)
		} else {
			title = fmt.Sprintf("Backup failed: %s (%s)", where, env)
			text = fmt.Sprintf("The backup of database %s in %s failed.", where, env)
		}
	default:
		if t, x, ok := renderAlert(zh, e, where, env); ok {
			title, text = t, x
		} else {
			title, text = e.Kind, e.Kind
		}
	}
	if d := strings.TrimSpace(e.Detail); d != "" {
		if zh {
			text += "\n原因：" + d
		} else {
			text += "\nReason: " + d
		}
	}
	return title, text
}

// PhaseExpired is the Phase of a GitTokenExpiring event once the token has expired.
const PhaseExpired = "expired"

func renderGitToken(zh bool, e Event) (title, text string) {
	name := e.Connection
	if name == "" {
		name = e.Hostname
	}
	prov := map[string]string{"gitlab": "GitLab", "gitea": "Gitea"}[e.Provider]
	if prov == "" {
		prov = "Git"
	}
	date := e.Expires.UTC().Format("2006-01-02")
	expired := e.Phase == PhaseExpired
	if zh {
		if expired {
			title = "Git 令牌已过期：" + name
			text = fmt.Sprintf("%s 连接“%s”（%s）的访问令牌已于 %s 过期，推送部署、预览和状态回写都会失败。请在“设置 → Git”换一个新令牌。", prov, name, e.Hostname, date)
		} else {
			title = "Git 令牌即将过期：" + name
			text = fmt.Sprintf("%s 连接“%s”（%s）的访问令牌将在 %d 天后（%s）过期。请在“设置 → Git”换一个新令牌。", prov, name, e.Hostname, e.Days, date)
		}
	} else {
		if expired {
			title = "Git token expired: " + name
			text = fmt.Sprintf("The access token of the %s connection %q (%s) expired on %s, so push deploys, previews and status updates will fail. Replace it in Settings → Git.", prov, name, e.Hostname, date)
		} else {
			title = "Git token expiring: " + name
			text = fmt.Sprintf("The access token of the %s connection %q (%s) expires in %d days (%s). Replace it in Settings → Git.", prov, name, e.Hostname, e.Days, date)
		}
	}
	if e.Link != "" {
		text += "\n" + e.Link
	}
	return title, text
}

// renderClosed words a closed incident (card-only). A notice for a removed target carries only
// the stored target name, which already includes the environment.
func renderClosed(zh bool, e Event, where, env string) (title, text string) {
	name := where
	switch {
	case e.Node != "":
		name = e.Node
	case e.Monitor != "":
		name = e.Monitor
	case e.Environment != "":
		name += " (" + env + ")"
	}
	label := e.Kind
	if s, ok := widgetSubjects[e.Kind]; ok {
		label = s[1]
		if zh {
			label = s[0]
		}
	}
	if zh {
		return "告警已关闭：" + label + " · " + name, "这条告警已关闭：规则被停用，或它监控的对象已被移除。"
	}
	return "Alert closed: " + label + " · " + name, "This alert was closed: its rule was turned off or what it watched was removed."
}

// renderAlert words the alert rule events. Firing and reminder messages say what was
// observed against the threshold; resolved ones say the condition cleared.
func renderAlert(zh bool, e Event, where, env string) (title, text string, ok bool) {
	win := duration(zh, e.Window)
	pct := func(v float64) string { return fmt.Sprintf("%.1f%%", v) }
	var subject, firing, resolved string // subject in the title, sentences for each state
	switch e.Kind {
	case ContainerCrashLoop:
		n := e.Count
		if n == 0 {
			n = int(e.Value)
		}
		if zh {
			subject = fmt.Sprintf("容器反复崩溃：%s（%s）", where, env)
			firing = fmt.Sprintf("服务 %s 在 %s 环境的实例 %s内退出了 %d 次（阈值 %d 次），请查看日志。", where, env, win, n, int(e.Threshold))
			resolved = fmt.Sprintf("服务 %s 在 %s 环境已有 %s没有反复崩溃。", where, env, win)
		} else {
			subject = fmt.Sprintf("Container crash loop: %s (%s)", where, env)
			firing = fmt.Sprintf("Instances of %s in %s exited %d times in %s (threshold %d). Check its logs.", where, env, n, win, int(e.Threshold))
			resolved = fmt.Sprintf("%s in %s has not crashed repeatedly for %s.", where, env, win)
		}
	case ContainerOOM:
		if zh {
			subject = fmt.Sprintf("内存不足被终止：%s（%s）", where, env)
			firing = fmt.Sprintf("服务 %s 在 %s 环境的实例达到容器内存上限，被系统终止（%s内 %d 次）。", where, env, win, int(e.Value))
			resolved = fmt.Sprintf("服务 %s 在 %s 环境 %s内没有再因内存不足被终止。", where, env, win)
		} else {
			subject = fmt.Sprintf("Out of memory: %s (%s)", where, env)
			firing = fmt.Sprintf("An instance of %s in %s hit its container memory limit and was killed (%d times in %s).", where, env, int(e.Value), win)
			resolved = fmt.Sprintf("%s in %s has not been killed for running out of memory in %s.", where, env, win)
		}
	case HealthFailing:
		if zh {
			subject = fmt.Sprintf("健康检查持续失败：%s（%s）", where, env)
			firing = fmt.Sprintf("服务 %s 在 %s 环境的实例健康检查已连续失败 %s。", where, env, duration(zh, time.Duration(e.Value*float64(time.Second))))
			resolved = fmt.Sprintf("服务 %s 在 %s 环境的健康检查已恢复正常。", where, env)
		} else {
			subject = fmt.Sprintf("Health checks failing: %s (%s)", where, env)
			firing = fmt.Sprintf("An instance of %s in %s has failed its health checks for %s.", where, env, duration(zh, time.Duration(e.Value*float64(time.Second))))
			resolved = fmt.Sprintf("Health checks of %s in %s pass again.", where, env)
		}
	case HTTPErrors:
		if zh {
			subject = fmt.Sprintf("5xx 错误率过高：%s（%s）", where, env)
			firing = fmt.Sprintf("服务 %s 在 %s 环境最近 %s的 5xx 响应占 %s（阈值 %s）。", where, env, win, pct(e.Value), pct(e.Threshold))
			resolved = fmt.Sprintf("服务 %s 在 %s 环境的 5xx 错误率已回落到 %s。", where, env, pct(e.Value))
		} else {
			subject = fmt.Sprintf("High 5xx rate: %s (%s)", where, env)
			firing = fmt.Sprintf("%s of the responses of %s in %s over the last %s were 5xx (threshold %s).", pct(e.Value), where, env, win, pct(e.Threshold))
			resolved = fmt.Sprintf("The 5xx rate of %s in %s is back to %s.", where, env, pct(e.Value))
		}
	case ServiceCPUHigh, ServiceMemoryHigh:
		res, resEn := "CPU", "CPU"
		if e.Kind == ServiceMemoryHigh {
			res, resEn = "内存", "Memory"
		}
		if zh {
			subject = fmt.Sprintf("%s使用率过高：%s（%s）", res, where, env)
			firing = fmt.Sprintf("服务 %s 在 %s 环境的实例 %s内%s使用率持续在上限的 %s 以上（当前 %s）。", where, env, win, res, pct(e.Threshold), pct(e.Value))
			resolved = fmt.Sprintf("服务 %s 在 %s 环境的%s使用率已回落。", where, env, res)
		} else {
			subject = fmt.Sprintf("%s high: %s (%s)", resEn, where, env)
			firing = fmt.Sprintf("An instance of %s in %s used more than %s of its %s limit for %s (now %s).", where, env, pct(e.Threshold), strings.ToLower(resEn), win, pct(e.Value))
			resolved = fmt.Sprintf("%s use of %s in %s is back below the threshold.", resEn, where, env)
		}
	case NodeDiskHigh:
		if zh {
			subject = "节点磁盘空间不足：" + e.Node
			firing = fmt.Sprintf("节点 %s 的数据磁盘已使用 %s（阈值 %s），请清理或扩容。", e.Node, pct(e.Value), pct(e.Threshold))
			resolved = fmt.Sprintf("节点 %s 的磁盘使用率已回落到 %s。", e.Node, pct(e.Value))
		} else {
			subject = "Node disk almost full: " + e.Node
			firing = fmt.Sprintf("The data disk of node %s is %s full (threshold %s). Free space or grow the disk.", e.Node, pct(e.Value), pct(e.Threshold))
			resolved = fmt.Sprintf("Disk use of node %s is back to %s.", e.Node, pct(e.Value))
		}
	case PitrLag:
		if zh {
			subject = fmt.Sprintf("时间点恢复归档异常：%s（%s）", where, env)
			firing = fmt.Sprintf("数据库 %s 在 %s 环境的 WAL 归档落后或出现缺口，可恢复的时间范围受影响。", where, env)
			resolved = fmt.Sprintf("数据库 %s 在 %s 环境的 WAL 归档已恢复正常。", where, env)
		} else {
			subject = fmt.Sprintf("Point-in-time recovery archive: %s (%s)", where, env)
			firing = fmt.Sprintf("The WAL archive of %s in %s lags or has a gap; the range you can restore is affected.", where, env)
			resolved = fmt.Sprintf("The WAL archive of %s in %s is healthy again.", where, env)
		}
	case UptimeDown:
		name := e.Monitor
		if name == "" {
			name = e.Hostname
		}
		if zh {
			subject = "可用性监控失败：" + name
			firing = fmt.Sprintf("监控 %s（%s）连续 %d 次检查失败。", name, e.Hostname, int(e.Value))
			resolved = fmt.Sprintf("监控 %s（%s）已恢复访问。", name, e.Hostname)
		} else {
			subject = "Uptime check failing: " + name
			firing = fmt.Sprintf("Monitor %s (%s) failed %d checks in a row.", name, e.Hostname, int(e.Value))
			resolved = fmt.Sprintf("Monitor %s (%s) is reachable again.", name, e.Hostname)
		}
	default:
		return "", "", false
	}
	switch e.State {
	case StateResolved:
		if zh {
			return "已恢复：" + subject, resolved, true
		}
		return "Resolved: " + subject, resolved, true
	case StateReminder:
		if zh {
			return "仍未恢复：" + subject, firing, true
		}
		return "Still firing: " + subject, firing, true
	}
	return subject, firing, true
}

// duration words a window in whole minutes, or hours when it is a whole number of them.
func duration(zh bool, d time.Duration) string {
	if d <= 0 {
		d = time.Minute
	}
	if d >= time.Hour && d%time.Hour == 0 {
		h := int(d / time.Hour)
		if zh {
			return fmt.Sprintf("%d 小时", h)
		}
		if h == 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", h)
	}
	m := max(int((d+30*time.Second)/time.Minute), 1)
	if zh {
		return fmt.Sprintf("%d 分钟", m)
	}
	if m == 1 {
		return "1 minute"
	}
	return fmt.Sprintf("%d minutes", m)
}

// Phases of a ReleaseControl event.
const (
	ReleaseAwaiting = "awaiting"
	ReleaseApproved = "approved"
	ReleaseRejected = "rejected"
	ReleaseExpired  = "expired"
	ReleaseOverride = "override"
	ReleaseFrozen   = "frozen"
)

func renderRelease(zh bool, e Event, where, env string) (title, text string) {
	type pair struct{ zhTitle, zhText, enTitle, enText string }
	dep := e.DeploymentID
	byPhase := map[string]pair{
		ReleaseAwaiting: {
			"等待审批：" + where, fmt.Sprintf("服务 %s 的生产发布 %s 正在等待审批，批准后才会开始部署。", where, dep),
			"Waiting for approval: " + where, fmt.Sprintf("Production release %s of %s waits for approval. It deploys once it is approved.", dep, where)},
		ReleaseApproved: {
			"发布已批准：" + where, fmt.Sprintf("服务 %s 的生产发布 %s 已获批准，开始部署。", where, dep),
			"Release approved: " + where, fmt.Sprintf("Production release %s of %s was approved and is deploying.", dep, where)},
		ReleaseRejected: {
			"发布被拒绝：" + where, fmt.Sprintf("服务 %s 的生产发布 %s 被拒绝，已取消。线上版本没有变化。", where, dep),
			"Release rejected: " + where, fmt.Sprintf("Production release %s of %s was rejected and cancelled. The live version is unchanged.", dep, where)},
		ReleaseExpired: {
			"审批超时：" + where, fmt.Sprintf("服务 %s 的生产发布 %s 在规定时间内没有人审批，已取消。", where, dep),
			"Approval timed out: " + where, fmt.Sprintf("Nobody decided on production release %s of %s in time. It was cancelled.", dep, where)},
		ReleaseOverride: {
			"越权发布：" + where, fmt.Sprintf("所有者跳过了发布管控，直接发布了服务 %s（部署 %s）。", where, dep),
			"Release policy overridden: " + where, fmt.Sprintf("An owner released %s past the release policy (deployment %s).", where, dep)},
		ReleaseFrozen: {
			"发布冻结中，未部署：" + where, fmt.Sprintf("服务 %s 收到了新的推送，但现在处于发布冻结期，没有部署。冻结结束后请手动部署。", where),
			"Frozen, not deployed: " + where, fmt.Sprintf("%s received a push during a release freeze. It was not deployed; deploy it once the freeze ends.", where)},
	}
	p, ok := byPhase[e.Phase]
	if !ok {
		p = byPhase[ReleaseAwaiting] // a sample or an event without a phase
	}
	_ = env // releases under a policy are production's
	if zh {
		return p.zhTitle, p.zhText
	}
	return p.enTitle, p.enText
}
