package api

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/staticbundle"
)

type staticArchive struct {
	file                *os.File
	body                io.Reader
	filename, mediaType string
	stripRoot           bool
}

// readStaticUpload defers reading a raw body until after authorization. Multipart
// fields can follow the archive, so only that form needs to spool before validation.
func readStaticUpload(w http.ResponseWriter, r *http.Request, in *staticPublish, tmp string) (staticArchive, error) {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Disposition"))
	q := r.URL.Query()
	a := staticArchive{mediaType: mt, filename: cmp.Or(q.Get("filename"), params["filename"])}
	if mt == "multipart/form-data" {
		r.Body = http.MaxBytesReader(w, r.Body, staticbundle.MaxBundleBytes+(2<<20))
		mr, err := r.MultipartReader()
		if err != nil {
			return a, invalid("archive", "invalid multipart upload")
		}
		var gotFile bool
		for i := 0; ; i++ {
			p, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil || i >= 32 {
				return a, invalid("archive", "invalid multipart upload")
			}
			key := p.FormName()
			switch key {
			case "file", "archive", "bundle":
				if gotFile {
					return a, invalid("archive", "provide one file or archive")
				}
				gotFile = true
				_, disposition, _ := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
				a.filename = cmp.Or(a.filename, disposition["filename"])
				a.mediaType, _, _ = mime.ParseMediaType(p.Header.Get("Content-Type"))
				f, err := os.Create(filepath.Join(tmp, "archive"))
				if err != nil {
					return a, err
				}
				a.file = f
				n, err := io.Copy(f, io.LimitReader(p, staticbundle.MaxBundleBytes+1))
				if err != nil {
					return a, err
				}
				if n > staticbundle.MaxBundleBytes {
					return a, &http.MaxBytesError{Limit: staticbundle.MaxBundleBytes}
				}
				a.body = io.NewSectionReader(f, 0, n)
			default:
				b, err := io.ReadAll(io.LimitReader(p, 4097))
				if err != nil || len(b) > 4096 {
					return a, invalid("archive", "invalid upload field")
				}
				if !q.Has(key) {
					q.Set(key, strings.TrimSpace(string(b)))
				}
			}
			_ = p.Close()
		}
		if !gotFile {
			return a, invalid("archive", "missing file or archive")
		}
	} else {
		a.body = http.MaxBytesReader(w, r.Body, staticbundle.MaxBundleBytes)
	}
	in.Environment = cmp.Or(q.Get("environment_id"), q.Get("environment"))
	in.Source, in.Message = q.Get("source"), q.Get("message")
	if q.Has("artifact_kind") {
		in.ArtifactKind = new(q.Get("artifact_kind"))
	}
	if q.Has("title") {
		in.Title = new(q.Get("title"))
	}
	if q.Has("description") {
		in.Description = new(q.Get("description"))
	}
	if q.Has("tags") {
		tags := []string{}
		if raw := q.Get("tags"); raw != "" {
			tags = strings.Split(raw, ",")
		}
		in.Tags = &tags
	}
	if q.Has("base_deployment_id") {
		in.Base = new(q.Get("base_deployment_id"))
	}
	if q.Has("ttl_seconds") {
		n, err := strconv.ParseInt(q.Get("ttl_seconds"), 10, 64)
		if err != nil {
			return a, invalid("ttl_seconds", "expected integer seconds")
		}
		in.TTL = &n
	}
	for key, dst := range map[string]**bool{
		"auto_viewer": &in.Viewer, "directory_listing": &in.Listing, "spa_fallback": &in.SPA,
		"auto_evumi": &in.AutoEvumi, "clean_urls": &in.Clean, "promote_single_html": &in.Promote,
	} {
		if q.Has(key) {
			b, err := strconv.ParseBool(q.Get(key))
			if err != nil {
				return a, invalid(key, "expected a boolean")
			}
			*dst = &b
		}
	}
	switch q.Get("strip_root") {
	case "", "auto", "true":
		a.stripRoot = true
	case "false":
	default:
		return a, invalid("strip_root", "expected auto, true or false")
	}
	if q.Has("force") {
		b, err := strconv.ParseBool(q.Get("force"))
		if err != nil {
			return a, invalid("force", "expected a boolean")
		}
		in.Force = b
	}
	return a, nil
}

func (a staticArchive) pack(dest string, opts staticbundle.PackOptions) (*staticbundle.PackResult, error) {
	r := bufio.NewReader(a.body)
	header, _ := r.Peek(512)
	name := strings.ToLower(a.filename)
	switch {
	case bytes.HasPrefix(header, []byte("PK\x03\x04")) || bytes.HasPrefix(header, []byte("PK\x05\x06")) || strings.HasSuffix(name, ".zip") || a.mediaType == "application/zip":
		// ZIP requires random access to its central directory.
		if sr, ok := a.body.(*io.SectionReader); ok {
			return staticbundle.PackZip(sr, sr.Size(), dest, opts)
		}
		f, err := os.Create(filepath.Join(filepath.Dir(dest), "archive.zip"))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		n, err := io.Copy(f, r)
		if err != nil {
			return nil, err
		}
		return staticbundle.PackZip(f, n, dest, opts)
	case bytes.HasPrefix(header, []byte{0x1f, 0x8b}) || strings.HasSuffix(name, ".tgz") || strings.HasSuffix(name, ".tar.gz") || a.mediaType == "application/gzip":
		gz, err := gzip.NewReader(r)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		return staticbundle.PackTar(gz, dest, opts)
	case len(header) >= 262 && string(header[257:262]) == "ustar", strings.HasSuffix(name, ".tar"), a.mediaType == "application/x-tar", a.filename == "" && (a.mediaType == "" || a.mediaType == "application/octet-stream"):
		return staticbundle.PackTar(r, dest, opts)
	default:
		if a.filename == "" {
			if a.mediaType == "text/html" {
				a.filename = "index.html"
			} else if exts, _ := mime.ExtensionsByType(a.mediaType); len(exts) > 0 {
				a.filename = "file" + exts[0]
			} else {
				a.filename = "file"
			}
		}
		data, err := io.ReadAll(io.LimitReader(r, staticbundle.MaxFileBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > staticbundle.MaxFileBytes {
			return nil, &http.MaxBytesError{Limit: staticbundle.MaxFileBytes}
		}
		return staticbundle.PackMemoryFiles([]staticbundle.MemoryFile{{Path: a.filename, Data: data}}, dest, opts)
	}
}
