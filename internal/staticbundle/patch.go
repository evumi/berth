package staticbundle

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
)

// Rule files are compiled into the manifest, never exposed as downloadable
// assets. Track their share separately so a patch can reapply changed settings.
type RuleSources struct {
	Redirects int `json:"redirects"`
	Headers   int `json:"headers"`
}

func (m Manifest) inheritedRules(opts *PackOptions) error {
	r, h := m.Redirects, m.Headers
	if src := m.RuleSources; src != nil {
		if src.Redirects < 0 || src.Redirects > len(r) || src.Headers < 0 || src.Headers > len(h) {
			return errors.New("invalid static rule counts")
		}
		r = r[len(r)-src.Redirects:]
		h = h[:src.Headers]
	} else {
		// Older bundles have only merged rules. Don't duplicate an unchanged
		// service prefix/suffix when migrating one of them.
		if decl, err := CompileRedirects(opts.Redirects); err == nil && len(decl) <= len(r) && slices.EqualFunc(r[:len(decl)], decl, redirectRuleEqual) {
			r = r[len(decl):]
		}
		if decl, err := CompileHeaders(opts.Headers); err == nil && len(decl) <= len(h) && slices.EqualFunc(h[len(h)-len(decl):], decl, headerRuleEqual) {
			h = h[:len(h)-len(decl)]
		}
	}
	opts.fileRedirects = r
	opts.fileHeaders = h
	return nil
}

func redirectRuleEqual(a, b RedirectRule) bool {
	return a.From == b.From && a.To == b.To && a.Status == b.Status && a.Force == b.Force
}

func headerRuleEqual(a, b HeaderRule) bool {
	return a.Path == b.Path && maps.Equal(a.Headers, b.Headers)
}

// Patch reads unchanged entries directly from the verified source, one at a
// time. Input paths are exact manifest keys, never host filesystem names.
func (b *Bundle) Patch(dest string, upserts []MemoryFile, deleted []string, opts PackOptions) (*PackResult, error) {
	if len(upserts)+len(deleted) == 0 || len(upserts) > MaxFiles || len(deleted) > MaxFiles {
		return nil, errors.New("invalid patch size")
	}
	opts.PromoteSingleHTML, opts.StripSingleRoot = false, false
	if err := b.manifest.inheritedRules(&opts); err != nil {
		return nil, err
	}
	touched := map[string]bool{}
	touch := func(name string) error {
		if clean, err := CleanPath(name); err != nil || clean != name || touched[name] {
			return errors.New("invalid or duplicate patch path")
		}
		touched[name] = true
		switch name {
		case RedirectsFile:
			opts.fileRedirects = nil
		case HeadersFile:
			opts.fileHeaders = nil
		}
		return nil
	}
	for _, name := range deleted {
		if err := touch(name); err != nil {
			return nil, err
		}
	}
	var inputs packInputs
	for _, f := range upserts {
		if err := touch(f.Path); err != nil {
			return nil, err
		}
		if err := inputs.add(f.Path, int64(len(f.Data)), func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(f.Data)), nil }); err != nil {
			return nil, err
		}
	}
	for name, meta := range b.manifest.Files {
		if touched[name] {
			continue
		}
		if err := inputs.add(name, meta.Size, func() (io.ReadCloser, error) {
			e, ok := b.Lookup(name)
			if !ok {
				return nil, errors.New("missing static file")
			}
			return io.NopCloser(e.RawReader()), nil
		}); err != nil {
			return nil, err
		}
	}
	return inputs.pack(dest, opts)
}

type Change struct {
	Path       string `json:"path"`
	BeforeSize *int64 `json:"before_size,omitempty"`
	AfterSize  *int64 `json:"after_size,omitempty"`
	BeforeSHA  string `json:"before_sha256,omitempty"`
	AfterSHA   string `json:"after_sha256,omitempty"`
	Text       bool   `json:"text"`
}

type Diff struct {
	Added     []Change `json:"added"`
	Removed   []Change `json:"removed"`
	Modified  []Change `json:"modified"`
	Unchanged []Change `json:"unchanged"`
}

func comparableText(f FileMeta) bool {
	mt, _, _ := strings.Cut(f.ContentType, ";")
	return f.Size <= 4<<20 && (strings.HasPrefix(mt, "text/") || mt == "application/json" || mt == "application/javascript" || mt == "application/xml" || mt == "image/svg+xml" || strings.HasSuffix(mt, "+json"))
}

func Compare(a, b map[string]FileMeta) Diff {
	d := Diff{[]Change{}, []Change{}, []Change{}, []Change{}}
	names := make([]string, 0, len(a)+len(b))
	for key := range a {
		names = append(names, key)
	}
	for key := range b {
		if _, ok := a[key]; !ok {
			names = append(names, key)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		before, had := a[name]
		after, has := b[name]
		c := Change{Path: name, BeforeSHA: before.SHA256, AfterSHA: after.SHA256, Text: (!had || comparableText(before)) && (!has || comparableText(after))}
		if had {
			c.BeforeSize = &before.Size
		}
		if has {
			c.AfterSize = &after.Size
		}
		switch {
		case !had:
			d.Added = append(d.Added, c)
		case !has:
			d.Removed = append(d.Removed, c)
		case before.SHA256 != after.SHA256:
			d.Modified = append(d.Modified, c)
		default:
			d.Unchanged = append(d.Unchanged, c)
		}
	}
	return d
}
