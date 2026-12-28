package staticbundle

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"runtime"
	"sort"
	"strings"
	"sync"
)

// MemoryFile is a relative path and its already-decoded contents.
type MemoryFile struct {
	Path string
	Data []byte
}

type packSource struct {
	name string
	size int64
	open func() (io.ReadCloser, error)
}

type packInputs struct {
	files []packSource
	total int64
}

// Validate before opening a zip entry or spooling a tar body. addFile independently
// checks actual lengths and rejects duplicate paths after normalization.
func (in *packInputs) add(raw string, size int64, open func() (io.ReadCloser, error)) error {
	name, err := CleanPath(raw)
	if err != nil {
		return fmt.Errorf("staticbundle: %w", err)
	}
	if len(in.files) >= MaxFiles {
		return fmt.Errorf("staticbundle: exceeds maximum file count of %d", MaxFiles)
	}
	if size < 0 || size > MaxFileBytes {
		return fmt.Errorf("staticbundle: invalid size for %q (limit %d MiB)", name, MaxFileBytes>>20)
	}
	in.total += size
	if in.total > MaxBundleBytes {
		return fmt.Errorf("staticbundle: raw files exceed %d MiB", MaxBundleBytes>>20)
	}
	in.files = append(in.files, packSource{name, size, open})
	return nil
}

func (in *packInputs) pack(destPath string, opts PackOptions) (*PackResult, error) {
	if len(in.files) == 0 {
		return nil, errors.New("staticbundle: no files to publish")
	}
	// Stable ordering gives identical content a common digest across transports.
	files := in.files
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
	var root, promoted string
	if opts.StripSingleRoot {
		if first, _, ok := strings.Cut(files[0].name, "/"); ok && strings.HasPrefix(files[len(files)-1].name, first+"/") {
			// All paths in a sorted prefix range share its prefix.
			root = first
			for i := range files {
				files[i].name = strings.TrimPrefix(files[i].name, root+"/")
			}
		}
	}
	if opts.PromoteSingleHTML && len(files) == 1 && files[0].name != "index.html" {
		switch strings.ToLower(path.Ext(files[0].name)) {
		case ".html", ".htm":
			promoted = files[0].name
			if root != "" {
				promoted = root + "/" + promoted
			}
			files[0].name = "index.html"
		}
	}

	pw, err := newPackWriter(destPath, opts)
	if err != nil {
		return nil, err
	}
	defer pw.cleanupOnErr()

	if len(files) == 1 {
		r, err := files[0].open()
		if err != nil {
			return nil, fmt.Errorf("staticbundle: open %q: %w", files[0].name, err)
		}
		err = pw.addFile(files[0].name, r, files[0].size)
		r.Close()
		if err != nil {
			return nil, err
		}
	} else {
		if err := packFilesParallel(pw, files); err != nil {
			return nil, err
		}
	}
	result, err := pw.finish()
	if err != nil {
		return nil, err
	}
	result.StrippedRoot, result.PromotedHTML = root, promoted
	return result, nil
}

// packFilesParallel reads, hashes, and compresses sorted packSources across a
// GOMAXPROCS worker pool while feeding results into pw in exact sorted order.
func packFilesParallel(pw *packWriter, files []packSource) error {
	workers := min(max(runtime.GOMAXPROCS(0), 1), len(files))
	window := min(workers*2, len(files))
	tokens := make(chan struct{}, window)
	ring := make([]chan preparedFile, window)
	for i := range window {
		tokens <- struct{}{}
		ring[i] = make(chan preparedFile, 1)
	}
	type job struct {
		idx  int
		slot int
	}
	jobs := make(chan job, window)
	cancel := make(chan struct{})
	var cancelOnce sync.Once
	doCancel := func() { cancelOnce.Do(func() { close(cancel) }) }

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				select {
				case <-cancel:
					ring[j.slot] <- preparedFile{}
					continue
				default:
				}
				f := files[j.idx]
				pf := prepareSource(f)
				ring[j.slot] <- pf
			}
		}()
	}

	// Producer feeds bounded in-flight jobs.
	go func() {
		defer close(jobs)
		for i := range files {
			select {
			case <-cancel:
				return
			case <-tokens:
			}
			select {
			case <-cancel:
				tokens <- struct{}{}
				return
			default:
			}
			jobs <- job{idx: i, slot: i % window}
		}
	}()

	var firstErr error
	for i := range files {
		pf := <-ring[i%window]
		if firstErr == nil {
			if pf.err != nil {
				firstErr = pf.err
				doCancel()
			} else if err := pw.addPrepared(pf); err != nil {
				firstErr = err
				doCancel()
			}
		}
		if firstErr != nil {
			// Stop waiting for subsequent slots once we cancel; drain happens below.
			doCancel()
			// Break only after releasing token so producer cannot block.
			tokens <- struct{}{}
			break
		}
		tokens <- struct{}{}
	}

	// Wait for producer (which closes jobs) and all workers to finish cleanly.
	// Drain any remaining ring messages while workers wind down.
	doneDrain := make(chan struct{})
	go func() {
		wg.Wait()
		close(doneDrain)
	}()
	for {
		select {
		case <-doneDrain:
			return firstErr
		default:
			drained := false
			for i := range ring {
				select {
				case <-ring[i]:
					select {
					case tokens <- struct{}{}:
					default:
					}
					drained = true
				default:
				}
			}
			if !drained {
				runtime.Gosched()
			}
		}
	}
}

func prepareSource(f packSource) preparedFile {
	clean, err := CleanPath(f.name)
	if err != nil {
		return preparedFile{name: f.name, err: fmt.Errorf("staticbundle: %w", err)}
	}
	if f.size < 0 || f.size > MaxFileBytes {
		return preparedFile{name: clean, err: fmt.Errorf("staticbundle: file %q exceeds maximum file size of %d MiB", clean, MaxFileBytes>>20)}
	}
	r, err := f.open()
	if err != nil {
		return preparedFile{name: clean, err: fmt.Errorf("staticbundle: open %q: %w", clean, err)}
	}
	limit := int64(MaxFileBytes)
	if clean == RedirectsFile || clean == HeadersFile {
		limit = MaxRuleFileBytes
	}
	data, err := readBounded(r, limit, clean)
	r.Close()
	if err != nil {
		return preparedFile{name: clean, err: err}
	}
	return prepareFileBytes(clean, data)
}

func checkDirectory(name string) error {
	if name == "." || name == "./" {
		return nil
	}
	_, err := CleanPath(strings.TrimSuffix(name, "/"))
	return err
}

func ignoreArchiveFile(name string, opts PackOptions) bool {
	return path.Base(name) == ".DS_Store" || path.Base(name) == "Thumbs.db" ||
		strings.HasPrefix(name, "__MACOSX/") || opts.Ignore != nil && opts.Ignore(name, false)
}

// PackMemoryFiles compiles JSON or single-file uploads using the same storage and rule
// format as locally built sites. No file is extracted to its supplied path.
func PackMemoryFiles(files []MemoryFile, destPath string, opts PackOptions) (*PackResult, error) {
	var in packInputs
	for _, f := range files {
		if err := in.add(f.Path, int64(len(f.Data)), func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(f.Data)), nil
		}); err != nil {
			return nil, err
		}
	}
	return in.pack(destPath, opts)
}

// archive/zip builds its entire central directory in memory before returning, and
// cannot trust the declared entry count (it wraps at 65536). Bound those reads as
// well as checking the actual count, then release the budget for file data.
type zipDirectoryReader struct {
	io.ReaderAt
	remaining int64
}

func (r *zipDirectoryReader) ReadAt(b []byte, off int64) (int, error) {
	if r.remaining >= 0 {
		if int64(len(b)) > r.remaining {
			return 0, errors.New("staticbundle: zip directory too large")
		}
		r.remaining -= int64(len(b))
	}
	return r.ReaderAt.ReadAt(b, off)
}

// PackZip accepts a regular-file ZIP and never extracts paths on the host.
func PackZip(r io.ReaderAt, size int64, destPath string, opts PackOptions) (*PackResult, error) {
	if size <= 0 || size > MaxBundleBytes {
		return nil, fmt.Errorf("staticbundle: invalid zip size (limit %d MiB)", MaxBundleBytes>>20)
	}
	reader := &zipDirectoryReader{ReaderAt: r, remaining: MaxFileBytes}
	zr, err := zip.NewReader(reader, size)
	if err != nil {
		return nil, fmt.Errorf("staticbundle: invalid zip: %w", err)
	}
	reader.remaining = -1
	if len(zr.File) > MaxFiles {
		return nil, fmt.Errorf("staticbundle: zip exceeds %d entry limit", MaxFiles)
	}
	var in packInputs
	var total uint64
	for _, f := range zr.File {
		mode := f.Mode()
		if mode.Type() != 0 && mode.Type() != fs.ModeDir || hasUnixLink(f.Extra) {
			return nil, fmt.Errorf("staticbundle: links and special files are not allowed: %q", f.Name)
		}
		if mode.IsDir() {
			if f.UncompressedSize64 != 0 {
				return nil, errors.New("staticbundle: non-empty zip directory entry")
			}
			if err := checkDirectory(f.Name); err != nil {
				return nil, err
			}
			continue
		}
		if f.UncompressedSize64 > MaxFileBytes || f.CompressedSize64 > uint64(size) {
			return nil, fmt.Errorf("staticbundle: invalid zip entry size for %q", f.Name)
		}
		total += f.UncompressedSize64
		if total > MaxTarStreamBytes {
			return nil, errors.New("staticbundle: zip exceeds decompressed size limit")
		}
		name, err := CleanPath(f.Name)
		if err != nil {
			return nil, fmt.Errorf("staticbundle: %w", err)
		}
		if ignoreArchiveFile(name, opts) {
			continue
		}
		if err := in.add(name, int64(f.UncompressedSize64), f.Open); err != nil {
			return nil, err
		}
	}
	return in.pack(destPath, opts)
}

// PKWARE Unix (12 bytes) and ASi Unix (14 bytes) may append a link target
// even when the central directory's mode advertises a regular file.
func hasUnixLink(extra []byte) bool {
	for len(extra) >= 4 {
		id, n := binary.LittleEndian.Uint16(extra), int(binary.LittleEndian.Uint16(extra[2:]))
		extra = extra[4:]
		if n > len(extra) || id == 0x000d && n > 12 || id == 0x756e && n > 14 {
			return true
		}
		extra = extra[n:]
	}
	return false
}
