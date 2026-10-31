package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSQL(t *testing.T) {
	var body map[string]any
	var uri string
	h := func(w http.ResponseWriter, r *http.Request) {
		uri = r.URL.RequestURI()
		_ = json.NewDecoder(r.Body).Decode(&body)
		io.WriteString(w, `{"columns":["id","name"],"rows":[["1","ann"],["2",null]],"affected_rows":0,"duration_ms":3,"mode":"read"}`)
	}
	out, errOut, err := runWith(t, h, "", "sql", "--org", "org_a", "--service", "svc_a", "--query", "select * from t;")
	if err != nil {
		t.Fatal(err)
	}
	want := "id | name\n---+-----\n1  | ann\n2  | NULL\n"
	if out != want || body["sql"] != "select * from t" || body["mode"] != "read" || uri != "/api/v1/orgs/org_a/services/svc_a/query" || !strings.Contains(errOut, "(2 rows, 3 ms)") {
		t.Errorf("out %q body %v uri %s err %q", out, body, uri, errOut)
	}
	// --env selects the environment; --json prints the panel's answer.
	out, _, err = runWith(t, h, "", "sql", "--org", "org_a", "--service", "svc_a", "--env", "env_b", "--query", "select 1", "--json")
	if err != nil || uri != "/api/v1/orgs/org_a/services/svc_a/query?environment=env_b" || !strings.Contains(out, `"columns"`) {
		t.Errorf("%v uri %s out %q", err, uri, out)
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
	for _, args := range [][]string{
		{"sql", "--service", "svc_a", "--query", "select 1"},
		{"sql", "--org", "org_a", "--query", "select 1"},
		{"sql", "--org", "org_a", "--service", "svc_a", "--query", "select 1", "--file", "x.sql"},
		{"sql", "--org", "org_a", "--service", "svc_a", "--query", ";"},
	} {
		if _, _, err := runWith(t, h, "", args...); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestSQLPrompt(t *testing.T) {
	var stmts []string
	h := func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		stmts = append(stmts, body["sql"].(string))
		io.WriteString(w, `{"columns":["n"],"rows":[["1"]],"mode":"read"}`)
	}
	server := testPanel(t, h)
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	in := &lineReader{r: bufio.NewReader(strings.NewReader("select\n 1;\n\nselect 2;\n\\q\nselect 3;\n"))}
	var errOut bytes.Buffer
	o := sqlOpts{org: "org_a", service: "svc_a"}
	run := func(stmt string) error {
		return runStatement(context.Background(), s, server.URL, transport(), o, stmt, in, io.Discard, &errOut)
	}
	if err := sqlPrompt(context.Background(), o, in, run, &errOut); err != nil {
		t.Fatal(err)
	}
	if strings.Join(stmts, "|") != "select\n 1|select 2" || !strings.Contains(errOut.String(), "berth> ") || !strings.Contains(errOut.String(), "   ... ") {
		t.Errorf("stmts %q err %q", stmts, errOut.String())
	}
}

func TestSQLPromptCtrlC(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- sqlPrompt(ctx, sqlOpts{service: "svc_a"}, &lineReader{r: bufio.NewReader(r)}, func(string) error { return nil }, io.Discard)
	}()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("err %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("prompt ignored Ctrl-C while waiting for input")
	}
}

func TestPrintSQLTableWide(t *testing.T) {
	var b bytes.Buffer
	name, long := "张三", strings.Repeat("宽", 40)
	esc := "a\x1b[31mred\x1b[0m\x1b[2J"
	printSQLTable(&b, []string{"name", "id"}, [][]*string{{&name, &name}, {&long, &name}, {&esc, nil}})
	lines := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	// Every separator sits in the same terminal column.
	col := sqlWidth(lines[0][:strings.Index(lines[0], "|")])
	for _, l := range lines[2:] {
		if got := sqlWidth(l[:strings.Index(l, "|")]); got != col {
			t.Errorf("%q: separator at %d, want %d", l, got, col)
		}
	}
	if col > 61 {
		t.Errorf("wide cell not cut: %d", col)
	}
	if strings.ContainsRune(b.String(), '\x1b') || !strings.Contains(b.String(), "NULL") {
		t.Errorf("escapes or NULL: %q", b.String())
	}
}
