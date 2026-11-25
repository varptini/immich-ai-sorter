package store

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestStore(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Has("a") || s.Meta("x") != "" {
		t.Fatal("expected empty store")
	}
	if _, ok := s.Get("missing"); ok {
		t.Fatal("expected missing key on Get")
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	want := Record{
		Category:    "meme",
		Confidence:  0.92,
		Reason:      "reaction macro",
		Album:       "IA - Memes",
		Archived:    true,
		ProcessedAt: now,
	}
	if err := s.Put(map[string]Record{"a": want}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMeta("x", "y"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(dir) // data survives reopen
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, ok := s.Get("missing"); ok {
		t.Fatal("expected missing key after reopen")
	}
	r, ok := s.Get("a")
	if !s.Has("a") || !ok || r.Category != want.Category || r.Confidence != want.Confidence ||
		r.Reason != want.Reason || r.Album != want.Album || r.Archived != want.Archived ||
		!r.ProcessedAt.Equal(want.ProcessedAt) || s.Meta("x") != "y" {
		t.Fatalf("lost or mismatched data: got=%+v want=%+v meta=%q", r, want, s.Meta("x"))
	}
}

func TestStoreConcurrent(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()

	const workers = 8
	const perWorker = 20
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range perWorker {
				id := fmt.Sprintf("w%d-%d", w, i)
				if err := s.Put(map[string]Record{
					id: {Category: "meme", Confidence: 0.9, ProcessedAt: time.Now().UTC()},
				}); err != nil {
					t.Error(err)
					return
				}
				_ = s.Has(id)
			}
		}(w)
	}
	wg.Wait()

	for w := range workers {
		for i := range perWorker {
			id := fmt.Sprintf("w%d-%d", w, i)
			if !s.Has(id) {
				t.Fatalf("missing concurrent record %s", id)
			}
		}
	}
}
