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
	// Dedicated release approval lifecycle events (Stage A/B ChatOps approvals).
	ApprovalRequested = "release.approval_requested"
	ApprovalApproved  = "release.approved"
	ApprovalRejected  = "release.rejected"
	// Alert rules (internal/panel/alerts). ContainerCrashLoop above is one of them too. Each
	// is sent when the incident starts and when it resolves (Event.State).
	ContainerOOM      = "container.oom"
	HealthFailing     = "service.health_failing"
	HTTPErrors        = "service.http_errors"
	ServiceCPUHigh    = "service.cpu_high"
	ServiceMemoryHigh = "service.memory_high"
	AutoscaleBlocked  = "service.autoscale_blocked"
	AutoscaleAtMax    = "service.autoscale_at_max"
	NodeDiskHigh      = "node.disk_high"
	// Connectivity alerts. NodeUnreachable is the control connection being down for the rule's
	// window (node.offline is the later grace-expired event that moves services);
	// NodeFlapping counts unclean disconnects; EdgeNoBackend is an ingress node answering 503
	// although the service's containers are healthy (Node lists the ingress nodes).
	NodeUnreachable = "node.unreachable"
	NodeFlapping    = "node.flapping"
	EdgeNoBackend   = "service.edge_no_backend"
	UptimeDown      = "uptime.down"
	// WAFBan: addresses are under an automatic ban for a service. It carries only their number.
	WAFBan         = "service.waf_ban"
	OTelErrorRate  = "service.otel_error_rate"
	OTelP95Latency = "service.otel_p95_latency"
	OTelDropped    = "service.otel_dropped"
	ErrorNew       = "service.error_new"
	ErrorSpike     = "service.error_spike"
	// Object storage cluster alerts (internal/panel/alerts, docs/proposals/multi-node-object-
	// storage.md §5). Project names the cluster's project; the member ones also set Node.
	StorageMemberOffline = "storage.member_offline"
	StorageNoQuorum      = "storage.no_quorum"
	StorageNoLeader      = "storage.no_leader"
	StorageRepairLost    = "storage.repair_unrecoverable"
	StorageDiskLow       = "storage.disk_low"
	StorageAmplification = "storage.amplification"
	// Mesh control plane alerts (internal/panel/alerts), about the Headscale the nodes join
	// through. Node lists the nodes concerned and Detail says what happened; the expiry ones set
	// Days (Phase is PhaseExpired once past) and MeshCertExpiring the certificate's Hostname.
	MeshControlDown     = "mesh.control_down"
	MeshVersionConflict = "mesh.version_conflict"
	MeshCertExpiring    = "mesh.cert_expiring"
	MeshAPIKeyExpiring  = "mesh.api_key_expiring"
	MeshUpgradeFailed   = "mesh.upgrade_failed"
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
var Kinds = []string{DeploymentFailed, DeploymentLive, ReleaseControl, ApprovalRequested, ApprovalApproved, ApprovalRejected,
	ContainerCrashLoop, CertExpiring, CertFailed, NodeOffline, BackupFailed, GitTokenExpiring,
	ContainerOOM, HealthFailing, HTTPErrors, ServiceCPUHigh, ServiceMemoryHigh, AutoscaleBlocked, AutoscaleAtMax, NodeDiskHigh, NodeUnreachable, NodeFlapping, EdgeNoBackend, WAFBan, UptimeDown, PitrLag,
	OTelErrorRate, OTelP95Latency, OTelDropped, ErrorNew, ErrorSpike,
	StorageMemberOffline, StorageNoQuorum, StorageNoLeader, StorageRepairLost, StorageDiskLow, StorageAmplification,
	MeshControlDown, MeshVersionConflict, MeshCertExpiring, MeshAPIKeyExpiring, MeshUpgradeFailed}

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
	ProjectID    string
	Project      string
	Service      string
	ServiceID    string
	Environment  string
	DeploymentID string
	Node         string
	Hostname     string
	Days         int    // certificate.expiring, git.token_expiring, mesh.cert_expiring, mesh.api_key_expiring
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
	// Reopens is how often the incident got worse after it was acknowledged. A firing notice
	// with it is about an alert the channel already shows as firing: Telegram pings besides
	// editing the card, PagerDuty gets an alert of its own (oncall.go).
	Reopens int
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
	// CustomTitle and CustomMessage allow bounded plain-text overrides from hooks (e.g. otel_alert).
	CustomTitle   string
	CustomMessage string
	// Error tracking (service.error_new, service.error_spike): redacted error issue metadata.
	ErrorIssueID   string
	ErrorType      string
	ErrorTitle     string
	ErrorCulprit   string
	ErrorCommitSHA string
	ErrorRegressed bool
	ErrorTraceID   string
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
	case ReleaseControl, ApprovalRequested, ApprovalApproved, ApprovalRejected:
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
	if e.CustomTitle != "" {
		title = e.CustomTitle
	}
	if e.CustomMessage != "" {
		text = e.CustomMessage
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
	if name == "" {
		name = e.Project // a storage cluster's alert is about its project
	}
	switch {
	case meshKind(e.Kind):
		name = meshSubject(e)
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
	} else {
		switch e.Kind {
		case OTelErrorRate:
			label = "OTel error rate"
			if zh {
				label = "OTel 错误率"
			}
		case OTelP95Latency:
			label = "OTel P95 latency"
			if zh {
				label = "OTel P95 延迟"
			}
		case OTelDropped:
			label = "OTel telemetry dropped"
			if zh {
				label = "OTel 遥测丢弃"
			}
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
	case AutoscaleBlocked:
		if zh {
			subject = fmt.Sprintf("自动扩缩容受阻：%s（%s）", where, env)
			firing = fmt.Sprintf("服务 %s 在 %s 环境的自动扩缩容受阻，未能扩展到目标副本数（%d）。", where, env, int(e.Value))
			resolved = fmt.Sprintf("服务 %s 在 %s 环境的自动扩缩容已恢复正常。", where, env)
		} else {
			subject = fmt.Sprintf("Autoscaling blocked: %s (%s)", where, env)
			firing = fmt.Sprintf("Autoscaling for %s in %s is blocked (desired %d replicas).", where, env, int(e.Value))
			resolved = fmt.Sprintf("Autoscaling for %s in %s is no longer blocked.", where, env)
		}
	case AutoscaleAtMax:
		if zh {
			subject = fmt.Sprintf("自动扩缩容已达上限：%s（%s）", where, env)
			firing = fmt.Sprintf("服务 %s 在 %s 环境持续 %s 达到最大副本上限，当前负载仍需求 %d 个副本。", where, env, win, int(e.Value))
			resolved = fmt.Sprintf("服务 %s 在 %s 环境的副本需求已回落至上限以内。", where, env)
		} else {
			subject = fmt.Sprintf("Autoscaling at max replicas: %s (%s)", where, env)
			firing = fmt.Sprintf("%s in %s has stayed at its maximum replica limit for %s (demand %d replicas).", where, env, win, int(e.Value))
			resolved = fmt.Sprintf("Demand for %s in %s is back within its autoscaling limit.", where, env)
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
	case NodeUnreachable:
		away := span(zh, e.Value)
		if zh {
			subject = "节点失联：" + e.Node
			firing = fmt.Sprintf("节点 %s 与面板的控制连接已中断 %s（规则阈值 %s）。", e.Node, away, span(zh, e.Window.Seconds()))
			resolved = fmt.Sprintf("节点 %s 已重新连上面板，中断了 %s。", e.Node, away)
		} else {
			subject = "Node unreachable: " + e.Node
			firing = fmt.Sprintf("The control connection of node %s to the panel has been down for %s (rule threshold %s).", e.Node, away, span(zh, e.Window.Seconds()))
			resolved = fmt.Sprintf("Node %s is connected to the panel again after %s.", e.Node, away)
		}
	case NodeFlapping:
		if zh {
			subject = "节点连接不稳定：" + e.Node
			firing = fmt.Sprintf("节点 %s 在最近 %s内与面板的连接异常断开了 %d 次（阈值 %d 次），链路可能不稳定。", e.Node, win, e.Count, int(e.Threshold))
			resolved = fmt.Sprintf("节点 %s 最近 %s内的异常断开已降到 %d 次，连接趋于稳定。", e.Node, win, e.Count)
		} else {
			subject = "Node connection unstable: " + e.Node
			firing = fmt.Sprintf("Node %s dropped its panel connection %d times in the last %s (threshold %d). The link may be unstable.", e.Node, e.Count, win, int(e.Threshold))
			resolved = fmt.Sprintf("Node %s is down to %d connection drops in the last %s and has settled.", e.Node, e.Count, win)
		}
	case EdgeNoBackend:
		if zh {
			subject = fmt.Sprintf("入口节点连不上后端：%s（%s）", where, env)
			firing = fmt.Sprintf("入口节点 %s 已有 %s 无法连到服务 %s 的任何后端，域名 %s 正在返回 503（已返回 %d 次）。服务的容器在自己的节点上运行正常，通常是两个节点之间的网格链路出了问题。", e.Node, span(zh, e.Value), where, e.Hostname, e.Count)
			resolved = fmt.Sprintf("入口节点 %s 已能重新连到服务 %s 的后端，域名 %s 恢复访问（中断 %s）。", e.Node, where, e.Hostname, span(zh, e.Value))
		} else {
			subject = fmt.Sprintf("Ingress cannot reach backend: %s (%s)", where, env)
			firing = fmt.Sprintf("Ingress node %s has had no reachable backend for %s for %s and is answering 503 for %s (%d responses so far). The service's containers are healthy on their own node; check the mesh link between the two nodes.", e.Node, where, span(zh, e.Value), e.Hostname, e.Count)
			resolved = fmt.Sprintf("Ingress node %s reaches a backend of %s again; %s is served normally (down for %s).", e.Node, where, e.Hostname, span(zh, e.Value))
		}
	case WAFBan:
		n := int(e.Value)
		if zh {
			subject = fmt.Sprintf("攻击地址已被临时封禁：%s（%s）", where, env)
			firing = fmt.Sprintf("服务 %s 在 %s 环境目前有 %d 个地址被临时封禁（阈值 %d 个）。封禁到期后自动解除。", where, env, n, int(e.Threshold))
			resolved = fmt.Sprintf("服务 %s 在 %s 环境已没有被封禁的地址。", where, env)
			if n > 0 {
				resolved = fmt.Sprintf("服务 %s 在 %s 环境被封禁的地址已降到 %d 个，低于阈值。", where, env, n)
			}
		} else {
			subject = fmt.Sprintf("Addresses temporarily banned: %s (%s)", where, env)
			firing = fmt.Sprintf("Addresses temporarily banned from %s in %s: %d (threshold %d). Bans expire by themselves.", where, env, n, int(e.Threshold))
			resolved = fmt.Sprintf("No address is banned from %s in %s any more.", where, env)
			if n > 0 {
				resolved = fmt.Sprintf("Banned addresses for %s in %s are down to %d, below the threshold.", where, env, n)
			}
		}
	case StorageMemberOffline, StorageNoQuorum, StorageNoLeader, StorageRepairLost, StorageDiskLow, StorageAmplification:
		subject, firing, resolved = storageAlertText(zh, e, win)
	case MeshControlDown, MeshVersionConflict, MeshCertExpiring, MeshAPIKeyExpiring, MeshUpgradeFailed:
		subject, firing, resolved = meshAlertText(zh, e)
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
	case OTelErrorRate:
		if zh {
			subject = fmt.Sprintf("OTel 错误率过高：%s（%s）", where, env)
			firing = fmt.Sprintf("服务 %s 在 %s 环境最近 %s的 OTel 错误率达到 %s（阈值 %s）。", where, env, win, pct(e.Value), pct(e.Threshold))
			resolved = fmt.Sprintf("服务 %s 在 %s 环境的 OTel 错误率已回落到 %s。", where, env, pct(e.Value))
		} else {
			subject = fmt.Sprintf("High OTel error rate: %s (%s)", where, env)
			firing = fmt.Sprintf("OTel error rate of %s in %s over the last %s reached %s (threshold %s).", where, env, win, pct(e.Value), pct(e.Threshold))
			resolved = fmt.Sprintf("The OTel error rate of %s in %s is back to %s.", where, env, pct(e.Value))
		}
	case OTelP95Latency:
		if zh {
			subject = fmt.Sprintf("OTel P95 延迟过高：%s（%s）", where, env)
			firing = fmt.Sprintf("服务 %s 在 %s 环境最近 %s的 OTel P95 延迟达到 %.0f ms（阈值 %.0f ms）。", where, env, win, e.Value, e.Threshold)
			resolved = fmt.Sprintf("服务 %s 在 %s 环境的 OTel P95 延迟已回落到 %.0f ms。", where, env, e.Value)
		} else {
			subject = fmt.Sprintf("High OTel P95 latency: %s (%s)", where, env)
			firing = fmt.Sprintf("OTel P95 latency of %s in %s over the last %s reached %.0f ms (threshold %.0f ms).", where, env, win, e.Value, e.Threshold)
			resolved = fmt.Sprintf("The OTel P95 latency of %s in %s is back to %.0f ms.", where, env, e.Value)
		}
	case OTelDropped:
		if zh {
			subject = fmt.Sprintf("OTel 遥测丢弃或限流：%s（%s）", where, env)
			firing = fmt.Sprintf("服务 %s 在 %s 环境最近 %s出现 OTel 遥测丢弃或限流（累计 %d，阈值 %d）。", where, env, win, int(e.Value), int(e.Threshold))
			resolved = fmt.Sprintf("服务 %s 在 %s 环境的 OTel 遥测上送已恢复正常。", where, env)
		} else {
			subject = fmt.Sprintf("OTel telemetry dropped: %s (%s)", where, env)
			firing = fmt.Sprintf("OTel telemetry for %s in %s experienced drops or rate limiting over the last %s (count %d, threshold %d).", where, env, win, int(e.Value), int(e.Threshold))
			resolved = fmt.Sprintf("OTel telemetry ingestion for %s in %s has recovered.", where, env)
		}
	case ErrorNew:
		errSummary := formatErrorSummary(e.ErrorType, e.ErrorTitle)
		culprit := cleanNotifyLine(e.ErrorCulprit, 120)
		sha := shortCommitSHA(e.ErrorCommitSHA)
		count := max(int(e.Value), 1)
		if zh {
			if e.ErrorRegressed {
				subject = fmt.Sprintf("异常回归：%s（%s）", where, env)
				firing = fmt.Sprintf("服务 %s 在 %s 环境出现已解决异常回归：%s（累计 %d 次）。", where, env, errSummary, count)
			} else {
				subject = fmt.Sprintf("发现新异常：%s（%s）", where, env)
				firing = fmt.Sprintf("服务 %s 在 %s 环境首次发现新异常：%s（累计 %d 次）。", where, env, errSummary, count)
			}
			if culprit != "" {
				firing += "\n位置：" + culprit
			}
			if sha != "" {
				firing += "\n版本：" + sha
			}
			resolved = fmt.Sprintf("服务 %s 在 %s 环境的异常 %s 已恢复。", where, env, errSummary)
		} else {
			if e.ErrorRegressed {
				subject = fmt.Sprintf("Error regressed: %s (%s)", where, env)
				firing = fmt.Sprintf("A resolved error regressed in %s (%s): %s (%d occurrences).", where, env, errSummary, count)
			} else {
				subject = fmt.Sprintf("New error: %s (%s)", where, env)
				firing = fmt.Sprintf("New error in %s (%s): %s (%d occurrences).", where, env, errSummary, count)
			}
			if culprit != "" {
				firing += "\nLocation: " + culprit
			}
			if sha != "" {
				firing += "\nCommit: " + sha
			}
			resolved = fmt.Sprintf("Error %s in %s (%s) is resolved.", errSummary, where, env)
		}
		if e.Link != "" {
			firing += "\n" + e.Link
		}
	case ErrorSpike:
		errSummary := formatErrorSummary(e.ErrorType, e.ErrorTitle)
		culprit := cleanNotifyLine(e.ErrorCulprit, 120)
		sha := shortCommitSHA(e.ErrorCommitSHA)
		if zh {
			subject = fmt.Sprintf("异常数量激增：%s（%s）", where, env)
			firing = fmt.Sprintf("服务 %s 在 %s 环境最近 %s 发生 %d 次异常（阈值 %d 次）。", where, env, win, int(e.Value), int(e.Threshold))
			if errSummary != "" {
				firing += "\n主要异常：" + errSummary
			}
			if culprit != "" {
				firing += "\n位置：" + culprit
			}
			if sha != "" {
				firing += "\n版本：" + sha
			}
			resolved = fmt.Sprintf("服务 %s 在 %s 环境最近 %s 的异常数量已回落到 %d 次。", where, env, win, int(e.Value))
		} else {
			subject = fmt.Sprintf("Error spike: %s (%s)", where, env)
			firing = fmt.Sprintf("%s in %s recorded %d exceptions over the last %s (threshold %d).", where, env, int(e.Value), win, int(e.Threshold))
			if errSummary != "" {
				firing += "\nTop error: " + errSummary
			}
			if culprit != "" {
				firing += "\nLocation: " + culprit
			}
			if sha != "" {
				firing += "\nCommit: " + sha
			}
			resolved = fmt.Sprintf("Exceptions in %s (%s) dropped back to %d over the last %s.", where, env, int(e.Value), win)
		}
		if e.Link != "" {
			firing += "\n" + e.Link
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
// span words a length of seconds, in seconds up to 90 and in duration's minutes or hours after.
func span(zh bool, secs float64) string {
	s := int(secs + 0.5)
	if s < 1 {
		s = 1
	}
	if s <= 90 {
		if zh {
			return fmt.Sprintf("%d 秒", s)
		}
		if s == 1 {
			return "1 second"
		}
		return fmt.Sprintf("%d seconds", s)
	}
	return duration(zh, time.Duration(s)*time.Second)
}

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
	phase := e.Phase
	if phase == "" {
		switch e.Kind {
		case ApprovalRequested:
			phase = ReleaseAwaiting
		case ApprovalApproved:
			phase = ReleaseApproved
		case ApprovalRejected:
			phase = ReleaseRejected
		}
	}
	p, ok := byPhase[phase]
	if !ok {
		p = byPhase[ReleaseAwaiting] // a sample or an event without a phase
	}
	_ = env // releases under a policy are production's
	if zh {
		title, text = p.zhTitle, p.zhText
	} else {
		title, text = p.enTitle, p.enText
	}
	if e.Link != "" {
		text += "\n" + e.Link
	}
	return title, text
}

// storageAlertText words the object storage cluster alerts: the title's subject and the
// sentences for firing and resolved. e.Project names the cluster, e.Node the member.
func storageAlertText(zh bool, e Event, win string) (subject, firing, resolved string) {
	proj, node := e.Project, e.Node
	pct := func(v float64) string { return fmt.Sprintf("%.1f%%", v) }
	ratio := func(v float64) string { return fmt.Sprintf("%.1f×", v) }
	switch e.Kind {
	case StorageMemberOffline:
		if zh {
			return fmt.Sprintf("存储成员离线：%s（%s）", proj, node),
				fmt.Sprintf("项目 %s 的对象存储集群里，节点 %s 上的成员已经 %s没有响应。其余成员继续服务，它回来后会自动追上。", proj, node, win),
				fmt.Sprintf("项目 %s 在节点 %s 上的存储成员已恢复。", proj, node)
		}
		return fmt.Sprintf("Storage member offline: %s (%s)", proj, node),
			fmt.Sprintf("The storage member of %s on node %s has not answered for %s. The other members keep serving; it catches up when it returns.", proj, node, win),
			fmt.Sprintf("The storage member of %s on node %s answers again.", proj, node)
	case StorageNoQuorum:
		if zh {
			return "存储集群失去多数派：" + proj,
				fmt.Sprintf("项目 %s 的对象存储集群只有 %d 个存活成员，不足多数派（%d），写入已被拒绝，只能读取本成员持有的对象。请尽快恢复成员。", proj, int(e.Value), int(e.Threshold)),
				fmt.Sprintf("项目 %s 的对象存储集群已重新达到多数派，写入恢复。", proj)
		}
		return "Storage cluster lost its majority: " + proj,
			fmt.Sprintf("The storage cluster of %s has %d live members, fewer than the majority of %d. Writes are refused and only objects a live member holds can be read. Bring members back.", proj, int(e.Value), int(e.Threshold)),
			fmt.Sprintf("The storage cluster of %s has a majority again and accepts writes.", proj)
	case StorageNoLeader:
		if zh {
			return "存储集群没有 leader：" + proj,
				fmt.Sprintf("项目 %s 的对象存储集群已 %s没有 leader，尽管多数成员存活。成员变更和写入元数据可能受影响。", proj, win),
				fmt.Sprintf("项目 %s 的对象存储集群已选出 leader。", proj)
		}
		return "Storage cluster has no leader: " + proj,
			fmt.Sprintf("The storage cluster of %s has had no leader for %s although most members are alive. Membership changes and metadata writes may be affected.", proj, win),
			fmt.Sprintf("The storage cluster of %s has a leader again.", proj)
	case StorageRepairLost:
		if zh {
			return "存储副本无法恢复：" + proj,
				fmt.Sprintf("项目 %s 的对象存储修复扫描发现 %d 个对象已没有任何可用副本。请从备份恢复这些对象。", proj, int(e.Value)),
				fmt.Sprintf("项目 %s 的对象存储修复扫描不再发现无法恢复的对象。", proj)
		}
		return "Storage objects cannot be recovered: " + proj,
			fmt.Sprintf("The repair scan of the storage cluster of %s found %d objects with no copy left. Restore them from a backup.", proj, int(e.Value)),
			fmt.Sprintf("The repair scan of the storage cluster of %s finds no unrecoverable objects.", proj)
	case StorageDiskLow:
		if zh {
			return fmt.Sprintf("存储成员磁盘空间不足：%s（%s）", proj, node),
				fmt.Sprintf("项目 %s 在节点 %s 上的存储成员只剩 %s 可用空间（阈值 %s）。可用空间低于 100 MiB 时它会拒绝写入，请清理或扩容。", proj, node, pct(e.Value), pct(e.Threshold)),
				fmt.Sprintf("项目 %s 在节点 %s 上的存储成员可用空间已回升到 %s。", proj, node, pct(e.Value))
		}
		return fmt.Sprintf("Storage member disk low: %s (%s)", proj, node),
			fmt.Sprintf("The storage member of %s on node %s has %s of its disk free (threshold %s). Below 100 MiB it refuses writes; free space or grow the disk.", proj, node, pct(e.Value), pct(e.Threshold)),
			fmt.Sprintf("The storage member of %s on node %s has %s of its disk free again.", proj, node, pct(e.Value))
	default: // StorageAmplification
		if zh {
			return "存储占用异常放大：" + proj,
				fmt.Sprintf("项目 %s 的对象存储实际占用是对象大小的 %s，而 %d 份副本预期约 %d×（超出 %s）。常见原因是未过期的旧版本、删除标记和未完成的分片上传。", proj, ratio(e.Value), e.Count, e.Count, pct(e.Threshold)),
				fmt.Sprintf("项目 %s 的对象存储占用比已回落到 %s。", proj, ratio(e.Value))
		}
		return "Storage use amplified: " + proj,
			fmt.Sprintf("The storage of %s occupies %s the size of its objects; %d copies should be about %d× (more than %s above that). Old versions, delete markers and unfinished multipart uploads are the usual cause.", proj, ratio(e.Value), e.Count, e.Count, pct(e.Threshold)),
			fmt.Sprintf("The storage of %s is back to %s the size of its objects.", proj, ratio(e.Value))
	}
}

func meshKind(kind string) bool {
	switch kind {
	case MeshControlDown, MeshVersionConflict, MeshCertExpiring, MeshAPIKeyExpiring, MeshUpgradeFailed:
		return true
	}
	return false
}

// meshSubject is what a mesh alert is about: the certificate's host, or Headscale itself.
func meshSubject(e Event) string {
	if e.Hostname != "" {
		return e.Hostname
	}
	return "Headscale"
}

// daysLeft words whole days, rounded down like the other expiry notices.
func daysLeft(zh bool, v float64) string {
	n := int(v)
	switch {
	case n < 1 && zh:
		return "不到 1 天"
	case n < 1:
		return "less than a day"
	case zh:
		return fmt.Sprintf("%d 天", n)
	case n == 1:
		return "1 day"
	}
	return fmt.Sprintf("%d days", n)
}

// meshAlertText words the mesh control plane alerts: the title's subject and the sentences for
// firing and resolved.
func meshAlertText(zh bool, e Event) (subject, firing, resolved string) {
	down, limit := span(zh, e.Value), span(zh, e.Window.Seconds())
	switch e.Kind {
	case MeshControlDown:
		if zh {
			subject = "组网控制面不可用：Headscale"
			firing = fmt.Sprintf("Headscale 已不可用 %s（规则阈值 %s）。节点之间已建立的连接通常还能用，但节点无法加入组网或重新连接。", down, limit)
			resolved = fmt.Sprintf("Headscale 已恢复，中断了 %s。", down)
		} else {
			subject = "Mesh control plane down: Headscale"
			firing = fmt.Sprintf("Headscale has been unavailable for %s (rule threshold %s). Links that are already up usually keep working, but nodes cannot join the mesh or reconnect.", down, limit)
			resolved = fmt.Sprintf("Headscale is available again after %s.", down)
		}
	case MeshVersionConflict:
		if zh {
			subject = "组网版本冲突：Headscale"
			firing = "当前的 Headscale 版本无法让新旧两种版本的 Tailscale 节点互通，这些节点之间的连接会中断。请升级 Headscale。"
			resolved = "Headscale 与各节点的 Tailscale 版本不再冲突。"
		} else {
			subject = "Mesh version conflict: Headscale"
			firing = "This Headscale version cannot connect nodes on newer and older Tailscale versions with each other, so the links between them fail. Upgrade Headscale."
			resolved = "The Headscale version no longer conflicts with the nodes' Tailscale versions."
		}
	case MeshCertExpiring, MeshAPIKeyExpiring:
		subject, firing, resolved = meshExpiryText(zh, e)
	default: // MeshUpgradeFailed
		if zh {
			subject = "组网升级失败：Headscale"
			firing = "Headscale 的升级没有完成，请到“节点”页面查看当前状态。"
			resolved = "Headscale 升级失败的问题已解决。"
		} else {
			subject = "Mesh upgrade failed: Headscale"
			firing = "The Headscale upgrade did not complete. Check its current state on the Nodes page."
			resolved = "The failed Headscale upgrade has been dealt with."
		}
	}
	if e.Node != "" {
		if zh {
			firing += "\n相关节点：" + e.Node
		} else {
			firing += "\nNodes: " + e.Node
		}
	}
	return subject, firing, resolved
}

func meshExpiryText(zh bool, e Event) (subject, firing, resolved string) {
	expired := e.Value < 0
	left, limit := daysLeft(zh, e.Value), daysLeft(zh, e.Threshold)
	// Without a new date (the expiry is no longer known) there are no days to name.
	renewed := e.Value >= e.Threshold
	name := meshSubject(e)
	remain := "剩余 " + left
	if left == daysLeft(true, 0) { // no space between Chinese words
		remain = "剩余" + left
	}
	if e.Kind == MeshCertExpiring {
		if zh {
			subject = "组网证书即将过期：" + name
			firing = fmt.Sprintf("组网控制面 %s 正在使用的证书%s（阈值 %s）。过期后节点将无法连接 Headscale。", name, remain, limit)
			if expired {
				subject = "组网证书已过期：" + name
				firing = fmt.Sprintf("组网控制面 %s 正在使用的证书已过期，节点无法连接 Headscale。", name)
			}
			resolved = fmt.Sprintf("组网控制面 %s 的证书不再临近过期。", name)
			if renewed {
				resolved = fmt.Sprintf("组网控制面 %s 正在使用的证书%s。", name, remain)
			}
			return subject, firing, resolved
		}
		subject = "Mesh certificate expiring: " + name
		firing = fmt.Sprintf("The certificate the mesh control plane %s is serving has %s left (threshold %s). Once it expires, nodes cannot connect to Headscale.", name, left, limit)
		if expired {
			subject = "Mesh certificate expired: " + name
			firing = fmt.Sprintf("The certificate the mesh control plane %s is serving has expired. Nodes cannot connect to Headscale.", name)
		}
		resolved = fmt.Sprintf("The certificate of the mesh control plane %s is no longer about to expire.", name)
		if renewed {
			resolved = fmt.Sprintf("The certificate the mesh control plane %s is serving has %s left.", name, left)
		}
		return subject, firing, resolved
	}
	if zh {
		subject = "组网 API key 即将过期：" + name
		firing = fmt.Sprintf("面板访问 Headscale 的 API key %s（阈值 %s）。过期后面板将无法添加节点或管理组网。", remain, limit)
		if expired {
			subject = "组网 API key 已过期：" + name
			firing = "面板访问 Headscale 的 API key 已过期，面板无法添加节点或管理组网。"
		}
		resolved = "面板访问 Headscale 的 API key 不再临近过期。"
		if renewed {
			resolved = fmt.Sprintf("面板访问 Headscale 的 API key %s。", remain)
		}
		return subject, firing, resolved
	}
	subject = "Mesh API key expiring: " + name
	firing = fmt.Sprintf("The API key the panel uses for Headscale has %s left (threshold %s). Once it expires, the panel cannot add nodes or manage the mesh.", left, limit)
	if expired {
		subject = "Mesh API key expired: " + name
		firing = "The API key the panel uses for Headscale has expired. The panel cannot add nodes or manage the mesh."
	}
	resolved = "The API key the panel uses for Headscale is no longer about to expire."
	if renewed {
		resolved = fmt.Sprintf("The API key the panel uses for Headscale has %s left.", left)
	}
	return subject, firing, resolved
}

func formatErrorSummary(errType, errTitle string) string {
	t := cleanNotifyLine(errType, 64)
	m := cleanNotifyLine(errTitle, 140)
	switch {
	case t != "" && m != "" && m != t:
		return t + ": " + m
	case t != "":
		return t
	case m != "":
		return m
	default:
		return ""
	}
}

func cleanNotifyLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")), " ")
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes-1]) + "…"
}

func shortCommitSHA(sha string) string {
	s := strings.TrimSpace(sha)
	if len(s) > 7 {
		return s[:7]
	}
	return s
}
