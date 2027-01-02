package edge

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Which clients went for the same kind of thing in a project (core.WAFSighting). Each one alone
// may send two or three requests a day and never reach a level.

const (
	maxScanGroups       = 4096
	maxWaitingSightings = 1000 // for the panel
	// sightingRepeat is after how long a client that is still at it is told to the others again.
	sightingRepeat = 6 * time.Hour
)

type groupKey struct{ org, project, class string }

type scanGroups struct {
	mu      sync.Mutex
	groups  map[groupKey]map[netip.Addr]time.Time // when last told or heard of
	waiting []core.WAFSighting
}

// add notes a client and returns the size of its group. fresh: the other nodes should hear of it.
func (g *scanGroups) add(k groupKey, client netip.Addr, at, now time.Time) (size int, fresh bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.groups == nil {
		g.groups = map[groupKey]map[netip.Addr]time.Time{}
	}
	cs := g.groups[k]
	if cs == nil {
		if len(g.groups) >= maxScanGroups {
			return 0, false
		}
		cs = map[netip.Addr]time.Time{}
		g.groups[k] = cs
	}
	last, known := cs[client]
	fresh = !known || at.Sub(last) >= sightingRepeat
	if fresh && !known && len(cs) >= core.WAFMaxGroupClients {
		var oldest netip.Addr
		for c, t := range cs {
			if !oldest.IsValid() || t.Before(cs[oldest]) {
				oldest = c
			}
		}
		if now.Sub(cs[oldest]) >= core.WAFGroupWindow {
			delete(cs, oldest)
		} else {
			// Full: one more changes nothing here or on any other node.
			fresh = false
		}
	}
	if fresh {
		cs[client] = at
	}
	for _, t := range cs {
		if now.Sub(t) < core.WAFGroupWindow {
			size++
		}
	}
	return size, fresh
}

func (g *scanGroups) tell(rs ...core.WAFSighting) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.waiting = append(g.waiting, rs...)
	g.waiting = g.waiting[max(len(g.waiting)-maxWaitingSightings, 0):]
}

func (g *scanGroups) take(limit int) []core.WAFSighting {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := min(len(g.waiting), limit)
	out := g.waiting[:n:n]
	if g.waiting = g.waiting[n:]; len(g.waiting) == 0 {
		g.waiting = nil
	}
	return out
}

func (g *scanGroups) sweep(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k, cs := range g.groups {
		for c, t := range cs {
			if now.Sub(t) >= core.WAFGroupWindow {
				delete(cs, c)
			}
		}
		if len(cs) == 0 {
			delete(g.groups, k)
		}
	}
}

// seen notes what a client went for and reports whether enough others did the same.
func (s *Server) seen(h *hostDetect, e *hostEntry, client netip.Addr, class string) bool {
	if class == "" {
		return false
	}
	now := s.cfg.Now()
	size, fresh := s.detect.groups.add(groupKey{h.org, h.ProjectID, class}, client, now, now)
	if fresh {
		s.detect.groups.tell(core.WAFSighting{OrgID: h.org, ProjectID: h.ProjectID, EnvironmentID: h.scope.env, Host: e.cfg.GetHost(), Class: class,
			Client: core.WAFClientText(core.WAFBanPrefix(client)), At: now.UTC()})
		// It goes with the next report. Sent at once, a scan from many addresses would make every
		// probe a message to the panel and from there to every node.
	}
	return size >= h.GroupClients
}

// ApplySightings counts clients other nodes saw. Repeating it changes nothing.
func (s *Server) ApplySightings(b []byte) error {
	if len(b) > core.WAFMaxSightingBytes {
		return errors.New("too many sightings")
	}
	var rs []core.WAFSighting
	if err := json.Unmarshal(b, &rs); err != nil {
		return fmt.Errorf("sightings: %w", err)
	}
	t, now := s.tab.Load(), s.cfg.Now()
	for _, r := range rs {
		e := t.hosts[strings.ToLower(r.Host)]
		if e == nil || e.detect == nil || e.detect.org != r.OrgID || e.detect.ProjectID != r.ProjectID {
			continue
		}
		if r.Class == core.WAFScanTally {
			s.addTally(e, r, now)
			continue
		}
		if !r.Valid(now) {
			continue
		}
		if p, err := core.ParseWAFClient(r.Client); err == nil {
			s.detect.groups.add(groupKey{r.OrgID, r.ProjectID, r.Class}, p.Addr(), r.At, now)
		}
	}
	return nil
}

var secretFiles = []string{"/.env", "/.git", "/.svn", "/.hg", "/.htaccess", "/.htpasswd", "/.ds_store", "/.aws", "/.ssh", "/wp-config", "etc/passwd", "win.ini", "boot.ini"}

// probeClass says what a path isProbePath knows is after.
func probeClass(rawPath, lowerCleanPath string) string {
	if hasDotDotSegment(rawPath) || hasDotDotSegment(lowerCleanPath) {
		return core.WAFScanFiles
	}
	for _, f := range secretFiles {
		if strings.Contains(lowerCleanPath, f) {
			return core.WAFScanFiles
		}
	}
	switch path.Ext(lowerCleanPath) {
	case ".sql", ".swp", ".pem", ".key", ".env":
		return core.WAFScanFiles
	}
	return core.WAFScanPanels
}
