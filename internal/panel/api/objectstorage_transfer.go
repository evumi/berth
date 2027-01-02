package api

import (
	"context"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/panel/objectstorage"
	"github.com/go-chi/chi/v5"
)

func (s *server) uploadStorageObject(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	if r.ContentLength < 0 || r.ContentLength > objectstorage.MaxUploadSize {
		s.writeError(w, r, &objectstorage.Error{Status: 413, Code: "too_large", Message: "Provide a file length of at most 256 MiB."})
		return
	}
	overwrite := r.URL.Query().Get("overwrite")
	if overwrite != "" && overwrite != "true" && overwrite != "false" {
		s.writeError(w, r, invalid("overwrite", "Use true or false."))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	// A canceled context alone does not interrupt a stalled incoming request body.
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(10 * time.Minute))
	r.Body = http.MaxBytesReader(w, r.Body, objectstorage.MaxUploadSize)
	defer r.Body.Close()
	object := objectstorage.Object{Key: r.URL.Query().Get("key"), Size: r.ContentLength, ContentType: r.Header.Get("Content-Type")}
	if object.ContentType == "" {
		object.ContentType = "application/octet-stream"
	}
	err := s.d.ObjectStorage.Upload(ctx, o, p, e, chi.URLParam(r, "bucket"), object, r.Body, overwrite == "true")
	if err == nil {
		// After an error it stays: cleared, a connection whose read ran out of time would be kept,
		// and every later request on it would arrive canceled.
		_ = controller.SetReadDeadline(time.Time{})
		s.storageAudit(r, "object.upload", map[string]any{"bucket": chi.URLParam(r, "bucket"), "size": object.Size})
	}
	s.storageResult(w, r, http.StatusNoContent, nil, err)
}

func (s *server) downloadStorageObject(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	object, body, err := s.d.ObjectStorage.OpenObject(ctx, o, p, e, chi.URLParam(r, "bucket"), r.URL.Query().Get("key"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	defer body.Close()
	// Tenant HTML/SVG must never execute with the panel's origin, even when opened directly.
	kind := "application/octet-stream"
	disposition := "attachment"
	if r.URL.Query().Get("preview") == "true" {
		switch object.ContentType {
		case "image/png", "image/jpeg", "image/gif", "image/webp", "image/avif":
			kind, disposition = object.ContentType, "inline"
		}
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": path.Base(object.Key)}))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	if object.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(object.Size, 10))
	}
	_, _ = io.Copy(w, body)
}
