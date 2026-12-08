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
	userAgent          string
	secFetchDest       string
	secPurpose         string
	purpose            string
	xMoz               string
	nextRouterPrefetch string
	rsc                string
	accept             string
	xRequestedWith     string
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
	"sogou",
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
	"whatsapp",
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
	"headlesschrome",
	"phantomjs",
	"puppeteer",
	"playwright",
	"selenium",
	"webdriver",
	"curl/",
	"wget/",
	"python-requests",
	"python-urllib",
	"httpx/",
	"aiohttp",
	"go-http-client",
	"java/",
	"okhttp",
	"apache-httpclient",
	"libwww-perl",
	"lwp-trivial",
	"node-fetch",
	"undici",
	"axios/",
	"got (",
	"guzzlehttp",
	"postmanruntime",
	"insomnia/",
	"httpie/",
	"k6/",
	"wrk/",
	"hey/",
	"apachebench",
	"nuclei",
	"nikto",
	"sqlmap",
	"zgrab",
	"masscan",
	"nmap",
	"censys",
	"shodan",
	"internetmeasurement",
	"crawler",
	"spider",
	"scraper",
	"bot/",
	"bot;",
	"bot)",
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
func classifyTrafficRequest(lowerCleanPath, method, contentType string, h trafficRequestHeaders) trafficClass {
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

	// 3. Bot User-Agent (empty User-Agent also counts as bot).
	if strings.TrimSpace(uaPrefix) == "" || matchesAnySubstring(uaPrefix, botUASubstrings) {
		return classBot
	}

	// 4. Prefetch / prerender hints.
	if isPrefetchRequest(h) {
		return classPrefetch
	}

	// 5. Next.js App Router client navigation (Rsc: 1).
	if strings.TrimSpace(h.rsc) == "1" {
		return classPage
	}

	// 6. Browser Sec-Fetch-Dest hint.
	switch strings.ToLower(strings.TrimSpace(h.secFetchDest)) {
	case "document":
		return classPage
	case "empty":
		return classAPI
	default:
		if dest := strings.ToLower(strings.TrimSpace(h.secFetchDest)); dest != "" && secFetchAssetDests[dest] {
			return classAsset
		}
	}

	// 7. Fallback based on response Content-Type, Accept, XHR header, and asset extension.
	lowerCT := strings.ToLower(contentType)
	lowerAccept := strings.ToLower(h.accept)
	if method == http.MethodGet && strings.Contains(lowerCT, "text/html") && strings.Contains(lowerAccept, "text/html") {
		return classPage
	}
	if strings.Contains(lowerCT, "application/json") ||
		strings.Contains(lowerCT, "+json") ||
		strings.Contains(lowerCT, "text/event-stream") ||
		strings.Contains(lowerCT, "application/grpc") ||
		strings.EqualFold(strings.TrimSpace(h.xRequestedWith), "XMLHttpRequest") {
		return classAPI
	}
	if isAssetExtension(lowerCleanPath) {
		return classAsset
	}
	return classOther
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
	if strings.TrimSpace(h.nextRouterPrefetch) == "1" {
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
