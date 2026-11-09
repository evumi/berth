package core

import (
	"errors"
	"slices"
	"testing"
)

func TestNormalizeDeploymentRegions(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want []string
		bad  int // index of the error, -2 = none
	}{
		{nil, []string{}, -2},
		{[]string{}, []string{}, -2},
		{[]string{"us-west", "hk", "us-west"}, []string{"us-west", "hk"}, -2},
		{[]string{"hk", ""}, nil, 1},
		{[]string{"HK"}, nil, 0},
		{[]string{"9k"}, nil, 0},
		{[]string{"hk", "a b"}, nil, 1},
	} {
		got, err := NormalizeDeploymentRegions(tc.in)
		if tc.bad == -2 {
			if err != nil || !slices.Equal(got, tc.want) || got == nil {
				t.Errorf("%v: got %v, %v", tc.in, got, err)
			}
			continue
		}
		var re *RegionError
		if !errors.As(err, &re) || re.Index != tc.bad || !errors.Is(err, ErrInvalid) {
			t.Errorf("%v: err %v, want index %d", tc.in, err, tc.bad)
		}
	}
	many := []string{}
	for i := 0; i <= MaxDeploymentRegions; i++ {
		many = append(many, "r"+string(rune('a'+i)))
	}
	if _, err := NormalizeDeploymentRegions(many); err == nil {
		t.Fatal("too many regions accepted")
	}
}

func TestInRegions(t *testing.T) {
	if !InRegions("", nil) || !InRegions("hk", nil) {
		t.Fatal("auto must allow every node")
	}
	if InRegions("", []string{"hk"}) || InRegions("sg", []string{"hk"}) || !InRegions("hk", []string{"us-west", "hk"}) {
		t.Fatal("selected list must be strict")
	}
}
