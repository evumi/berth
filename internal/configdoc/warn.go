package configdoc

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Warning flags a value that looks like a secret. It names the place, never the value.
type Warning struct {
	Path string `json:"path"`
	Code string `json:"code"` // secret_pattern | secret_key_name
}

const maxWarnings = 20

var (
	secretPatterns = regexp.MustCompile(`(sk|rk)_live_[0-9A-Za-z]{8,}|AKIA[0-9A-Z]{16}|gh[pousr]_[0-9A-Za-z]{20,}|github_pat_[0-9A-Za-z_]{20,}|xox[bpas]-[0-9A-Za-z-]{8,}|-----BEGIN`)
	secretKeyName  = regexp.MustCompile(`(?i)(secret|token|password|passwd|key)`)
)

// Scan returns warnings for secret-looking values in a canonical document, in document order
// (keys sorted), at most 20.
func Scan(doc []byte) []Warning {
	var v any
	if err := json.Unmarshal(doc, &v); err != nil {
		return nil
	}
	var out []Warning
	scan(v, "", "", &out)
	return out
}

func scan(v any, path, key string, out *[]Warning) {
	if len(*out) >= maxWarnings {
		return
	}
	switch x := v.(type) {
	case string:
		switch {
		case secretPatterns.MatchString(x):
			*out = append(*out, Warning{Path: path, Code: "secret_pattern"})
		case key != "" && secretKeyName.MatchString(key) && highEntropy(x):
			*out = append(*out, Warning{Path: path, Code: "secret_key_name"})
		}
	case []any:
		for i, e := range x {
			scan(e, path+"["+strconv.Itoa(i)+"]", key, out)
		}
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := k
			if path != "" {
				p = path + "." + k
			}
			scan(x[k], p, k, out)
		}
	}
}

// highEntropy: 16+ characters, no whitespace, at least 3 bits of Shannon entropy per character
// (random tokens; ordinary words and URLs with spaces do not qualify).
func highEntropy(s string) bool {
	if len(s) < 16 || strings.ContainsAny(s, " \t\n") {
		return false
	}
	counts := map[rune]int{}
	n := 0
	for _, r := range s {
		counts[r]++
		n++
	}
	var h float64
	for _, c := range counts {
		p := float64(c) / float64(n)
		h -= p * math.Log2(p)
	}
	return h >= 3
}
