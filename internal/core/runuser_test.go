package core

import "testing"

func TestValidRunUser(t *testing.T) {
	for s, want := range map[string]bool{
		"": true, "1000": true, "1000:1000": true, "node": true, "node:node": true, "1000:users": true, "root": true,
		"0:0": true, "_apt": true, "a.b-c": true,
		"1000:": false, ":1000": false, "a:b:c": false, "-x": false, "a b": false, "$(id)": false, "a;b": false,
		"99999999999": false, "4294967295": false, "a\nb": false, "user'x": false,
	} {
		if got := ValidRunUser(s); got != want {
			t.Errorf("ValidRunUser(%q) = %v, want %v", s, got, want)
		}
	}
	for s, want := range map[string]bool{"": false, "0": true, "0:0": true, "root": true, "root:x": true, "1000": false, "node": false} {
		if got := RunUserIsRoot(s); got != want {
			t.Errorf("RunUserIsRoot(%q) = %v, want %v", s, got, want)
		}
	}
}
