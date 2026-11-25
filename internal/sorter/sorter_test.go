package sorter

import (
	"context"
	"errors"
	"fmt"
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
}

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
