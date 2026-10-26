package install

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/evumi/berth/internal/panel/panelurl"
)

// install.sh follows the effective panel URL: an http IP install refuses to serve the script,
// and binding and switching to an https domain lifts that and bakes the new URL in. A value
// that is not a plain URL falls back to the startup one.
func TestScriptFollowsPanelURL(t *testing.T) {
	pu := panelurl.New(panelurl.State{Local: "http://203.0.113.7:7000"})
	h, err := New(Config{PanelURL: "http://203.0.113.7:7000"})
	if err != nil {
		t.Fatal(err)
	}
	h.SetPanelURLFunc(pu.URL)
	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/install.sh", nil))
		return rec
	}
	if rec := get(); rec.Code != http.StatusServiceUnavailable || h.Disabled() == "" {
		t.Fatalf("http IP: %d", rec.Code)
	}
	pu.Set(panelurl.State{Local: "http://203.0.113.7:7000", Pending: "berth.example.com"})
	if rec := get(); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("pending domain must not change the script: %d", rec.Code)
	}
	pu.Set(panelurl.State{Local: "http://203.0.113.7:7000", Active: "berth.example.com"})
	rec := get()
	if rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte("PANEL_URL='https://berth.example.com'")) || h.Disabled() != "" {
		t.Fatalf("after switch: %d\n%s", rec.Code, rec.Body.String())
	}

	h2, _ := New(Config{PanelURL: "https://fallback.example.com"})
	h2.SetPanelURLFunc(func() string { return "https://x.example.com/'; id; '" })
	s, err := h2.Script()
	if err != nil || !bytes.Contains(s, []byte("PANEL_URL='https://fallback.example.com'")) {
		t.Fatalf("bad dynamic value: %v\n%s", err, s)
	}
}
