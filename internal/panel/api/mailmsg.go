package api

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/mailtmpl"
	"github.com/evumi/berth/internal/panel/sso"
)

// Account emails share one frame (internal/panel/mailtmpl). Each builder below supplies the
// Chinese part and the English part; accountMail adds the host and the footer.

const mailTimeFormat = "2006-01-02 15:04 UTC"

// panelOrigin is the configured public origin, or "" when there is none. Like accountLink it
// never trusts the request's Host.
func (s *server) panelOrigin() string {
	origin := strings.TrimSuffix(s.d.PanelOrigin, "/")
	if s.d.PanelURL != nil {
		origin = strings.TrimSuffix(s.d.PanelURL.URL(), "/")
	}
	return origin
}

// panelHost is the host of the public origin, or "".
func (s *server) panelHost() string {
	u, err := url.Parse(s.panelOrigin())
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return u.Host
}

// accountMail completes m with the panel host and the two-language footer.
func (s *server) accountMail(m mailtmpl.Message) mailtmpl.Message {
	m.Host = s.panelHost()
	m.Footer = mailtmpl.AccountFooter(m.Host)
	return m
}

// oneLine keeps a user-supplied name usable in a subject or title: control characters become
// spaces and runs of spaces collapse.
func oneLine(v string) string {
	v = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, v)
	return strings.Join(strings.Fields(v), " ")
}

func loginCodeMail(code, when, from string) mailtmpl.Message {
	zh := []mailtmpl.Block{mailtmpl.Paragraph("在登录页输入这个验证码完成登录："), mailtmpl.Code(code)}
	rows := []mailtmpl.Row{{Key: "时间", Value: when}}
	if from != "" {
		rows = append(rows, mailtmpl.Row{Key: "来自", Value: from, Mono: true})
	}
	zh = append(zh, mailtmpl.Meta(rows...), mailtmpl.Note("10 分钟内有效，只能用一次。如果不是你本人在登录，忽略这封邮件即可。"))
	return mailtmpl.Message{Title: "你的登录验证码", Blocks: zh, English: &mailtmpl.Part{Title: "Your sign-in code", Blocks: []mailtmpl.Block{
		mailtmpl.Paragraph("Enter this code on the sign-in page:"), mailtmpl.Code(code),
		mailtmpl.Note("It expires in 10 minutes and works once. If you did not try to sign in, you can ignore this email."),
	}}}
}

var roleNames = map[core.Role][2]string{
	core.RoleOwner:  {"所有者", "an owner"},
	core.RoleEng:    {"成员", "an engineer"},
	core.RoleQA:     {"测试工程师（QA）", "a QA engineer"},
	core.RoleViewer: {"只读", "a viewer"},
}

func invitationMail(inviter, org string, role core.Role, link string) mailtmpl.Message {
	return invitationMailFor(inviter, org, role, core.ScopeAllProjects, link)
}

func invitationMailFor(inviter, org string, role core.Role, scope core.AccessScope, link string) mailtmpl.Message {
	norm := core.NormalizeRole(role)
	names, ok := roleNames[norm]
	if !ok {
		names = [2]string{string(norm), "a " + string(norm)}
	}
	scoped := core.NormalizeAccessScope(scope) == core.ScopeSelectedProjects && norm != core.RoleOwner
	var can [2]string
	switch norm {
	case core.RoleOwner:
		can = [2]string{"可以管理成员、额度和这个团队的所有项目。", "manage members, quotas and all of its projects."}
	case core.RoleEng:
		if scoped {
			can = [2]string{"可以查看、配置和部署所授权的项目。", "view, configure and deploy the projects you are granted access to."}
		} else {
			can = [2]string{"可以查看和部署这个团队的项目。", "view and deploy its projects."}
		}
	case core.RoleQA:
		if scoped {
			can = [2]string{"可以在所授权的项目中操作预览环境、验证发布、管理监控和告警静默，以及只读查询生产数据库。", "manage preview environments, verify releases, manage monitors and silences, and run read-only queries on production databases in the projects you are granted access to."}
		} else {
			can = [2]string{"可以操作预览环境、验证发布、管理监控和告警静默，以及只读查询生产数据库。", "manage preview environments, verify releases, manage monitors and silences, and run read-only queries on production databases."}
		}
	case core.RoleViewer:
		if scoped {
			can = [2]string{"可以查看所授权的项目，但不能修改。", "view the projects you are granted access to, but not change them."}
		} else {
			can = [2]string{"可以查看这个团队的项目，但不能修改。", "view its projects but not change them."}
		}
	default:
		can = [2]string{"可以访问这个团队。", "access it."}
	}
	return mailtmpl.Message{
		Title: inviter + " 邀请你加入 " + org,
		Blocks: []mailtmpl.Block{
			mailtmpl.Paragraph("你会以「" + names[0] + "」身份加入团队 " + org + "，" + can[0]),
			mailtmpl.Button("接受邀请", link, false),
			mailtmpl.Note("链接 7 天内有效。按钮打不开时，把下面的地址复制到浏览器："),
			mailtmpl.Link(link),
		},
		English: &mailtmpl.Part{Title: inviter + " invited you to " + org, Blocks: []mailtmpl.Block{
			mailtmpl.Paragraph("You will join the team " + org + " as " + names[1] + " and can " + can[1]),
			mailtmpl.Button("Accept invitation", link, false),
			mailtmpl.Note("The link works for 7 days."),
		}},
	}
}

func invitationSubject(inviter, org string) string {
	return inviter + " 邀请你加入 " + org + " / " + inviter + " invited you to " + org + " on Berth"
}

func passwordResetMail(email, link string) mailtmpl.Message {
	return mailtmpl.Message{
		Title: "设置新的密码",
		Blocks: []mailtmpl.Block{
			mailtmpl.Paragraph("管理员为你的账号 " + email + " 生成了重置密码的链接。"),
			mailtmpl.Button("设置新密码", link, false),
			mailtmpl.Note("链接 1 小时内有效，只能用一次。如果你没有请管理员重置，联系这个面板的管理员。"),
			mailtmpl.Link(link),
		},
		English: &mailtmpl.Part{Title: "Set a new password", Blocks: []mailtmpl.Block{
			mailtmpl.Paragraph("An administrator created a password reset link for " + email + "."),
			mailtmpl.Button("Set a new password", link, false),
			mailtmpl.Note("The link works once, for 1 hour."),
		}},
	}
}

func emailChangedMail(newEmail, when string) mailtmpl.Message {
	return mailtmpl.Message{
		Title: "登录邮箱已修改",
		Blocks: []mailtmpl.Block{
			mailtmpl.Paragraph("你的 Berth 账号登录邮箱已经改了，之后请用新邮箱登录。"),
			mailtmpl.Meta(mailtmpl.Row{Key: "新邮箱", Value: newEmail, Mono: true}, mailtmpl.Row{Key: "时间", Value: when}),
			mailtmpl.Warning("如果不是你本人操作，立即联系这个面板的管理员。"),
		},
		English: &mailtmpl.Part{Title: "Your sign-in email was changed", Blocks: []mailtmpl.Block{
			mailtmpl.Paragraph("Your Berth account now signs in with " + newEmail + "."),
			mailtmpl.Note("If you did not do this, contact the administrator of this panel now."),
		}},
	}
}

// providerName is how the account page names a linked sign-in provider.
func providerName(id string) string {
	if id == sso.OIDC {
		return "OpenID Connect"
	}
	return "Google"
}

// passwordChangedMail says what still signs in: passkeys and linked accounts survive a
// password change. securityURL is empty when the panel has no public origin.
func passwordChangedMail(when string, signedOutOthers bool, passkeys int, providers []string, securityURL string) mailtmpl.Message {
	zhP, enP := "你的 Berth 账号密码刚刚被修改。", "The password of your Berth account was just changed"
	if signedOutOthers {
		zhP = "你的 Berth 账号密码刚刚被修改，其他设备上的登录已经退出。"
		enP += ", and other devices were signed out."
	} else {
		enP += "."
	}
	rows := []mailtmpl.Row{{Key: "时间", Value: when}}
	var zhStill, enStill []string
	if passkeys > 0 {
		zhStill = append(zhStill, strconv.Itoa(passkeys)+" 个通行密钥")
		enStill = append(enStill, plural(passkeys, "passkey"))
	}
	if n := len(providers); n > 0 {
		names := strings.Join(providers, ", ")
		zhStill = append(zhStill, strconv.Itoa(n)+" 个关联账号（"+names+"）")
		enStill = append(enStill, plural(n, "linked account")+" ("+names+")")
	}
	if len(zhStill) > 0 {
		rows = append(rows, mailtmpl.Row{Key: "仍可登录", Value: strings.Join(zhStill, " · ")})
		enP += " " + strings.Join(enStill, " and ") + " still work."
	}
	zh := []mailtmpl.Block{mailtmpl.Paragraph(zhP), mailtmpl.Meta(rows...)}
	if securityURL != "" {
		zh = append(zh, mailtmpl.Button("查看账号安全", securityURL, true))
	}
	zh = append(zh, mailtmpl.Warning("如果不是你本人操作，立即重置密码或联系管理员，并移除不认识的通行密钥。"))
	return mailtmpl.Message{Title: "密码已修改", Blocks: zh, English: &mailtmpl.Part{Title: "Your password was changed", Blocks: []mailtmpl.Block{
		mailtmpl.Paragraph(enP),
		mailtmpl.Note("If you did not do this, reset it or contact your administrator now."),
	}}}
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

func testMail(host, from, replyTo string) mailtmpl.Message {
	zhWho, enWho := "这个面板", "this panel"
	if host != "" {
		zhWho, enWho = host, host
	}
	rows := []mailtmpl.Row{{Key: "发件人", Value: from, Mono: true}}
	if replyTo != "" {
		rows = append(rows, mailtmpl.Row{Key: "回复地址", Value: replyTo, Mono: true})
	}
	rows = append(rows, mailtmpl.Row{Key: "服务", Value: "Resend"})
	return mailtmpl.Message{
		Title: "邮件配置正常", Dot: mailtmpl.DotSuccess,
		Blocks: []mailtmpl.Block{
			mailtmpl.Paragraph("这封测试邮件说明 " + zhWho + " 已经可以发送邮件。登录验证码、邀请和安全提醒都会用这个配置发出。"),
			mailtmpl.Meta(rows...),
		},
		English: &mailtmpl.Part{Title: "Email is working", Blocks: []mailtmpl.Block{
			mailtmpl.Paragraph("This test email shows that " + enWho + " can send email. Sign-in codes, invitations and security notices will use this configuration."),
		}},
	}
}

// browserSummary reduces a User-Agent to "Chrome · macOS", omitting what it cannot tell. The
// raw header is never echoed.
func browserSummary(ua string) string {
	var browser, osName string
	switch {
	case strings.Contains(ua, "Edg/") || strings.Contains(ua, "EdgA/") || strings.Contains(ua, "EdgiOS/"):
		browser = "Edge"
	case strings.Contains(ua, "Firefox/") || strings.Contains(ua, "FxiOS/"):
		browser = "Firefox"
	case strings.Contains(ua, "Chrome/") || strings.Contains(ua, "CriOS/"):
		browser = "Chrome"
	case strings.Contains(ua, "Safari/") && strings.Contains(ua, "Version/"):
		browser = "Safari"
	}
	switch {
	case strings.Contains(ua, "iPhone") || strings.Contains(ua, "iPad") || strings.Contains(ua, "iPod"):
		osName = "iOS"
	case strings.Contains(ua, "Android"):
		osName = "Android"
	case strings.Contains(ua, "Windows"):
		osName = "Windows"
	case strings.Contains(ua, "Macintosh") || strings.Contains(ua, "Mac OS X"):
		osName = "macOS"
	case strings.Contains(ua, "Linux") || strings.Contains(ua, "X11"):
		osName = "Linux"
	}
	var parts []string
	for _, p := range []string{browser, osName} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " · ")
}

// requestOrigin is "ip · Browser · OS" for the sign-in code mail; each part is optional.
func (s *server) requestOrigin(r *http.Request) string {
	parts := []string{}
	if ip := s.limiter.Client(r); ip != "" {
		parts = append(parts, ip)
	}
	if b := browserSummary(r.UserAgent()); b != "" {
		parts = append(parts, b)
	}
	return strings.Join(parts, " · ")
}

// twoFactorMail tells the account owner that their two-factor settings changed (kind is
// "enabled", "disabled", "reset" by an administrator, "recovery_used" or "recovery_new").
// remaining is the number of unused recovery codes, shown for "recovery_used".
func twoFactorMail(kind, when string, remaining int, securityURL string) mailtmpl.Message {
	var zhT, enT, zhP, enP string
	switch kind {
	case "enabled":
		zhT, enT = "两步验证已开启", "Two-factor authentication was turned on"
		zhP, enP = "你的 Berth 账号刚刚开启了两步验证。", "Two-factor authentication was just turned on for your Berth account."
	case "disabled":
		zhT, enT = "两步验证已关闭", "Two-factor authentication was turned off"
		zhP, enP = "你的 Berth 账号刚刚关闭了两步验证。", "Two-factor authentication was just turned off for your Berth account."
	case "reset":
		zhT, enT = "两步验证已被管理员重置", "An administrator reset your two-factor authentication"
		zhP, enP = "这个面板的管理员刚刚关闭了你账号的两步验证。需要的话请重新开启。", "An administrator of this panel just turned off two-factor authentication for your account. Turn it on again if you want it."
	case "recovery_new":
		zhT, enT = "恢复码已重新生成", "Your recovery codes were regenerated"
		zhP, enP = "你的 Berth 账号刚刚重新生成了恢复码，之前的恢复码全部失效。", "New recovery codes were just generated for your Berth account; the earlier ones no longer work."
	default: // recovery_used
		zhT, enT = "恢复码已被使用", "A recovery code was used"
		zhP = "你的 Berth 账号刚刚用恢复码完成了登录。剩余 " + strconv.Itoa(remaining) + " 个恢复码。"
		enP = "A recovery code was just used to sign in to your Berth account. " + plural(remaining, "recovery code") + " left."
	}
	zh := []mailtmpl.Block{mailtmpl.Paragraph(zhP), mailtmpl.Meta(mailtmpl.Row{Key: "时间", Value: when})}
	if securityURL != "" {
		zh = append(zh, mailtmpl.Button("查看账号安全", securityURL, true))
	}
	zh = append(zh, mailtmpl.Warning("如果不是你本人操作，立即修改密码并联系这个面板的管理员。"))
	return mailtmpl.Message{Title: zhT, Blocks: zh, English: &mailtmpl.Part{Title: enT, Blocks: []mailtmpl.Block{
		mailtmpl.Paragraph(enP),
		mailtmpl.Note("If you did not do this, change your password and contact the administrator of this panel now."),
	}}}
}
