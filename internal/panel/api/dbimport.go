package api

// Database dump imports (docs/API.md "Database imports"). Listing and reading are for members;
// staging and running an import write to the database, so they are for owners, like SQL writes.

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbimport"
)

func (s *server) dbImportRoutes(r chi.Router) {
	member := s.mw.RequireRole(core.RoleMember)
	owner := s.mw.RequireRole(core.RoleOwner)
	r.With(member).Get("/services/{service}/imports", s.listImports)
	r.With(owner).Post("/services/{service}/imports", s.createImport)
	r.With(member).Get("/services/{service}/imports/{import}", s.getImport)
	r.With(owner).Put("/services/{service}/imports/{import}/content", s.uploadImportChunk)
	r.With(owner).Post("/services/{service}/imports/{import}/start", s.startImport)
	r.With(owner).Post("/services/{service}/imports/{import}/cancel", s.cancelImport)
}

// importError maps the import manager's errors.
func importError(err error) error {
	var ie *dbimport.InputError
	var oe *dbimport.OffsetError
	switch {
	case errors.As(err, &oe):
		return &Error{Status: http.StatusConflict, Code: "upload_offset", Message: oe.Error()}
	case errors.As(err, &ie):
		if ie.Code != "" {
			return &Error{Status: http.StatusUnprocessableEntity, Code: ie.Code, Message: ie.Msg, Field: ie.Field}
		}
		return invalid(ie.Field, ie.Msg)
	case errors.Is(err, core.ErrConflict):
		return conflict(strings.TrimSuffix(err.Error(), ": "+core.ErrConflict.Error()))
	}
	return err
}

// imports loads the URL's service through the org-scoped store first, so another org's ids are
// "not found" before anything else is said about the route.
func (s *server) imports(w http.ResponseWriter, r *http.Request) (*dbimport.Manager, bool) {
	if _, err := s.org(r).Service(r.Context(), chi.URLParam(r, "service")); err != nil {
		s.writeError(w, r, err)
		return nil, false
	}
	if s.d.P2.Imports == nil {
		s.writeError(w, r, unavailable("database imports"))
		return nil, false
	}
	return s.d.P2.Imports, true
}

func (s *server) listImports(w http.ResponseWriter, r *http.Request) {
	m, ok := s.imports(w, r)
	if !ok {
		return
	}
	limit, err := queryInt(r, "limit", 20, 1, 100)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	list, err := m.List(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "service"), limit)
	if err != nil {
		s.writeError(w, r, importError(err))
		return
	}
	writeJSON(w, http.StatusOK, items(list))
}

func (s *server) getImport(w http.ResponseWriter, r *http.Request) {
	m, ok := s.imports(w, r)
	if !ok {
		return
	}
	v, err := m.Get(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "service"), chi.URLParam(r, "import"))
	if err != nil {
		s.writeError(w, r, importError(err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, v)
}

func (s *server) createImport(w http.ResponseWriter, r *http.Request) {
	m, ok := s.imports(w, r)
	if !ok {
		return
	}
	var req dbimport.CreateInput
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	v, err := m.Create(r.Context(), os.OrgID(), chi.URLParam(r, "service"), s.user(r).ID, req)
	if err != nil {
		s.writeError(w, r, importError(err))
		return
	}
	// Never the header value; the URL without its query.
	s.audit(r, os, "database.import.create", "service:"+v.ServiceID, map[string]any{"import_id": v.ID, "source": v.Source,
		"filename": v.Filename, "url": v.SourceURL, "size_bytes": v.SizeBytes, "auth_header": req.HeaderValue != ""})
	writeJSON(w, http.StatusCreated, v)
}

func (s *server) uploadImportChunk(w http.ResponseWriter, r *http.Request) {
	m, ok := s.imports(w, r)
	if !ok {
		return
	}
	offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil || offset < 0 {
		s.writeError(w, r, invalid("offset", "offset must be the byte position of the chunk"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, dbimport.MaxChunk)
	v, err := m.Append(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "service"), chi.URLParam(r, "import"), offset, r.Body)
	if err != nil {
		if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
			err = invalid("", "an upload chunk carries at most 16 MiB")
		}
		s.writeError(w, r, importError(err))
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) startImport(w http.ResponseWriter, r *http.Request) {
	m, ok := s.imports(w, r)
	if !ok {
		return
	}
	var req dbimport.StartInput
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	v, err := m.Start(r.Context(), os.OrgID(), chi.URLParam(r, "service"), chi.URLParam(r, "import"), s.user(r).ID, req)
	if err != nil {
		s.writeError(w, r, importError(err))
		return
	}
	s.audit(r, os, "database.import.start", "service:"+v.ServiceID, map[string]any{"import_id": v.ID, "filename": v.Filename,
		"format": v.Format, "environment_id": v.EnvironmentID, "options": v.Options, "backup_id": v.BackupID})
	writeJSON(w, http.StatusAccepted, v)
}

func (s *server) cancelImport(w http.ResponseWriter, r *http.Request) {
	m, ok := s.imports(w, r)
	if !ok {
		return
	}
	os := s.org(r)
	v, err := m.Cancel(r.Context(), os.OrgID(), chi.URLParam(r, "service"), chi.URLParam(r, "import"))
	if err != nil {
		s.writeError(w, r, importError(err))
		return
	}
	s.audit(r, os, "database.import.cancel", "service:"+v.ServiceID, map[string]any{"import_id": v.ID, "status": v.Status})
	writeJSON(w, http.StatusOK, v)
}
