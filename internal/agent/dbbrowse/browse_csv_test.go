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
