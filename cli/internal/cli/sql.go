package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/evumi/berth/cli/catalog"

	"golang.org/x/term"
)

// stdin is the process's standard input; tests replace it.
var stdin io.Reader = os.Stdin

// sqlOpts are the flags of `berth sql`.
type sqlOpts struct {
	org, service, env string
	query, file       string
	write, yes        bool
	jsonOut           bool
}

type sqlResult struct {
	Columns      []string    `json:"columns"`
	Rows         [][]*string `json:"rows"`
	AffectedRows int64       `json:"affected_rows"`
	Truncated    bool        `json:"truncated"`
	DurationMS   int64       `json:"duration_ms"`
	Mode         string      `json:"mode"`
}

const sqlMaxBytes = 32 << 10

// sqlCommand runs SQL against a database service through the workbench route that
// `database query` also uses: one statement from --query, a file or piped stdin, or an
// interactive prompt on a terminal. Writes need --write and are confirmed one by one.
func sqlCommand(ctx context.Context, s store, panel string, h *http.Client, o sqlOpts, out, errOut io.Writer) error {
	if err := catalog.ValidID(o.org); err != nil {
		return fmt.Errorf("--org: %w", err)
	}
	if err := catalog.ValidID(o.service); err != nil {
		return fmt.Errorf("--service: %w", err)
	}
	if o.env != "" {
		if err := catalog.ValidID(o.env); err != nil {
			return fmt.Errorf("--env: %w", err)
		}
	}
	if o.query != "" && o.file != "" {
		return errors.New("use either --query or --file")
	}
	inFile, _ := stdin.(*os.File)
	tty := inFile != nil && term.IsTerminal(int(inFile.Fd()))
	if o.write && !o.yes && !tty {
		return errors.New("--write without a terminal to confirm on needs --yes")
	}
	lines := &lineReader{r: bufio.NewReader(stdin)}
	run := func(stmt string) error { return runStatement(ctx, s, panel, h, o, stmt, lines, out, errOut) }
	switch {
	case o.query != "":
		return run(o.query)
	case o.file != "":
		b, err := readSQLFile(o.file)
		if err != nil {
			return err
		}
		return run(string(b))
	case !tty:
		b, err := io.ReadAll(io.LimitReader(stdin, sqlMaxBytes+1))
		if err != nil {
			return err
		}
		if len(b) > sqlMaxBytes {
			return errors.New("SQL is limited to 32 KiB")
		}
		return run(string(b))
	}
	return sqlPrompt(ctx, o, lines, run, errOut)
}

func readSQLFile(p string) ([]byte, error) {
	var r io.Reader
	if p == "-" {
		r = stdin
	} else {
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, sqlMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > sqlMaxBytes {
		return nil, errors.New("SQL is limited to 32 KiB")
	}
	return b, nil
}

// lineReader reads lines in the background so a prompt waiting for input still ends on Ctrl-C.
type lineReader struct {
	r    *bufio.Reader
	once sync.Once
	ch   chan lineResult
	err  error // sticky once input ended
}

type lineResult struct {
	s   string
	err error
}

func (l *lineReader) next(ctx context.Context) (string, error) {
	if l.err != nil {
		return "", l.err
	}
	l.once.Do(func() {
		l.ch = make(chan lineResult)
		go func() {
			for {
				s, err := l.r.ReadString('\n')
				l.ch <- lineResult{s, err}
				if err != nil {
					return
				}
			}
		}()
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-l.ch:
		l.err = r.err
		return r.s, r.err
	}
}

// sqlPrompt reads statements ending with ";" until EOF, \q, exit or quit.
func sqlPrompt(ctx context.Context, o sqlOpts, in *lineReader, run func(string) error, errOut io.Writer) error {
	env := o.env
	if env == "" {
		env = "production"
	}
	mode := "read-only"
	if o.write {
		mode = "writes allowed, each confirmed"
	}
	fmt.Fprintf(errOut, "SQL on service %s (%s, %s). End statements with ; and quit with \\q.\n", o.service, env, mode)
	var buf strings.Builder
	for {
		if buf.Len() == 0 {
			fmt.Fprint(errOut, "berth> ")
		} else {
			fmt.Fprint(errOut, "   ... ")
		}
		line, err := in.next(ctx)
		if err != nil && line == "" {
			fmt.Fprintln(errOut)
			return nil // EOF or Ctrl-C ends the prompt
		}
		trimmed := strings.TrimSpace(line)
		if buf.Len() == 0 {
			switch trimmed {
			case "":
				continue
			case `\q`, "exit", "quit":
				return nil
			}
		}
		buf.WriteString(line)
		if !strings.HasSuffix(trimmed, ";") {
			continue
		}
		stmt := buf.String()
		buf.Reset()
		if err := run(stmt); err != nil {
			if ctx.Err() != nil {
				fmt.Fprintln(errOut)
				return nil
			}
			fmt.Fprintln(errOut, "error:", err)
		}
	}
}

func runStatement(ctx context.Context, s store, panel string, h *http.Client, o sqlOpts, stmt string, in *lineReader, out, errOut io.Writer) error {
	stmt = strings.TrimSpace(stmt)
	for strings.HasSuffix(stmt, ";") {
		stmt = strings.TrimSpace(strings.TrimSuffix(stmt, ";"))
	}
	if stmt == "" {
		return errors.New("empty SQL statement")
	}
	if len(stmt) > sqlMaxBytes {
		return errors.New("SQL is limited to 32 KiB")
	}
	body := map[string]any{"sql": stmt, "mode": "read"}
	if o.write {
		if !o.yes {
			env := o.env
			if env == "" {
				env = "production"
			}
			fmt.Fprintf(errOut, "Run this statement with write access on %s? Committed changes cannot be undone. Type yes: ", env)
			answer, _ := in.next(ctx)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if strings.TrimSpace(answer) != "yes" {
				return errors.New("not confirmed; nothing was sent")
			}
		}
		body["mode"], body["confirm_write"] = "write", true
	}
	b, _ := json.Marshal(body)
	path := "/orgs/" + o.org + "/services/" + o.service + "/query"
	if o.env != "" {
		path += "?environment=" + url.QueryEscape(o.env)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	raw, err := callRaw(ctx, s, panel, h, "POST", path, b)
	if err != nil {
		return err
	}
	if o.jsonOut {
		return printJSON(raw, out)
	}
	var r sqlResult
	if err := json.Unmarshal(raw, &r); err != nil {
		return errors.New("API returned an unexpected JSON shape")
	}
	printSQLTable(out, r.Columns, r.Rows)
	summary := fmt.Sprintf("(%d rows", len(r.Rows))
	if r.Mode == "write" {
		summary = fmt.Sprintf("(%d rows affected", r.AffectedRows)
	}
	if r.Truncated {
		summary += ", truncated to the first 200"
	}
	fmt.Fprintf(errOut, "%s, %d ms)\n", summary, r.DurationMS)
	return nil
}

var sgrRE = regexp.MustCompile("\x1b\\[[0-9;]*m")

// printSQLTable renders a result as an aligned text table; NULL is shown as NULL and long
// cells are cut, so one value cannot flood the screen.
func printSQLTable(w io.Writer, cols []string, rows [][]*string) {
	if len(cols) == 0 {
		return
	}
	const maxWidth = 60
	cell := func(s string) string {
		s = strings.Join(strings.Fields(sanitize(sgrRE.ReplaceAllString(s, ""))), " ")
		if sqlWidth(s) <= maxWidth {
			return s
		}
		var b strings.Builder
		w := 0
		for _, r := range s {
			if w+sqlRuneWidth(r) > maxWidth-1 {
				break
			}
			w += sqlRuneWidth(r)
			b.WriteRune(r)
		}
		return b.String() + "…"
	}
	widths := make([]int, len(cols))
	header := make([]string, len(cols))
	for i, c := range cols {
		header[i] = cell(c)
		widths[i] = sqlWidth(header[i])
	}
	body := make([][]string, len(rows))
	for r, row := range rows {
		body[r] = make([]string, len(cols))
		for i := range cols {
			v := "NULL"
			if i < len(row) && row[i] != nil {
				v = cell(*row[i])
			}
			body[r][i] = v
			widths[i] = max(widths[i], sqlWidth(v))
		}
	}
	line := func(vals []string) {
		var b strings.Builder
		for i, v := range vals {
			if i > 0 {
				b.WriteString(" | ")
			}
			b.WriteString(v)
			if i < len(vals)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-sqlWidth(v)))
			}
		}
		fmt.Fprintln(w, b.String())
	}
	line(header)
	sep := make([]string, len(cols))
	for i := range sep {
		sep[i] = strings.Repeat("-", widths[i])
	}
	fmt.Fprintln(w, strings.Join(sep, "-+-"))
	for _, row := range body {
		line(row)
	}
}

// sqlWidth is the number of terminal cells s takes, so wide (CJK, emoji) cells align.
func sqlWidth(s string) int {
	w := 0
	for _, r := range s {
		w += sqlRuneWidth(r)
	}
	return w
}

func sqlRuneWidth(r rune) int {
	switch {
	case unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || r == 0x200b:
		return 0
	case r >= 0x1100 && r <= 0x115f, r >= 0x2e80 && r <= 0xa4cf && r != 0x303f,
		r >= 0xac00 && r <= 0xd7a3, r >= 0xf900 && r <= 0xfaff, r >= 0xfe30 && r <= 0xfe4f,
		r >= 0xff00 && r <= 0xff60, r >= 0xffe0 && r <= 0xffe6, r >= 0x1f300 && r <= 0x1f64f,
		r >= 0x1f900 && r <= 0x1f9ff, r >= 0x20000 && r <= 0x3fffd:
		return 2
	}
	return 1
}

// callRaw performs one JSON API call and returns the response body (at most 8 MiB).
func callRaw(ctx context.Context, s store, panel string, h *http.Client, method, path string, body []byte) ([]byte, error) {
	var r io.Reader
	ct := ""
	if len(body) > 0 {
		r, ct = strings.NewReader(string(body)), "application/json"
	}
	res, _, err := send(ctx, s, panel, h, method, path, r, int64(len(body)), ct, "application/json")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, (8<<20)+1))
	if err != nil {
		return nil, errors.New("could not read API response")
	}
	if len(b) > 8<<20 {
		return nil, errors.New("API response exceeds 8 MiB")
	}
	return b, nil
}
