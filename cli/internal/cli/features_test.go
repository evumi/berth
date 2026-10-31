package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/coder/websocket"
	minisign "github.com/jedisct1/go-minisign"
)

// runWith runs the CLI against a seeded test panel with the given stdin.
func runWith(t *testing.T, h http.HandlerFunc, in string, args ...string) (string, string, error) {
	t.Helper()
	server := testPanel(t, h)
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	old := stdin
	stdin = strings.NewReader(in)
	t.Cleanup(func() { stdin = old })
	var out, errOut bytes.Buffer
	err := Run(context.Background(), append(args, "--panel", server.URL, "--config-dir", s.dir), &out, &errOut, "test")
	return out.String(), errOut.String(), err
}

func sse(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for i := 0; i+1 < len(events); i += 2 {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", events[i], events[i+1])
	}
}

func TestReadSSE(t *testing.T) {
	in := ": comment\nevent: a\ndata: {\"x\":1}\n\ndata: one\ndata: two\n\nevent: b\ndata: 3\n\n"
	var got []string
	err := readSSE(strings.NewReader(in), func(ev sseEvent) error {
		got = append(got, ev.name+"="+string(ev.data))
		if ev.name == "b" {
			return errStop
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`a={"x":1}`, "=one\ntwo", "b=3"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q", got)
	}
}

func TestCleanText(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain\ttext\n", "plain\ttext\n"},
		{"\x1b[31mred\x1b[0m", "\x1b[31mred\x1b[0m"},
		{"title\x1b]0;evil\x07 here", "title here"},
		{"clear\x1b[2J screen", "clear screen"},
		{"bell\x07 cr\r", "bell cr"},
		{"bad \xff utf8", "bad � utf8"},
	}
	for _, c := range cases {
		if got := cleanText(c.in); got != c.want {
			t.Errorf("cleanText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParseDotenv(t *testing.T) {
	got, err := parseDotenv([]byte("# c\n\nA=1\nexport B = \"x\\ny\"\nC='$lit\\n'\nA=2\nD=\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]string{{"A", "2"}, {"B", "x\ny"}, {"C", `$lit\n`}, {"D", ""}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %q", got)
	}
	for _, bad := range []string{"NOEQUALS", "1A=x", "A=\"open", "A=\"x\\\""} {
		_, err := parseDotenv([]byte("SECRET=hunter2\n" + bad))
		if err == nil {
			t.Errorf("accepted %q", bad)
		} else if strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("%q: error %q", bad, err)
		}
	}
}

func TestVariablesSetFromStdin(t *testing.T) {
	var body struct {
		Items []variableItem `json:"items"`
	}
	var path string
	out, _, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.Method + " " + r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&body)
		io.WriteString(w, `{"items":[]}`)
	}, "API_KEY=s3cret\n", "variables", "set", "--org", "org_a", "--env", "env_a", "--service", "svc_a", "--file", "-")
	if err != nil {
		t.Fatal(err)
	}
	if path != "PUT /api/v1/orgs/org_a/environments/env_a/variables" || len(body.Items) != 1 || body.Items[0] != (variableItem{Key: "API_KEY", Value: "s3cret", ServiceID: "svc_a"}) {
		t.Errorf("%s %+v", path, body)
	}
	if strings.Contains(out, "s3cret") {
		t.Error("value echoed")
	}
	if _, _, err := runWith(t, nil, "", "variables", "set", "--org", "org_a", "--env", "env_a"); err == nil {
		t.Error("set without --file accepted")
	}
}

func TestDeployWait(t *testing.T) {
	for _, final := range []string{"live", "failed"} {
		t.Run(final, func(t *testing.T) {
			out, errOut, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST /api/v1/orgs/org_a/services/svc_a/deployments":
					io.WriteString(w, `{"id":"dep_1","status":"queued"}`)
				case "GET /api/v1/orgs/org_a/deployments/dep_1/stream":
					sse(w, "status", `{"status":"building"}`, "build_log", `{"chunk":"step 1\n"}`, "build_log", `{"chunk":"step 2\n"}`,
						"status", `{"status":"`+final+`","error":"exit 1"}`)
				case "GET /api/v1/orgs/org_a/deployments/dep_1":
					io.WriteString(w, `{"id":"dep_1","status":"`+final+`"}`)
				default:
					http.NotFound(w, r)
				}
			}, "", "deploy", "--org", "org_a", "--service", "svc_a", "--env", "env_a", "--wait")
			if !strings.Contains(errOut, "step 1\nstep 2\n") || !strings.Contains(out, `"status": "`+final+`"`) {
				t.Errorf("out %q err %q", out, errOut)
			}
			if (final == "live") != (err == nil) {
				t.Errorf("err %v", err)
			}
		})
	}
}

func TestDeploymentLogFinished(t *testing.T) {
	// A finished deployment's stream carries only its status; the stored log is printed.
	out, _, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/orgs/org_a/deployments/dep_1/stream":
			sse(w, "status", `{"status":"live"}`)
		case "/api/v1/orgs/org_a/deployments/dep_1/build-log":
			io.WriteString(w, "stored \x1b]0;x\x07log\n")
		}
	}, "", "deployments", "log", "--org", "org_a", "--deployment", "dep_1", "--follow")
	if err != nil || out != "stored log\n" {
		t.Errorf("%q %v", out, err)
	}
}

func TestLogs(t *testing.T) {
	var query string
	out, _, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		sse(w, "log", `{"instance_id":"ins_1","at":"2026-10-31T10:00:00.5Z","line":"hello\r\n"}`,
			"heartbeat", `{}`,
			"log", `{"instance_id":"ins_1","at":"2026-10-31T10:00:01Z","stderr":true,"line":"\u001b[2Jworld"}`)
	}, "", "logs", "--org", "org_a", "--service", "svc_a", "--tail", "5")
	if err != nil || out != "hello\nworld\n" {
		t.Errorf("%q %v", out, err)
	}
	if !strings.Contains(query, "tail=5") || !strings.Contains(query, "follow=0") || strings.Contains(query, "since=") {
		t.Errorf("query %q", query)
	}
}

func TestSQL(t *testing.T) {
	var body map[string]any
	h := func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		io.WriteString(w, `{"columns":["id","name"],"rows":[["1","ann"],["2",null]],"affected_rows":0,"duration_ms":3,"mode":"read"}`)
	}
	out, _, err := runWith(t, h, "", "sql", "--org", "org_a", "--service", "svc_a", "--query", "select * from t;")
	if err != nil {
		t.Fatal(err)
	}
	want := "id | name\n---+-----\n1  | ann\n2  | NULL\n"
	if out != want || body["sql"] != "select * from t" || body["mode"] != "read" {
		t.Errorf("out %q body %v", out, body)
	}
	// Piped stdin is one statement.
	if _, _, err := runWith(t, h, "select 1", "sql", "--org", "org_a", "--service", "svc_a"); err != nil || body["sql"] != "select 1" {
		t.Errorf("%v %v", err, body)
	}
	// Writes need a terminal to confirm on, or --yes.
	if _, _, err := runWith(t, h, "", "sql", "--org", "org_a", "--service", "svc_a", "--query", "delete from t", "--write"); err == nil {
		t.Error("unconfirmed write accepted")
	}
	if _, _, err := runWith(t, h, "", "sql", "--org", "org_a", "--service", "svc_a", "--query", "delete from t", "--write", "--yes"); err != nil || body["mode"] != "write" || body["confirm_write"] != true {
		t.Errorf("%v %v", err, body)
	}
}

func TestTerminal(t *testing.T) {
	var got bytes.Buffer
	var auth string
	out, _, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/orgs/org_a/instances/ins_1/terminal" || r.URL.Query().Get("cols") != "80" {
			http.NotFound(w, r)
			return
		}
		auth = r.Header.Get("Authorization")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ctx := r.Context()
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ready"}`))
		for {
			typ, b, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageBinary {
				continue
			}
			got.Write(b)
			if bytes.HasSuffix(b, []byte{4}) {
				break
			}
		}
		_ = conn.Write(ctx, websocket.MessageBinary, []byte("output\r\n"))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exit","code":3}`))
		conn.Close(websocket.StatusNormalClosure, "")
	}, "echo hi\n", "terminal", "--org", "org_a", "--instance", "ins_1")
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != 3 {
		t.Fatalf("err %v", err)
	}
	if out != "output\r\n" || got.String() != "echo hi\n\x04" || auth != "Bearer access-secret" {
		t.Errorf("out %q in %q auth %q", out, got.String(), auth)
	}
}

func TestTerminalHandshakeError(t *testing.T) {
	_, _, err := runWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"error":{"code":"insufficient_scope","message":"needs terminal"}}`)
	}, "", "terminal", "--org", "org_a", "--instance", "ins_1")
	if err == nil || strings.Contains(err.Error(), "access-secret") {
		t.Errorf("err %v", err)
	}
}

func TestNewerVersion(t *testing.T) {
	cases := []struct {
		tag, cur string
		want     bool
	}{
		{"v0.0.41", "v0.0.40", true},
		{"v0.1.0", "v0.0.99", true},
		{"v0.0.40", "v0.0.40", false},
		{"v0.0.39", "v0.0.40", false},
		{"v0.0.40", "v0.0.40-rc.1", true},
		{"v0.0.40-rc.1", "v0.0.40", false},
		{"v0.0.1", "dev", true},
		{"latest", "dev", false},
	}
	for _, c := range cases {
		if got := newerVersion(c.tag, c.cur); got != c.want {
			t.Errorf("newerVersion(%s, %s) = %v", c.tag, c.cur, got)
		}
	}
}

func TestUpdate(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	var sk minisign.PrivateKey
	sk.SignatureAlgorithm = [2]byte{'E', 'd'}
	_, _ = rand.Read(sk.KeyId[:])
	copy(sk.SecretKey[:], priv)
	key := base64.StdEncoding.EncodeToString(append(append([]byte("Ed"), sk.KeyId[:]...), pub...))

	name := "berth-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := []byte("new binary")
	sum := sha256.Sum256(bin)

	cases := []struct {
		name    string
		sums    string
		sign    bool
		bin     []byte
		version string
		wantErr string
		updated bool
	}{
		{"installs", hex.EncodeToString(sum[:]) + "  " + name + "\n", true, bin, "v0.0.1", "", true},
		{"up to date", hex.EncodeToString(sum[:]) + "  " + name + "\n", true, bin, "v0.0.2", "", false},
		{"unsigned sums", hex.EncodeToString(sum[:]) + "  " + name + "\n", false, bin, "v0.0.1", "signature", false},
		{"tampered binary", hex.EncodeToString(sum[:]) + "  " + name + "\n", true, []byte("evil"), "v0.0.1", "checksum", false},
		{"not listed", hex.EncodeToString(sum[:]) + "  berth-plan9-mips\n", true, bin, "v0.0.1", "does not list", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sig := "untrusted comment: x\nnot a signature\n"
			if c.sign {
				s, err := sk.Sign([]byte(c.sums), minisign.SignOptions{Hashed: true, TrustedComment: "berth test"})
				if err != nil {
					t.Fatal(err)
				}
				sig = string(s.Encode())
			}
			server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/evumi/berth/releases/latest":
					fmt.Fprintf(w, `{"tag_name":"v0.0.2","assets":[{"id":1,"name":"SHA256SUMS"},{"id":2,"name":"SHA256SUMS.minisig"},{"id":3,"name":%q}]}`, name)
				case "/repos/evumi/berth/releases/assets/1":
					io.WriteString(w, c.sums)
				case "/repos/evumi/berth/releases/assets/2":
					io.WriteString(w, sig)
				case "/repos/evumi/berth/releases/assets/3":
					w.Write(c.bin)
				default:
					http.NotFound(w, r)
				}
			})
			exe := filepath.Join(t.TempDir(), "berth")
			if err := os.WriteFile(exe, []byte("old binary"), 0o755); err != nil {
				t.Fatal(err)
			}
			oldAPI, oldKey, oldExe := githubAPI, releasePublicKey, executablePath
			githubAPI, releasePublicKey, executablePath = server.URL, key, func() (string, error) { return exe, nil }
			t.Cleanup(func() { githubAPI, releasePublicKey, executablePath = oldAPI, oldKey, oldExe })
			t.Setenv("GITHUB_TOKEN", "")
			t.Setenv("GH_TOKEN", "")

			var out bytes.Buffer
			err := Run(context.Background(), []string{"update"}, &out, io.Discard, c.version)
			if c.wantErr == "" && err != nil || c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err %v, want %q", err, c.wantErr)
			}
			b, _ := os.ReadFile(exe)
			if updated := string(b) == string(bin); updated != c.updated {
				t.Errorf("exe now %q", b)
			}
			if entries, _ := os.ReadDir(filepath.Dir(exe)); len(entries) != 1 {
				t.Errorf("left temp files: %v", entries)
			}
		})
	}
}
