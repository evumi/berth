package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/term"
)

func sqlFlags(fs *flag.FlagSet, o *opts) {
	withServiceEnv(fs, o)
	fs.StringVar(&o.query, "query", "", "One SQL statement (default: read --file, piped stdin, or open a prompt)")
	fs.StringVar(&o.file, "file", "", "Read one SQL statement from a file (- for stdin)")
	fs.BoolVar(&o.write, "write", false, "Allow INSERT/UPDATE/DELETE (owners only; each statement is confirmed)")
	fs.BoolVar(&o.yes, "yes", false, "With --write, skip the confirmation (for scripts)")
	fs.BoolVar(&o.jsonOut, "json", false, "Print the raw JSON result instead of a table")
}

type sqlResult struct {
	Columns      []string    `json:"columns"`
	Rows         [][]*string `json:"rows"`
	AffectedRows int64       `json:"affected_rows"`
	Truncated    bool        `json:"truncated"`
	DurationMS   int64       `json:"duration_ms"`
	Mode         string      `json:"mode"`
}

func runSQL(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org, "service", o.service); err != nil {
		return err
	}
	if err := optionalID("env", o.env); err != nil {
		return err
	}
	if o.query != "" && o.file != "" {
		return errors.New("use either --query or --file")
	}
	inFile, _ := c.in.(*os.File)
	tty := inFile != nil && term.IsTerminal(int(inFile.Fd()))
	if o.write && !o.yes && !tty {
		return errors.New("--write without a terminal to confirm on needs --yes")
	}
	in := bufio.NewReader(c.in)
	lines := &lineReader{r: in}
	run := func(stmt string) error { return c.runStatement(ctx, o, stmt, lines) }
	switch {
	case o.query != "":
		return run(o.query)
	case o.file != "":
		b, err := readInput(c, o.file, 32<<10)
		if err != nil {
			return err
		}
		return run(string(b))
	case !tty:
		b, err := io.ReadAll(io.LimitReader(in, (32<<10)+1))
		if err != nil {
			return err
		}
		if len(b) > 32<<10 {
			return errors.New("SQL is limited to 32 KiB")
		}
		return run(string(b))
	}
	return c.sqlPrompt(ctx, o, lines, run)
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
func (c *client) sqlPrompt(ctx context.Context, o *opts, in *lineReader, run func(string) error) error {
	env := o.env
	if env == "" {
		env = "production"
	}
	mode := "read-only"
	if o.write {
		mode = "writes allowed, each confirmed"
	}
	fmt.Fprintf(c.err, "SQL on service %s (%s, %s). End statements with ; and quit with \\q.\n", o.service, env, mode)
	var buf strings.Builder
	for {
		if buf.Len() == 0 {
			fmt.Fprint(c.err, "berth> ")
		} else {
			fmt.Fprint(c.err, "   ... ")
		}
		line, err := in.next(ctx)
		if err != nil && line == "" {
			fmt.Fprintln(c.err)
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
				fmt.Fprintln(c.err)
				return nil
			}
			fmt.Fprintln(c.err, "error:", err)
		}
	}
}

func (c *client) runStatement(ctx context.Context, o *opts, stmt string, in *lineReader) error {
	stmt = strings.TrimSpace(stmt)
	for strings.HasSuffix(stmt, ";") {
		stmt = strings.TrimSpace(strings.TrimSuffix(stmt, ";"))
	}
	if stmt == "" {
		return errors.New("empty SQL statement")
	}
	if len(stmt) > 32<<10 {
		return errors.New("SQL is limited to 32 KiB")
	}
	body := map[string]any{"sql": stmt, "mode": "read"}
	if o.write {
		if !o.yes {
			env := o.env
			if env == "" {
				env = "production"
			}
			fmt.Fprintf(c.err, "Run this statement with write access on %s? Committed changes cannot be undone. Type yes: ", env)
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
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	raw, err := c.call(ctx, "POST", "/orgs/"+o.org+"/services/"+o.service+"/query", url.Values{"environment": {o.env}}, b)
	if err != nil {
		return err
	}
	if o.jsonOut {
		return printJSON(c.out, raw)
	}
	var r sqlResult
	if err := json.Unmarshal(raw, &r); err != nil {
		return errors.New("API returned an unexpected JSON shape")
	}
	printTable(c.out, r.Columns, r.Rows)
	summary := fmt.Sprintf("(%d rows", len(r.Rows))
	if r.Mode == "write" {
		summary = fmt.Sprintf("(%d rows affected", r.AffectedRows)
	}
	if r.Truncated {
		summary += ", truncated to the first 200"
	}
	fmt.Fprintf(c.err, "%s, %d ms)\n", summary, r.DurationMS)
	return nil
}

var sgrRE = regexp.MustCompile("\x1b\\[[0-9;]*m")

// printTable renders a result as an aligned text table; NULL is shown as NULL and long
// cells are cut, so one value cannot flood the screen.
func printTable(w io.Writer, cols []string, rows [][]*string) {
	if len(cols) == 0 {
		return
	}
	const maxWidth = 60
	cell := func(s string) string {
		s = strings.Join(strings.Fields(sgrRE.ReplaceAllString(cleanText(s), "")), " ")
		if displayWidth(s) <= maxWidth {
			return s
		}
		var b strings.Builder
		w := 0
		for _, r := range s {
			if w+runeWidth(r) > maxWidth-1 {
				break
			}
			w += runeWidth(r)
			b.WriteRune(r)
		}
		return b.String() + "…"
	}
	widths := make([]int, len(cols))
	header := make([]string, len(cols))
	for i, c := range cols {
		header[i] = cell(c)
		widths[i] = displayWidth(header[i])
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
			widths[i] = max(widths[i], displayWidth(v))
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
				b.WriteString(strings.Repeat(" ", widths[i]-displayWidth(v)))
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

// displayWidth is the number of terminal cells s takes, so wide (CJK, emoji) cells align.
func displayWidth(s string) int {
	w := 0
	for _, r := range s {
		w += runeWidth(r)
	}
	return w
}

func runeWidth(r rune) int {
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
