package notify

import (
	"fmt"
	"strings"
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
)

// Kinds lists every event kind.
var Kinds = []string{DeploymentFailed, DeploymentLive, ContainerCrashLoop, CertExpiring, CertFailed, NodeOffline, BackupFailed}

// ValidKind reports whether k is an event kind.
func ValidKind(k string) bool {
	for _, x := range Kinds {
		if x == k {
			return true
		}
	}
	return false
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
	Days         int    // certificate.expiring
	Count        int    // container.crash_loop: exits in the window
	Detail       string // reason, already scrubbed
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
	case ContainerCrashLoop:
		if zh {
			title = fmt.Sprintf("容器反复崩溃：%s（%s）", where, env)
			text = fmt.Sprintf("服务 %s 在 %s 环境的一个实例 5 分钟内退出了 %d 次，请查看日志。", where, env, e.Count)
		} else {
			title = fmt.Sprintf("Container crash loop: %s (%s)", where, env)
			text = fmt.Sprintf("An instance of %s in %s exited %d times in 5 minutes. Check its logs.", where, env, e.Count)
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
		title, text = e.Kind, e.Kind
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
