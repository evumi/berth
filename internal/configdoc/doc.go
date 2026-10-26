// Package configdoc is the project config format and its read protocol, shared by the panel
// (storage, management API, the public /v1/config fallback) and the agent (the node-local
// /v1/config listener). It depends on the standard library only.
package configdoc

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
)

// Limits (docs/API.md "Config").
const (
	MaxDocumentBytes = 512 << 10 // one canonical document
	MaxOrgBytes      = 5 << 20   // current documents of one org together
	KeepVersions     = 50        // versions kept per document
	MaxKeyLen        = 256
	DefaultPort      = 7300
)

var keyRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,256}$`)

// Empty is the canonical empty document, served before the first write (version 0).
var Empty = []byte("{}")

// FieldError is a validation error about one place in the request (API field path).
type FieldError struct {
	Field string
	Msg   string
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Msg }

// ValidKey reports whether k may be a top-level key.
func ValidKey(k string) bool { return keyRE.MatchString(k) }

// Canonical parses raw as one JSON object and returns its canonical bytes: keys sorted at every
// level, no insignificant whitespace, numbers as written, HTML characters not escaped. It checks
// the shape (an object), the top-level keys and the size. Errors are *FieldError with paths under
// field ("document").
func Canonical(raw []byte, field string) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, &FieldError{field, "must be valid JSON"}
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, &FieldError{field, "unexpected data after the JSON value"}
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, &FieldError{field, "must be a JSON object"}
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !ValidKey(k) {
			return nil, &FieldError{field + "." + cut(k, 64), "top-level keys must match ^[A-Za-z0-9_.-]{1,256}$"}
		}
	}
	var b bytes.Buffer
	b.Grow(len(raw))
	if err := writeCanon(&b, v); err != nil {
		return nil, &FieldError{field, err.Error()}
	}
	if b.Len() > MaxDocumentBytes {
		return nil, &FieldError{field, fmt.Sprintf("the document is %d bytes; the limit is %d bytes", b.Len(), MaxDocumentBytes)}
	}
	return b.Bytes(), nil
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func writeCanon(b *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case json.Number:
		b.WriteString(x.String())
	case string:
		writeString(b, x)
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanon(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeString(b, k)
			b.WriteByte(':')
			if err := writeCanon(b, x[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		return fmt.Errorf("unsupported value %T", v)
	}
	return nil
}

func writeString(b *bytes.Buffer, s string) {
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s) // a string always encodes
	b.Write(bytes.TrimSuffix(tmp.Bytes(), []byte("\n")))
}

// Digest is the document's ETag value: the first 16 bytes of SHA-256 of the canonical bytes, hex.
func Digest(canonical []byte) string {
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:16])
}

// TopLevel splits a canonical document into its top-level values (canonical too).
func TopLevel(doc []byte) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(doc, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// Diff names the top-level keys added, removed and changed from old to new (canonical
// documents), each sorted. Values are never part of it (they may be sensitive by mistake).
func Diff(old, new []byte) (added, removed, changed []string) {
	a, _ := TopLevel(old)
	b, _ := TopLevel(new)
	for k, v := range b {
		ov, ok := a[k]
		switch {
		case !ok:
			added = append(added, k)
		case !bytes.Equal(ov, v):
			changed = append(changed, k)
		}
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			removed = append(removed, k)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(changed)
	return added, removed, changed
}

// ---- tokens ----

// TokenPrefix starts every config token.
const TokenPrefix = "bcfg_"

// NewToken returns a new random token: the prefix and 32 random bytes in base64url.
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return TokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// HashToken is what the panel stores and the agent compares: SHA-256 of the token string.
func HashToken(tok string) []byte {
	sum := sha256.Sum256([]byte(tok))
	return sum[:]
}

// WellFormed reports whether tok looks like a config token (cheap check before any lookup).
func WellFormed(tok string) bool {
	rest, ok := strings.CutPrefix(tok, TokenPrefix)
	if !ok || len(rest) != 43 {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(rest)
	return err == nil
}

// HashEqual compares two token hashes in constant time.
func HashEqual(a, b []byte) bool {
	return len(a) == sha256.Size && subtle.ConstantTimeCompare(a, b) == 1
}

// ErrUnauthorized and ErrUnavailable are what a Source returns for a refused token and for an
// environment whose config is not loaded.
var (
	ErrUnauthorized = errors.New("unauthorized")
	ErrUnavailable  = errors.New("config is not available yet")
)
