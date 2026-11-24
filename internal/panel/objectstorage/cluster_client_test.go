package objectstorage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorded is one request as the emulated VaultS3 saw it.
type recorded struct {
	Method, Path, Auth, ClusterSecret string
	Body                              string
}

// adminEmulator answers the VaultS3 5.0.16 admin endpoints the cluster client uses with canned
// replies, the shapes taken from internal/api/clusterops.go (see cluster_client.go).
type adminEmulator struct {
	mu       sync.Mutex
	requests []recorded
	logins   int
	// replies maps "METHOD path" to the canned status and JSON body.
	replies map[string]emulated
}

type emulated struct {
	status int
	body   string
}

func newAdminEmulator(replies map[string]emulated) (*adminEmulator, *httptest.Server) {
	e := &adminEmulator{replies: replies}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		defer e.mu.Unlock()
		if r.URL.Path == "/api/v1/auth/login" {
			e.logins++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"session-token"}`))
			return
		}
		e.requests = append(e.requests, recorded{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Cluster-Secret"), strings.TrimSpace(string(body))})
		rep, ok := e.replies[r.Method+" "+r.URL.Path]
		if !ok {
			rep = emulated{http.StatusNotFound, `{"error":"not found"}`}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rep.status)
		_, _ = w.Write([]byte(rep.body))
	}))
	return e, srv
}

func (e *adminEmulator) seen() []recorded {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]recorded(nil), e.requests...)
}

const (
	statusThree = `{"clustered":true,"selfId":"node-2","leaderId":"node-1","isLeader":false,"writable":true,"members":[` +
		`{"nodeId":"node-1","address":"10.0.0.1:9001","suffrage":"Voter","leader":true},` +
		`{"nodeId":"node-2","address":"10.0.0.2:9001","suffrage":"Voter","leader":false},` +
		`{"nodeId":"node-3","address":"10.0.0.3:9001","suffrage":"Nonvoter","leader":false}]}`
	notLeader = `{"error":"join failed: not cluster leader (run join against the leader node)"}`
)

func clusterClient(t *testing.T, srv *httptest.Server) Client {
	t.Helper()
	c, err := newS3Client(Connection{Endpoint: srv.URL, Region: Region, AccessKey: "admin-access", SecretKey: "admin-secret-value"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClusterClientRequests(t *testing.T) {
	ctx := context.Background()
	lastRun := time.Date(2026, 11, 24, 9, 30, 0, 0, time.UTC)
	tests := []struct {
		name    string
		replies map[string]emulated
		call    func(Client) (any, error)
		want    recorded // Auth is always the session token
		result  any
		wantErr error
	}{
		{
			name:    "status of a three member cluster",
			replies: map[string]emulated{"GET /api/v1/cluster/status": {200, statusThree}},
			call:    func(c Client) (any, error) { return c.ClusterStatus(ctx) },
			want:    recorded{Method: "GET", Path: "/api/v1/cluster/status"},
			result: ClusterStatus{Clustered: true, SelfID: "node-2", LeaderID: "node-1", Writable: true, Members: []ClusterMember{
				{"node-1", "10.0.0.1:9001", "Voter", true}, {"node-2", "10.0.0.2:9001", "Voter", false}, {"node-3", "10.0.0.3:9001", "Nonvoter", false}}},
		},
		{
			name:    "status of a standalone member is not an error",
			replies: map[string]emulated{"GET /api/v1/cluster/status": {200, `{"clustered":false,"writable":true}`}},
			call:    func(c Client) (any, error) { return c.ClusterStatus(ctx) },
			want:    recorded{Method: "GET", Path: "/api/v1/cluster/status"},
			result:  ClusterStatus{Writable: true, Members: []ClusterMember{}},
		},
		{
			name:    "join on the leader",
			replies: map[string]emulated{"POST /api/v1/cluster/join": {200, `{"status":"ok","message":"node node-4 joined"}`}},
			call:    func(c Client) (any, error) { return nil, c.Join(ctx, "node-4", "10.0.0.4:9001") },
			want:    recorded{Method: "POST", Path: "/api/v1/cluster/join", Body: `{"addr":"10.0.0.4:9001","nodeId":"node-4"}`},
		},
		{
			name:    "join through an east-west alias host",
			replies: map[string]emulated{"POST /api/v1/cluster/join": {200, `{"status":"ok"}`}},
			call: func(c Client) (any, error) {
				return nil, c.Join(ctx, "berth-s3-ab12cd34", "berth-s3-ab12cd34.internal:9001")
			},
			want: recorded{Method: "POST", Path: "/api/v1/cluster/join", Body: `{"addr":"berth-s3-ab12cd34.internal:9001","nodeId":"berth-s3-ab12cd34"}`},
		},
		{
			name:    "join on a follower is ErrNotLeader",
			replies: map[string]emulated{"POST /api/v1/cluster/join": {500, notLeader}},
			call:    func(c Client) (any, error) { return nil, c.Join(ctx, "node-4", "10.0.0.4:9001") },
			want:    recorded{Method: "POST", Path: "/api/v1/cluster/join", Body: `{"addr":"10.0.0.4:9001","nodeId":"node-4"}`},
			wantErr: ErrNotLeader,
		},
		{
			name:    "join on a standalone member is ErrNotClustered",
			replies: map[string]emulated{"POST /api/v1/cluster/join": {400, `{"error":"this node is not running in cluster mode"}`}},
			call:    func(c Client) (any, error) { return nil, c.Join(ctx, "node-4", "10.0.0.4:9001") },
			want:    recorded{Method: "POST", Path: "/api/v1/cluster/join", Body: `{"addr":"10.0.0.4:9001","nodeId":"node-4"}`},
			wantErr: ErrNotClustered,
		},
		{
			name:    "leave on the leader",
			replies: map[string]emulated{"POST /api/v1/cluster/leave": {200, `{"status":"ok","message":"node node-3 removed"}`}},
			call:    func(c Client) (any, error) { return nil, c.Leave(ctx, "node-3") },
			want:    recorded{Method: "POST", Path: "/api/v1/cluster/leave", Body: `{"nodeId":"node-3"}`},
		},
		{
			name:    "leave on a follower is ErrNotLeader",
			replies: map[string]emulated{"POST /api/v1/cluster/leave": {500, `{"error":"leave failed: not cluster leader (run leave against the leader node)"}`}},
			call:    func(c Client) (any, error) { return nil, c.Leave(ctx, "node-3") },
			want:    recorded{Method: "POST", Path: "/api/v1/cluster/leave", Body: `{"nodeId":"node-3"}`},
			wantErr: ErrNotLeader,
		},
		{
			name:    "a leader that lost its majority mid-commit is ErrNoQuorum (message observed from 5.0.16)",
			replies: map[string]emulated{"POST /api/v1/cluster/join": {500, `{"error":"join failed: leadership lost while committing log (run join against the leader node)"}`}},
			call:    func(c Client) (any, error) { return nil, c.Join(ctx, "node-4", "10.0.0.4:9001") },
			want:    recorded{Method: "POST", Path: "/api/v1/cluster/join", Body: `{"addr":"10.0.0.4:9001","nodeId":"node-4"}`},
			wantErr: ErrNoQuorum,
		},
		{
			name:    "a raft timeout stays unclassified",
			replies: map[string]emulated{"POST /api/v1/cluster/leave": {500, `{"error":"leave failed: timed out"}`}},
			call:    func(c Client) (any, error) { return nil, c.Leave(ctx, "node-3") },
			want:    recorded{Method: "POST", Path: "/api/v1/cluster/leave", Body: `{"nodeId":"node-3"}`},
			wantErr: &adminError{status: 500},
		},
		{
			name:    "drain names the member",
			replies: map[string]emulated{"POST /api/v1/cluster/drain": {200, `{"nodeId":"node-2","writable":false}`}},
			call:    func(c Client) (any, error) { return nil, c.Drain(ctx, "node-2") },
			want:    recorded{Method: "POST", Path: "/api/v1/cluster/drain", Body: `{"nodeId":"node-2"}`},
		},
		{
			name:    "undrain names the member",
			replies: map[string]emulated{"POST /api/v1/cluster/undrain": {200, `{"nodeId":"node-2","writable":true}`}},
			call:    func(c Client) (any, error) { return nil, c.Undrain(ctx, "node-2") },
			want:    recorded{Method: "POST", Path: "/api/v1/cluster/undrain", Body: `{"nodeId":"node-2"}`},
		},
		{
			name:    "drain of an unreachable peer surfaces the bad gateway",
			replies: map[string]emulated{"POST /api/v1/cluster/drain": {502, `{"error":"forward drain to node-3 failed: dial tcp: refused"}`}},
			call:    func(c Client) (any, error) { return nil, c.Drain(ctx, "node-3") },
			want:    recorded{Method: "POST", Path: "/api/v1/cluster/drain", Body: `{"nodeId":"node-3"}`},
			wantErr: &adminError{status: 502},
		},
		{
			name:    "repair is accepted",
			replies: map[string]emulated{"POST /api/v1/cluster/repair": {202, `{"status":"triggered"}`}},
			call:    func(c Client) (any, error) { return nil, c.Repair(ctx) },
			want:    recorded{Method: "POST", Path: "/api/v1/cluster/repair"},
		},
		{
			name:    "repair on a standalone member is ErrNotClustered",
			replies: map[string]emulated{"POST /api/v1/cluster/repair": {400, `{"error":"replica repair is unavailable (node not clustered)"}`}},
			call:    func(c Client) (any, error) { return nil, c.Repair(ctx) },
			want:    recorded{Method: "POST", Path: "/api/v1/cluster/repair"},
			wantErr: ErrNotClustered,
		},
		{
			name: "repair status of a finished scan",
			replies: map[string]emulated{"GET /api/v1/cluster/repair": {200,
				`{"scanned":1200,"repaired":37,"undecidable":2,"unrecoverable":1,"bytesCopied":9437184,"durationMs":5120,"lastRun":"2026-11-24T09:30:00Z"}`}},
			call:   func(c Client) (any, error) { return c.RepairStatus(ctx) },
			want:   recorded{Method: "GET", Path: "/api/v1/cluster/repair"},
			result: RepairStatus{Scanned: 1200, Repaired: 37, Undecidable: 2, Unrecoverable: 1, BytesCopied: 9437184, DurationMs: 5120, LastRun: &lastRun},
		},
		{
			name:    "repair status before any scan has no LastRun",
			replies: map[string]emulated{"GET /api/v1/cluster/repair": {200, `{"scanned":0,"repaired":0,"undecidable":0,"unrecoverable":0,"bytesCopied":0,"durationMs":0}`}},
			call:    func(c Client) (any, error) { return c.RepairStatus(ctx) },
			want:    recorded{Method: "GET", Path: "/api/v1/cluster/repair"},
			result:  RepairStatus{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			emu, srv := newAdminEmulator(tc.replies)
			defer srv.Close()
			got, err := tc.call(clusterClient(t, srv))
			switch {
			case tc.wantErr == nil && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != nil && !errorMatches(err, tc.wantErr):
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			seen := emu.seen()
			if len(seen) != 1 {
				t.Fatalf("requests = %+v", seen)
			}
			if seen[0].Auth != "Bearer session-token" {
				t.Errorf("Authorization = %q, want the admin session token", seen[0].Auth)
			}
			if seen[0].ClusterSecret != "" {
				t.Error("the cluster secret header must never be sent by the panel")
			}
			seen[0].Auth = ""
			if seen[0] != tc.want {
				t.Errorf("request = %+v, want %+v", seen[0], tc.want)
			}
			if tc.result != nil && !jsonEqual(got, tc.result) {
				t.Errorf("result = %+v, want %+v", got, tc.result)
			}
		})
	}
}

func errorMatches(err, want error) bool {
	if ae, ok := want.(*adminError); ok {
		var got *adminError
		return errors.As(err, &got) && got.status == ae.status
	}
	return errors.Is(err, want)
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// A refused or invalid call never reaches the member: IDs and addresses land in the Raft
// configuration of every member, so they are checked before they are sent.
func TestClusterClientRejectsBadIdentifiers(t *testing.T) {
	ctx := context.Background()
	emu, srv := newAdminEmulator(nil)
	defer srv.Close()
	c := clusterClient(t, srv)
	long := strings.Repeat("a", 64)
	tests := []struct {
		name string
		call func() error
	}{
		{"empty id", func() error { return c.Join(ctx, "", "10.0.0.4:9001") }},
		{"id with a slash", func() error { return c.Leave(ctx, "a/b") }},
		{"id with a space", func() error { return c.Drain(ctx, "node 1") }},
		{"id that starts with a dash", func() error { return c.Undrain(ctx, "-node") }},
		{"id longer than 63", func() error { return c.Leave(ctx, long) }},
		{"empty drain id would drain the member asked", func() error { return c.Drain(ctx, "") }},
		{"address without a port", func() error { return c.Join(ctx, "node-4", "10.0.0.4") }},
		{"address with port zero", func() error { return c.Join(ctx, "node-4", "10.0.0.4:0") }},
		{"address with a huge port", func() error { return c.Join(ctx, "node-4", "10.0.0.4:65536") }},
		{"address with an empty host", func() error { return c.Join(ctx, "node-4", ":9001") }},
		{"address with a path", func() error { return c.Join(ctx, "node-4", "host/evil:9001") }},
		{"address with a scheme", func() error { return c.Join(ctx, "node-4", "http://10.0.0.4:9001") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var e *Error
			if err := tc.call(); !errors.As(err, &e) || e.Status != http.StatusUnprocessableEntity {
				t.Fatalf("error = %v, want a 422 validation error", err)
			}
		})
	}
	if seen := emu.seen(); len(seen) != 0 {
		t.Fatalf("invalid calls reached the member: %+v", seen)
	}
}

// The session token is fetched once and reused; the admin secret is only ever in the login body.
func TestClusterClientLoginAndSecrets(t *testing.T) {
	ctx := context.Background()
	emu, srv := newAdminEmulator(map[string]emulated{
		"GET /api/v1/cluster/status":   {200, statusThree},
		"POST /api/v1/cluster/repair":  {202, `{"status":"triggered"}`},
		"POST /api/v1/cluster/leave":   {500, `{"error":"leave failed: key=SUPER-SECRET-VALUE"}`},
		"GET /api/v1/cluster/repair":   {200, `{}`},
		"POST /api/v1/cluster/drain":   {200, `{}`},
		"POST /api/v1/cluster/undrain": {200, `{}`},
	})
	defer srv.Close()
	c := clusterClient(t, srv)
	_, _ = c.ClusterStatus(ctx)
	_ = c.Repair(ctx)
	_, _ = c.RepairStatus(ctx)
	_ = c.Drain(ctx, "node-1")
	_ = c.Undrain(ctx, "node-1")
	err := c.Leave(ctx, "node-3")
	if err == nil {
		t.Fatal("expected the failure")
	}
	if strings.Contains(err.Error(), "SUPER-SECRET-VALUE") || strings.Contains(err.Error(), "leave failed") {
		t.Errorf("error text carries the member's message: %q", err)
	}
	if emu.logins != 1 {
		t.Errorf("logins = %d, want 1", emu.logins)
	}
	for _, r := range emu.seen() {
		if strings.Contains(r.Body, "admin-secret-value") || strings.Contains(r.Path, "admin-secret-value") {
			t.Errorf("admin secret in a cluster request: %+v", r)
		}
	}
}

func TestClusterStatusHelpers(t *testing.T) {
	st := ClusterStatus{Members: []ClusterMember{{NodeID: "a", Suffrage: SuffrageVoter}, {NodeID: "b", Suffrage: SuffrageNonvoter}, {NodeID: "c", Suffrage: SuffrageVoter}}}
	if st.Voters() != 2 {
		t.Errorf("Voters = %d", st.Voters())
	}
	if m, ok := st.Member("b"); !ok || m.Suffrage != SuffrageNonvoter {
		t.Errorf("Member(b) = %+v, %v", m, ok)
	}
	if _, ok := st.Member("z"); ok {
		t.Error("unknown member found")
	}
	at := time.Now()
	for _, tc := range []struct {
		name string
		r    RepairStatus
		want bool
	}{
		{"never ran", RepairStatus{}, false},
		{"ran and found nothing", RepairStatus{LastRun: &at, Scanned: 10}, true},
		{"repaired something", RepairStatus{LastRun: &at, Repaired: 1}, false},
		{"undecidable", RepairStatus{LastRun: &at, Undecidable: 1}, false},
		{"unrecoverable", RepairStatus{LastRun: &at, Unrecoverable: 1}, false},
	} {
		if got := tc.r.Settled(); got != tc.want {
			t.Errorf("%s: Settled = %v", tc.name, got)
		}
	}
}

// The /api/v1/cluster/info reply of VaultS3 5.0.16 (internal/api/system.go): three sizes that
// are not the same thing; the logical one is not summed, a peer that could not be read is
// unreachable, and a member that has not walked its directories has no usage yet.
func TestClusterInfo(t *testing.T) {
	const info = `{"clustered":true,"nodeCount":3,"reachableNodes":2,"nodes":[` +
		`{"nodeId":"n1","reachable":true,"version":"5.0.16","disk":{"totalBytes":1000,"usedBytes":300,"freeBytes":700},"objectBytes":100,"usage":{"bytes":210,"files":9}},` +
		`{"nodeId":"n2","address":"b:9000","reachable":true,"version":"5.0.16","disk":{"totalBytes":2000,"usedBytes":400,"freeBytes":1600},"objectBytes":100,"usage":{"bytes":190,"files":8}},` +
		`{"nodeId":"n3","address":"c:9000","error":"dial tcp: refused"}],` +
		`"totals":{"disk":{"totalBytes":3000,"usedBytes":700,"freeBytes":2300},"objectBytes":100,"objectCount":7,"vaultBytes":400,"vaultFiles":17,"measuredNodes":2}}`
	e, srv := newAdminEmulator(map[string]emulated{"GET /api/v1/cluster/info": {200, info}})
	defer srv.Close()
	got, err := clusterClient(t, srv).ClusterInfo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.ObjectBytes != 100 || got.ObjectCount != 7 || got.StoredBytes != 400 || got.MeasuredNodes != 2 || len(got.Nodes) != 3 {
		t.Fatalf("%+v", got)
	}
	n1, n3 := got.Nodes[0], got.Nodes[2]
	if !n1.Reachable || n1.Stored == nil || *n1.Stored != 210 || n1.DiskTotal != 1000 || n1.DiskFree != 700 || n1.Version != "5.0.16" {
		t.Fatalf("n1 %+v", n1)
	}
	if n3.Reachable || n3.Stored != nil {
		t.Fatalf("n3 %+v", n3)
	}
	// Two reachable members measured: 400 stored for 100 logical bytes.
	if a, ok := got.Amplification(); !ok || a != 4 {
		t.Fatalf("amplification %v %v", a, ok)
	}
	for _, r := range e.seen() {
		if r.ClusterSecret != "" {
			t.Fatal("the cluster secret was sent")
		}
	}
	// A reachable member without a measurement makes the ratio unknown rather than too low.
	got.MeasuredNodes = 1
	if _, ok := got.Amplification(); ok {
		t.Fatal("a partial sum was used as a ratio")
	}
	if _, ok := (ClusterInfo{}).Amplification(); ok {
		t.Fatal("an empty cluster has a ratio")
	}
}
