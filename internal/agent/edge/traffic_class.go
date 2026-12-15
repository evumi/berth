package edge

import (
	"net/http"
	"path"
	"strings"
)

type trafficClass uint8

const (
	classOther trafficClass = iota
	classPage
	classAPI
	classAsset
	classBot
	classMonitor
	classPrefetch
)

// trafficRequestHeaders holds read-only request metadata inspected for classification.
// None of these values are ever persisted or transmitted.
type trafficRequestHeaders struct {
	userAgent                 string
	secFetchDest              string
	secFetchMode              string
	secFetchSite              string
	secCHUA                   string
	secPurpose                string
	purpose                   string
	xMoz                      string
	nextRouterPrefetch        string
	nextRouterSegmentPrefetch string
	rsc                       string
	accept                    string
	acceptLanguage            string
	xRequestedWith            string
	isHTTPS                   bool
}

const maxUAMatchBytes = 512

const (
	uaFlagMonitor uint8 = 1 << iota
	uaFlagBot
	uaFlagInApp
	uaFlagGenericBot
	uaFlagMozillaOrOpera
	uaFlagAndroid
)

// acMatcher is an immutable flat-array ASCII case-insensitive Aho-Corasick DFA.
type acMatcher struct {
	trans [][128]uint16
	flags []uint8
}

type acPatternGroup struct {
	flag     uint8
	patterns []string
}

func buildACMatcher(groups ...acPatternGroup) *acMatcher {
	trans := make([][128]uint16, 1, 256)
	flags := make([]uint8, 1, 256)
	for _, g := range groups {
		for _, pat := range g.patterns {
			if pat == "" {
				continue
			}
			var cur uint16
			for i := 0; i < len(pat); i++ {
				c := pat[i]
				if c >= 'A' && c <= 'Z' {
					c += 'a' - 'A'
				}
				if c >= 128 {
					panic("edge: non-ASCII pattern in UA matcher: " + pat)
				}
				next := trans[cur][c]
				if next == 0 {
					next = uint16(len(trans))
					trans = append(trans, [128]uint16{})
					flags = append(flags, 0)
					trans[cur][c] = next
				}
				cur = next
			}
			flags[cur] |= g.flag
		}
	}
	fail := make([]uint16, len(trans))
	queue := make([]uint16, 0, len(trans))
	for c := 0; c < 128; c++ {
		if child := trans[0][c]; child != 0 {
			queue = append(queue, child)
		}
	}
	for head := 0; head < len(queue); head++ {
		u := queue[head]
		fu := fail[u]
		flags[u] |= flags[fu]
		for c := 0; c < 128; c++ {
			v := trans[u][c]
			if v != 0 {
				fail[v] = trans[fu][c]
				queue = append(queue, v)
			} else {
				trans[u][c] = trans[fu][c]
			}
		}
	}
	// Fold ASCII uppercase transitions directly into the flat table so matching is
	// case-insensitive in a single pass with zero allocations.
	for s := range trans {
		for k := 0; k < 26; k++ {
			trans[s]['A'+k] = trans[s]['a'+k]
		}
	}
	return &acMatcher{trans: trans, flags: flags}
}

func (m *acMatcher) matchMask(s string) uint8 {
	var state uint16
	var mask uint8
	trans := m.trans
	flags := m.flags
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 128 {
			state = trans[state][c]
			mask |= flags[state]
		} else {
			state = 0
		}
	}
	return mask
}

func (m *acMatcher) matches(s string) bool {
	var state uint16
	trans := m.trans
	flags := m.flags
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 128 {
			state = trans[state][c]
			if flags[state] != 0 {
				return true
			}
		} else {
			state = 0
		}
	}
	return false
}

var (
	uaClassDFA *acMatcher
	inAppDFA   *acMatcher
)

func init() {
	uaClassDFA = buildACMatcher(
		acPatternGroup{flag: uaFlagMonitor, patterns: monitorUASubstrings},
		acPatternGroup{flag: uaFlagBot, patterns: botUASubstrings},
		acPatternGroup{flag: uaFlagInApp, patterns: inAppOrWebViewUASubstrings},
		acPatternGroup{flag: uaFlagGenericBot, patterns: []string{"bot/", "bot;", "bot)"}},
		acPatternGroup{flag: uaFlagMozillaOrOpera, patterns: []string{"mozilla/", "opera/"}},
		acPatternGroup{flag: uaFlagAndroid, patterns: []string{"android"}},
	)
	inAppDFA = buildACMatcher(
		acPatternGroup{flag: uaFlagInApp, patterns: inAppOrWebViewUASubstrings},
		acPatternGroup{flag: uaFlagAndroid, patterns: []string{"android"}},
	)
}

// monitorUASubstrings matches uptime, synthetic monitoring, and health-probe user agents
// (case-insensitive substring match against the first 512 bytes of User-Agent).
var monitorUASubstrings = []string{
	"uptimerobot",
	"pingdom",
	"statuscake",
	"datadog",
	"newrelic",
	"site24x7",
	"betterstack",
	"better uptime",
	"checkly",
	"freshping",
	"hetrixtools",
	"uptime-kuma",
	"blackbox_exporter",
	"prometheus/",
	"grafana",
	"synthetic",
	"kube-probe",
	"healthcheck",
	"health-check",
	"elb-healthchecker",
	"googlehc",
	"aws-route53",
	"route53",
	"azure-application-gateway",
	"cloudflare-healthchecks",
	"fastly-healthcheck",
	"ohdear",
	"cronitor",
	"deadmanssnitch",
	"nodeping",
	"monitis",
	"statuspage",
	"pulsetic",
	"hyperping",
	"check-host",
	"gtmetrix",
	"pagespeed",
	"lighthouse",
	"webpagetest",
	"monit/",
	"berth-uptime",
}

// botUASubstrings matches search crawlers, AI fetchers, link previewers, headless browsers,
// and automated HTTP libraries (case-insensitive substring match against the first 512 bytes).
var botUASubstrings = []string{
	"googlebot",
	"google-inspectiontool",
	"google-extended",
	"adsbot-google",
	"mediapartners-google",
	"apis-google",
	"feedfetcher-google",
	"bingbot",
	"bingpreview",
	"msnbot",
	"adidxbot",
	"slurp",
	"duckduckbot",
	"duckduckgo-favicons",
	"baiduspider",
	"yandexbot",
	"yandeximages",
	"sogou web spider",
	"sogou inst spider",
	"sogou news spider",
	"sogou pic spider",
	"sogou orion spider",
	"sogou head spider",
	"exabot",
	"seznambot",
	"qwantify",
	"petalbot",
	"bytespider",
	"applebot",
	"amazonbot",
	"facebookexternalhit",
	"facebot",
	"meta-externalagent",
	"meta-externalfetcher",
	"twitterbot",
	"linkedinbot",
	"whatsapp/",
	"telegrambot",
	"discordbot",
	"slackbot",
	"slack-imgproxy",
	"redditbot",
	"pinterestbot",
	"pinterest/0.",
	"tumblr/1.",
	"tumblrpreview",
	"vkshare",
	"vkrobot",
	"embedly",
	"quora link preview",
	"outbrain",
	"skypeuripreview",
	"bitlybot",
	"flipboardproxy",
	"flipboardrss",
	"line-poker",
	"kakaotalk-scrap",
	"gptbot",
	"chatgpt-user",
	"oai-searchbot",
	"claudebot",
	"claude-web",
	"anthropic-ai",
	"perplexitybot",
	"perplexity-user",
	"ccbot",
	"cohere-ai",
	"diffbot",
	"omgili",
	"youbot",
	"timpibot",
	"semrushbot",
	"ahrefsbot",
	"mj12bot",
	"dotbot",
	"rogerbot",
	"screaming frog",
	"archive.org_bot",
	"ia_archiver",
	"scrapy",
	"headless",
	"phantomjs",
	"puppeteer",
	"playwright",
	"selenium",
	"webdriver",
	"chromedp",
	"cypress",
	"nightwatch",
	"testcafe",
	"katalon",
	"jsdom",
	"happy-dom",
	"curl/",
	"pycurl",
	"wget/",
	"python-requests",
	"python-urllib",
	"urllib3",
	"http.client",
	"httpx/",
	"aiohttp",
	"beautifulsoup",
	"mechanize",
	"go-http-client",
	"fasthttp",
	"colly",
	"resty",
	"reqwest",
	"hyper/",
	"java/",
	"okhttp",
	"apache-httpclient",
	"ktor-client",
	"ktor client",
	"dalvik/",
	"cfnetwork/",
	"alamofire",
	"dart:io",
	"libwww-perl",
	"lwp-trivial",
	"node-fetch",
	"undici",
	"axios/",
	"got (",
	"cheerio",
	"deno/",
	"bun/",
	"guzzlehttp",
	"php/",
	"symfony",
	"faraday",
	"typhoeus",
	"powershell",
	"invoke-webrequest",
	"winhttp",
	"postmanruntime",
	"insomnia/",
	"httpie/",
	"k6/",
	"wrk/",
	"hey/0.",
	"apachebench",
	"nuclei",
	"nikto",
	"sqlmap",
	"zgrab",
	"masscan",
	"nmap scripting engine",
	"censys",
	"shodan",
	"internetmeasurement",
	"apify",
	"zyte",
	"scrapingbee",
	"zenrows",
	"brightdata",
	"oxylabs",
	"firecrawl",
	"crawl4ai",
	"httrack",
	"nutch",
	"heritrix",
	"sitebulb",
	"oncrawl",
	"deepcrawl",
	"lumar",
	"barkrowler",
	"blexbot",
	"dataforseo",
	"serpstatbot",
	"seekport",
	"coccocbot",
	"yeti/",
	"babbar",
	"mojeek",
	"turnitin",
	"zoominfobot",
	"facebookcatalog",
	"feedly",
	"inoreader",
	"miniflux",
	"freshrss",
	"newsblur",
	"tiny tiny rss",
	"feedparser",
	"crawler",
	"spider",
	"scraper",
}

// inAppOrWebViewUASubstrings exempts embedded WebViews, desktop containers, and in-app/OEM
// browsers from mandatory Fetch Metadata checks since some WebView kernels omit Sec-Fetch-*.
var inAppOrWebViewUASubstrings = []string{
	"; wv)",
	" wv)",
	"micromessenger",
	"mqqbrowser",
	"qq/",
	"alipay",
	"dingtalk",
	"baiduboxapp",
	"weibo",
	"fban/",
	"fbav/",
	"fb_iab",
	"instagram",
	"line/",
	"kakaotalk",
	"ucbrowser",
	"quark",
	"samsungbrowser",
	"huaweibrowser",
	"miuibrowser",
	"vivobrowser",
	"heytapbrowser",
	"sogoumobilebrowser",
	"sogoumse",
	"bytedance",
	"toutiao",
	"aweme",
	"tiktok",
	"naver",
	"twitter",
	"linkedinapp",
	"snapchat",
	"pinterest",
	"reddit",
	"electron/",
	"qtwebengine/",
	"cef/",
	"crios/",
	"fxios/",
	"edgios/",
	"opios/",
	"gsa/",
}

var apiExactOrPrefixes = []string{
	"/api",
	"/graphql",
	"/trpc",
	"/_next/data",
	"/socket.io",
}

var assetPathPrefixes = []string{
	"/_next/static/",
	"/_nuxt/",
	"/_astro/",
	"/assets/",
	"/static/",
	"/build/",
	"/.well-known/",
}

var assetExactPaths = map[string]bool{
	"/favicon.ico":          true,
	"/favicon.svg":          true,
	"/favicon.png":          true,
	"/apple-touch-icon.png": true,
	"/robots.txt":           true,
	"/manifest.json":        true,
	"/site.webmanifest":     true,
	"/sw.js":                true,
}

var assetExtensions = map[string]bool{
	".js":    true,
	".mjs":   true,
	".cjs":   true,
	".css":   true,
	".map":   true,
	".png":   true,
	".jpg":   true,
	".jpeg":  true,
	".gif":   true,
	".webp":  true,
	".avif":  true,
	".svg":   true,
	".ico":   true,
	".bmp":   true,
	".woff":  true,
	".woff2": true,
	".ttf":   true,
	".eot":   true,
	".otf":   true,
	".mp4":   true,
	".webm":  true,
	".ogg":   true,
	".mp3":   true,
	".wav":   true,
	".flac":  true,
	".wasm":  true,
}

var secFetchAssetDests = map[string]bool{
	"script":        true,
	"style":         true,
	"image":         true,
	"font":          true,
	"audio":         true,
	"video":         true,
	"track":         true,
	"manifest":      true,
	"worker":        true,
	"sharedworker":  true,
	"serviceworker": true,
	"object":        true,
	"embed":         true,
}

// classifyTrafficRequest assigns a non-probe HTTP request to one of seven classes
// using strict priority ordering (first match wins).
// isExternalRef is optional and invoked lazily only when Sec-Fetch-Site is "same-origin".
func classifyTrafficRequest(lowerCleanPath, method, contentType string, h trafficRequestHeaders, isExternalRef ...func() bool) trafficClass {
	// 1. Built-in path rules (API and static asset prefixes/well-known files).
	if isAPIPath(lowerCleanPath) {
		return classAPI
	}
	if isAssetRulePath(lowerCleanPath) {
		return classAsset
	}

	// 2. Monitor User-Agent (single-pass compiled Aho-Corasick DFA over first 512 bytes).
	uaPrefix := prefixMax(h.userAgent, maxUAMatchBytes)
	uaMask := uaClassDFA.matchMask(uaPrefix)
	if uaPrefix != "" && (uaMask&uaFlagMonitor) != 0 {
		return classMonitor
	}

	// 3. Explicit Bot User-Agent or headless Client Hint (empty User-Agent also counts as bot).
	if strings.TrimSpace(uaPrefix) == "" ||
		(uaMask&uaFlagBot) != 0 ||
		((uaMask&uaFlagGenericBot) != 0 && hasGenericBotToken(uaPrefix)) ||
		containsFoldASCII(prefixMax(h.secCHUA, maxUAMatchBytes), "headless") {
		return classBot
	}

	// 4. Prefetch / prerender hints.
	if isPrefetchRequest(h) {
		return classPrefetch
	}

	var extRef func() bool
	if len(isExternalRef) > 0 {
		extRef = isExternalRef[0]
	}

	dest := trimLowerASCII(h.secFetchDest)
	mode := trimLowerASCII(h.secFetchMode)
	site := trimLowerASCII(h.secFetchSite)

	// 5. Next.js App Router client navigation (Rsc: 1).
	if strings.TrimSpace(h.rsc) == "1" && method == http.MethodGet {
		if isBrowserNavigationBot(uaPrefix, uaMask, dest, mode, site, h.accept, h, true, extRef) {
			return classBot
		}
		if contentType != "" && !containsFoldASCII(contentType, "text/x-component") && !isHTMLContentType(contentType) {
			if isAPIContentType(contentType) {
				return classAPI
			}
			return classOther
		}
		return classPage
	}

	// 6. Browser Sec-Fetch-Dest / Sec-Fetch-Mode hints.
	switch dest {
	case "document":
		if isBrowserNavigationBot(uaPrefix, uaMask, dest, mode, site, h.accept, h, false, extRef) {
			return classBot
		}
		// Direct downloads / feeds / APIs opened in a tab send Sec-Fetch-Dest: document
		// without returning HTML; keep them out of page views without mislabeling as bots.
		if contentType != "" && !isHTMLContentType(contentType) {
			return classOther
		}
		return classPage
	case "empty":
		return classAPI
	case "iframe", "frame", "fencedframe", "nested-document":
		return classOther
	default:
		if dest != "" {
			if secFetchAssetDests[dest] {
				return classAsset
			}
			// Unknown non-empty Sec-Fetch-Dest must never fall through into top-level pages.
			if isBrowserNavigationBot(uaPrefix, uaMask, dest, mode, site, h.accept, h, false, extRef) {
				return classBot
			}
			return classOther
		}
	}
	// Explicit non-navigation fetch (e.g. fetch('/page') with Sec-Fetch-Mode: cors/no-cors/same-origin)
	// must not fall through into top-level page views.
	if mode != "" && mode != "navigate" {
		if isAPIContentType(contentType) || strings.EqualFold(strings.TrimSpace(h.xRequestedWith), "XMLHttpRequest") {
			return classAPI
		}
		if isAssetExtension(lowerCleanPath) {
			return classAsset
		}
		return classOther
	}

	// 7. Fallback based on response Content-Type, Accept, XHR header, and asset extension.
	isXHR := strings.EqualFold(strings.TrimSpace(h.xRequestedWith), "XMLHttpRequest")
	if !isXHR && (method == http.MethodGet || method == http.MethodHead) {
		isHTML := isHTMLContentType(contentType)
		wantsHTML := acceptsHTML(h.accept)
		if isHTML || wantsHTML {
			if isBrowserNavigationBot(uaPrefix, uaMask, dest, mode, site, h.accept, h, false, extRef) {
				return classBot
			}
			if method == http.MethodGet && isHTML && wantsHTML {
				return classPage
			}
		} else if h.isHTTPS && !hasFullSecFetch(dest, mode, site) && requiresHTTPSFetchMetadataWithFlags(uaPrefix, (uaMask&uaFlagInApp) != 0, (uaMask&uaFlagAndroid) != 0) &&
			!isAPIContentType(contentType) && !isAssetExtension(lowerCleanPath) {
			// Forged modern Chromium/Firefox UA over HTTPS missing Fetch Metadata on a non-HTML
			// response (e.g. text/plain 404, 301 redirect, or 403 WAF block).
			return classBot
		}
	}
	if isAPIContentType(contentType) || isXHR {
		return classAPI
	}
	if isAssetExtension(lowerCleanPath) {
		return classAsset
	}
	return classOther
}

// hasGenericBotToken matches generic "...bot/", "...bot;", and "...bot)" tokens while
// exempting known real consumer hardware/app tokens ending in "bot" (e.g. CUBOT Android
// phones and iRobot apps). Case-insensitive on ASCII without allocations.
func hasGenericBotToken(ua string) bool {
	for off := 0; off < len(ua); {
		rel := indexFoldASCII(ua[off:], "bot")
		if rel < 0 {
			return false
		}
		idx := off + rel
		end := idx + 3
		off = end
		if end >= len(ua) {
			return false
		}
		next := ua[end]
		if next != '/' && next != ';' && next != ')' {
			continue
		}
		start := idx
		for start > 0 {
			c := ua[start-1]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
				start--
			} else {
				break
			}
		}
		word := ua[start:end]
		if strings.EqualFold(word, "cubot") || strings.EqualFold(word, "irobot") {
			continue
		}
		return true
	}
	return false
}

func isHTMLContentType(ct string) bool {
	return containsFoldASCII(ct, "text/html") || containsFoldASCII(ct, "application/xhtml+xml")
}

func isAPIContentType(ct string) bool {
	return containsFoldASCII(ct, "application/json") ||
		containsFoldASCII(ct, "+json") ||
		containsFoldASCII(ct, "text/event-stream") ||
		containsFoldASCII(ct, "application/grpc")
}

func acceptsHTML(accept string) bool {
	return containsFoldASCII(accept, "text/html") || containsFoldASCII(accept, "application/xhtml+xml")
}

func hasFullSecFetch(dest, mode, site string) bool {
	return dest != "" && mode != "" && site != ""
}

func isValidSecFetchSite(site string) bool {
	switch site {
	case "same-origin", "same-site", "cross-site", "none":
		return true
	default:
		return false
	}
}

// isBrowserNavigationBot detects automated HTTP scrapers that spoof ordinary browser User-Agents
// on page-navigation candidates while preserving Safari, iOS/Android in-app WebViews (e.g. WeChat),
// legacy browsers, plain-HTTP requests, privacy proxies, and Next.js Rsc navigations.
func isBrowserNavigationBot(ua string, uaMask uint8, dest, mode, site, accept string, h trafficRequestHeaders, isRSC bool, isExternalRef func() bool) bool {
	// C. Every real web browser UA carries Mozilla/ or Opera/.
	if (uaMask & uaFlagMozillaOrOpera) == 0 {
		return true
	}
	// D. Over HTTPS, modern non-WebView Chromium (Chrome/Edg >= 85, OPR >= 71) and Firefox >= 95
	// unconditionally emit the full Fetch Metadata triad (Sec-Fetch-Dest/Mode/Site); omitting
	// any part of the triad indicates a spoofed HTTP client.
	if h.isHTTPS && !hasFullSecFetch(dest, mode, site) && requiresHTTPSFetchMetadataWithFlags(ua, (uaMask&uaFlagInApp) != 0, (uaMask&uaFlagAndroid) != 0) {
		return true
	}
	// G0. Any non-empty Sec-Fetch-Site must be one of the four W3C Fetch Metadata values.
	if site != "" && !isValidSecFetchSite(site) {
		return true
	}
	// G1. Contradictory Fetch Metadata: document destination never pairs with non-navigate mode.
	if dest == "document" && mode != "" && mode != "navigate" {
		return true
	}
	// G2. Contradictory Fetch Metadata: same-origin never pairs with an external Referer.
	if site == "same-origin" && isExternalRef != nil && isExternalRef() {
		return true
	}
	// F. Document navigations (non-RSC) always advertise HTML in Accept.
	if !isRSC && dest == "document" && !acceptsHTML(accept) {
		return true
	}
	// E. Require Accept-Language unless the request carries a complete, valid browser document
	// navigation signature (preserving privacy/corporate proxies that strip Accept-Language
	// while still catching spoofed Safari/WebView/script clients lacking Fetch Metadata).
	if strings.TrimSpace(h.acceptLanguage) == "" {
		completeDocNav := !isRSC && dest == "document" && mode == "navigate" && isValidSecFetchSite(site) && acceptsHTML(accept)
		if !completeDocNav {
			return true
		}
	}
	return false
}

// requiresHTTPSFetchMetadata reports whether lowerUA claims a modern non-WebView Chromium or Firefox
// release that always sends Sec-Fetch-* headers over HTTPS. Safari, iOS browsers/WKWebView, Android
// WebView, WeChat/QQ/in-app browsers, and legacy releases are explicitly exempted.
func requiresHTTPSFetchMetadata(lowerUA string) bool {
	mask := inAppDFA.matchMask(lowerUA)
	return requiresHTTPSFetchMetadataWithFlags(lowerUA, (mask&uaFlagInApp) != 0, (mask&uaFlagAndroid) != 0)
}

func requiresHTTPSFetchMetadataWithFlags(ua string, inApp, hasAndroid bool) bool {
	if inApp {
		return false
	}
	// Android WebViews occasionally omit "; wv)" while retaining "Version/x.y" alongside "Chrome/".
	if hasAndroid && containsFoldASCII(ua, "version/") {
		return false
	}
	if v, ok := uaMajorVersion(ua, "chrome/"); ok && v >= 85 {
		return true
	}
	if v, ok := uaMajorVersion(ua, "edg/"); ok && v >= 85 {
		return true
	}
	if v, ok := uaMajorVersion(ua, "opr/"); ok && v >= 71 {
		return true
	}
	if v, ok := uaMajorVersion(ua, "firefox/"); ok && v >= 95 {
		return true
	}
	return false
}

func uaMajorVersion(ua, token string) (int, bool) {
	for off := 0; off < len(ua); {
		rel := indexFoldASCII(ua[off:], token)
		if rel < 0 {
			return 0, false
		}
		idx := off + rel
		off = idx + len(token)
		if idx > 0 {
			prev := ua[idx-1]
			if prev != ' ' && prev != ';' && prev != '(' && prev != '/' {
				continue
			}
		}
		rest := ua[off:]
		n := 0
		digits := 0
		for i := 0; i < len(rest); i++ {
			c := rest[i]
			if c < '0' || c > '9' {
				break
			}
			digits++
			if n < 10000 {
				n = n*10 + int(c-'0')
			}
		}
		if digits > 0 {
			return n, true
		}
	}
	return 0, false
}

func isAPIPath(lowerPath string) bool {
	for _, p := range apiExactOrPrefixes {
		if lowerPath == p || strings.HasPrefix(lowerPath, p+"/") {
			return true
		}
	}
	return false
}

func isAssetRulePath(lowerPath string) bool {
	if assetExactPaths[lowerPath] {
		return true
	}
	if strings.HasPrefix(lowerPath, "/sitemap") && strings.HasSuffix(lowerPath, ".xml") {
		return true
	}
	for _, p := range assetPathPrefixes {
		if strings.HasPrefix(lowerPath, p) {
			return true
		}
	}
	return false
}

func isAssetExtension(lowerPath string) bool {
	return assetExtensions[strings.ToLower(path.Ext(lowerPath))]
}

func isPrefetchRequest(h trafficRequestHeaders) bool {
	if strings.TrimSpace(h.nextRouterPrefetch) == "1" || strings.TrimSpace(h.nextRouterSegmentPrefetch) != "" {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(h.xMoz), "prefetch") {
		return true
	}
	if h.secPurpose != "" && (containsFoldASCII(h.secPurpose, "prefetch") || containsFoldASCII(h.secPurpose, "prerender")) {
		return true
	}
	if h.purpose != "" && (containsFoldASCII(h.purpose, "prefetch") || containsFoldASCII(h.purpose, "prerender")) {
		return true
	}
	return false
}

func prefixMax(s string, maxBytes int) string {
	if len(s) > maxBytes {
		return s[:maxBytes]
	}
	return s
}

func trimLowerASCII(s string) string {
	s = strings.TrimSpace(s)
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			return strings.ToLower(s)
		}
	}
	return s
}

// indexFoldASCII finds the first index of lowerNeedle (which must be lowercase ASCII) in s,
// matching ASCII letters case-insensitively with zero allocations.
func indexFoldASCII(s, lowerNeedle string) int {
	n := len(lowerNeedle)
	if n == 0 {
		return 0
	}
	if n > len(s) {
		return -1
	}
	c0 := lowerNeedle[0]
	c0Up := c0
	if c0 >= 'a' && c0 <= 'z' {
		c0Up = c0 - ('a' - 'A')
	}
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		b := s[i]
		if b != c0 && b != c0Up {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			sb := s[i+j]
			if sb >= 'A' && sb <= 'Z' {
				sb += 'a' - 'A'
			}
			if sb != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

func containsFoldASCII(s, lowerNeedle string) bool {
	return indexFoldASCII(s, lowerNeedle) >= 0
}

func lowerPrefix(s string, maxBytes int) string {
	if len(s) > maxBytes {
		s = s[:maxBytes]
	}
	return strings.ToLower(s)
}

func matchesAnySubstring(s string, needles []string) bool {
	for _, needle := range needles {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

var probeExactOrPrefixes = []string{
	"/.env",
	"/.git",
	"/.svn",
	"/.hg",
	"/.htaccess",
	"/.htpasswd",
	"/.ds_store",
	"/.aws",
	"/.ssh",
	"/wp-login",
	"/wp-admin",
	"/wp-includes",
	"/wp-content",
	"/wp-config",
	"/wordpress",
	"/xmlrpc.php",
	"/wlwmanifest.xml",
	"/phpmyadmin",
	"/pma",
	"/myadmin",
	"/adminer",
	"/cgi-bin",
	"/actuator",
	"/vendor/phpunit",
	"/eval-stdin.php",
	"/solr/admin",
	"/boaform",
	"/manager/html",
	"/server-status",
	"/server-info",
	"/debug/vars",
	"/autodiscover",
}

var probeTargets = []string{
	"\\",
	"etc/passwd",
	"win.ini",
	"boot.ini",
	"phpunit",
	"/.env",
	"/.git/",
}

var probeExtensions = map[string]bool{
	".php":   true,
	".phtml": true,
	".php5":  true,
	".asp":   true,
	".aspx":  true,
	".jsp":   true,
	".jspx":  true,
	".cgi":   true,
	".sql":   true,
	".swp":   true,
	".pem":   true,
	".key":   true,
	".env":   true,
}

// isProbePath identifies scanner/exploit probes. Callers must gate this on 4xx responses
// so legitimate PHP/WordPress apps returning 2xx/3xx/5xx are never quarantined as probes.
func isProbePath(rawPath, lowerCleanPath string) bool {
	if hasDotDotSegment(rawPath) || hasDotDotSegment(lowerCleanPath) {
		return true
	}
	for _, p := range probeExactOrPrefixes {
		if lowerCleanPath == p || strings.HasPrefix(lowerCleanPath, p+"/") || strings.HasPrefix(lowerCleanPath, p+".") {
			return true
		}
		if strings.HasSuffix(p, "/") && strings.HasPrefix(lowerCleanPath, p) {
			return true
		}
	}
	lowerRaw := strings.ToLower(rawPath)
	for _, sub := range probeTargets {
		if strings.Contains(lowerCleanPath, sub) || strings.Contains(lowerRaw, sub) {
			return true
		}
	}
	ext := strings.ToLower(path.Ext(lowerCleanPath))
	return probeExtensions[ext]
}

// hasDotDotSegment matches path segments equal to ".." or percent-encoded traversal forms,
// avoiding false positives on legitimate slugs like "/docs/v1..v2".
func hasDotDotSegment(p string) bool {
	if p == "" {
		return false
	}
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	for _, seg := range strings.Split(strings.ToLower(p), "/") {
		switch seg {
		case "..", "%2e%2e", ".%2e", "%2e.":
			return true
		}
		if strings.Contains(seg, "%2e%2e%2f") ||
			strings.Contains(seg, "%2e%2e%5c") ||
			strings.Contains(seg, "..%2f") ||
			strings.Contains(seg, "..%5c") ||
			strings.Contains(seg, "%2e.%2f") ||
			strings.Contains(seg, ".%2e%2f") ||
			strings.Contains(seg, "%252e%252e%252f") ||
			strings.Contains(seg, "%252e%252e%255c") {
			return true
		}
	}
	return false
}
