package core

import (
	"errors"
	"slices"
	"testing"
)

func TestNormalizeValkeyRegions(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
		err  bool
	}{
		{"two", []string{"nrt", "sgp"}, []string{"nrt", "sgp"}, false},
		{"order is kept", []string{"sgp", "nrt", "fra"}, []string{"sgp", "nrt", "fra"}, false},
		{"repeats dropped", []string{"nrt", "sgp", "nrt"}, []string{"nrt", "sgp"}, false},
		{"four", []string{"a", "b", "c", "d"}, []string{"a", "b", "c", "d"}, false},
		{"none", nil, nil, true},
		{"one", []string{"nrt"}, nil, true},
		{"one after repeats", []string{"nrt", "nrt"}, nil, true},
		{"five", []string{"a", "b", "c", "d", "e"}, nil, true},
		{"empty name", []string{"nrt", ""}, nil, true},
		{"bad name", []string{"nrt", "SGP"}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeValkeyRegions(tt.in)
			if tt.err {
				var re *RegionError
				if !errors.As(err, &re) || !errors.Is(err, ErrInvalid) {
					t.Fatalf("err = %v, want a RegionError", err)
				}
				return
			}
			if err != nil || !slices.Equal(got, tt.want) {
				t.Fatalf("= %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestValkeyCellRegion(t *testing.T) {
	order := []string{"sgp", "nrt", "fra"}
	tests := []struct {
		name       string
		node       string
		cells      []string
		home, want string
	}{
		{"its own region", "nrt", []string{"nrt", "sgp"}, "nrt", "nrt"},
		{"own region wins over the order", "fra", []string{"nrt", "sgp", "fra"}, "nrt", "fra"},
		{"no cell in its region: the order decides", "mars", []string{"nrt", "fra"}, "nrt", "nrt"},
		{"the first ready region of the order", "mars", []string{"nrt", "sgp", "fra"}, "nrt", "sgp"},
		{"unlabelled node", "", []string{"nrt", "fra"}, "nrt", "nrt"},
		{"a cell that is not ready is not picked", "fra", []string{"nrt"}, "nrt", "nrt"},
		{"nothing listed: home", "mars", nil, "nrt", "nrt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ValkeyCellRegion(tt.node, order, tt.cells, tt.home); got != tt.want {
				t.Fatalf("= %q, want %q", got, tt.want)
			}
		})
	}
	if !ValkeyRegional.Valid() || !ValkeySingle.Valid() || ValkeyMode("global").Valid() || ValkeyMode("").Valid() {
		t.Fatal("ValkeyMode.Valid")
	}
}
