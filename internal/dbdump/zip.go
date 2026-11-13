package dbdump

import (
	"archive/zip"
	"encoding/binary"
	"errors"
	"io"
	"path"
	"strings"
)

// archive/zip allocates every central directory entry before OpenZip sees one, and it reads
// entries from the directory's offset to the end of the file. A dump archive holds a file or
// two: the directory must be small and sit at the end, which bounds that allocation.
const (
	MaxZipEntries   = 1000
	MaxZipDirectory = 1 << 20
)

// ErrZipDirectory refuses a zip whose central directory is too large or not at its end.
var ErrZipDirectory = errors.New("the zip archive has too many entries; it must contain one dump file")

// ZipMember is the one dump file inside a zip archive.
type ZipMember struct {
	Name string
	Size uint64 // uncompressed, as the archive claims
	f    *zip.File
}

// Open streams the member's decompressed bytes.
func (m *ZipMember) Open() (io.ReadCloser, error) { return m.f.Open() }

// OpenZip finds the single dump file in a zip archive. Directories and macOS resource forks
// are skipped; anything else beyond one file is ErrZipMembers.
func OpenZip(r io.ReaderAt, size int64) (*ZipMember, error) {
	if err := checkZipDirectory(r, size); err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, err
	}
	var found *zip.File
	for _, f := range zr.File {
		name := f.Name
		if f.FileInfo().IsDir() || strings.HasPrefix(name, "__MACOSX/") || strings.HasPrefix(path.Base(name), "._") || path.Base(name) == ".DS_Store" {
			continue
		}
		if found != nil {
			return nil, ErrZipMembers
		}
		found = f
	}
	if found == nil {
		return nil, ErrZipMembers
	}
	return &ZipMember{Name: found.Name, Size: found.UncompressedSize64, f: found}, nil
}

var errNotZipEnd = errors.New("zip: not a valid zip file")

// checkZipDirectory finds the end of central directory the way archive/zip does (last 1 KiB,
// then last 65 KiB; zip64 records) and refuses an archive whose directory is large, or where
// archive/zip would read entry headers from far before the end of the file.
func checkZipDirectory(r io.ReaderAt, size int64) error {
	const endLen, end64Len, locLen = 22, 56, 20
	var buf []byte
	endOff := int64(-1)
	for _, n := range []int64{1024, 65 * 1024} {
		n = min(n, size)
		buf = make([]byte, n)
		if _, err := r.ReadAt(buf, size-n); err != nil && err != io.EOF {
			return err
		}
		if p := findEnd(buf, endLen); p >= 0 {
			buf, endOff = buf[p:], size-n+int64(p)
			break
		}
	}
	if endOff < 0 {
		return errNotZipEnd
	}
	entries := uint64(binary.LittleEndian.Uint16(buf[10:]))
	dirSize := uint64(binary.LittleEndian.Uint32(buf[12:]))
	dirOffset := uint64(binary.LittleEndian.Uint32(buf[16:]))
	if entries == 0xffff || dirSize == 0xffffffff || dirOffset == 0xffffffff {
		if endOff < locLen {
			return errNotZipEnd
		}
		loc := make([]byte, locLen)
		if _, err := r.ReadAt(loc, endOff-locLen); err != nil {
			return err
		}
		if string(loc[:4]) == "PK\x06\x07" {
			off := binary.LittleEndian.Uint64(loc[8:])
			if off > uint64(size) || uint64(size)-off < end64Len {
				return errNotZipEnd
			}
			rec := make([]byte, end64Len)
			if _, err := r.ReadAt(rec, int64(off)); err != nil {
				return err
			}
			if string(rec[:4]) != "PK\x06\x06" {
				return errNotZipEnd
			}
			endOff = int64(off)
			entries = binary.LittleEndian.Uint64(rec[32:])
			dirSize = binary.LittleEndian.Uint64(rec[40:])
			dirOffset = binary.LittleEndian.Uint64(rec[48:])
		}
	}
	if entries > MaxZipEntries || dirSize > MaxZipDirectory || dirOffset > uint64(size) || dirSize > uint64(endOff) {
		return ErrZipDirectory
	}
	// archive/zip reads headers from endOff-dirSize, or from dirOffset when that is earlier
	// and holds a header (a wrong base offset); either way up to the end of the file.
	start := uint64(endOff) - dirSize
	if dirOffset < start {
		start = dirOffset
	}
	if uint64(size)-start > MaxZipDirectory+65*1024+end64Len+locLen {
		return ErrZipDirectory
	}
	return nil
}

// findEnd is archive/zip's findSignatureInBlock.
func findEnd(b []byte, endLen int) int {
	for i := len(b) - endLen; i >= 0; i-- {
		if b[i] == 'P' && b[i+1] == 'K' && b[i+2] == 0x05 && b[i+3] == 0x06 {
			n := int(b[i+endLen-2]) | int(b[i+endLen-1])<<8
			if n+endLen+i > len(b) {
				return -1
			}
			return i
		}
	}
	return -1
}
