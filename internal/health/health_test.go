package health

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStatusLifecycle(t *testing.T) {
	tr := New()
	tr.ScanStarted(true)
	if s := tr.Snapshot(); !s.LastScanInProgress || !s.DryRun || s.LastScanStart.IsZero() {
		t.Fatalf("unexpected status after start: %+v", s)
	}
	tr.ScanFinished(10, 2, errors.New("boom"))
	tr.AddActioned(3)
	s := tr.Snapshot()
	if s.LastScanInProgress || s.LastScanEnd.IsZero() || s.LastScanSeconds < 0 ||
		s.LastScanClassified != 10 || s.LastScanFailed != 2 || s.LastError != "boom" ||
		s.TotalClassified != 10 || s.TotalFailed != 2 || s.TotalActioned != 3 {
		t.Fatalf("unexpected status after finish: %+v", s)
	}
	// A clean scan clears the previous error and accumulates counters.
	tr.ScanFinished(5, 0, nil)
	s = tr.Snapshot()
	if s.LastError != "" || s.TotalClassified != 15 || s.TotalFailed != 2 {
		t.Fatalf("unexpected status after clean scan: %+v", s)
	}
}

func TestHandler(t *testing.T) {
	tr := New()
	tr.ScanStarted(false)
	tr.ScanFinished(7, 1, nil)
	tr.AddActioned(4)
	h := Handler(tr)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz status %d", rec.Code)
	}
	var body struct {
		OK     bool   `json:"ok"`
		Status Status `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || !body.OK || body.Status.TotalClassified != 7 {
		t.Fatalf("bad /healthz body: %s (err=%v)", rec.Body.String(), err)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status %d", rec.Code)
	}
	out := rec.Body.String()
	for _, want := range []string{
		"sorter_last_scan_duration_seconds",
		"sorter_assets_classified_total 7",
		"sorter_assets_failed_total 1",
		"sorter_assets_actioned_total 4",
		"sorter_dry_run 0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("/metrics missing %q in:\n%s", want, out)
		}
	}
}
