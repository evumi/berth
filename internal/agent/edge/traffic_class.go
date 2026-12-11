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

	// 2. Monitor User-Agent.
	uaPrefix := lowerPrefix(h.userAgent, maxUAMatchBytes)
	if uaPrefix != "" && matchesAnySubstring(uaPrefix, monitorUASubstrings) {
		return classMonitor
	}

	// 3. Explicit Bot User-Agent or headless Client Hint (empty User-Agent also counts as bot).
	if strings.TrimSpace(uaPrefix) == "" ||
		matchesAnySubstring(uaPrefix, botUASubstrings) ||
		hasGenericBotToken(uaPrefix) ||
		strings.Contains(lowerPrefix(h.secCHUA, maxUAMatchBytes), "headless") {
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

	dest := strings.ToLower(strings.TrimSpace(h.secFetchDest))
	mode := strings.ToLower(strings.TrimSpace(h.secFetchMode))
	site := strings.ToLower(strings.TrimSpace(h.secFetchSite))
	lowerAccept := strings.ToLower(h.accept)
	lowerCT := strings.ToLower(contentType)

	// 5. Next.js App Router client navigation (Rsc: 1).
	if strings.TrimSpace(h.rsc) == "1" && method == http.MethodGet {
		if isBrowserNavigationBot(uaPrefix, dest, mode, site, lowerAccept, h, true, extRef) {
			return classBot
		}
		if lowerCT != "" && !strings.Contains(lowerCT, "text/x-component") && !isHTMLContentType(lowerCT) {
			if isAPIContentType(lowerCT) {
				return classAPI
			}
			return classOther
		}
		return classPage
	}

	// 6. Browser Sec-Fetch-Dest / Sec-Fetch-Mode hints.
	switch dest {
	case "document":
		if isBrowserNavigationBot(uaPrefix, dest, mode, site, lowerAccept, h, false, extRef) {
			return classBot
		}
		// Direct downloads / feeds / APIs opened in a tab send Sec-Fetch-Dest: document
		// without returning HTML; keep them out of page views without mislabeling as bots.
		if lowerCT != "" && !isHTMLContentType(lowerCT) {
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
			if isBrowserNavigationBot(uaPrefix, dest, mode, site, lowerAccept, h, false, extRef) {
				return classBot
			}
			return classOther
		}
	}
	// Explicit non-navigation fetch (e.g. fetch('/page') with Sec-Fetch-Mode: cors/no-cors/same-origin)
	// must not fall through into top-level page views.
	if mode != "" && mode != "navigate" {
		if isAPIContentType(lowerCT) || strings.EqualFold(strings.TrimSpace(h.xRequestedWith), "XMLHttpRequest") {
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
		isHTML := isHTMLContentType(lowerCT)
		wantsHTML := acceptsHTML(lowerAccept)
		if isHTML || wantsHTML {
			if isBrowserNavigationBot(uaPrefix, dest, mode, site, lowerAccept, h, false, extRef) {
				return classBot
			}
			if method == http.MethodGet && isHTML && wantsHTML {
				return classPage
			}
		} else if h.isHTTPS && !hasFullSecFetch(dest, mode, site) && requiresHTTPSFetchMetadata(uaPrefix) &&
			!isAPIContentType(lowerCT) && !isAssetExtension(lowerCleanPath) {
			// Forged modern Chromium/Firefox UA over HTTPS missing Fetch Metadata on a non-HTML
			// response (e.g. text/plain 404, 301 redirect, or 403 WAF block).
			return classBot
		}
	}
	if isAPIContentType(lowerCT) || isXHR {
		return classAPI
	}
	if isAssetExtension(lowerCleanPath) {
		return classAsset
	}
	return classOther
}

// hasGenericBotToken matches generic "...bot/", "...bot;", and "...bot)" tokens while
// exempting known real consumer hardware/app tokens ending in "bot" (e.g. CUBOT Android
// phones and iRobot apps).
func hasGenericBotToken(lowerUA string) bool {
	for off := 0; off < len(lowerUA); {
		rel := strings.Index(lowerUA[off:], "bot")
		if rel < 0 {
			return false
		}
		idx := off + rel
		end := idx + 3
		off = end
		if end >= len(lowerUA) {
			return false
		}
		next := lowerUA[end]
		if next != '/' && next != ';' && next != ')' {
			continue
		}
		start := idx
		for start > 0 && lowerUA[start-1] >= 'a' && lowerUA[start-1] <= 'z' {
			start--
		}
		word := lowerUA[start:end]
		if word == "cubot" || word == "irobot" {
			continue
		}
		return true
	}
	return false
}

func isHTMLContentType(lowerCT string) bool {
	return strings.Contains(lowerCT, "text/html") || strings.Contains(lowerCT, "application/xhtml+xml")
}

func isAPIContentType(lowerCT string) bool {
	return strings.Contains(lowerCT, "application/json") ||
		strings.Contains(lowerCT, "+json") ||
		strings.Contains(lowerCT, "text/event-stream") ||
		strings.Contains(lowerCT, "application/grpc")
}

func acceptsHTML(lowerAccept string) bool {
	return strings.Contains(lowerAccept, "text/html") || strings.Contains(lowerAccept, "application/xhtml+xml")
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
func isBrowserNavigationBot(lowerUA, dest, mode, site, lowerAccept string, h trafficRequestHeaders, isRSC bool, isExternalRef func() bool) bool {
	// C. Every real web browser UA carries Mozilla/ or Opera/.
	if !strings.Contains(lowerUA, "mozilla/") && !strings.Contains(lowerUA, "opera/") {
		return true
	}
	// D. Over HTTPS, modern non-WebView Chromium (Chrome/Edg >= 85, OPR >= 71) and Firefox >= 95
	// unconditionally emit the full Fetch Metadata triad (Sec-Fetch-Dest/Mode/Site); omitting
	// any part of the triad indicates a spoofed HTTP client.
	if h.isHTTPS && requiresHTTPSFetchMetadata(lowerUA) && !hasFullSecFetch(dest, mode, site) {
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
	if !isRSC && dest == "document" && !acceptsHTML(lowerAccept) {
		return true
	}
	// E. Require Accept-Language unless the request carries a complete, valid browser document
	// navigation signature (preserving privacy/corporate proxies that strip Accept-Language
	// while still catching spoofed Safari/WebView/script clients lacking Fetch Metadata).
	if strings.TrimSpace(h.acceptLanguage) == "" {
		completeDocNav := !isRSC && dest == "document" && mode == "navigate" && isValidSecFetchSite(site) && acceptsHTML(lowerAccept)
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
	if matchesAnySubstring(lowerUA, inAppOrWebViewUASubstrings) {
		return false
	}
	// Android WebViews occasionally omit "; wv)" while retaining "Version/x.y" alongside "Chrome/".
	if strings.Contains(lowerUA, "android") && strings.Contains(lowerUA, "version/") {
		return false
	}
	if v, ok := uaMajorVersion(lowerUA, "chrome/"); ok && v >= 85 {
		return true
	}
	if v, ok := uaMajorVersion(lowerUA, "edg/"); ok && v >= 85 {
		return true
	}
	if v, ok := uaMajorVersion(lowerUA, "opr/"); ok && v >= 71 {
		return true
	}
	if v, ok := uaMajorVersion(lowerUA, "firefox/"); ok && v >= 95 {
		return true
	}
	return false
}

func uaMajorVersion(lowerUA, token string) (int, bool) {
	for off := 0; off < len(lowerUA); {
		rel := strings.Index(lowerUA[off:], token)
		if rel < 0 {
			return 0, false
		}
		idx := off + rel
		off = idx + len(token)
		if idx > 0 {
			prev := lowerUA[idx-1]
			if prev != ' ' && prev != ';' && prev != '(' && prev != '/' {
				continue
			}
		}
		rest := lowerUA[off:]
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
	for _, v := range []string{h.secPurpose, h.purpose} {
		if v == "" {
			continue
		}
		lv := strings.ToLower(v)
		if strings.Contains(lv, "prefetch") || strings.Contains(lv, "prerender") {
			return true
		}
	}
	return false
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
