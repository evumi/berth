package dbbrowse

import (
	"reflect"
	"strings"
	"testing"
)

func TestCSVResultKeepsBlankRowsOfOneColumn(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want [][]string
	}{
		{"null and empty values", "v\na\n\n\"\"\nb\n\n", [][]string{{"a"}, {""}, {""}, {"b"}, {""}}},
		{"only blank rows", "v\n\n\n\n", [][]string{{""}, {""}, {""}}},
		{"blank line inside a quoted value is not a row", "v\n\"x\n\ny\"\n\nz\n", [][]string{{"x\n\ny"}, {""}, {"z"}}},
		{"escaped quotes", "v\n\"a\"\"b\"\n\n", [][]string{{"a\"b"}, {""}}},
		{"crlf", "v\r\n\r\na\r\n", [][]string{{""}, {"a"}}},
		{"several columns keep their rows", "a,b\n1,\n,2\n", [][]string{{"1", ""}, {"", "2"}}},
		{"no rows", "v\n", [][]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := csvResult([]byte(tc.raw), ',')
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Rows, tc.want) {
				t.Fatalf("rows = %q, want %q", got.Rows, tc.want)
			}
		})
	}
	// The browse query asks for 51 rows so that a 51st one means "more".
	raw := "v\n" + strings.Repeat("a\n\n", 26)
	got, err := csvResult([]byte(raw), ',')
	if err != nil || len(got.Rows) != 52 {
		t.Fatalf("rows = %d, %v", len(got.Rows), err)
	}
}

func TestCSVResultRespectsConfiguredDelimiter(t *testing.T) {
	// One-column header containing a comma with a non-comma delimiter must still quote blank rows.
	got, err := csvResult([]byte("a,b\n1\n\n2\n"), ';')
	if err != nil {
		t.Fatalf("semicolon one-column: %v", err)
	}
	if !reflect.DeepEqual(got.Columns, []string{"a,b"}) || !reflect.DeepEqual(got.Rows, [][]string{{"1"}, {""}, {"2"}}) {
		t.Fatalf("semicolon one-column: cols=%q rows=%q", got.Columns, got.Rows)
	}

	// Multi-column header with non-comma delimiter must NOT be mistaken for a one-column table
	// (which would turn blank lines into single-field "" records and fail with ErrFieldCount).
	got, err = csvResult([]byte("a;b\n1;2\n\n3;4\n"), ';')
	if err != nil {
		t.Fatalf("semicolon multi-column: %v", err)
	}
	if !reflect.DeepEqual(got.Columns, []string{"a", "b"}) || !reflect.DeepEqual(got.Rows, [][]string{{"1", "2"}, {"3", "4"}}) {
		t.Fatalf("semicolon multi-column: cols=%q rows=%q", got.Columns, got.Rows)
	}

	// Tab-delimited single column whose header contains a comma keeps blank rows.
	got, err = csvResult([]byte("col,1\nx\n\ny\n"), '\t')
	if err != nil {
		t.Fatalf("tab one-column: %v", err)
	}
	if !reflect.DeepEqual(got.Columns, []string{"col,1"}) || !reflect.DeepEqual(got.Rows, [][]string{{"x"}, {""}, {"y"}}) {
		t.Fatalf("tab one-column: cols=%q rows=%q", got.Columns, got.Rows)
	}
}
