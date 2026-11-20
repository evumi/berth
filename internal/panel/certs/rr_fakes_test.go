package certs

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeDNS is an in-memory provider API behind an httptest server.
type fakeDNS interface {
	creds() DNSCredentials
	// values are the stored values of the RRset (or the records) of full name and type.
	values(name, typ string) []string
	seed(name, typ string, values ...string)
	addZone(name string)
	calls() []string
}

const (
	fakeToken  = "tok-SECRET-0123456789"
	fakeKeyID  = "AKIDSECRETEXAMPLE"
	fakeKeySec = "sekrit/key+material"
)

const fakePage = 2 // every list endpoint pages by 2 so pagination is always exercised

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// DigitalOcean.

type fakeDO struct {
	mu      sync.Mutex
	srv     *httptest.Server
	zones   []string
	recs    []doFakeRec
	nextID  int64
	log     []string
	wantTok string
}

type doFakeRec struct {
	id             int64
	zone, rel, typ string
	data           string
	ttl            int
}

func newFakeDO(t *testing.T) *fakeDO {
	f := &fakeDO{nextID: 100, wantTok: fakeToken}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	old := doAPIBase
	doAPIBase = f.srv.URL
	t.Cleanup(func() { doAPIBase = old })
	return f
}

func (f *fakeDO) creds() DNSCredentials {
	return DNSCredentials{Kind: "digitalocean", Token: fakeToken}
}
func (f *fakeDO) addZone(n string) { f.zones = append(f.zones, n) }
func (f *fakeDO) calls() []string  { return f.log }
func (f *fakeDO) rel(zone, name string) string {
	if name == zone {
		return "@"
	}
	return strings.TrimSuffix(name, "."+zone)
}
func (f *fakeDO) zoneOf(name string) string {
	best := ""
	for _, z := range f.zones {
		if (name == z || strings.HasSuffix(name, "."+z)) && len(z) > len(best) {
			best = z
		}
	}
	return best
}
func (f *fakeDO) seed(name, typ string, values ...string) {
	z := f.zoneOf(name)
	for _, v := range values {
		f.nextID++
		f.recs = append(f.recs, doFakeRec{id: f.nextID, zone: z, rel: f.rel(z, name), typ: typ, data: v, ttl: 3600})
	}
}
func (f *fakeDO) values(name, typ string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	z := f.zoneOf(name)
	var out []string
	for _, r := range f.recs {
		if r.zone == z && r.rel == f.rel(z, name) && r.typ == typ {
			out = append(out, r.data)
		}
	}
	return out
}

func (f *fakeDO) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, r.Method+" "+r.URL.Path)
	if r.Header.Get("Authorization") != "Bearer "+f.wantTok {
		writeJSON(w, 401, map[string]string{"id": "unauthorized", "message": "echo " + r.Header.Get("Authorization")})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // v2 domains [zone [records [id]]]
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	pageOf := func(n int) (lo, hi int, next string) {
		lo, hi = (page-1)*fakePage, page*fakePage
		if lo > n {
			lo = n
		}
		if hi >= n {
			hi = n
		} else {
			next = "https://api.example/next"
		}
		return
	}
	links := func(next string) map[string]any { return map[string]any{"pages": map[string]string{"next": next}} }
	if len(parts) == 2 && r.Method == "GET" {
		lo, hi, next := pageOf(len(f.zones))
		var ds []map[string]string
		for _, z := range f.zones[lo:hi] {
			ds = append(ds, map[string]string{"name": z})
		}
		writeJSON(w, 200, map[string]any{"domains": ds, "links": links(next)})
		return
	}
	if len(parts) < 4 || parts[3] != "records" {
		writeJSON(w, 404, map[string]string{"id": "not_found"})
		return
	}
	zone := parts[2]
	known := false
	for _, z := range f.zones {
		known = known || z == zone
	}
	if !known {
		writeJSON(w, 404, map[string]string{"id": "not_found", "message": "no " + zone})
		return
	}
	switch {
	case len(parts) == 4 && r.Method == "GET":
		var match []doFakeRec
		for _, rc := range f.recs {
			if rc.zone != zone {
				continue
			}
			if n := r.URL.Query().Get("name"); n != "" && n != fullName(zone, rc.rel) {
				continue
			}
			if t := r.URL.Query().Get("type"); t != "" && t != rc.typ {
				continue
			}
			match = append(match, rc)
		}
		lo, hi, next := pageOf(len(match))
		var rows []map[string]any
		for _, m := range match[lo:hi] {
			rows = append(rows, map[string]any{"id": m.id, "type": m.typ, "name": m.rel, "data": m.data, "ttl": m.ttl})
		}
		writeJSON(w, 200, map[string]any{"domain_records": rows, "links": links(next)})
	case len(parts) == 4 && r.Method == "POST":
		var b struct {
			Type, Name, Data string
			TTL              int
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &b)
		f.nextID++
		f.recs = append(f.recs, doFakeRec{id: f.nextID, zone: zone, rel: b.Name, typ: b.Type, data: b.Data, ttl: b.TTL})
		writeJSON(w, 201, map[string]any{"domain_record": map[string]any{"id": f.nextID}})
	case len(parts) == 5 && r.Method == "DELETE":
		id, _ := strconv.ParseInt(parts[4], 10, 64)
		for i, rc := range f.recs {
			if rc.id == id && rc.zone == zone {
				f.recs = append(f.recs[:i], f.recs[i+1:]...)
				w.WriteHeader(204)
				return
			}
		}
		writeJSON(w, 404, map[string]string{"id": "not_found"})
	default:
		writeJSON(w, 405, nil)
	}
}

// Hetzner Cloud.

type fakeHZ struct {
	mu      sync.Mutex
	srv     *httptest.Server
	zones   []string
	sets    map[string]*hzFakeSet // zone|rel|type
	log     []string
	ttls    map[string]int
	running int // actions answer "running" this many polls
}

type hzFakeSet struct {
	zone, rel, typ string
	ttl            int
	values         []string
}

func newFakeHZ(t *testing.T) *fakeHZ {
	f := &fakeHZ{sets: map[string]*hzFakeSet{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	old := hetznerAPIBase
	hetznerAPIBase = f.srv.URL + "/v1"
	t.Cleanup(func() { hetznerAPIBase = old })
	return f
}

func (f *fakeHZ) creds() DNSCredentials { return DNSCredentials{Kind: "hetzner", Token: fakeToken} }
func (f *fakeHZ) addZone(n string)      { f.zones = append(f.zones, n) }
func (f *fakeHZ) calls() []string       { return f.log }
func (f *fakeHZ) zoneOf(name string) string {
	best := ""
	for _, z := range f.zones {
		if (name == z || strings.HasSuffix(name, "."+z)) && len(z) > len(best) {
			best = z
		}
	}
	return best
}
func (f *fakeHZ) relOf(z, name string) string {
	if name == z {
		return "@"
	}
	return strings.TrimSuffix(name, "."+z)
}
func (f *fakeHZ) seed(name, typ string, values ...string) {
	z := f.zoneOf(name)
	rel := f.relOf(z, name)
	f.sets[z+"|"+rel+"|"+typ] = &hzFakeSet{zone: z, rel: rel, typ: typ, ttl: 3600, values: values}
}
func (f *fakeHZ) values(name, typ string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	z := f.zoneOf(name)
	if s := f.sets[z+"|"+f.relOf(z, name)+"|"+typ]; s != nil {
		return s.values
	}
	return nil
}

func hzErr(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": "secret echo " + fakeToken}})
}

func (f *fakeHZ) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, r.Method+" "+r.URL.Path)
	if r.Header.Get("Authorization") != "Bearer "+fakeToken {
		hzErr(w, 401, "unauthorized")
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1"), "/"), "/")
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	meta := func(n int) (int, int, map[string]any) {
		lo, hi := (page-1)*fakePage, page*fakePage
		if lo > n {
			lo = n
		}
		var next any
		if hi >= n {
			hi = n
		} else {
			next = page + 1
		}
		return lo, hi, map[string]any{"pagination": map[string]any{"page": page, "next_page": next}}
	}
	switch {
	case len(parts) == 1 && parts[0] == "zones":
		lo, hi, m := meta(len(f.zones))
		var zs []map[string]any
		for _, z := range f.zones[lo:hi] {
			zs = append(zs, map[string]any{"id": 1, "name": z})
		}
		writeJSON(w, 200, map[string]any{"zones": zs, "meta": m})
		return
	case len(parts) == 2 && parts[0] == "actions":
		st := "success"
		if f.running > 0 {
			f.running--
			st = "running"
		}
		writeJSON(w, 200, map[string]any{"action": map[string]any{"id": 7, "status": st}})
		return
	}
	if len(parts) < 3 || parts[0] != "zones" || parts[2] != "rrsets" {
		hzErr(w, 404, "not_found")
		return
	}
	zone := parts[1]
	known := false
	for _, z := range f.zones {
		known = known || z == zone
	}
	if !known {
		hzErr(w, 404, "not_found")
		return
	}
	setJSON := func(s *hzFakeSet) map[string]any {
		var recs []map[string]string
		for _, v := range s.values {
			recs = append(recs, map[string]string{"value": v})
		}
		return map[string]any{"name": s.rel, "type": s.typ, "ttl": s.ttl, "records": recs}
	}
	action := func() {
		st := "success"
		if f.running > 0 {
			st = "running"
		}
		writeJSON(w, 201, map[string]any{"action": map[string]any{"id": 7, "status": st}})
	}
	switch {
	case len(parts) == 3 && r.Method == "GET":
		var match []*hzFakeSet
		keys := make([]string, 0, len(f.sets))
		for k := range f.sets {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s := f.sets[k]
			if s.zone != zone || (r.URL.Query().Get("name") != "" && r.URL.Query().Get("name") != s.rel) || (r.URL.Query().Get("type") != "" && r.URL.Query().Get("type") != s.typ) {
				continue
			}
			match = append(match, s)
		}
		lo, hi, m := meta(len(match))
		var rows []map[string]any
		for _, s := range match[lo:hi] {
			rows = append(rows, setJSON(s))
		}
		writeJSON(w, 200, map[string]any{"rrsets": rows, "meta": m})
	case len(parts) == 5 && r.Method == "GET":
		s := f.sets[zone+"|"+parts[3]+"|"+parts[4]]
		if s == nil {
			hzErr(w, 404, "not_found")
			return
		}
		writeJSON(w, 200, map[string]any{"rrset": setJSON(s)})
	case len(parts) == 5 && r.Method == "DELETE":
		k := zone + "|" + parts[3] + "|" + parts[4]
		if f.sets[k] == nil {
			hzErr(w, 404, "not_found")
			return
		}
		delete(f.sets, k)
		action()
	case len(parts) == 7 && r.Method == "POST":
		var b struct {
			TTL     int
			Records []struct{ Value string }
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &b)
		k := zone + "|" + parts[3] + "|" + parts[4]
		s := f.sets[k]
		switch parts[6] {
		case "add_records":
			if s == nil {
				s = &hzFakeSet{zone: zone, rel: parts[3], typ: parts[4], ttl: b.TTL}
				f.sets[k] = s
			}
			for _, x := range b.Records {
				s.values = append(s.values, x.Value)
			}
		case "remove_records":
			if s == nil {
				hzErr(w, 404, "not_found")
				return
			}
			var keep []string
			for _, v := range s.values {
				drop := false
				for _, x := range b.Records {
					drop = drop || x.Value == v
				}
				if !drop {
					keep = append(keep, v)
				}
			}
			s.values = keep
			if len(keep) == 0 {
				delete(f.sets, k)
			}
		}
		action()
	default:
		hzErr(w, 405, "method_not_allowed")
	}
}

// Route 53.

type fakeR53 struct {
	mu    sync.Mutex
	srv   *httptest.Server
	zones []r53FakeZone
	sets  []*r53FakeSet
	log   []string
}

type r53FakeZone struct {
	id, name string
	private  bool
}

type r53FakeSet struct {
	zid, name, typ string
	ttl            int64
	values         []string
	alias          bool
}

func newFakeR53(t *testing.T) *fakeR53 {
	f := &fakeR53{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	old := route53BaseEndpoint
	route53BaseEndpoint = f.srv.URL
	t.Cleanup(func() { route53BaseEndpoint = old })
	return f
}

func (f *fakeR53) creds() DNSCredentials {
	return DNSCredentials{Kind: "route53", KeyID: fakeKeyID, KeySecret: fakeKeySec}
}
func (f *fakeR53) calls() []string { return f.log }
func (f *fakeR53) addZone(n string) {
	f.zones = append(f.zones, r53FakeZone{id: "Z" + strconv.Itoa(len(f.zones)+1), name: n + "."})
}
func (f *fakeR53) addPrivate(n string) {
	f.zones = append(f.zones, r53FakeZone{id: "ZP" + strconv.Itoa(len(f.zones)+1), name: n + ".", private: true})
}
func (f *fakeR53) zoneOf(name string) string {
	best, id := "", ""
	for _, z := range f.zones {
		n := strings.TrimSuffix(z.name, ".")
		if !z.private && (name == n || strings.HasSuffix(name, "."+n)) && len(n) > len(best) {
			best, id = n, z.id
		}
	}
	return id
}
func (f *fakeR53) seed(name, typ string, values ...string) {
	f.sets = append(f.sets, &r53FakeSet{zid: f.zoneOf(name), name: name + ".", typ: typ, ttl: 300, values: values})
}
func (f *fakeR53) find(name, typ string) *r53FakeSet {
	for _, s := range f.sets {
		if s.name == name+"." && s.typ == typ && s.zid == f.zoneOf(name) {
			return s
		}
	}
	return nil
}
func (f *fakeR53) values(name, typ string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.find(name, typ); s != nil {
		return s.values
	}
	return nil
}

func r53Err(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<ErrorResponse xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><Error><Type>Sender</Type><Code>%s</Code><Message>echo %s</Message></Error><RequestId>r</RequestId></ErrorResponse>`, code, fakeKeySec)
}

func (f *fakeR53) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, r.Method+" "+r.URL.Path)
	if !strings.Contains(r.Header.Get("Authorization"), "Credential="+fakeKeyID+"/") {
		r53Err(w, 403, "InvalidClientTokenId")
		return
	}
	if f.denyAll() {
		r53Err(w, 403, "AccessDenied")
		return
	}
	w.Header().Set("Content-Type", "text/xml")
	const ns = ` xmlns="https://route53.amazonaws.com/doc/2013-04-01/"`
	zoneXML := func(z r53FakeZone) string {
		return fmt.Sprintf(`<HostedZone><Id>/hostedzone/%s</Id><Name>%s</Name><CallerReference>c</CallerReference><Config><PrivateZone>%v</PrivateZone></Config></HostedZone>`, z.id, z.name, z.private)
	}
	q := r.URL.Query()
	p := strings.Trim(r.URL.Path, "/") // 2013-04-01/hostedzone...
	switch {
	case p == "2013-04-01/hostedzone" && r.Method == "GET":
		start, _ := strconv.Atoi(q.Get("marker"))
		end := min(start+fakePage, len(f.zones))
		fmt.Fprintf(w, `<ListHostedZonesResponse%s><HostedZones>`, ns)
		for _, z := range f.zones[start:end] {
			fmt.Fprint(w, zoneXML(z))
		}
		fmt.Fprintf(w, `</HostedZones><Marker>%s</Marker><IsTruncated>%v</IsTruncated>`, q.Get("marker"), end < len(f.zones))
		if end < len(f.zones) {
			fmt.Fprintf(w, `<NextMarker>%d</NextMarker>`, end)
		}
		fmt.Fprint(w, `<MaxItems>100</MaxItems></ListHostedZonesResponse>`)
	case p == "2013-04-01/hostedzonesbyname" && r.Method == "GET":
		want := strings.ToLower(q.Get("dnsname"))
		var match []r53FakeZone
		for _, z := range f.zones {
			if z.name >= want+"." || z.name >= want {
				match = append(match, z)
			}
		}
		sort.SliceStable(match, func(i, j int) bool { return match[i].name < match[j].name })
		if hz := q.Get("hostedzoneid"); hz != "" {
			for i, z := range match {
				if z.id == hz {
					match = match[i:]
					break
				}
			}
		}
		end := min(1, len(match)) // one per page: forces the walk over the same-named private zone
		fmt.Fprintf(w, `<ListHostedZonesByNameResponse%s><HostedZones>`, ns)
		for _, z := range match[:end] {
			fmt.Fprint(w, zoneXML(z))
		}
		fmt.Fprintf(w, `</HostedZones><IsTruncated>%v</IsTruncated>`, end < len(match))
		if end < len(match) {
			fmt.Fprintf(w, `<NextDNSName>%s</NextDNSName><NextHostedZoneId>%s</NextHostedZoneId>`, match[end].name, match[end].id)
		}
		fmt.Fprint(w, `<MaxItems>1</MaxItems></ListHostedZonesByNameResponse>`)
	case strings.HasPrefix(p, "2013-04-01/hostedzone/") && strings.HasSuffix(p, "/rrset") && r.Method == "GET":
		zid := strings.Split(p, "/")[2]
		known := false
		for _, z := range f.zones {
			known = known || z.id == zid
		}
		if !known {
			r53Err(w, 404, "NoSuchHostedZone")
			return
		}
		var all []*r53FakeSet
		for _, s := range f.sets {
			if s.zid == zid {
				all = append(all, s)
			}
		}
		sort.SliceStable(all, func(i, j int) bool {
			if all[i].name != all[j].name {
				return all[i].name < all[j].name
			}
			return all[i].typ < all[j].typ
		})
		sn, st := strings.TrimSuffix(strings.ToLower(q.Get("name")), "."), q.Get("type")
		var rest []*r53FakeSet
		for _, s := range all {
			sname := strings.TrimSuffix(s.name, ".")
			if sn == "" || sname > sn || (sname == sn && s.typ >= st) {
				rest = append(rest, s)
			}
		}
		n := min(fakePage, len(rest))
		if mi, _ := strconv.Atoi(q.Get("maxitems")); mi > 0 && mi < n {
			n = mi
		}
		fmt.Fprintf(w, `<ListResourceRecordSetsResponse%s><ResourceRecordSets>`, ns)
		for _, s := range rest[:n] {
			fmt.Fprintf(w, `<ResourceRecordSet><Name>%s</Name><Type>%s</Type>`, strings.ReplaceAll(s.name, "*", `\052`), s.typ)
			if s.alias {
				fmt.Fprint(w, `<AliasTarget><HostedZoneId>Z</HostedZoneId><DNSName>x.</DNSName><EvaluateTargetHealth>false</EvaluateTargetHealth></AliasTarget>`)
			} else {
				fmt.Fprintf(w, `<TTL>%d</TTL><ResourceRecords>`, s.ttl)
				for _, v := range s.values {
					fmt.Fprintf(w, `<ResourceRecord><Value>%s</Value></ResourceRecord>`, v)
				}
				fmt.Fprint(w, `</ResourceRecords>`)
			}
			fmt.Fprint(w, `</ResourceRecordSet>`)
		}
		fmt.Fprintf(w, `</ResourceRecordSets><IsTruncated>%v</IsTruncated>`, n < len(rest))
		if n < len(rest) {
			fmt.Fprintf(w, `<NextRecordName>%s</NextRecordName><NextRecordType>%s</NextRecordType>`, rest[n].name, rest[n].typ)
		}
		fmt.Fprint(w, `<MaxItems>1</MaxItems></ListResourceRecordSetsResponse>`)
	case strings.HasPrefix(p, "2013-04-01/hostedzone/") && strings.HasSuffix(p, "/rrset") && r.Method == "POST":
		zid := strings.Split(p, "/")[2]
		var req struct {
			Changes []struct {
				Action string `xml:"Action"`
				Set    struct {
					Name   string   `xml:"Name"`
					Type   string   `xml:"Type"`
					TTL    int64    `xml:"TTL"`
					Values []string `xml:"ResourceRecords>ResourceRecord>Value"`
				} `xml:"ResourceRecordSet"`
			} `xml:"ChangeBatch>Changes>Change"`
		}
		raw, _ := io.ReadAll(r.Body)
		if xml.Unmarshal(raw, &req) != nil || len(req.Changes) != 1 {
			r53Err(w, 400, "MalformedInput")
			return
		}
		c := req.Changes[0]
		name := strings.ToLower(c.Set.Name)
		if !strings.HasSuffix(name, ".") {
			name += "."
		}
		var existing *r53FakeSet
		idx := -1
		for i, s := range f.sets {
			if s.zid == zid && s.name == name && s.typ == c.Set.Type {
				existing, idx = s, i
			}
		}
		switch c.Action {
		case "UPSERT":
			if existing != nil {
				existing.values, existing.ttl = c.Set.Values, c.Set.TTL
			} else {
				f.sets = append(f.sets, &r53FakeSet{zid: zid, name: name, typ: c.Set.Type, ttl: c.Set.TTL, values: c.Set.Values})
			}
		case "DELETE":
			if existing == nil || existing.ttl != c.Set.TTL || strings.Join(existing.values, ",") != strings.Join(c.Set.Values, ",") {
				r53Err(w, 400, "InvalidChangeBatch")
				return
			}
			f.sets = append(f.sets[:idx], f.sets[idx+1:]...)
		}
		fmt.Fprintf(w, `<ChangeResourceRecordSetsResponse%s><ChangeInfo><Id>/change/C1</Id><Status>PENDING</Status><SubmittedAt>2026-01-01T00:00:00Z</SubmittedAt></ChangeInfo></ChangeResourceRecordSetsResponse>`, ns)
	default:
		r53Err(w, 404, "NoSuchResource")
	}
}

func (f *fakeR53) denyAll() bool { return false }
