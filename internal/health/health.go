// Package health exposes scan status over HTTP for monitoring (Uptime Kuma, Prometheus, dashboards).
package health

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Status is the snapshot returned by /healthz and rendered in /metrics.
type Status struct {
	DryRun             bool      `json:"dry_run"`
	LastScanInProgress bool      `json:"last_scan_in_progress"`
	LastScanStart      time.Time `json:"last_scan_start,omitempty"`
	LastScanEnd        time.Time `json:"last_scan_end,omitempty"`
	LastScanSeconds    float64   `json:"last_scan_seconds"`
	LastScanClassified int       `json:"last_scan_classified"`
	LastScanFailed     int       `json:"last_scan_failed"`
	LastError          string    `json:"last_error,omitempty"`
	TotalClassified    uint64    `json:"total_classified"`
	TotalFailed        uint64    `json:"total_failed"`
	TotalActioned      uint64    `json:"total_actioned"`
	DailyUsed          int       `json:"daily_used"`
	DailyLimit         int       `json:"daily_limit"`
}

// Tracker is safe for concurrent use by the sorter workers and the HTTP handler.
type Tracker struct {
	mu sync.RWMutex
	st Status
}

func New() *Tracker { return &Tracker{} }

// ScanStarted marks the beginning of a scan cycle.
func (t *Tracker) ScanStarted(dryRun bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.st.DryRun = dryRun
	t.st.LastScanInProgress = true
	t.st.LastScanStart = time.Now().UTC()
}

// ScanFinished records the outcome of a finished scan cycle.
func (t *Tracker) ScanFinished(classified, failed int, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now().UTC()
	t.st.LastScanInProgress = false
	t.st.LastScanEnd = now
	t.st.LastScanClassified = classified
	t.st.LastScanFailed = failed
	if !t.st.LastScanStart.IsZero() {
		t.st.LastScanSeconds = now.Sub(t.st.LastScanStart).Seconds()
	}
	if err != nil {
		t.st.LastError = err.Error()
	} else {
		t.st.LastError = ""
	}
	t.st.TotalClassified += uint64(max(classified, 0))
	t.st.TotalFailed += uint64(max(failed, 0))
}

// SetDaily records today's processed count and the configured daily limit.
func (t *Tracker) SetDaily(used, limit int) {
	t.mu.Lock()
	t.st.DailyUsed = used
	t.st.DailyLimit = limit
	t.mu.Unlock()
}

// AddActioned counts assets that were actually filed into an album / archived.
func (t *Tracker) AddActioned(n int) {
	if n <= 0 {
		return
	}
	t.mu.Lock()
	t.st.TotalActioned += uint64(n)
	t.mu.Unlock()
}

// Snapshot returns a copy of the current status.
func (t *Tracker) Snapshot() Status {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.st
}

// Handler serves GET /healthz (JSON) and GET /metrics (Prometheus text format).
func Handler(t *Tracker) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "status": t.Snapshot()})
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		s := t.Snapshot()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		var b strings.Builder
		metric := func(name, typ, help string, value any) {
			fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n%s %v\n", name, help, name, typ, name, value)
		}
		boolF := func(v bool) int {
			if v {
				return 1
			}
			return 0
		}
		metric("sorter_scan_in_progress", "gauge", "1 while a scan cycle is running.", boolF(s.LastScanInProgress))
		metric("sorter_dry_run", "gauge", "1 when the last scan ran in dry-run mode.", boolF(s.DryRun))
		epoch := func(t time.Time) float64 {
			if t.IsZero() {
				return 0
			}
			return float64(t.Unix())
		}
		metric("sorter_last_scan_timestamp_seconds", "gauge", "Unix time of the last finished scan.", epoch(s.LastScanEnd))
		metric("sorter_last_scan_duration_seconds", "gauge", "Duration of the last scan cycle.", s.LastScanSeconds)
		metric("sorter_assets_classified_total", "counter", "Total assets classified successfully.", s.TotalClassified)
		metric("sorter_assets_failed_total", "counter", "Total assets that failed classification or apply.", s.TotalFailed)
		metric("sorter_assets_actioned_total", "counter", "Total assets filed into an album or archived.", s.TotalActioned)
		_, _ = w.Write([]byte(b.String()))
	})
	return mux
}
