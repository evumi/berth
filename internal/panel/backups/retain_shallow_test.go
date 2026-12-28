package backups

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type shallowTrackingS3 struct {
	objects         []Object
	recursiveCalls  []string
	shallowCalls    []string
	removed         []string
}

func (s *shallowTrackingS3) List(_ context.Context, _ string, prefix string) ([]Object, error) {
	s.recursiveCalls = append(s.recursiveCalls, prefix)
	var out []Object
	for _, o := range s.objects {
		if strings.HasPrefix(o.Key, prefix) {
			out = append(out, o)
		}
	}
	return out, nil
}

func (s *shallowTrackingS3) ListShallow(_ context.Context, _ string, prefix string) ([]Object, error) {
	s.shallowCalls = append(s.shallowCalls, prefix)
	var out []Object
	for _, o := range s.objects {
		rest, ok := strings.CutPrefix(o.Key, prefix)
		if ok && !strings.Contains(rest, "/") {
			out = append(out, o)
		}
	}
	return out, nil
}

func (s *shallowTrackingS3) Remove(_ context.Context, _ string, key string) error {
	s.removed = append(s.removed, key)
	return nil
}

func TestRetainSkipsPITRWALSubtreeWithShallowLister(t *testing.T) {
	e := setup(t)
	now := e.now
	s3 := &shallowTrackingS3{
		objects: []Object{
			{Key: "org1/" + e.db.ID + "/" + e.prod.ID + "/2026-01-01T00:00:00Z.sql.gz", LastModified: now.Add(-30 * 24 * time.Hour)},
			{Key: "org1/" + e.db.ID + "/" + e.prod.ID + "/2026-01-20T00:00:00Z.sql.gz", LastModified: now.Add(-1 * time.Hour)},
			{Key: "org1/" + e.db.ID + "/" + e.prod.ID + "/pitr/wal/00000001/000000010000000000000001.gz", LastModified: now.Add(-40 * 24 * time.Hour)},
		},
	}
	e.m.cfg.S3 = func(*store.BackupTarget, string) (ObjectStore, error) { return s3, nil }

	tgt := &store.BackupTarget{Bucket: "bak", RetentionDays: 14}
	if err := e.m.retain(context.Background(), "org1", e.db.ID, e.prod, tgt, "secret"); err != nil {
		t.Fatal(err)
	}
	// Recursive List must ONLY scan the narrow volumes/ prefix, never the env/service root or pitr/wal/.
	for _, p := range s3.recursiveCalls {
		if !strings.HasSuffix(p, "/volumes/") {
			t.Fatalf("unexpected recursive List on %q (would scan pitr/wal/)", p)
		}
	}
	if len(s3.shallowCalls) != 2 {
		t.Fatalf("expected 2 shallow listings (env + legacy prod), got %v", s3.shallowCalls)
	}
	if len(s3.removed) != 1 || !strings.Contains(s3.removed[0], "2026-01-01") {
		t.Fatalf("removed = %v", s3.removed)
	}
	_ = core.EnvProduction
}
