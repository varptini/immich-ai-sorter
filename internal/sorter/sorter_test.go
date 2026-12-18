package sorter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/varptini/immich-ai-sorter/internal/config"
	"github.com/varptini/immich-ai-sorter/internal/immich"
	"github.com/varptini/immich-ai-sorter/internal/store"
	"github.com/varptini/immich-ai-sorter/internal/vision"
)

type fakeImmich struct {
	mu          sync.Mutex
	assets      []immich.Asset
	pageSize    int
	afters      []time.Time
	albums      map[string][]string // album ID -> asset IDs
	albumIDSeq  int
	albumByName map[string]string // album name -> current ID
	staleAlbums map[string]bool
	archived    []string
	failAdd     bool
	nextPageFn  func(page int) string
	onSearch    func(page int)
}

func (f *fakeImmich) Search(_ context.Context, page, size int, after time.Time) ([]immich.Asset, string, error) {
	f.mu.Lock()
	f.afters = append(f.afters, after)
	lo := min((page-1)*size, len(f.assets))
	hi := min(lo+size, len(f.assets))
	items := slices.Clone(f.assets[lo:hi])
	next := ""
	if f.nextPageFn != nil {
		next = f.nextPageFn(page)
	} else if hi < len(f.assets) {
		next = strconv.Itoa(page + 1)
	}
	cb := f.onSearch
	f.mu.Unlock()
	if cb != nil {
		cb(page)
	}
	return items, next, nil
}

func (f *fakeImmich) Thumbnail(context.Context, string, string) ([]byte, string, error) {
	return []byte("x"), "image/jpeg", nil
}

func (f *fakeImmich) EnsureAlbum(_ context.Context, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.albumByName != nil {
		if id, ok := f.albumByName[name]; ok && !f.staleAlbums[id] {
			return id, nil
		}
		f.albumIDSeq++
		id := fmt.Sprintf("%s#%d", name, f.albumIDSeq)
		f.albumByName[name] = id
		return id, nil
	}
	return name, nil
}

func (f *fakeImmich) AddToAlbum(_ context.Context, id string, ids []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failAdd {
		return errors.New("boom")
	}
	if f.staleAlbums[id] {
		return &immich.StatusError{StatusCode: 404, Method: "PUT", Path: "/albums/" + id + "/assets", Body: "not found"}
	}
	f.albums[id] = append(f.albums[id], ids...)
	return nil
}

func (f *fakeImmich) Archive(_ context.Context, ids []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.archived = append(f.archived, ids...)
	return nil
}

// fakeAI keys verdicts by thumbnail id through idImmich to stay race-free across workers.
type fakeAI struct {
	verdicts map[string]vision.Result
	failID   atomic.Pointer[string]
	model    string
	hash     string
}

func (a *fakeAI) Model() string      { return a.model }
func (a *fakeAI) PromptHash() string { return a.hash }

func (a *fakeAI) Classify(_ context.Context, img []byte, _ string) (vision.Result, error) {
	id := string(img)
	if fail := a.failID.Load(); fail != nil && *fail == id {
		return vision.Result{}, errors.New("model error")
	}
	return a.verdicts[id], nil
}

// idImmich returns the asset ID as the image bytes so fakeAI can pick a verdict.
type idImmich struct{ *fakeImmich }

func (i idImmich) Thumbnail(_ context.Context, id, _ string) ([]byte, string, error) {
	return []byte(id), "image/jpeg", nil
}

func setup(t *testing.T, dry bool) (*Sorter, *fakeImmich, *fakeAI, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	f := &fakeImmich{
		albums:   map[string][]string{},
		pageSize: 2,
		assets: []immich.Asset{
			{ID: "meme1", Type: "IMAGE", Visibility: "timeline"},
			{ID: "shot1", Type: "IMAGE"},
			{ID: "doc1", Type: "IMAGE"},
			{ID: "keep1", Type: "IMAGE"},
			{ID: "fav", Type: "IMAGE", IsFavorite: true},
			{ID: "trashed", Type: "IMAGE", IsTrashed: true},
			{ID: "offline", Type: "IMAGE", IsOffline: true},
			{ID: "hidden", Type: "IMAGE", Visibility: "archive"},
			{ID: "low", Type: "IMAGE"},
			{ID: "vid", Type: "VIDEO"},
		},
	}
	ai := &fakeAI{verdicts: map[string]vision.Result{
		"meme1": {Category: "meme", Confidence: .95, Reason: "funny"},
		"shot1": {Category: "screenshot", Confidence: .9, Reason: "chat"},
		"doc1":  {Category: "document", Confidence: .99, Reason: "receipt"},
		"keep1": {Category: "keep", Confidence: .99, Reason: "photo"},
		"low":   {Category: "meme", Confidence: .5, Reason: "unsure"},
	}}
	cfg := config.Config{
		AlbumPrefix:         "IA - ",
		SortCategories:      []string{"meme", "screenshot", "trash", "document"},
		ArchiveDetected:     true,
		ConfidenceThreshold: .85,
		Workers:             3,
		PageSize:            2,
		DryRun:              dry,
	}
	return New(cfg, idImmich{f}, ai, st), f, ai, st
}

func TestScanSortsAndPersists(t *testing.T) {
	s, f, _, st := setup(t, false)
	if err := s.Scan(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if len(f.albums["IA - Memes"]) != 1 || len(f.albums["IA - Capturas"]) != 1 || len(f.albums["IA - Documentos"]) != 1 {
		t.Fatalf("albums: %v", f.albums)
	}
	gotArchived := slices.Clone(f.archived)
	slices.Sort(gotArchived)
	if !slices.Equal(gotArchived, []string{"meme1", "shot1"}) { // never "doc1"
		t.Fatalf("archived=%v, want [meme1 shot1]", gotArchived)
	}
	for _, id := range []string{"meme1", "shot1", "doc1", "keep1", "low"} {
		if !st.Has(id) {
			t.Errorf("%s not stored", id)
		}
	}
	rMeme, ok := st.Get("meme1")
	if !ok || rMeme.Category != "meme" || rMeme.Confidence != 0.95 || rMeme.Reason != "funny" ||
		rMeme.Album != "IA - Memes" || !rMeme.Archived || rMeme.ProcessedAt.IsZero() {
		t.Fatalf("bad meme1 record: ok=%v %+v", ok, rMeme)
	}
	rDoc, ok := st.Get("doc1")
	if !ok || rDoc.Album != "IA - Documentos" || rDoc.Archived {
		t.Fatalf("bad doc1 record: ok=%v %+v", ok, rDoc)
	}
	rKeep, ok := st.Get("keep1")
	if !ok || rKeep.Album != "" || rKeep.Archived {
		t.Fatalf("bad keep1 record: ok=%v %+v", ok, rKeep)
	}
	for _, skip := range []string{"fav", "trashed", "offline", "hidden", "vid"} {
		if st.Has(skip) {
			t.Errorf("%s must be skipped", skip)
		}
	}
	if st.Meta(metaFullScan) != "true" || st.Meta(metaLastScan) == "" {
		t.Fatal("meta not set")
	}
	// Second scan is incremental and does not reprocess.
	if err := s.Scan(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if f.afters[len(f.afters)-1].IsZero() || len(f.albums["IA - Memes"]) != 1 {
		t.Fatalf("expected incremental scan without duplicates: %v", f.afters)
	}
}

func TestDryRunTouchesNothing(t *testing.T) {
	s, f, _, st := setup(t, true)
	if err := s.Scan(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if len(f.albums) != 0 || len(f.archived) != 0 || st.Has("meme1") || st.Meta(metaFullScan) != "" {
		t.Fatal("dry run modified state")
	}
	if !s.seen["meme1"] {
		t.Fatal("dry run should track seen")
	}

	// Verify dry-run seen cache clears instead of growing without bound.
	for i := len(s.seen); i < maxDryRunSeen; i++ {
		s.seen[strconv.Itoa(i)] = true
	}
	if err := s.applyGroup(context.Background(), "", []classified{{id: "overflow", res: vision.Result{Category: "keep"}}}); err != nil {
		t.Fatal(err)
	}
	if len(s.seen) != 1 || !s.seen["overflow"] {
		t.Fatalf("expected bounded seen map to reset, len=%d", len(s.seen))
	}
}

func TestFailedScanKeepsCheckpointAndRetries(t *testing.T) {
	t.Run("failed apply", func(t *testing.T) {
		s, f, _, st := setup(t, false)
		f.failAdd = true
		if err := s.Scan(context.Background(), true); err != nil {
			t.Fatal(err)
		}
		if st.Has("meme1") || st.Has("doc1") || !st.Has("keep1") {
			t.Fatalf("unexpected persistence: meme1=%v doc1=%v keep1=%v", st.Has("meme1"), st.Has("doc1"), st.Has("keep1"))
		}
		if st.Meta(metaFullScan) != "" || st.Meta(metaLastScan) != "" {
			t.Fatalf("checkpoint must not advance on failures: full=%q last=%q", st.Meta(metaFullScan), st.Meta(metaLastScan))
		}
		// Next scan retries without forceFull and succeeds once failure clears.
		f.failAdd = false
		if err := s.Scan(context.Background(), false); err != nil {
			t.Fatal(err)
		}
		if !f.afters[len(f.afters)-1].IsZero() {
			t.Fatal("retry scan should remain non-incremental until checkpoint advances")
		}
		if !st.Has("meme1") || !st.Has("doc1") || st.Meta(metaFullScan) != "true" || st.Meta(metaLastScan) == "" {
			t.Fatalf("retry did not finish cleanly: meme1=%v meta=%q", st.Has("meme1"), st.Meta(metaFullScan))
		}
	})

	t.Run("failed classify", func(t *testing.T) {
		s, _, ai, st := setup(t, false)
		bad := "meme1"
		ai.failID.Store(&bad)
		if err := s.Scan(context.Background(), true); err != nil {
			t.Fatal(err)
		}
		if st.Has("meme1") || !st.Has("shot1") {
			t.Fatalf("meme1=%v shot1=%v", st.Has("meme1"), st.Has("shot1"))
		}
		if st.Meta(metaFullScan) != "" || st.Meta(metaLastScan) != "" {
			t.Fatal("checkpoint advanced despite classify failure")
		}
		ai.failID.Store(nil)
		if err := s.Scan(context.Background(), false); err != nil {
			t.Fatal(err)
		}
		if !st.Has("meme1") || st.Meta(metaFullScan) != "true" {
			t.Fatal("meme1 was not retried on next scan")
		}
	})
}

func TestStaleAlbumRecovery(t *testing.T) {
	s, f, ai, st := setup(t, false)
	f.albumByName = map[string]string{}
	f.staleAlbums = map[string]bool{}
	if err := s.Scan(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	staleID := f.albumByName["IA - Memes"]
	if staleID == "" {
		t.Fatal("missing initial album ID")
	}
	// Simulate album deletion in Immich and arrival of a new meme asset.
	f.mu.Lock()
	f.staleAlbums[staleID] = true
	f.assets = append(f.assets, immich.Asset{ID: "meme2", Type: "IMAGE"})
	ai.verdicts["meme2"] = vision.Result{Category: "meme", Confidence: .95, Reason: "new"}
	f.mu.Unlock()

	if err := s.Scan(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	freshID := f.albumByName["IA - Memes"]
	if freshID == staleID || !slices.Equal(f.albums[freshID], []string{"meme2"}) || !st.Has("meme2") {
		t.Fatalf("stale recovery failed: stale=%s fresh=%s albums=%v stored=%v", staleID, freshID, f.albums, st.Has("meme2"))
	}
}

func TestRepeatingNextPageError(t *testing.T) {
	s, f, _, _ := setup(t, false)
	f.nextPageFn = func(page int) string { return strconv.Itoa(page) }
	err := s.Scan(context.Background(), true)
	if err == nil || !strings.Contains(err.Error(), "non-advancing nextPage") {
		t.Fatalf("expected non-advancing nextPage error, got %v", err)
	}
}

func TestRunPeriodicAndCancel(t *testing.T) {
	s, f, _, _ := setup(t, true)
	s.cfg.ScanInterval = 30 * time.Millisecond
	var scans atomic.Int32
	twoScans := make(chan struct{})
	f.onSearch = func(page int) {
		if page == 1 && scans.Add(1) == 2 {
			close(twoScans)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	select {
	case <-twoScans:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for periodic scan tick")
	}
	// Brief pause so Run settles into the ScanInterval timer before cancellation.
	time.Sleep(5 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop after cancellation")
	}
}

func TestReclassifyOnModelChange(t *testing.T) {
	s, f, ai, st := setup(t, false)
	s.cfg.ReclassifyOnModelChange = true
	ai.model, ai.hash = "m1", "h1"
	s = New(s.cfg, s.im, ai, st)
	if err := s.Scan(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	r, ok := st.Get("meme1")
	if !ok || r.Model != "m1" || r.PromptHash != "h1" {
		t.Fatalf("record should store model/prompt hash: ok=%v %+v", ok, r)
	}
	baseAlbums := len(f.albums["IA - Memes"])
	if baseAlbums != 1 {
		t.Fatalf("albums after first scan: %v", f.albums)
	}
	if err := s.Scan(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if len(f.albums["IA - Memes"]) != baseAlbums {
		t.Fatalf("same fingerprint must not reprocess: %v", f.albums)
	}
	ai.model = "m2"
	s = New(s.cfg, s.im, ai, st) // simulate restart with the new model
	if err := s.Scan(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if !f.afters[len(f.afters)-1].IsZero() {
		t.Fatalf("model change should trigger full scan, got after=%v", f.afters[len(f.afters)-1])
	}
	r2, _ := st.Get("meme1")
	if r2.Model != "m2" || r2.PromptHash != "h1" {
		t.Fatalf("record not updated after reclassification: %+v", r2)
	}
	if len(f.albums["IA - Memes"]) != baseAlbums+1 {
		t.Fatalf("expected reprocessing on model change: %v", f.albums)
	}
}

func TestPerCategoryThresholdAndCustomCategory(t *testing.T) {
	s, f, ai, _ := setup(t, false)
	ai.verdicts["doc1"] = vision.Result{Category: "recibo", Confidence: 0.9, Reason: "factura"}
	s.cfg.CustomCategories = []config.Category{{ID: "recibo", Album: "Recibos", Description: "facturas"}}
	s.sort["recibo"] = true
	s.cfg.ConfidenceByCategory = map[string]float64{"meme": 0.99}
	if err := s.Scan(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if len(f.albums["IA - Recibos"]) != 1 {
		t.Fatalf("custom category not filed into its album: %v", f.albums)
	}
	if len(f.albums["IA - Memes"]) != 0 {
		t.Fatalf("meme (0.95) is below per-category threshold 0.99 and must not be filed: %v", f.albums)
	}
}

func TestDryRunReport(t *testing.T) {
	s, _, _, _ := setup(t, true)
	report := filepath.Join(t.TempDir(), "report.csv")
	s.cfg.DryRunReport = report
	if err := s.Scan(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	out := string(b)
	if !strings.Contains(out, "assetId,category,confidence,reason,action") {
		t.Fatalf("missing header:\n%s", out)
	}
	if !strings.Contains(out, "meme1,meme,0.950,funny,album:IA - Memes") {
		t.Fatalf("missing meme row:\n%s", out)
	}
}

func TestMaxAssetsStopsPartial(t *testing.T) {
	s, f, _, st := setup(t, false)
	s.cfg.MaxAssets = 2
	if err := s.Scan(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if len(f.afters) != 1 {
		t.Fatalf("expected scan to stop after first page, searches=%d", len(f.afters))
	}
	if st.Meta(metaFullScan) == "true" {
		t.Fatal("partial scan must not mark full scan completed")
	}
	if got := s.Health().Snapshot().LastScanClassified; got != 2 {
		t.Fatalf("classified=%d, want 2", got)
	}
}

func TestAlbumNameOverrides(t *testing.T) {
	s, f, _, _ := setup(t, false)
	s.cfg.AlbumPrefix = ""
	s.cfg.CategoryAlbums = map[string]string{"screenshot": "Capturas de pantalla"}
	if err := s.Scan(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if len(f.albums["Capturas de pantalla"]) != 1 || len(f.albums["Memes"]) != 1 {
		t.Fatalf("expected existing album names to be used: %v", f.albums)
	}
}

func TestDailyLimitAndReset(t *testing.T) {
	s, f, _, st := setup(t, false)
	s.cfg.MaxAssetsPerDay = 2
	date := time.Now().Format("2006-01-02")
	if err := s.Scan(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if got := st.DailyCount(date); got != 2 {
		t.Fatalf("daily count = %d, want 2", got)
	}
	if len(f.afters) != 1 {
		t.Fatalf("searches=%d, want 1", len(f.afters))
	}
	// Same day: limit already reached, scan is skipped without searching.
	if err := s.Scan(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if len(f.afters) != 1 {
		t.Fatalf("daily limit should skip scan, searches=%d", len(f.afters))
	}
	// Simulate a new day: an old stored date resets the counter to zero.
	if err := st.SetMeta("daily_date", "2000-01-01"); err != nil {
		t.Fatal(err)
	}
	if st.DailyCount(date) != 0 {
		t.Fatalf("old date should reset the counter, got %d", st.DailyCount(date))
	}
	if err := s.Scan(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if len(f.afters) < 2 {
		t.Fatalf("new day should scan again, searches=%d", len(f.afters))
	}
	if st.DailyCount(date) == 0 {
		t.Fatal("daily counter should be updated again after reset")
	}
}
