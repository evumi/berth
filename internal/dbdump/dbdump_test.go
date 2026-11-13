package dbdump

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// customHeader imitates the start of a pg_dump -Fc file: magic, archive version, int sizes,
// format, then length-prefixed strings (database name, server version, pg_dump version).
func customHeader(db, server, dump string) []byte {
	b := []byte("PGDMP\x01\x10\x00\x04\x08\x01")
	for _, s := range []string{db, server, dump} {
		b = append(b, 0, byte(len(s)), 0, 0, 0)
		b = append(b, s...)
	}
	return b
}

func pgTar(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := customHeader("app", "15.4 (Debian 15.4-1)", "15.4")
	if err := tw.WriteHeader(&tar.Header{Name: "toc.dat", Mode: 0o600, Size: int64(len(body)), Format: tar.FormatUSTAR}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(body)
	_ = tw.Close()
	return buf.Bytes()
}

func mongoArchive() []byte {
	b := append([]byte{}, mongoMagic...)
	b = append(b, 0x40, 0, 0, 0, 0x02)
	b = append(b, "server_version\x00"...)
	b = append(b, 6, 0, 0, 0)
	b = append(b, "7.0.4\x00"...)
	return b
}

func TestDetect(t *testing.T) {
	tests := []struct {
		name, file, kind string
		head             []byte
		want             Format
		version, flavor  string
		notes            []string
	}{
		{name: "pg plain", file: "db.sql", kind: "postgres",
			head: []byte("--\n-- PostgreSQL database dump\n--\n\n-- Dumped from database version 16.2 (Debian 16.2-1)\n-- Dumped by pg_dump version 16.2\n\nSET statement_timeout = 0;\nSET client_encoding = 'UTF8';\n"),
			want: PGPlain, version: "16.2"},
		{name: "pg plain with create", file: "all.sql", kind: "postgres",
			head: []byte("-- PostgreSQL database dump\nCREATE DATABASE app;\n\\connect app\nBEGIN;\nSELECT 1;\nCOMMIT;\n"),
			want: PGPlain, notes: []string{NoteCreatesDatabase, NoteHasTransactions}},
		{name: "pg custom", file: "db.dump", kind: "postgres", head: customHeader("app", "17.1 (Debian)", "17.1"), want: PGCustom, version: "17.1"},
		{name: "pg custom name with digits", file: "x", kind: "mysql", head: customHeader("shop", "9.6.24", "9.6.24"), want: PGCustom, version: "9.6.24"},
		{name: "mysql dump", file: "db.sql", kind: "mysql",
			head: []byte("-- MySQL dump 10.13  Distrib 8.0.36, for Linux (x86_64)\n--\n-- Host: localhost    Database: app\n-- Server version\t8.0.36\n\n/*!40101 SET @OLD_CHARACTER_SET_CLIENT=@@CHARACTER_SET_CLIENT */;\n"),
			want: MySQLSQL, version: "8.0.36"},
		{name: "mariadb dump with use", file: "db.sql", kind: "mysql",
			head: []byte("/*M!999999\\- enable the sandbox mode */ \n-- MariaDB dump 10.19  Distrib 10.11.6-MariaDB\n-- Server version\t10.11.6-MariaDB-0+deb12u1\n\nCREATE DATABASE /*!32312 IF NOT EXISTS*/ `app`;\nUSE `app`;\n"),
			want: MySQLSQL, version: "10.11.6", flavor: "mariadb", notes: []string{NoteMariaDB, NoteCreatesDatabase}},
		{name: "bare sql picks the target kind", file: "x.sql", kind: "mysql", head: []byte("CREATE TABLE t (id int);\n"), want: MySQLSQL},
		{name: "bare sql for postgres", file: "x.sql", kind: "postgres", head: []byte("CREATE TABLE t (id int);\n"), want: PGPlain},
		{name: "bare sql, unknown kind, extension", file: "x.sql", kind: "", head: []byte("CREATE TABLE t (id int);\n"), want: PGPlain},
		{name: "mongo archive", file: "db.archive", kind: "mongodb", head: mongoArchive(), want: MongoArchive, version: "7.0.4"},
		{name: "redis rdb", file: "dump.rdb", kind: "redis", head: []byte("REDIS0011\xfa\tredis-ver"), want: RedisRDB},
		{name: "binary garbage", file: "x.bin", kind: "postgres", head: []byte{0, 1, 2, 3, 0xff}, want: Unknown},
		{name: "empty", file: "x.sql", kind: "postgres", head: nil, want: Unknown},
		{name: "directory toc", file: "dump/toc.dat", kind: "postgres", head: []byte{0, 1}, want: PGDirectory},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := Detect(tc.head, tc.file, tc.kind)
			if d.Format != tc.want || d.SourceVersion != tc.version || d.Flavor != tc.flavor || !slices.Equal(d.Notes, tc.notes) {
				t.Fatalf("Detect = %+v, want format %q version %q flavor %q notes %v", d, tc.want, tc.version, tc.flavor, tc.notes)
			}
		})
	}
	t.Run("pg tar", func(t *testing.T) {
		d := Detect(pgTar(t), "db.tar", "postgres")
		if d.Format != PGTar || d.SourceVersion != "15.4" {
			t.Fatalf("Detect = %+v", d)
		}
	})
	t.Run("plain tar is not pg_tar", func(t *testing.T) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_ = tw.WriteHeader(&tar.Header{Name: "other.sql", Size: 5, Mode: 0o600, Format: tar.FormatUSTAR})
		_, _ = tw.Write([]byte("PGDMP"))
		_ = tw.Close()
		if d := Detect(buf.Bytes(), "x.tar", "postgres"); d.Format == PGTar {
			t.Fatalf("Detect = %+v", d)
		}
	})
}

func TestDetectCompression(t *testing.T) {
	tests := []struct {
		name string
		head []byte
		file string
		want Compression
	}{
		{"gzip magic", []byte{0x1f, 0x8b, 8, 0}, "x.sql", Gzip},
		{"zstd magic", []byte{0x28, 0xb5, 0x2f, 0xfd, 0}, "x", Zstd},
		{"zip magic", []byte("PK\x03\x04rest"), "x.sql", Zip},
		{"magic beats extension", []byte("-- PostgreSQL"), "x.sql.gz", None},
		{"short file falls back to extension", []byte{1}, "x.zst", Zstd},
		{"plain", []byte("SELECT 1;"), "x.sql", None},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectCompression(tc.head, tc.file); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStripCompression(t *testing.T) {
	for in, want := range map[string]string{"a.sql.gz": "a.sql", "a.dump.ZST": "a.dump", "a.zip": "a", "a.tgz": "a.tar", "a.sql": "a.sql"} {
		if got := StripCompression(in); got != want {
			t.Errorf("StripCompression(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestVersions(t *testing.T) {
	tests := []struct {
		kind, v, major string
	}{
		{"postgres", "16.2", "16"}, {"postgres", "9.6.24", "9.6"}, {"postgres", "17", "17"},
		{"mysql", "8.0.36", "8.0"}, {"mysql", "8.4", "8.4"}, {"mongodb", "7.0.4", "7.0"},
		{"postgres", "", ""}, {"mysql", "8.x", ""},
	}
	for _, tc := range tests {
		if got := Major(tc.kind, tc.v); got != tc.major {
			t.Errorf("Major(%s, %q) = %q, want %q", tc.kind, tc.v, got, tc.major)
		}
	}
	newer := []struct {
		a, b string
		want bool
	}{{"17", "16", true}, {"16", "17", false}, {"16", "16", false}, {"9.6", "16", false}, {"8.4", "8.0", true}, {"10.11", "8.4", true}, {"", "16", false}, {"17", "", false}}
	for _, tc := range newer {
		if got := Newer(tc.a, tc.b); got != tc.want {
			t.Errorf("Newer(%q, %q) = %v", tc.a, tc.b, got)
		}
	}
}

func TestDecompress(t *testing.T) {
	want := bytes.Repeat([]byte("INSERT INTO t VALUES (1);\n"), 1000)
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(want)
	_ = w.Close()
	var zs bytes.Buffer
	zw, _ := zstd.NewWriter(&zs)
	_, _ = zw.Write(want)
	_ = zw.Close()
	for _, tc := range []struct {
		c Compression
		b []byte
	}{{None, want}, {Gzip, gz.Bytes()}, {Zstd, zs.Bytes()}} {
		r, err := Decompress(tc.c, bytes.NewReader(tc.b))
		if err != nil {
			t.Fatalf("%s: %v", tc.c, err)
		}
		got, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: got %d bytes, err %v", tc.c, len(got), err)
		}
	}
	if _, err := Decompress(Zip, bytes.NewReader(nil)); err == nil {
		t.Fatal("zip is not a stream format")
	}
	if _, err := Decompress(Gzip, bytes.NewReader([]byte("nope"))); err == nil {
		t.Fatal("bad gzip accepted")
	}
}

func TestOpenZip(t *testing.T) {
	build := func(names ...string) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for _, n := range names {
			w, _ := zw.Create(n)
			_, _ = w.Write([]byte("-- PostgreSQL database dump\n"))
		}
		_ = zw.Close()
		return buf.Bytes()
	}
	ok := build("dir/", "__MACOSX/._db.sql", "db.sql")
	m, err := OpenZip(bytes.NewReader(ok), int64(len(ok)))
	if err != nil || m.Name != "db.sql" {
		t.Fatalf("OpenZip = %+v, %v", m, err)
	}
	r, _ := m.Open()
	b, _ := io.ReadAll(r)
	if !bytes.HasPrefix(b, []byte("-- PostgreSQL")) {
		t.Fatalf("member = %q", b)
	}
	for _, bad := range [][]byte{build("a.sql", "b.sql"), build("dir/")} {
		if _, err := OpenZip(bytes.NewReader(bad), int64(len(bad))); err != ErrZipMembers {
			t.Fatalf("want ErrZipMembers, got %v", err)
		}
	}
}

func TestOpenZipBoundsTheDirectory(t *testing.T) {
	build := func(n int) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for i := range n {
			w, _ := zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("__MACOSX/._%d", i), Method: zip.Store})
			_, _ = w.Write(nil)
		}
		w, _ := zw.Create("db.sql")
		_, _ = w.Write([]byte("SELECT 1;\n"))
		_ = zw.Close()
		return buf.Bytes()
	}
	ok := build(10)
	if _, err := OpenZip(bytes.NewReader(ok), int64(len(ok))); err != nil {
		t.Fatalf("small archive: %v", err)
	}
	many := build(MaxZipEntries + 1)
	if _, err := OpenZip(bytes.NewReader(many), int64(len(many))); !errors.Is(err, ErrZipDirectory) {
		t.Fatalf("too many entries: %v", err)
	}
	// A record that declares one entry but puts the directory far from the end: archive/zip
	// would read every header from there on.
	far := append([]byte(nil), ok...)
	end := bytes.LastIndex(far, []byte("PK\x05\x06"))
	far = append(far[:end:end], append(bytes.Repeat([]byte{0}, MaxZipDirectory+200000), far[end:]...)...)
	if _, err := OpenZip(bytes.NewReader(far), int64(len(far))); !errors.Is(err, ErrZipDirectory) {
		t.Fatalf("directory far from the end: %v", err)
	}
	if _, err := OpenZip(bytes.NewReader([]byte("not a zip")), 9); err == nil {
		t.Fatal("garbage accepted")
	}
}
