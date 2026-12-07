package api

import (
	"encoding/csv"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/sandboxes"
	"github.com/evumi/berth/internal/panel/store"
)

// ---- P2e: Managed Background Processes (Panel Fallback) ----

func (s *server) startSandboxProcess(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	var req sandboxes.ProcessStartInput
	if err := decode(w, r, &req, sandboxExecBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	p, err := s.d.Sandboxes.StartProcess(s.sandboxCtx(r), membership(r).OrgID, chi.URLParam(r, "sandbox"), req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *server) listSandboxProcesses(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	items, err := s.d.Sandboxes.ListProcesses(s.sandboxCtx(r), membership(r).OrgID, chi.URLParam(r, "sandbox"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if items == nil {
		items = []core.SandboxProcess{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *server) getSandboxProcess(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	p, err := s.d.Sandboxes.GetProcess(s.sandboxCtx(r), membership(r).OrgID, chi.URLParam(r, "sandbox"), chi.URLParam(r, "proc"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *server) getSandboxProcessLogs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	tail, err := queryInt(r, "tail_bytes", 256<<10, 1, 1<<20)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("tail")); raw != "" && r.URL.Query().Get("tail_bytes") == "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 && v <= 1<<20 {
			tail = v
		}
	}
	logs, err := s.d.Sandboxes.ProcessLogs(s.sandboxCtx(r), membership(r).OrgID, chi.URLParam(r, "sandbox"), chi.URLParam(r, "proc"), tail)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": string(logs)})
}

func (s *server) sendSandboxProcessInput(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	var req struct {
		Data     string `json:"data"`
		Encoding string `json:"encoding"`
	}
	if err := decode(w, r, &req, 1<<20); err != nil {
		s.writeError(w, r, err)
		return
	}
	data, err := decodeSandboxStdin(req.Data, req.Encoding)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Sandboxes.SendProcessInput(s.sandboxCtx(r), membership(r).OrgID, chi.URLParam(r, "sandbox"), chi.URLParam(r, "proc"), data); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) signalSandboxProcess(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	var req struct {
		Signal string `json:"signal"`
	}
	if err := decode(w, r, &req, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Sandboxes.SignalProcess(s.sandboxCtx(r), membership(r).OrgID, chi.URLParam(r, "sandbox"), chi.URLParam(r, "proc"), req.Signal); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) killSandboxProcess(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	if err := s.d.Sandboxes.KillProcess(s.sandboxCtx(r), membership(r).OrgID, chi.URLParam(r, "sandbox"), chi.URLParam(r, "proc")); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- P2e: Stateful Code Interpreter (Panel Fallback) ----

func (s *server) createSandboxCodeContext(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	var req sandboxes.CodeContextInput
	if err := decodeOptional(w, r, &req, 64<<10); err != nil {
		s.writeError(w, r, err)
		return
	}
	c, err := s.d.Sandboxes.CreateCodeContext(s.sandboxCtx(r), membership(r).OrgID, chi.URLParam(r, "sandbox"), req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *server) listSandboxCodeContexts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	items, err := s.d.Sandboxes.ListCodeContexts(s.sandboxCtx(r), membership(r).OrgID, chi.URLParam(r, "sandbox"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if items == nil {
		items = []core.SandboxCodeContext{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *server) deleteSandboxCodeContext(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	if err := s.d.Sandboxes.DeleteCodeContext(s.sandboxCtx(r), membership(r).OrgID, chi.URLParam(r, "sandbox"), chi.URLParam(r, "context")); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) restartSandboxCodeContext(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	c, err := s.d.Sandboxes.RestartCodeContext(s.sandboxCtx(r), membership(r).OrgID, chi.URLParam(r, "sandbox"), chi.URLParam(r, "context"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *server) runSandboxCode(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	var req sandboxes.CodeRunInput
	if err := decode(w, r, &req, sandboxExecBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.d.Sandboxes.RunCode(s.sandboxCtx(r), membership(r).OrgID, chi.URLParam(r, "sandbox"), req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// ---- P2f: Immutable Usage Ledger Query & Export ----

func parseSandboxUsageTime(raw string, endOfDay bool) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		if endOfDay {
			return t.UTC().Add(24*time.Hour - time.Nanosecond), nil
		}
		return t.UTC(), nil
	}
	return time.Time{}, invalid("time", "timestamp must be RFC3339 or YYYY-MM-DD")
}

func parseSandboxUsageQuery(r *http.Request) (store.SandboxUsageQuery, error) {
	q := r.URL.Query()
	from, err := parseSandboxUsageTime(q.Get("from"), false)
	if err != nil {
		return store.SandboxUsageQuery{}, err
	}
	to, err := parseSandboxUsageTime(q.Get("to"), true)
	if err != nil {
		return store.SandboxUsageQuery{}, err
	}
	if !from.IsZero() && !to.IsZero() && to.Before(from) {
		return store.SandboxUsageQuery{}, invalid("to", "to must be after from")
	}
	limit, err := queryInt(r, "limit", 500, 1, 5000)
	if err != nil {
		return store.SandboxUsageQuery{}, err
	}
	projID := strings.TrimSpace(chi.URLParam(r, "project"))
	if projID == "" {
		projID = strings.TrimSpace(q.Get("project_id"))
	}
	return store.SandboxUsageQuery{
		From:           from,
		To:             to,
		Granularity:    strings.TrimSpace(q.Get("granularity")),
		GroupBy:        strings.TrimSpace(q.Get("group_by")),
		ProjectID:      projID,
		ExternalUserID: strings.TrimSpace(q.Get("external_user_id")),
		Template:       strings.TrimSpace(q.Get("template")),
		Limit:          limit,
	}, nil
}

func (s *server) querySandboxUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	q, err := parseSandboxUsageQuery(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	items, err := s.d.Sandboxes.QueryUsage(r.Context(), membership(r).OrgID, q)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if items == nil {
		items = []core.SandboxUsageBucket{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"granularity": firstNonEmpty(q.Granularity, "day"),
		"group_by":    firstNonEmpty(q.GroupBy, "org"),
		"items":       items,
	})
}

func (s *server) exportSandboxUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	q, err := parseSandboxUsageQuery(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	q.Limit = 50000
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "ndjson"
	}
	if format != "ndjson" && format != "csv" {
		s.writeError(w, r, invalid("format", "format must be ndjson or csv"))
		return
	}
	slices, err := s.d.Sandboxes.ListUsageSlices(r.Context(), membership(r).OrgID, q)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if format == "csv" {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="sandbox-usage.csv"`)
		w.WriteHeader(http.StatusOK)
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{
			"window_start", "sandbox_id", "project_id", "external_user_id", "template",
			"node_id", "state", "storage_mode", "duration_seconds",
			"vcpu_seconds", "cpu_core_seconds", "memory_gib_seconds", "storage_gib_seconds",
			"net_rx_bytes", "net_tx_bytes", "data_rx_bytes", "data_tx_bytes", "exec_count",
		})
		for _, sl := range slices {
			_ = cw.Write([]string{
				sl.WindowStart.UTC().Format(time.RFC3339),
				sl.SandboxID,
				sl.ProjectID,
				sl.ExternalUserID,
				sl.Template,
				sl.NodeID,
				string(sl.State),
				string(sl.StorageMode),
				strconv.FormatInt(sl.DurationSeconds, 10),
				strconv.FormatFloat(sl.VCPUSeconds, 'f', 4, 64),
				strconv.FormatFloat(sl.CPUCoreSeconds, 'f', 4, 64),
				strconv.FormatFloat(sl.MemoryGiBSeconds, 'f', 4, 64),
				strconv.FormatFloat(sl.StorageGiBSeconds, 'f', 4, 64),
				strconv.FormatInt(sl.NetRxBytes, 10),
				strconv.FormatInt(sl.NetTxBytes, 10),
				strconv.FormatInt(sl.DataRxBytes, 10),
				strconv.FormatInt(sl.DataTxBytes, 10),
				strconv.FormatInt(sl.ExecCount, 10),
			})
		}
		cw.Flush()
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="sandbox-usage.ndjson"`)
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	for _, sl := range slices {
		_ = enc.Encode(sl)
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
