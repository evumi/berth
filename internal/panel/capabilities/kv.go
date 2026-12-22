package capabilities

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/store"
)

// The panel's KV browser (docs/API.md "Project KV"): it runs as the admin user through the
// Valkey's agent, always inside the environment's prefix.

// MaxKeyBytes and MaxValueBytes bound what the browser reads and writes.
const (
	MaxKeyBytes   = 512
	MaxValueBytes = 1 << 20
)

// maxExecCommands is what the agent accepts in one ValkeyExec (valkey.MaxCommands).
const maxExecCommands = 1024

// maxKVScanCount caps one SCAN COUNT so even max-sized keys stay well below the agent's
// RESP reply limit (valkey.MaxTotal) and small pages do not over-fetch.
const maxKVScanCount = 500

var (
	errKeyNotFound = &Error{Status: http.StatusNotFound, Code: "not_found", Message: "no such key"}
	errKVFull      = &Error{Status: http.StatusInsufficientStorage, Code: "kv_full", Message: "the project's KV memory limit is reached"}
)

// KVItem is one key of a list (no value).
type KVItem struct {
	Key        string `json:"key"`
	KeyBase64  string `json:"key_base64,omitempty"` // set when the key is not UTF-8 (then Key is lossy)
	Type       string `json:"type"`
	Size       int64  `json:"size"`        // bytes (MEMORY USAGE), -1 when unknown
	TTLSeconds int64  `json:"ttl_seconds"` // -1: no expiry
}

// KVPage is a list page; Next is the cursor of the next page ("" at the end).
type KVPage struct {
	Items []KVItem `json:"items"`
	Next  string   `json:"next"`
}

// KVValue is one string value.
type KVValue struct {
	Key        string `json:"key"`
	Type       string `json:"type"`
	Value      string `json:"value"`
	Encoding   string `json:"encoding"` // utf8 | base64
	Size       int64  `json:"size"`
	TTLSeconds int64  `json:"ttl_seconds"`
}

// kvTarget checks the environment (and that kv is on for its project) and finds the Valkey cell
// in region ("" or the home region: the home cell). A preview with its own ACL user exists in
// the home cell only.
func (m *Manager) kvTarget(ctx context.Context, orgID, projectID, envID, region string) (*target, string, error) {
	os := m.Store.Org(orgID)
	env, err := capabilityscope.Resolve(ctx, os, projectID, envID)
	if err != nil {
		return nil, "", err
	}
	if env.ProjectID != projectID || env.Status.RemovesData() {
		return nil, "", fmt.Errorf("environment %s: %w", envID, core.ErrNotFound)
	}
	caps, err := os.ProjectCapabilities(ctx, projectID)
	if err != nil {
		return nil, "", err
	}
	enabled := false
	for _, c := range caps {
		enabled = enabled || c == core.CapabilityKV
	}
	if !enabled {
		return nil, "", ErrDisabled
	}
	pv, err := os.ProjectValkey(ctx, projectID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, "", ErrNotReady
	}
	if err != nil {
		return nil, "", err
	}
	c, err := m.cellOf(ctx, os, pv, region)
	if err != nil {
		return nil, "", err
	}
	if !c.Home && env.Kind == core.EnvPreview {
		return nil, "", &Error{Status: http.StatusUnprocessableEntity, Code: "invalid", Field: "region",
			Message: "a preview environment uses the home region's KV store only"}
	}
	if c.Status != store.ValkeyReady {
		return nil, "", ErrNotReady
	}
	t, err := m.target(ctx, os, c.ProjectValkey)
	if err != nil {
		return nil, "", err
	}
	user, _, err := m.ensureUser(ctx, os, env, pv)
	if err != nil {
		return nil, "", ErrNotReady
	}
	return t, UserPrefix(user), nil
}

func checkKey(key string) error {
	if key == "" || len(key) > MaxKeyBytes {
		return &Error{Status: http.StatusUnprocessableEntity, Code: "invalid", Message: "the key must be 1 to 512 bytes"}
	}
	return nil
}

// globEscape quotes the glob characters of SCAN MATCH.
func globEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// The region of each call picks the cell ("" is the home cell); a project that is not regional
// has the home cell only.

// KVList returns a page of the environment's keys that start with prefix (values are not read).
func (m *Manager) KVList(ctx context.Context, orgID, projectID, envID, region, prefix, cursor string, limit int) (*KVPage, error) {
	if len(prefix) > MaxKeyBytes {
		return nil, &Error{Status: http.StatusUnprocessableEntity, Code: "invalid", Message: "prefix is too long"}
	}
	if cursor == "" {
		cursor = "0"
	}
	if _, err := strconv.ParseUint(cursor, 10, 64); err != nil {
		return nil, &Error{Status: http.StatusUnprocessableEntity, Code: "invalid", Message: "cursor must be the next value of the previous page"}
	}
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	t, envPrefix, err := m.kvTarget(ctx, orgID, projectID, envID, region)
	if err != nil {
		return nil, err
	}
	match := globEscape(envPrefix+prefix) + "*"
	var keys [][]byte
	// SCAN may return few keys per call (or none) on a sparse match; keep going for a while
	// without over-fetching on small limits or overflowing the RESP reply budget.
	count := min(limit, maxKVScanCount)
	for i := 0; i < 10 && len(keys) < limit; i++ {
		r, err := m.exec(ctx, t, []string{"SCAN", cursor, "MATCH", match, "COUNT", strconv.Itoa(count)})
		if err != nil {
			return nil, err
		}
		if r[0].GetError() != "" || len(r[0].GetArray()) != 2 {
			return nil, errors.New("valkey: unexpected SCAN reply")
		}
		cursor = string(r[0].GetArray()[0].GetStr())
		batch := r[0].GetArray()[1].GetArray()
		for _, k := range batch {
			keys = append(keys, k.GetStr())
		}
		if cursor == "0" {
			break
		}
		remaining := limit - len(keys)
		if remaining <= 0 {
			break
		}
		if len(batch) == 0 {
			count = min(max(count*2, remaining), maxKVScanCount)
		} else {
			count = min(remaining, maxKVScanCount)
		}
	}
	page := &KVPage{Items: []KVItem{}}
	if cursor != "0" {
		page.Next = cursor
	}
	if len(keys) == 0 {
		return page, nil
	}
	req := &agentpb.ValkeyExec{ContainerId: t.containerID}
	for _, k := range keys {
		req.Commands = append(req.Commands,
			&agentpb.ValkeyCommand{Args: [][]byte{[]byte("TYPE"), k}},
			&agentpb.ValkeyCommand{Args: [][]byte{[]byte("MEMORY"), []byte("USAGE"), k, []byte("SAMPLES"), []byte("0")}},
			&agentpb.ValkeyCommand{Args: [][]byte{[]byte("PTTL"), k}})
	}
	// SCAN's COUNT is a hint: one page can hold more keys than one ValkeyExec may describe.
	var rs []*agentpb.ValkeyReply
	for cmds := range slices.Chunk(req.Commands, maxExecCommands/3*3) {
		part, err := m.execRaw(ctx, t, &agentpb.ValkeyExec{ContainerId: t.containerID, Commands: cmds})
		if err != nil {
			return nil, err
		}
		rs = append(rs, part...)
	}
	for i, k := range keys {
		typ := string(rs[3*i].GetStr())
		if typ == "none" || typ == "" {
			continue // expired or deleted meanwhile
		}
		it := KVItem{Type: typ, Size: -1, TTLSeconds: -1}
		rel := k[len(envPrefix):]
		it.Key = string(rel)
		if !utf8.Valid(rel) {
			it.KeyBase64 = base64.StdEncoding.EncodeToString(rel)
		}
		if r := rs[3*i+1]; r.GetIsInt() {
			it.Size = r.GetInt()
		}
		if r := rs[3*i+2]; r.GetIsInt() && r.GetInt() >= 0 {
			it.TTLSeconds = (r.GetInt() + 999) / 1000
		}
		page.Items = append(page.Items, it)
	}
	return page, nil
}

// wrongType refuses to show or replace a key that is not a string (the browser edits strings).
func wrongType(typ string) error {
	return &Error{Status: http.StatusConflict, Code: "conflict", Message: "the key holds a " + typ + "; only string values can be shown and edited here"}
}

// KVGet returns a string value (other types: 409 conflict naming the type).
func (m *Manager) KVGet(ctx context.Context, orgID, projectID, envID, region, key string) (*KVValue, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	t, envPrefix, err := m.kvTarget(ctx, orgID, projectID, envID, region)
	if err != nil {
		return nil, err
	}
	full := envPrefix + key
	r, err := m.exec(ctx, t, []string{"TYPE", full}, []string{"STRLEN", full}, []string{"PTTL", full})
	if err != nil {
		return nil, err
	}
	typ := string(r[0].GetStr())
	switch {
	case typ == "none":
		return nil, errKeyNotFound
	case typ != "string":
		return nil, wrongType(typ)
	case r[1].GetInt() > MaxValueBytes:
		return nil, &Error{Status: http.StatusUnprocessableEntity, Code: "too_large", Message: "the value is larger than 1 MiB"}
	}
	g, err := m.exec(ctx, t, []string{"GET", full})
	if err != nil {
		return nil, err
	}
	if g[0].GetIsNil() {
		return nil, errKeyNotFound
	}
	v := &KVValue{Key: key, Type: "string", Size: int64(len(g[0].GetStr())), TTLSeconds: -1}
	if r[2].GetIsInt() && r[2].GetInt() >= 0 {
		v.TTLSeconds = (r[2].GetInt() + 999) / 1000
	}
	if b := g[0].GetStr(); utf8.Valid(b) {
		v.Value, v.Encoding = string(b), "utf8"
	} else {
		v.Value, v.Encoding = base64.StdEncoding.EncodeToString(b), "base64"
	}
	return v, nil
}

// KVPut sets a string value; ttl 0 means no expiry. A key of another type is 409 conflict.
func (m *Manager) KVPut(ctx context.Context, orgID, projectID, envID, region, key string, value []byte, ttlSeconds int) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if len(value) > MaxValueBytes {
		return &Error{Status: http.StatusUnprocessableEntity, Code: "too_large", Message: "values are at most 1 MiB"}
	}
	t, envPrefix, err := m.kvTarget(ctx, orgID, projectID, envID, region)
	if err != nil {
		return err
	}
	full := envPrefix + key
	tr, err := m.exec(ctx, t, []string{"TYPE", full})
	if err != nil {
		return err
	}
	if typ := string(tr[0].GetStr()); typ != "none" && typ != "string" {
		return wrongType(typ)
	}
	// SET without EX also clears an earlier expiry (ttl 0: no expiry).
	args := [][]byte{[]byte("SET"), []byte(full), value}
	if ttlSeconds > 0 {
		args = append(args, []byte("EX"), []byte(strconv.Itoa(ttlSeconds)))
	}
	r, err := m.execRaw(ctx, t, &agentpb.ValkeyExec{ContainerId: t.containerID, Commands: []*agentpb.ValkeyCommand{{Args: args}}})
	if err != nil {
		return err
	}
	if e := r[0].GetError(); e != "" {
		if strings.HasPrefix(e, "OOM") {
			return errKVFull
		}
		return errors.New("valkey: SET refused")
	}
	return nil
}

// KVDelete removes a key (any type); not_found when it does not exist.
func (m *Manager) KVDelete(ctx context.Context, orgID, projectID, envID, region, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	t, envPrefix, err := m.kvTarget(ctx, orgID, projectID, envID, region)
	if err != nil {
		return err
	}
	r, err := m.exec(ctx, t, []string{"UNLINK", envPrefix + key})
	if err != nil {
		return err
	}
	if r[0].GetInt() == 0 {
		return errKeyNotFound
	}
	return nil
}
