package duckquery

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"

	"github.com/evumi/berth/internal/core"
)

func TestNeedsUnionByNameAutoSchemaDetection(t *testing.T) {
	type schemaV1 struct {
		OrgID string `parquet:"org_id"`
		Count int64  `parquet:"count"`
	}
	type schemaV2 struct {
		OrgID string `parquet:"org_id"`
		Count int64  `parquet:"count"`
		Extra string `parquet:"extra"`
	}
	writeParquet := func(t *testing.T, p string, write func(f *os.File) error) {
		t.Helper()
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := write(f); err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	f1 := filepath.Join(dir, "p-00001.parquet")
	f2 := filepath.Join(dir, "p-00002.parquet")
	f3 := filepath.Join(dir, "p-00003.parquet")
	writeParquet(t, f1, func(f *os.File) error {
		w := parquet.NewGenericWriter[schemaV1](f)
		_, err := w.Write([]schemaV1{{OrgID: "org1", Count: 1}})
		if err != nil {
			return err
		}
		return w.Close()
	})
	writeParquet(t, f2, func(f *os.File) error {
		w := parquet.NewGenericWriter[schemaV1](f)
		_, err := w.Write([]schemaV1{{OrgID: "org1", Count: 2}})
		if err != nil {
			return err
		}
		return w.Close()
	})
	writeParquet(t, f3, func(f *os.File) error {
		w := parquet.NewGenericWriter[schemaV2](f)
		_, err := w.Write([]schemaV2{{OrgID: "org1", Count: 3, Extra: "v2"}})
		if err != nil {
			return err
		}
		return w.Close()
	})

	now := time.Date(2026, time.June, 10, 12, 0, 0, 0, time.UTC)
	nq, err := normalizeQueryRequest(QueryRequest{Dataset: core.ColdDatasetEdgeEvents}, now)
	if err != nil {
		t.Fatal(err)
	}
	dcfg := core.DefaultTelemetryPlatform().DuckDBQuery

	// Single file skips union_by_name=true.
	sql1, err := buildHardenedSQL("org1", []string{f1}, nq, dcfg, dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sql1, "union_by_name=true") {
		t.Fatalf("single file should omit union_by_name=true:\n%s", sql1)
	}

	// Multiple files with identical schema skip union_by_name=true.
	sqlSame, err := buildHardenedSQL("org1", []string{f1, f2}, nq, dcfg, dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sqlSame, "union_by_name=true") {
		t.Fatalf("uniform-schema files should omit union_by_name=true:\n%s", sqlSame)
	}

	// Multiple files with differing schemas automatically enable union_by_name=true.
	sqlMixed, err := buildHardenedSQL("org1", []string{f1, f3}, nq, dcfg, dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sqlMixed, "union_by_name=true") {
		t.Fatalf("mixed-schema files must enable union_by_name=true:\n%s", sqlMixed)
	}
}

// Footers are read in the panel process, so a query over many files must not open each of them.
func TestNeedsUnionByNameSkipsProbeForManyFiles(t *testing.T) {
	p := filepath.Join(t.TempDir(), "p.parquet")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	w := parquet.NewGenericWriter[struct {
		OrgID string `parquet:"org_id"`
	}](f)
	if err := errors.Join(w.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
	files := make([]string, maxSchemaProbeFiles+1)
	for i := range files {
		files[i] = p
	}
	if needsUnionByName(files[:maxSchemaProbeFiles], nil) {
		t.Error("identical files were not probed")
	}
	if !needsUnionByName(files, nil) {
		t.Error("footers were read for more files than the limit")
	}
}
