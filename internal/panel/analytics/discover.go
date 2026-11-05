package analytics

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/outbound"
)

const (
	discoverPageLimit      = 512 << 10
	discoverPageTimeout    = 5 * time.Second
	discoverRedirects      = 2
	discoverInterval       = time.Minute
	discoverStaleAfter     = 24 * time.Hour
	discoverMaxCandidate   = 8
	discoverSource         = "script_tag"
	problemPageUnreachable = "page_unreachable"
)

// DiscoverRequest checks the production page of a service for a tracker the site installed itself.
// DataDomain is the production domain the panel decided; it is the only page that is fetched.
type DiscoverRequest struct {
	OrgID         string
	ServiceID     string
	EnvironmentID string
	DataDomain    string
}

// Discover fetches the production page and records the verified Evumi trackers found on it. It is
// limited to one run a minute per service; a failed fetch is recorded as a problem, not an error.
func (s *Service) Discover(ctx context.Context, req DiscoverRequest) error {
	if !s.allowDiscover(req.OrgID + "/" + req.ServiceID + "/" + req.EnvironmentID) {
		return ErrRateLimited
	}
	return s.discoverSite(ctx, req)
}

func (s *Service) allowDiscover(key string) bool {
	s.discoverMu.Lock()
	defer s.discoverMu.Unlock()
	now := s.now()
	if last, ok := s.discoverAt[key]; ok && now.Sub(last) < discoverInterval {
		return false
	}
	if s.discoverAt == nil {
		s.discoverAt = map[string]time.Time{}
	}
	s.discoverAt[key] = now
	return true
}

// discoverInBackground runs a discovery for a service whose last check is missing or older than a
// day. The state request does not wait for it.
func (s *Service) discoverInBackground(ctx context.Context, req StateRequest, d *core.AnalyticsDiscovery) {
	if req.DataDomain == "" || (d != nil && !d.CheckedAt.IsZero() && s.now().Sub(d.CheckedAt) < discoverStaleAfter) {
		return
	}
	dr := DiscoverRequest{OrgID: req.OrgID, ServiceID: req.ServiceID, EnvironmentID: req.EnvironmentID, DataDomain: req.DataDomain}
	go func() {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = s.discoverSite(bg, dr)
	}()
}

func (s *Service) discoverSite(ctx context.Context, req DiscoverRequest) error {
	cands, problem := s.findCandidates(ctx, req.DataDomain)
	raw, err := json.Marshal(cands)
	if err != nil {
		return err
	}
	return s.cfg.Store.Org(req.OrgID).PutAnalyticsDiscovery(ctx, &core.AnalyticsDiscovery{
		OrgID:          req.OrgID,
		ServiceID:      req.ServiceID,
		EnvironmentID:  req.EnvironmentID,
		CandidatesJSON: string(raw),
		CheckedAt:      s.now(),
		ProblemCode:    problem,
	})
}

func (s *Service) findCandidates(ctx context.Context, host string) ([]storedCandidate, string) {
	out := []storedCandidate{}
	page, base, err := s.fetchPage(ctx, host)
	if err != nil {
		return out, problemPageUnreachable
	}
	ctx, cancel := context.WithTimeout(ctx, discoverPageTimeout)
	defer cancel()
	for _, t := range scanTrackers(page, base) {
		if len(out) == discoverMaxCandidate {
			break
		}
		if !s.verifiedEvumi(ctx, t.origin) {
			continue
		}
		out = append(out, storedCandidate{URL: t.origin, DataDomain: t.dataDomain, Source: discoverSource})
	}
	return out, ""
}

// fetchPage reads the production domain's HTML through Berth's own ingress, following at most
// discoverRedirects redirects to the same host.
func (s *Service) fetchPage(ctx context.Context, host string) ([]byte, *url.URL, error) {
	if s.cfg.Ingress == nil {
		return nil, nil, ErrProviderUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, discoverPageTimeout)
	defer cancel()
	u := &url.URL{Scheme: "https", Host: host, Path: "/"}
	for hop := 0; ; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Accept", "text/html")
		resp, err := s.cfg.Ingress.Do(req)
		if err != nil {
			return nil, nil, err
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := resp.Header.Get("Location")
			_ = resp.Body.Close()
			next, err := u.Parse(loc)
			if hop >= discoverRedirects || err != nil || next.Scheme != "https" || next.Host != host {
				return nil, nil, fmt.Errorf("discovery redirect not followed: status %d", resp.StatusCode)
			}
			u = next
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
			return nil, nil, fmt.Errorf("discovery page status %d", resp.StatusCode)
		}
		b, err := outbound.ReadLimited(resp.Body, discoverPageLimit)
		return b, u, err
	}
}

// verifiedEvumi reports whether an origin serves an Evumi discovery document for itself.
func (s *Service) verifiedEvumi(ctx context.Context, origin string) bool {
	var doc discovery
	if err := s.getJSON(ctx, s.cfg.Outbound, origin+"/.well-known/evumi", &doc); err != nil {
		return false
	}
	app, err := normalizeOrigin(doc.AppURL)
	return err == nil && doc.InstanceID != "" && app == origin
}

type tracker struct {
	origin     string
	dataDomain *string
}

// scanTrackers lists the Evumi trackers a page carries: script tags with data-domain, and the
// evumi-site meta tag. Each yields the origin of its API or script and the domain it reports for.
func scanTrackers(page []byte, base *url.URL) []tracker {
	var out []tracker
	seen := map[string]bool{}
	add := func(ref string, dd string) {
		origin, err := originOf(base, ref)
		if err != nil || dd == "" {
			return
		}
		key := origin + " " + dd
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, tracker{origin: origin, dataDomain: nullableString(dd)})
	}
	z := html.NewTokenizer(bytes.NewReader(page))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return out
		case html.StartTagToken, html.SelfClosingTagToken:
			name, more := z.TagName()
			attrs := tagAttrs(z, more)
			switch string(name) {
			case "script":
				// data-berth marks the tag edge injects; only a tracker the site installed counts.
				if _, injected := attrs["data-berth"]; injected {
					continue
				}
				if dd, ok := attrs["data-domain"]; ok {
					ref := attrs["data-api"]
					if ref == "" {
						ref = attrs["src"]
					}
					add(ref, dd)
				}
			case "meta":
				if attrs["name"] == "evumi-site" {
					domain, api := parseSiteMeta(attrs["content"])
					add(api, domain)
				}
			}
		}
	}
}

func tagAttrs(z *html.Tokenizer, more bool) map[string]string {
	m := map[string]string{}
	for more {
		var k, v []byte
		k, v, more = z.TagAttr()
		m[strings.ToLower(string(k))] = string(v)
	}
	return m
}

// parseSiteMeta reads `domain=…; api=…`.
func parseSiteMeta(content string) (domain, api string) {
	for _, part := range strings.Split(content, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "domain":
			domain = strings.TrimSpace(v)
		case "api":
			api = strings.TrimSpace(v)
		}
	}
	return domain, api
}

func originOf(base *url.URL, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("empty reference")
	}
	r, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	return normalizeOrigin(base.ResolveReference(r).String())
}
