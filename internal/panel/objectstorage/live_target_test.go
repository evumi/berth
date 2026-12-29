package objectstorage

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// liveTarget stores an application's own object when the pass writes for the first time, after
// the target was listed.
type liveTarget struct {
	*fakeClient
	once sync.Once
	key  string
}

func (l *liveTarget) Write(ctx context.Context, b string, o Object, r io.Reader) error {
	l.once.Do(func() {
		_ = l.fakeClient.Write(ctx, b, Object{Key: l.key, Size: 3, ETag: "app", LastModified: time.Now()}, strings.NewReader("new"))
	})
	return l.fakeClient.Write(ctx, b, o, r)
}

func TestMirrorKeepsObjectsWrittenDuringThePass(t *testing.T) {
	for name, mode := range map[string]int{"stale": mirrorStale, "missing": mirrorMissing} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			src, tgt := newFake(), &liveTarget{fakeClient: newFake(), key: "k099"}
			must(t, src.CreateBucket(ctx, "b"))
			for i := range 100 {
				k := fmt.Sprintf("k%03d", i)
				must(t, src.Write(ctx, "b", Object{Key: k, Size: 3, ETag: "e" + k, LastModified: time.Now().Add(-time.Hour)}, strings.NewReader("old")))
			}
			var st passStats
			must(t, (&Manager{}).mirrorBucket(ctx, src, tgt, "b", mode, time.Time{}, &st))
			if got := tgt.objects["b"][tgt.key].body; got != "new" {
				t.Fatalf("application object = %q after the pass, want it kept", got)
			}
			if st.copied.Load() != 99 {
				t.Fatalf("copied %d objects, want 99", st.copied.Load())
			}
		})
	}
}

func testClient(t *testing.T, m *Manager, srv *httptest.Server) *s3Client {
	t.Helper()
	c, err := m.newClient(context.Background(), Connection{srv.URL, Region, "access", "secretkey", fixedTransport(strings.TrimPrefix(srv.URL, "http://"))})
	must(t, err)
	return c.(*s3Client)
}

func TestVerifyAsksTheServerDespiteCachedToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"token":"t"}`)
	}))
	defer srv.Close()
	m := &Manager{}
	must(t, testClient(t, m, srv).Verify(context.Background()))
	srv.Close()
	if testClient(t, m, srv).Verify(context.Background()) == nil {
		t.Fatal("Verify succeeded for a stopped storage")
	}
}

func TestAdminLogsInAgainOnceAfterUnauthorized(t *testing.T) {
	logins, calls := 0, 0
	valid := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/login" {
			logins++
			valid = fmt.Sprintf("t%d", logins)
			fmt.Fprintf(w, `{"token":%q}`, valid)
			return
		}
		calls++
		if r.Header.Get("Authorization") != "Bearer "+valid {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	c := testClient(t, &Manager{}, srv)
	must(t, c.login(ctx))
	valid = "rotated" // the server restarted and forgot the token
	must(t, c.admin(ctx, "GET", "/api/v1/x", nil, nil))
	if logins != 2 || calls != 2 {
		t.Fatalf("logins=%d calls=%d, want 2 and 2", logins, calls)
	}
}

func TestDeleteBatchFallsBackAndReportsKeys(t *testing.T) {
	type key struct{ Key string }
	type keyError struct{ Key, Code, Message string }
	for name, tc := range map[string]struct {
		multi       func(w http.ResponseWriter, keys []string)
		wantSingles []string
		wantErr     string
		wantMulti   int // over two calls
	}{
		"supported": {
			multi: func(w http.ResponseWriter, keys []string) {
				res := struct {
					XMLName xml.Name `xml:"DeleteResult"`
					Deleted []key
				}{}
				for _, k := range keys {
					res.Deleted = append(res.Deleted, key{k})
				}
				_ = xml.NewEncoder(w).Encode(res)
			},
			wantMulti: 2,
		},
		"not implemented": {
			multi: func(w http.ResponseWriter, _ []string) {
				w.WriteHeader(http.StatusNotImplemented)
				_, _ = io.WriteString(w, `<Error><Code>NotImplemented</Code></Error>`)
			},
			wantSingles: []string{"a", "b", "c", "a", "b", "c"},
			wantMulti:   1,
		},
		"accepted but ignored": {
			multi:       func(http.ResponseWriter, []string) {},
			wantSingles: []string{"a", "b", "c", "a", "b", "c"},
			wantMulti:   2,
		},
		"one key refused": {
			multi: func(w http.ResponseWriter, _ []string) {
				_ = xml.NewEncoder(w).Encode(struct {
					XMLName xml.Name `xml:"DeleteResult"`
					Deleted []key
					Error   []keyError
				}{Deleted: []key{{"a"}, {"c"}}, Error: []keyError{{"b", "AccessDenied", "no"}}})
			},
			wantErr:   `delete "b"`,
			wantMulti: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var singles []string
			multi := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Method == http.MethodDelete {
					singles = append(singles, strings.TrimPrefix(r.URL.Path, "/bucket/"))
					w.WriteHeader(http.StatusNoContent)
					return
				}
				multi++
				var in struct {
					Object []key
				}
				if err := xml.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Error(err)
				}
				keys := []string{}
				for _, k := range in.Object {
					keys = append(keys, k.Key)
				}
				tc.multi(w, keys)
			}))
			defer srv.Close()
			c := testClient(t, &Manager{}, srv)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			for range 2 {
				err := c.DeleteBatch(ctx, "bucket", []string{"a", "b", "c"})
				if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
			}
			if !slices.Equal(singles, tc.wantSingles) || multi != tc.wantMulti {
				t.Fatalf("singles=%v multi=%d, want %v and %d", singles, multi, tc.wantSingles, tc.wantMulti)
			}
		})
	}
}
