// Package sorter scans Immich, classifies images and files them into albums.
package sorter

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/varptini/immich-ai-sorter/internal/config"
	"github.com/varptini/immich-ai-sorter/internal/health"
	"github.com/varptini/immich-ai-sorter/internal/immich"
	"github.com/varptini/immich-ai-sorter/internal/store"
	"github.com/varptini/immich-ai-sorter/internal/vision"
)

const (
	metaFullScan  = "full_scan_completed"
	metaLastScan  = "last_scan_at"
	metaModelFP   = "model_fingerprint"
	overlap       = time.Hour
	flushGrace    = 30 * time.Second
	maxDryRunSeen = 100_000
)

// fingerprinter is implemented by classifiers that can identify their model and prompt.
type fingerprinter interface {
	Model() string
	PromptHash() string
}

// Immich is the subset of the Immich client used by the sorter.
type Immich interface {
	Search(ctx context.Context, page, size int, createdAfter time.Time) ([]immich.Asset, string, error)
	Thumbnail(ctx context.Context, id, size string) ([]byte, string, error)
	EnsureAlbum(ctx context.Context, name string) (string, error)
	AddToAlbum(ctx context.Context, albumID string, ids []string) error
	Archive(ctx context.Context, ids []string) error
}

// Classifier labels an image.
type Classifier interface {
	Classify(ctx context.Context, img []byte, mime string) (vision.Result, error)
}

// Sorter holds the scan dependencies and state.
type Sorter struct {
	cfg        config.Config
	im         Immich
	ai         Classifier
	st         *store.Store
	albums     map[string]string // album name -> ID cache
	seen       map[string]bool   // dry-run only: avoids re-classifying within one process
	sort       map[string]bool
	health     *health.Tracker
	model      string
	promptHash string
}

// New builds a Sorter.
func New(cfg config.Config, im Immich, ai Classifier, st *store.Store) *Sorter {
	s := &Sorter{cfg: cfg, im: im, ai: ai, st: st, albums: map[string]string{}, seen: map[string]bool{},
		sort: map[string]bool{}, health: health.New()}
	for _, c := range cfg.SortCategories {
		s.sort[c] = true
	}
	if fp, ok := ai.(fingerprinter); ok {
		s.model, s.promptHash = fp.Model(), fp.PromptHash()
	}
	return s
}

// Health returns the live scan tracker exposed over HTTP.
func (s *Sorter) Health() *health.Tracker { return s.health }

func (s *Sorter) fingerprint() string { return s.model + "\x00" + s.promptHash }

func (s *Sorter) albumName(cat string) string { return s.cfg.AlbumName(cat) }

// Run does an initial scan and then, if ScanInterval > 0, keeps scanning until ctx is cancelled.
func (s *Sorter) Run(ctx context.Context) error {
	first := true
	for {
		if err := s.Scan(ctx, first && s.cfg.FullOnStart); err != nil && ctx.Err() == nil {
			slog.Error("scan failed", "err", err)
		}
		first = false
		if s.cfg.ScanInterval == 0 || ctx.Err() != nil {
			return ctx.Err()
		}
		timer := time.NewTimer(s.cfg.ScanInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func (s *Sorter) done(id string) bool {
	if s.cfg.DryRun {
		return s.seen[id]
	}
	if !s.st.Has(id) {
		return false
	}
	if !s.cfg.ReclassifyOnModelChange {
		return true
	}
	r, ok := s.st.Get(id)
	if !ok {
		return false
	}
	return r.Model == s.model && r.PromptHash == s.promptHash
}

// Scan walks the timeline once. When forceFull is false and a full scan was already completed,
// only assets created since the last scan (minus an overlap) are visited.
func (s *Sorter) Scan(ctx context.Context, forceFull bool) (err error) {
	start := time.Now()
	s.health.ScanStarted(s.cfg.DryRun)
	var failed, total int
	defer func() { s.health.ScanFinished(total, failed, err) }()
	date := time.Now().Format("2006-01-02")
	dailyUsed := 0
	limit := s.cfg.MaxAssets
	if s.cfg.MaxAssetsPerDay > 0 && !s.cfg.DryRun {
		dailyUsed = s.st.DailyCount(date)
		s.health.SetDaily(dailyUsed, s.cfg.MaxAssetsPerDay)
		if dailyUsed >= s.cfg.MaxAssetsPerDay {
			slog.Info("daily asset limit reached, skipping scan", "used", dailyUsed, "limit", s.cfg.MaxAssetsPerDay, "date", date)
			return nil
		}
		rem := s.cfg.MaxAssetsPerDay - dailyUsed
		if limit == 0 || rem < limit {
			limit = rem
		}
	}
	var after time.Time
	incremental := !forceFull && !s.cfg.DryRun && s.st.Meta(metaFullScan) == "true"
	if incremental && s.cfg.ReclassifyOnModelChange && s.st.Meta(metaModelFP) != s.fingerprint() {
		incremental = false // model or prompt changed: revisit every asset
	}
	if incremental {
		if t, err := time.Parse(time.RFC3339, s.st.Meta(metaLastScan)); err == nil {
			after = t.Add(-overlap)
		} else {
			incremental = false
		}
	}
	slog.Info("scan started", "incremental", incremental, "dry_run", s.cfg.DryRun)

	for page := 1; ; {
		items, next, err := s.im.Search(ctx, page, s.cfg.PageSize, after)
		if err != nil {
			return fmt.Errorf("search page %d: %w", page, err)
		}
		f, n := s.processPage(ctx, items)
		failed, total = failed+f, total+n
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !s.cfg.DryRun && s.cfg.MaxAssetsPerDay > 0 && f+n > 0 {
			if err := s.st.AddDailyCount(date, f+n); err != nil {
				slog.Warn("daily counter update failed", "err", err)
			}
			dailyUsed += f + n
			s.health.SetDaily(dailyUsed, s.cfg.MaxAssetsPerDay)
		}
		if limit > 0 && total+failed >= limit {
			slog.Info("scan stopped early by limit", "limit", limit, "max_assets", s.cfg.MaxAssets,
				"max_assets_per_day", s.cfg.MaxAssetsPerDay, "daily_used", dailyUsed, "classified", total, "failed", failed)
			// Partial scan: never advance the checkpoint or mark the full scan complete.
			if s.cfg.DryRun {
				return nil
			}
			slog.Warn("partial scan (limit reached): checkpoint not advanced")
			return nil
		}
		if next == "" || len(items) == 0 {
			break
		}
		nextPage, err := strconv.Atoi(strings.TrimSpace(next))
		if err != nil {
			return fmt.Errorf("bad nextPage %q: %w", next, err)
		}
		if nextPage <= page {
			return fmt.Errorf("non-advancing nextPage %d <= %d", nextPage, page)
		}
		page = nextPage
	}
	slog.Info("scan finished", "classified", total, "failed", failed)
	if s.cfg.DryRun {
		return nil
	}
	// Keep the checkpoint unchanged when any asset failed so the next scan retries them.
	if failed > 0 {
		slog.Warn("scan had failures, keeping checkpoint for retry", "failed", failed)
		return nil
	}
	errs := []error{
		s.st.SetMeta(metaLastScan, start.UTC().Format(time.RFC3339)),
		s.st.SetMeta(metaFullScan, "true"),
	}
	if s.cfg.ReclassifyOnModelChange {
		errs = append(errs, s.st.SetMeta(metaModelFP, s.fingerprint()))
	}
	return errors.Join(errs...)
}

type classified struct {
	id  string
	res vision.Result
}

// processPage classifies the new assets of a page concurrently, then applies the results.
// It returns the number of failed and successfully classified assets.
func (s *Sorter) processPage(ctx context.Context, items []immich.Asset) (failed, total int) {
	jobs := make(chan immich.Asset)
	out := make(chan classified)
	var failures int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range s.cfg.Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for a := range jobs {
				res, err := s.classify(ctx, a.ID)
				if err != nil {
					if ctx.Err() == nil {
						slog.Error("classify failed", "asset", a.ID, "file", a.OriginalFileName, "err", err)
						mu.Lock()
						failures++
						mu.Unlock()
					}
					continue
				}
				out <- classified{a.ID, res}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, a := range items {
			if a.Type != "IMAGE" || a.IsFavorite || a.IsTrashed || a.IsOffline ||
				(a.Visibility != "" && a.Visibility != "timeline") || s.done(a.ID) {
				continue
			}
			select {
			case jobs <- a:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(out) }()

	var results []classified
	for c := range out {
		results = append(results, c)
	}
	// Apply even after cancellation: results are already paid for, and state is saved only after success.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushGrace)
	defer cancel()
	failures += s.apply(fctx, results)
	return failures, len(results)
}

func (s *Sorter) classify(ctx context.Context, id string) (vision.Result, error) {
	img, mime, err := s.im.Thumbnail(ctx, id, s.cfg.ImageSize)
	if err != nil {
		return vision.Result{}, err
	}
	return s.ai.Classify(ctx, img, mime)
}

type dryRunRow struct {
	ID, Category, Confidence, Reason, Action string
}

// apply files results into albums (and archives), persisting each category group only after Immich succeeded.
// It returns the number of assets that could not be applied.
func (s *Sorter) apply(ctx context.Context, results []classified) (failed int) {
	groups := map[string][]classified{} // category -> matches; "" -> assets that need no action
	var rows []dryRunRow
	for _, c := range results {
		cat := ""
		if s.sort[c.res.Category] && c.res.Confidence >= s.cfg.ThresholdFor(c.res.Category) {
			cat = c.res.Category
		}
		slog.Info("classified", "asset", c.id, "category", c.res.Category, "confidence", c.res.Confidence, "reason", c.res.Reason, "action", cat != "")
		groups[cat] = append(groups[cat], c)
		if s.cfg.DryRun {
			action := ""
			if cat != "" {
				action = "album:" + s.cfg.AlbumPrefix + s.albumName(cat)
			}
			rows = append(rows, dryRunRow{ID: c.id, Category: c.res.Category,
				Confidence: strconv.FormatFloat(c.res.Confidence, 'f', 3, 64), Reason: c.res.Reason, Action: action})
		}
	}
	if s.cfg.DryRun {
		s.writeDryRunReport(rows)
	}
	for cat, group := range groups {
		if err := s.applyGroup(ctx, cat, group); err != nil {
			slog.Error("apply failed", "category", cat, "assets", len(group), "err", err)
			failed += len(group)
		}
	}
	return failed
}

// dryRunReportPath returns where the dry-run CSV is written ("" disables it).
func (s *Sorter) dryRunReportPath() string {
	if s.cfg.DryRunReport != "" {
		return s.cfg.DryRunReport
	}
	if s.cfg.DataDir != "" {
		return filepath.Join(s.cfg.DataDir, "dryrun.csv")
	}
	return ""
}

// writeDryRunReport appends the classifications of one page to the dry-run CSV (with header).
func (s *Sorter) writeDryRunReport(rows []dryRunRow) {
	path := s.dryRunReportPath()
	if path == "" || len(rows) == 0 {
		return
	}
	_, statErr := os.Stat(path)
	needHeader := statErr != nil
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		slog.Warn("dry-run report", "err", err)
		return
	}
	defer f.Close()
	w := csv.NewWriter(f)
	if needHeader {
		_ = w.Write([]string{"assetId", "category", "confidence", "reason", "action"})
	}
	for _, r := range rows {
		_ = w.Write([]string{r.ID, r.Category, r.Confidence, r.Reason, r.Action})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		slog.Warn("dry-run report write", "err", err)
	}
}

func (s *Sorter) applyGroup(ctx context.Context, cat string, group []classified) error {
	album, archive := "", false
	if cat != "" {
		album = s.cfg.AlbumPrefix + s.albumName(cat)
		archive = s.cfg.ArchiveDetected && cat != "document"
	}
	recs := make(map[string]store.Record, len(group))
	ids := make([]string, len(group))
	for i, c := range group {
		ids[i] = c.id
		recs[c.id] = store.Record{Category: c.res.Category, Confidence: c.res.Confidence, Reason: c.res.Reason,
			Album: album, Archived: archive, ProcessedAt: time.Now().UTC(), Model: s.model, PromptHash: s.promptHash}
	}
	if s.cfg.DryRun {
		for _, id := range ids {
			if len(s.seen) >= maxDryRunSeen {
				clear(s.seen)
			}
			s.seen[id] = true
		}
		return nil
	}
	if album != "" {
		id, ok := s.albums[album]
		if !ok {
			var err error
			if id, err = s.im.EnsureAlbum(ctx, album); err != nil {
				return err
			}
			s.albums[album] = id
		}
		if err := s.im.AddToAlbum(ctx, id, ids); err != nil {
			delete(s.albums, album)
			var statusErr *immich.StatusError
			if !errors.As(err, &statusErr) || (statusErr.StatusCode != 404 && statusErr.StatusCode != 400) {
				return err
			}
			if id, err = s.im.EnsureAlbum(ctx, album); err != nil {
				return err
			}
			s.albums[album] = id
			if err := s.im.AddToAlbum(ctx, id, ids); err != nil {
				delete(s.albums, album)
				return err
			}
		}
		if archive {
			if err := s.im.Archive(ctx, ids); err != nil {
				return err
			}
		}
		s.health.AddActioned(len(ids))
	}
	return s.st.Put(recs)
}
