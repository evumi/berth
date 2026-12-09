package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
)

// multiTagEngine refuses to remove an image by ID while it has more than one tag, the way
// Docker (409) and Podman (a plain 500) do, and untags/removes it when asked tag by tag.
type multiTagEngine struct {
	tags    map[string][]string // image id -> remaining tags
	status  int                 // answer for a refused removal
	removed []string
}

func (f *multiTagEngine) serve(req *http.Request) (*http.Response, error) {
	reply := func(code int, body any) (*http.Response, error) {
		b, _ := json.Marshal(body)
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
	}
	p := req.URL.Path
	switch {
	case strings.HasSuffix(p, "/containers/json"):
		return reply(200, []any{})
	case strings.HasSuffix(p, "/images/json"):
		old := time.Now().Add(-48 * time.Hour).Unix()
		var out []image.Summary
		for id, tags := range f.tags {
			if len(tags) > 0 {
				out = append(out, image.Summary{ID: id, Created: old, RepoTags: tags})
			}
		}
		return reply(200, out)
	case strings.HasSuffix(p, "/system/df"):
		return reply(200, map[string]any{"ImageUsage": map[string]any{}})
	case req.Method == http.MethodGet && strings.HasSuffix(p, "/json") && strings.Contains(p, "/images/"):
		ref := strings.TrimSuffix(p[strings.Index(p, "/images/")+len("/images/"):], "/json")
		for id, tags := range f.tags {
			if id == ref || slices.Contains(tags, ref) {
				return reply(200, map[string]any{"Id": id})
			}
		}
		return reply(404, map[string]string{"message": "no such image"})
	case req.Method == http.MethodDelete && strings.Contains(p, "/images/"):
		if req.URL.Query().Get("force") == "1" {
			return nil, errors.New("image removal must not force")
		}
		ref := p[strings.Index(p, "/images/")+len("/images/"):]
		if tags, ok := f.tags[ref]; ok { // by ID
			if len(tags) > 1 {
				return reply(f.status, map[string]string{"message": "image is referenced in multiple repositories"})
			}
			f.tags[ref] = nil
			f.removed = append(f.removed, ref)
			return reply(200, []image.DeleteResponse{{Deleted: ref}})
		}
		for id, tags := range f.tags {
			if i := slices.Index(tags, ref); i >= 0 {
				f.tags[id] = slices.Delete(slices.Clone(tags), i, i+1)
				f.removed = append(f.removed, ref)
				resp := []image.DeleteResponse{{Untagged: ref}}
				if len(f.tags[id]) == 0 {
					resp = append(resp, image.DeleteResponse{Deleted: id})
				}
				return reply(200, resp)
			}
		}
		return reply(404, map[string]string{"message": "no such image"})
	}
	return reply(404, map[string]string{"message": "unexpected " + p})
}

func TestPruneRemovesMultiTagImageTagByTag(t *testing.T) {
	for _, status := range []int{http.StatusConflict, http.StatusInternalServerError} {
		f := &multiTagEngine{status: status, tags: map[string][]string{
			"img_two":      {"berth/svc_a:dep_1", "berth/svc_a:latest"},
			"img_one":      {"berth/svc_b:dep_1"},
			"img_untagged": {"<none>:<none>"},
		}}
		cli, err := client.New(client.WithHost("http://docker.invalid"), client.WithHTTPClient(&http.Client{Transport: jobRoundTrip(f.serve)}), client.WithAPIVersion("1.52"))
		if err != nil {
			t.Fatal(err)
		}
		r := &Runtime{cli: cli}
		n, _, err := r.pruneImagesScoped(context.Background(), map[string]bool{}, ServiceScope{}, false)
		if err != nil || n != 3 {
			t.Fatalf("status %d: removed %d err %v (removals %v)", status, n, err, f.removed)
		}
		if len(f.tags["img_two"]) != 0 || len(f.tags["img_one"]) != 0 {
			t.Errorf("status %d: tags left %v", status, f.tags)
		}
		// Multi-tag image goes tag by tag; single-tag and untagged images go by immutable ID.
		for _, want := range []string{"berth/svc_a:dep_1", "berth/svc_a:latest", "img_one", "img_untagged"} {
			if !slices.Contains(f.removed, want) {
				t.Errorf("status %d: %s not removed (%v)", status, want, f.removed)
			}
		}
	}
}

func TestImageRemovalRefs(t *testing.T) {
	cases := []struct {
		name string
		im   image.Summary
		want []string
	}{
		{"tags win", image.Summary{ID: "id", RepoTags: []string{"a:1", "a:2"}, RepoDigests: []string{"a@sha256:x"}}, []string{"a:1", "a:2"}},
		{"placeholder tag is no tag", image.Summary{ID: "id", RepoTags: []string{"<none>:<none>"}, RepoDigests: []string{"a@sha256:x"}}, []string{"id"}},
		{"several digest references", image.Summary{ID: "id", RepoDigests: []string{"a@sha256:x", "b@sha256:x"}}, []string{"a@sha256:x", "b@sha256:x"}},
		{"nothing but the id", image.Summary{ID: "id"}, []string{"id"}},
	}
	for _, c := range cases {
		if got := imageRemovalRefs(c.im); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
