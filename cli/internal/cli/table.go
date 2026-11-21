package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// printTable renders a JSON answer for a person: the items of a {items, next} list (or a
// bare array) as one row each, a single object as key/value lines. Columns are the keys of
// the items in the order they first appear; a nested object or array is summarized, never
// expanded. A cursor is printed after the rows so paging stays visible. JSON stays the
// default output; this is opt-in with --table, so scripts are not affected.
func printTable(b []byte, out io.Writer) error {
	var v any
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return printJSON(b, out)
	}
	switch t := v.(type) {
	case []any:
		return printRows(t, "", out)
	case map[string]any:
		if items, ok := t["items"].([]any); ok {
			next, _ := t["next"].(string)
			// A list that carries more than items and next (quota, alarms, storage) shows the
			// rest as key/value lines first.
			extra := map[string]any{}
			for k, val := range t {
				if k != "items" && k != "next" {
					extra[k] = val
				}
			}
			if len(extra) > 0 {
				if err := printObject(extra, out); err != nil {
					return err
				}
				fmt.Fprintln(out)
			}
			return printRows(items, next, out)
		}
		return printObject(t, out)
	default:
		_, err := fmt.Fprintln(out, cell(v))
		return err
	}
}

// printRows prints one row per item with a header of the union of keys.
func printRows(items []any, next string, out io.Writer) error {
	if len(items) == 0 {
		_, err := fmt.Fprintln(out, "(no items)")
		return err
	}
	var cols []string
	seen := map[string]bool{}
	rows := make([]map[string]any, 0, len(items))
	for _, it := range items {
		obj, ok := it.(map[string]any)
		if !ok {
			// A list of scalars: one per line.
			for _, s := range items {
				fmt.Fprintln(out, cell(s))
			}
			return nil
		}
		rows = append(rows, obj)
		for _, k := range orderedKeys(obj) {
			if !seen[k] {
				seen[k] = true
				cols = append(cols, k)
			}
		}
	}
	// id and name first, timestamps last: what a person scans for.
	sort.SliceStable(cols, func(i, j int) bool { return colRank(cols[i]) < colRank(cols[j]) })
	widths := make([]int, len(cols))
	table := make([][]string, 0, len(rows)+1)
	header := make([]string, len(cols))
	for i, c := range cols {
		header[i] = strings.ToUpper(c)
		widths[i] = utf8.RuneCountInString(header[i])
	}
	table = append(table, header)
	for _, r := range rows {
		line := make([]string, len(cols))
		for i, c := range cols {
			line[i] = cell(r[c])
			if w := utf8.RuneCountInString(line[i]); w > widths[i] {
				widths[i] = w
			}
		}
		table = append(table, line)
	}
	if err := writeTable(table, widths, out); err != nil {
		return err
	}
	if next != "" {
		_, err := fmt.Fprintf(out, "\nnext: %s\n", next)
		return err
	}
	return nil
}

// writeTable prints header and rows with each column padded to its width.
func writeTable(table [][]string, widths []int, out io.Writer) error {
	for _, line := range table {
		var sb strings.Builder
		for i, v := range line {
			if i > 0 {
				sb.WriteString("  ")
			}
			sb.WriteString(v)
			if i < len(line)-1 {
				sb.WriteString(strings.Repeat(" ", widths[i]-utf8.RuneCountInString(v)))
			}
		}
		if _, err := fmt.Fprintln(out, strings.TrimRight(sb.String(), " ")); err != nil {
			return err
		}
	}
	return nil
}

func printObject(obj map[string]any, out io.Writer) error {
	keys := orderedKeys(obj)
	width := 0
	for _, k := range keys {
		if n := utf8.RuneCountInString(k); n > width {
			width = n
		}
	}
	for _, k := range keys {
		if _, err := fmt.Fprintf(out, "%-*s  %s\n", width, k, cell(obj[k])); err != nil {
			return err
		}
	}
	return nil
}

// orderedKeys returns an object's keys in the order the JSON had them. encoding/json loses
// that order, so the keys are sorted with the same ranking rows use.
func orderedKeys(obj map[string]any) []string {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.SliceStable(keys, func(i, j int) bool {
		if a, b := colRank(keys[i]), colRank(keys[j]); a != b {
			return a < b
		}
		return keys[i] < keys[j]
	})
	return keys
}

func colRank(k string) int {
	switch {
	case k == "id":
		return 0
	case k == "name" || k == "key" || k == "hostname" || k == "email":
		return 1
	case strings.HasSuffix(k, "_id"):
		return 2
	case strings.HasSuffix(k, "_at") || k == "at":
		return 9
	}
	return 5
}

// cell is one value for a column: scalars as they are, times trimmed to the second, nested
// values summarized so a row stays one line. Control characters are quoted.
func cell(v any) string {
	switch t := v.(type) {
	case nil:
		return "-"
	case string:
		if ts, err := time.Parse(time.RFC3339Nano, t); err == nil && strings.Contains(t, "T") {
			return ts.UTC().Format("2006-01-02 15:04:05")
		}
		return sanitizeCell(t)
	case bool:
		if t {
			return "true"
		}
		return "false"
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case []any:
		if len(t) == 0 {
			return "[]"
		}
		scalars := true
		for _, e := range t {
			switch e.(type) {
			case map[string]any, []any:
				scalars = false
			}
		}
		if scalars && len(t) <= 4 {
			parts := make([]string, len(t))
			for i, e := range t {
				parts[i] = cell(e)
			}
			return strings.Join(parts, ",")
		}
		return fmt.Sprintf("[%d items]", len(t))
	case map[string]any:
		// A nested object is summarized by its most telling key.
		for _, k := range []string{"name", "status", "state", "id", "kind", "type", "url", "path", "hostname"} {
			if s, ok := t[k]; ok {
				return cell(s)
			}
		}
		return fmt.Sprintf("{%d fields}", len(t))
	}
	return fmt.Sprint(v)
}

func sanitizeCell(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, s)
	if utf8.RuneCountInString(s) > 60 {
		return string([]rune(s)[:57]) + "..."
	}
	return s
}
