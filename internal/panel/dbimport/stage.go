package dbimport

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/evumi/berth/internal/dbdump"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Staged files live at <dir>/<org>/<import>.dump (0600, directories 0700) until the import
// ends or is discarded. The data directory's recovery archive copies an allowlist, so they never
// enter a panel backup.

func (m *Manager) stagePath(orgID, id string) (string, error) {
	if !ids.Valid("org", orgID) && !safeSegment(orgID) || !ids.Valid("imp", id) {
		return "", errors.New("invalid import id")
	}
	return filepath.Join(m.cfg.Dir, orgID, id+".dump"), nil
}

// safeSegment accepts the org ids older installs used (anything without path syntax).
func safeSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`) && len(s) <= 64
}

func (m *Manager) createStage(orgID, id string) error {
	p, err := m.stagePath(orgID, id)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

func (m *Manager) removeStage(orgID, id string) {
	if p, err := m.stagePath(orgID, id); err == nil {
		_ = os.Remove(p)
	}
}

// cleanName keeps the base name of an uploaded file, without control characters.
func cleanName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, `\`, "/"))
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	if name == "." || name == "/" || name == "" {
		return "dump"
	}
	if len(name) > 200 {
		name = name[:200]
	}
	return name
}

// staged describes how to read a staged file: the bytes the agent receives and how they are
// compressed (a zip is unpacked here, so the agent gets its member as is).
type staged struct {
	path        string
	compression dbdump.Compression
	member      string             // zip member name
	inner       dbdump.Compression // the zip member's own compression (a .sql.gz in a zip)
	sendSize    int64              // bytes the agent receives (the member's size for a zip)
}

// wire is the compression of the bytes the agent receives: a zip is unpacked by the panel,
// its member's own gzip or zstd is left to the agent.
func (s *staged) wire() dbdump.Compression {
	if s.compression == dbdump.Zip {
		return s.inner
	}
	return s.compression
}

// open returns the bytes for the agent.
func (s *staged) open() (io.ReadCloser, error) {
	f, err := os.Open(s.path)
	if err != nil {
		return nil, err
	}
	if s.compression != dbdump.Zip {
		return f, nil
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	zm, err := dbdump.OpenZip(f, st.Size())
	if err != nil {
		f.Close()
		return nil, err
	}
	r, err := zm.Open()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &closeBoth{r, f}, nil
}

type closeBoth struct {
	io.ReadCloser
	f *os.File
}

func (c *closeBoth) Close() error { c.ReadCloser.Close(); return c.f.Close() }

// inspect reads the head of a staged file and fills the pre-flight of im.
func inspect(p string, im *store.DatabaseImport, kind, serverVersion, defaultDB string) (*staged, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	head := make([]byte, 8)
	n, _ := io.ReadFull(f, head)
	s := &staged{path: p, compression: dbdump.DetectCompression(head[:n], im.Filename), sendSize: st.Size()}
	name := dbdump.StripCompression(im.Filename)
	var body io.Reader
	switch s.compression {
	case dbdump.Zip:
		zm, err := dbdump.OpenZip(f, st.Size())
		if err != nil {
			if errors.Is(err, dbdump.ErrZipMembers) || errors.Is(err, dbdump.ErrZipDirectory) {
				return nil, &InputError{Msg: err.Error()}
			}
			return nil, &InputError{Msg: "the zip archive cannot be read"}
		}
		s.member, s.sendSize, name = zm.Name, int64(zm.Size), zm.Name
		r, err := zm.Open()
		if err != nil {
			return nil, &InputError{Msg: "the zip archive cannot be read"}
		}
		defer r.Close()
		br := bufio.NewReader(r)
		mhead, _ := br.Peek(8)
		s.inner = dbdump.DetectCompression(mhead, zm.Name)
		switch s.inner {
		case dbdump.None:
			body = br
		case dbdump.Zip:
			return nil, &InputError{Msg: "the zip archive contains another zip archive; extract it first"}
		default:
			dec, err := dbdump.Decompress(s.inner, br)
			if err != nil {
				return nil, &InputError{Msg: fmt.Sprintf("the file in the zip archive looks %s-compressed but cannot be read", s.inner)}
			}
			defer dec.Close()
			body, name = dec, dbdump.StripCompression(zm.Name)
		}
	default:
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		r, err := dbdump.Decompress(s.compression, bufio.NewReader(f))
		if err != nil {
			return nil, &InputError{Msg: fmt.Sprintf("the file looks %s-compressed but cannot be read", s.compression)}
		}
		defer r.Close()
		body = r
	}
	sniff := make([]byte, dbdump.SniffSize)
	n, err = io.ReadFull(body, sniff)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, &InputError{Msg: fmt.Sprintf("the %s data is corrupt", s.compression)}
	}
	d := dbdump.Detect(sniff[:n], name, kind)
	comp := string(s.compression)
	if s.inner != dbdump.None && s.inner != "" {
		comp += "+" + string(s.inner)
	}
	pre := store.ImportPreflight{DetectedFormat: string(d.Format), Compression: comp, InnerName: s.member,
		SourceVersion: d.SourceVersion, ServerVersion: serverVersion, Flavor: d.Flavor, Database: defaultDB, Notes: d.Notes}
	if dbdump.Major(kind, d.SourceVersion) != "" && d.Flavor == "" &&
		dbdump.Newer(dbdump.Major(kind, d.SourceVersion), dbdump.Major(kind, serverVersion)) {
		pre.Warnings = append(pre.Warnings, WarnNewerMajor)
	}
	switch {
	case d.Format == dbdump.Unknown:
		pre.Warnings = append(pre.Warnings, WarnUnknownFormat)
	case !dbdump.Importable(kind, d.Format):
		pre.Warnings = append(pre.Warnings, WarnOtherEngine)
	}
	if d.Flavor == "mariadb" && kind == "mysql" {
		pre.Warnings = append(pre.Warnings, WarnMariaDB)
	}
	im.Preflight = pre
	if dbdump.Importable(kind, d.Format) {
		im.Format = string(d.Format)
	}
	return s, nil
}

// Pre-flight warning codes (the UI words them).
const (
	WarnNewerMajor    = "newer_major"    // the dump comes from a newer major version than the server
	WarnUnknownFormat = "unknown_format" // nothing recognizable: choose the format by hand
	WarnOtherEngine   = "other_engine"   // a dump of another database engine
	WarnMariaDB       = "mariadb_dump"   // a MariaDB dump into MySQL may use incompatible syntax
)

// File helpers: callers name their org store "os", as the rest of the panel does.

func openAppend(p string) (*os.File, error) { return os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0) }

func fileSize(p string) (int64, error) {
	st, err := os.Stat(p)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func readDir(p string) ([]os.DirEntry, error) { return os.ReadDir(p) }

func removeFile(p string) error { return os.Remove(p) }
