// Package dbdump knows database dump files: which engine and tool a dump belongs to (from its
// first bytes, with the file name as a hint), how it is compressed, which server version made
// it, and how to decompress it as a stream. The panel uses it for the import pre-flight and
// the agent for decompression, so both agree on the format names sent in RunImport.
package dbdump

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// Format is the dump format; it decides the client that applies it.
type Format string

const (
	PGPlain      Format = "pg_plain"      // pg_dump -Fp: SQL for psql
	PGCustom     Format = "pg_custom"     // pg_dump -Fc: pg_restore
	PGTar        Format = "pg_tar"        // pg_dump -Ft: pg_restore
	PGDirectory  Format = "pg_directory"  // pg_dump -Fd: recognized, not importable yet
	MySQLSQL     Format = "mysql_sql"     // mysqldump / mariadb-dump: SQL for mysql
	MongoArchive Format = "mongo_archive" // mongodump --archive: mongorestore
	RedisRDB     Format = "redis_rdb"     // redis-cli --rdb: recognized, not importable yet
	Unknown      Format = ""
)

// Compression is how the uploaded file is packed.
type Compression string

const (
	None Compression = "none"
	Gzip Compression = "gzip"
	Zstd Compression = "zstd"
	Zip  Compression = "zip"
)

// SniffSize is how many (decompressed) leading bytes Detect wants.
const SniffSize = 64 << 10

// Formats lists the formats each database kind can import, in the order the UI offers them.
var Formats = map[string][]Format{
	"postgres": {PGPlain, PGCustom, PGTar},
	"mysql":    {MySQLSQL},
	"mongodb":  {MongoArchive},
}

// Importable reports whether kind can import f.
func Importable(kind string, f Format) bool {
	for _, g := range Formats[kind] {
		if g == f {
			return true
		}
	}
	return false
}

// KindOf is the engine a format belongs to.
func KindOf(f Format) string {
	switch f {
	case PGPlain, PGCustom, PGTar, PGDirectory:
		return "postgres"
	case MySQLSQL:
		return "mysql"
	case MongoArchive:
		return "mongodb"
	case RedisRDB:
		return "redis"
	}
	return ""
}

// ParseFormat validates a format name from a request.
func ParseFormat(s string) (Format, bool) {
	switch f := Format(s); f {
	case PGPlain, PGCustom, PGTar, MySQLSQL, MongoArchive:
		return f, true
	}
	return Unknown, false
}

var (
	gzipMagic  = []byte{0x1f, 0x8b}
	zstdMagic  = []byte{0x28, 0xb5, 0x2f, 0xfd}
	zipMagic   = []byte("PK\x03\x04")
	pgdmpMagic = []byte("PGDMP")
	// mongodump archives start with the magic number 0x8199e26d, little endian.
	mongoMagic = []byte{0x6d, 0xe2, 0x99, 0x81}
	rdbMagic   = []byte("REDIS")
)

// DetectCompression looks at the first bytes of a file (magic numbers win; the extension only
// decides when the file is too short to tell).
func DetectCompression(head []byte, name string) Compression {
	switch {
	case bytes.HasPrefix(head, gzipMagic):
		return Gzip
	case bytes.HasPrefix(head, zstdMagic):
		return Zstd
	case bytes.HasPrefix(head, zipMagic):
		return Zip
	}
	if len(head) < 4 {
		switch strings.ToLower(extension(name)) {
		case ".gz", ".tgz":
			return Gzip
		case ".zst", ".zstd":
			return Zstd
		case ".zip":
			return Zip
		}
	}
	return None
}

// StripCompression drops a compression extension from a file name ("a.sql.gz" -> "a.sql").
func StripCompression(name string) string {
	lower := strings.ToLower(name)
	for _, ext := range []string{".gz", ".zst", ".zstd", ".zip"} {
		if strings.HasSuffix(lower, ext) {
			return name[:len(name)-len(ext)]
		}
	}
	if strings.HasSuffix(lower, ".tgz") {
		return name[:len(name)-4] + ".tar"
	}
	return name
}

func extension(name string) string {
	if i := strings.LastIndexByte(name, '.'); i >= 0 && !strings.ContainsAny(name[i:], "/\\") {
		return name[i:]
	}
	return ""
}

// Detection is what Detect found.
type Detection struct {
	Format Format `json:"format"`
	// SourceVersion is the server version that produced the dump, when the dump says.
	SourceVersion string `json:"source_version,omitempty"`
	// Flavor is "mariadb" for a MariaDB dump, "" otherwise.
	Flavor string `json:"flavor,omitempty"`
	// Notes are facts worth showing before the import (machine readable codes).
	Notes []string `json:"notes,omitempty"`
}

// Note codes.
const (
	NoteCreatesDatabase = "creates_database" // the dump switches database itself (CREATE DATABASE / USE / \connect)
	NoteMariaDB         = "mariadb_dump"     // a MariaDB dump into MySQL
	NoteHasTransactions = "has_transactions" // plain SQL with its own BEGIN/COMMIT
)

var (
	pgPlainMarkers = [][]byte{[]byte("-- PostgreSQL database dump"), []byte("SET client_encoding"), []byte("pg_catalog.set_config"),
		[]byte("SET standard_conforming_strings")}
	mysqlMarkers = [][]byte{[]byte("-- MySQL dump"), []byte("-- MariaDB dump"), []byte("/*!40101 SET"), []byte("/*!40014 SET"),
		[]byte("/*M!999999"), []byte("ENGINE=InnoDB")}
	pgVersionRe    = regexp.MustCompile(`(?m)^-- Dumped from database version (\d+(?:\.\d+)*)`)
	mysqlVersionRe = regexp.MustCompile(`(?m)^-- Server version\s+(\d+(?:\.\d+)*)(\S*)`)
	mysqlUseRe     = regexp.MustCompile("(?m)^(USE `|CREATE DATABASE )")
	pgConnectRe    = regexp.MustCompile(`(?m)^(\\connect |CREATE DATABASE )`)
	pgTxRe         = regexp.MustCompile(`(?m)^(BEGIN|COMMIT|ROLLBACK);`)
	versionWordRe  = regexp.MustCompile(`^(\d{1,2}\.\d{1,3}(?:\.\d{1,3})?)`)
)

// Detect identifies the dump from its first (decompressed) bytes. kind, the target database
// kind, decides only between ambiguous text formats; name is the file name without its
// compression extension. Unknown means the bytes match no supported format.
func Detect(head []byte, name, kind string) Detection {
	switch {
	case bytes.HasPrefix(head, pgdmpMagic):
		return Detection{Format: PGCustom, SourceVersion: customVersion(head)}
	case isPGTar(head):
		return Detection{Format: PGTar, SourceVersion: customVersion(head[512:])}
	case bytes.HasPrefix(head, mongoMagic):
		return Detection{Format: MongoArchive, SourceVersion: mongoVersion(head)}
	case bytes.HasPrefix(head, rdbMagic):
		return Detection{Format: RedisRDB}
	}
	if isToc(name) {
		return Detection{Format: PGDirectory}
	}
	if !isText(head) {
		return Detection{}
	}
	pg, my := markers(head, pgPlainMarkers), markers(head, mysqlMarkers)
	var d Detection
	switch {
	case my > pg:
		d.Format = MySQLSQL
	case pg > my:
		d.Format = PGPlain
	case kind == "mysql":
		d.Format = MySQLSQL
	case kind == "postgres":
		d.Format = PGPlain
	default:
		lower := strings.ToLower(name)
		if strings.Contains(lower, "mysql") || strings.Contains(lower, "maria") {
			d.Format = MySQLSQL
		} else if strings.HasSuffix(lower, ".sql") || strings.HasSuffix(lower, ".pgsql") || strings.HasSuffix(lower, ".psql") {
			d.Format = PGPlain
		}
	}
	switch d.Format {
	case PGPlain:
		if m := pgVersionRe.FindSubmatch(head); m != nil {
			d.SourceVersion = string(m[1])
		}
		if pgConnectRe.Match(head) {
			d.Notes = append(d.Notes, NoteCreatesDatabase)
		}
		if pgTxRe.Match(head) {
			d.Notes = append(d.Notes, NoteHasTransactions)
		}
	case MySQLSQL:
		if m := mysqlVersionRe.FindSubmatch(head); m != nil {
			d.SourceVersion = string(m[1])
			if bytes.Contains(bytes.ToLower(m[2]), []byte("mariadb")) {
				d.Flavor = "mariadb"
			}
		}
		if bytes.Contains(head, []byte("-- MariaDB dump")) || bytes.Contains(head, []byte("/*M!999999")) {
			d.Flavor = "mariadb"
		}
		if d.Flavor == "mariadb" {
			d.Notes = append(d.Notes, NoteMariaDB)
		}
		if mysqlUseRe.Match(head) {
			d.Notes = append(d.Notes, NoteCreatesDatabase)
		}
	}
	return d
}

func markers(head []byte, ms [][]byte) int {
	n := 0
	for _, m := range ms {
		if bytes.Contains(head, m) {
			n++
		}
	}
	return n
}

func isToc(name string) bool {
	return strings.EqualFold(name, "toc.dat") || strings.HasSuffix(strings.ToLower(name), "/toc.dat")
}

// isText reports whether head looks like SQL text: valid-ish UTF-8 without NUL bytes.
func isText(head []byte) bool {
	if len(head) == 0 {
		return false
	}
	return !bytes.ContainsRune(head, 0)
}

// isPGTar: a pg_dump -Ft archive is a ustar file whose first member is toc.dat.
func isPGTar(head []byte) bool {
	if len(head) < 512+len(pgdmpMagic) || !bytes.Equal(head[257:262], []byte("ustar")) {
		return false
	}
	h, err := tar.NewReader(bytes.NewReader(head)).Next()
	return err == nil && h.Name == "toc.dat" && bytes.HasPrefix(head[512:], pgdmpMagic)
}

// customVersion finds the server version in a custom-format header: after the archive
// version bytes come length-prefixed strings (database name, server version, pg_dump version);
// the first printable run that starts like a version number is the server's.
func customVersion(head []byte) string {
	if len(head) > 1024 {
		head = head[:1024]
	}
	start := len(pgdmpMagic)
	for i := start; i <= len(head); i++ {
		if i < len(head) && head[i] >= 0x20 && head[i] < 0x7f {
			continue
		}
		run := head[start:i]
		if len(run) >= 3 {
			if m := versionWordRe.Find(run); m != nil {
				return string(m)
			}
		}
		start = i + 1
	}
	return ""
}

// mongoVersion reads server_version from the archive prelude (a BSON string field).
func mongoVersion(head []byte) string {
	key := []byte("server_version\x00")
	i := bytes.Index(head, key)
	if i < 0 || i+len(key)+4 > len(head) {
		return ""
	}
	j := i + len(key)
	n := int(binary.LittleEndian.Uint32(head[j : j+4]))
	if n <= 1 || n > 64 || j+4+n > len(head) {
		return ""
	}
	return strings.TrimRight(string(head[j+4:j+4+n]), "\x00")
}

// Major is the release line used to compare versions: "16" for Postgres 16.2, "8.4" for MySQL
// 8.4.3 and "7.0" for MongoDB 7.0.4 (minor releases of those are feature releases).
func Major(kind, v string) string {
	parts := strings.Split(strings.TrimSpace(v), ".")
	if len(parts) == 0 || parts[0] == "" {
		return ""
	}
	for _, p := range parts {
		if _, err := strconv.Atoi(p); err != nil {
			return ""
		}
	}
	if kind == "postgres" {
		// 9.6 and older used two-part majors.
		if n, _ := strconv.Atoi(parts[0]); n < 10 && len(parts) > 1 {
			return parts[0] + "." + parts[1]
		}
		return parts[0]
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return parts[0] + "." + parts[1]
}

// Newer reports whether release line a is newer than b (both from Major). Unknown versions
// are never newer.
func Newer(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(pa), len(pb)); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x > y
		}
	}
	return false
}

// MaxZstdWindow bounds the decoder's memory (zstd --long=27 is the largest common setting).
const MaxZstdWindow = 1 << 28

// Decompress wraps r according to c. Zip is not a stream format; the panel unpacks it with
// OpenZip and sends the member as None.
func Decompress(c Compression, r io.Reader) (io.ReadCloser, error) {
	switch c {
	case None, "":
		return io.NopCloser(r), nil
	case Gzip:
		z, err := gzip.NewReader(r)
		if err != nil {
			return nil, fmt.Errorf("gzip: %w", err)
		}
		return z, nil
	case Zstd:
		z, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(MaxZstdWindow), zstd.WithDecoderMaxMemory(1<<40))
		if err != nil {
			return nil, fmt.Errorf("zstd: %w", err)
		}
		return zstdCloser{z}, nil
	}
	return nil, fmt.Errorf("unsupported compression %q", c)
}

type zstdCloser struct{ *zstd.Decoder }

func (z zstdCloser) Close() error { z.Decoder.Close(); return nil }

// ErrZipMembers means a zip archive does not hold exactly one dump file.
var ErrZipMembers = errors.New("the zip archive must contain exactly one dump file")
