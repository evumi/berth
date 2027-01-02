package edge

import (
	_ "embed"
	"encoding/json"
	"html"
	"net/http"
	"strconv"
	"strings"
)

//go:embed pow_page.html
var powPageHTML string

// powPageText is what the page says in one language. Each message is a label and a sentence.
type powPageText struct {
	opening, requestID, retry string
	run, noscript             [2]string
	messages                  powPageMessages
}

// powPageMessages are the states the page's script switches to.
type powPageMessages struct {
	Slow     [2]string `json:"slow"`
	Done     [2]string `json:"done"`
	Network  [2]string `json:"network"`
	Rejected [2]string `json:"rejected"`
	Again    [2]string `json:"again"`
	Expired  [2]string `json:"expired"`
	Cookies  [2]string `json:"cookies"`
}

var powPageTexts = map[string]powPageText{
	"en": {
		opening: "Opening", requestID: "Request ID", retry: "Try again",
		run:      [2]string{"Checking your browser", "An automatic check before the site opens. You will be taken there when it is done."},
		noscript: [2]string{"JavaScript is needed", "The check runs in your browser. Turn JavaScript on, then reload the page."},
		messages: powPageMessages{
			Slow:     [2]string{"Still checking your browser", "This device needs a little longer. Please keep the page open."},
			Done:     [2]string{"Check complete", "Opening the site."},
			Network:  [2]string{"Check not finished", "The connection dropped before the result was sent."},
			Rejected: [2]string{"Check not finished", "The result was not accepted. Please try again."},
			Again:    [2]string{"Check not finished", "A browser extension or a changing network may be in the way. Turn extensions off, or use another browser or network."},
			Expired:  [2]string{"Check expired", "The page was open for too long. Please check again."},
			Cookies:  [2]string{"Cookies are needed", "The result is kept in a cookie. Allow cookies for this site, then try again."},
		},
	},
	"zh": {
		opening: "正在前往", requestID: "请求 ID", retry: "重试",
		run:      [2]string{"正在检查浏览器", "打开网站前的自动检查，完成后会自动进入。"},
		noscript: [2]string{"需要启用 JavaScript", "检查在浏览器里运行，启用后请刷新页面。"},
		messages: powPageMessages{
			Slow:     [2]string{"仍在检查浏览器", "这台设备需要多一点时间，请不要关闭页面。"},
			Done:     [2]string{"检查完成", "正在打开网站。"},
			Network:  [2]string{"检查没有完成", "网络中断，结果没有提交成功。"},
			Rejected: [2]string{"检查没有完成", "结果没有通过，请重试。"},
			Again:    [2]string{"检查没有完成", "可能是浏览器扩展或不稳定的网络在干扰。请关闭扩展，或换一个浏览器或网络。"},
			Expired:  [2]string{"检查已过期", "页面停留太久，请重新检查。"},
			Cookies:  [2]string{"需要允许 Cookie", "检查结果保存在 Cookie 里，允许后再重试。"},
		},
	},
	"ja": {
		opening: "移動先", requestID: "リクエスト ID", retry: "再試行",
		run:      [2]string{"ブラウザを確認しています", "サイトを開く前の自動確認です。完了すると自動で移動します。"},
		noscript: [2]string{"JavaScript が必要です", "確認はブラウザ内で行われます。有効にしてから再読み込みしてください。"},
		messages: powPageMessages{
			Slow:     [2]string{"まだ確認しています", "この端末では少し時間がかかります。ページを閉じずにお待ちください。"},
			Done:     [2]string{"確認が完了しました", "サイトを開いています。"},
			Network:  [2]string{"確認が完了していません", "接続が切れたため、結果を送信できませんでした。"},
			Rejected: [2]string{"確認が完了していません", "結果が受け付けられませんでした。もう一度お試しください。"},
			Again:    [2]string{"確認が完了していません", "ブラウザの拡張機能や不安定なネットワークが原因かもしれません。拡張機能を無効にするか、別のブラウザやネットワークをお試しください。"},
			Expired:  [2]string{"確認の有効期限が切れました", "ページを開いてから時間が経ちすぎました。もう一度確認してください。"},
			Cookies:  [2]string{"Cookie の許可が必要です", "確認結果は Cookie に保存されます。許可してから再試行してください。"},
		},
	},
	"es": {
		opening: "Abriendo", requestID: "ID de solicitud", retry: "Reintentar",
		run:      [2]string{"Comprobando el navegador", "Una comprobación automática antes de abrir el sitio. Entrarás en cuanto termine."},
		noscript: [2]string{"Se necesita JavaScript", "La comprobación se ejecuta en el navegador. Activa JavaScript y vuelve a cargar la página."},
		messages: powPageMessages{
			Slow:     [2]string{"Seguimos comprobando", "Este dispositivo necesita un poco más de tiempo. No cierres la página."},
			Done:     [2]string{"Comprobación completada", "Abriendo el sitio."},
			Network:  [2]string{"Comprobación sin terminar", "La conexión se cortó antes de enviar el resultado."},
			Rejected: [2]string{"Comprobación sin terminar", "El resultado no se aceptó. Inténtalo de nuevo."},
			Again:    [2]string{"Comprobación sin terminar", "Puede que interfiera una extensión o una red inestable. Desactiva las extensiones o prueba con otro navegador u otra red."},
			Expired:  [2]string{"La comprobación caducó", "La página estuvo abierta demasiado tiempo. Vuelve a comprobar."},
			Cookies:  [2]string{"Se necesitan cookies", "El resultado se guarda en una cookie. Permite las cookies de este sitio y reinténtalo."},
		},
	},
}

// powPage is the page in one language, cut at the values that differ per request: literal text
// at even indexes, the name of a value at odd ones. It is served during floods, so the rest is
// put together once.
type powPage struct {
	lang  string
	parts []string
}

var powPages = buildPoWPages()

func buildPoWPages() map[string]powPage {
	pages := make(map[string]powPage, len(powPageTexts))
	for lang, t := range powPageTexts {
		// json.Marshal escapes <, > and &, so the messages cannot end the script element.
		messages, err := json.Marshal(t.messages)
		if err != nil {
			panic(err)
		}
		filled := strings.NewReplacer(
			"%%LANG%%", lang,
			"%%OPENING%%", html.EscapeString(t.opening),
			"%%REQUEST_ID%%", html.EscapeString(t.requestID),
			"%%RETRY%%", html.EscapeString(t.retry),
			"%%RUN_LABEL%%", html.EscapeString(t.run[0]),
			"%%RUN_TEXT%%", html.EscapeString(t.run[1]),
			"%%NOSCRIPT_LABEL%%", html.EscapeString(t.noscript[0]),
			"%%NOSCRIPT_TEXT%%", html.EscapeString(t.noscript[1]),
			"%%MESSAGES%%", string(messages),
		).Replace(powPageHTML)
		pages[lang] = powPage{lang: lang, parts: strings.Split(filled, "%%")}
	}
	return pages
}

func (p powPage) render(host, rid, challenge string, difficulty int) []byte {
	host = html.EscapeString(host)
	rid = html.EscapeString(rid)
	quoted, _ := json.Marshal(challenge)
	out := make([]byte, 0, len(powPageHTML)+2048)
	for i, part := range p.parts {
		if i%2 == 0 {
			out = append(out, part...)
			continue
		}
		switch part {
		case "HOST":
			out = append(out, host...)
		case "RID":
			out = append(out, rid...)
		case "CHALLENGE":
			out = append(out, quoted...)
		case "DIFF":
			out = strconv.AppendInt(out, int64(difficulty), 10)
		}
	}
	return out
}

func writePoWChallengePage(w http.ResponseWriter, r *http.Request, host, challenge string, difficulty int, rid string) {
	page := acceptedLanguage(r, powPages)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Language", page.lang)
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline' 'wasm-unsafe-eval' blob:; worker-src blob:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusTooManyRequests)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(page.render(host, rid, challenge, difficulty))
}
