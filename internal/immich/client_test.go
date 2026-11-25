package immich

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewNormalizesURL(t *testing.T) {
	for _, u := range []string{"http://h:2283", "http://h:2283/", "http://h:2283/api", "http://h:2283/api/"} {
		if got := New(u, "k").root; got != "http://h:2283/api" {
			t.Errorf("%s -> %s", u, got)
		}
	}
}

func TestSearch(t *testing.T) {
	t.Run("with createdAfter and nextPage", func(t *testing.T) {
		var body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/search/metadata" || r.Header.Get("x-api-key") != "k" {
				t.Errorf("bad request %s", r.URL.Path)
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, `{"assets":{"items":[{"id":"a","type":"IMAGE"}],"nextPage":"2"}}`)
		}))
		defer srv.Close()
		items, next, err := New(srv.URL, "k").Search(context.Background(), 1, 10, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		if err != nil || len(items) != 1 || next != "2" {
			t.Fatalf("%v %v %q", err, items, next)
		}
		if body["createdAfter"] != "2026-01-01T00:00:00Z" || body["visibility"] != "timeline" || body["isFavorite"] != false {
			t.Fatalf("bad body %v", body)
		}
	})

	t.Run("zero createdAfter and nil nextPage", func(t *testing.T) {
		var body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, `{"assets":{"items":[],"nextPage":null}}`)
		}))
		defer srv.Close()
		items, next, err := New(srv.URL, "k").Search(context.Background(), 2, 50, time.Time{})
		if err != nil || len(items) != 0 || next != "" {
			t.Fatalf("err=%v items=%v next=%q", err, items, next)
		}
		if _, has := body["createdAfter"]; has {
			t.Fatalf("unexpected createdAfter in %v", body)
		}
	})
}

func TestThumbnailAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("size") {
		case "preview":
			w.Write([]byte("\xff\xd8\xff\xe0jpeg"))
		case "params":
			w.Header().Set("Content-Type", "image/jpeg; charset=utf-8")
			w.Write([]byte("raw"))
		case "empty-type":
			w.Header().Set("Content-Type", "; charset=utf-8")
			w.Write([]byte("\xff\xd8\xff\xe0jpeg"))
		case "huge":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(bytes.Repeat([]byte("a"), maxImageBytes+1))
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "asset missing")
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "k")
	ctx := context.Background()

	data, mime, err := c.Thumbnail(ctx, "a", "preview")
	if err != nil || mime != "image/jpeg" || len(data) == 0 {
		t.Fatalf("%v %s", err, mime)
	}
	if _, mime, err := c.Thumbnail(ctx, "a", "params"); err != nil || mime != "image/jpeg" {
		t.Fatalf("params: err=%v mime=%q", err, mime)
	}
	if _, mime, err := c.Thumbnail(ctx, "a", "empty-type"); err != nil || mime != "image/jpeg" {
		t.Fatalf("empty-type: err=%v mime=%q", err, mime)
	}
	if _, _, err := c.Thumbnail(ctx, "a", "huge"); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("expected size limit error, got %v", err)
	}
	_, _, err = c.Thumbnail(ctx, "a", "thumbnail")
	var se *StatusError
	if !errors.As(err, &se) || se.StatusCode != 404 || se.Method != http.MethodGet ||
		!strings.HasPrefix(se.Path, "/assets/a/thumbnail") || se.Body != "asset missing" {
		t.Fatalf("expected StatusError 404, got %v (%#v)", err, se)
	}
}

func TestAlbumsAndArchive(t *testing.T) {
	var addBatches, archiveBatches []int
	var failAddResp, failArchive bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/albums":
			fmt.Fprint(w, `[{"id":"1","albumName":"IA - Memes"}]`)
		case r.Method == "POST" && r.URL.Path == "/api/albums":
			fmt.Fprint(w, `{"id":"2","albumName":"new"}`)
		case r.Method == "PUT" && r.URL.Path == "/api/albums/1/assets":
			var b struct{ IDs []string }
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
				t.Error(err)
			}
			addBatches = append(addBatches, len(b.IDs))
			if failAddResp {
				fmt.Fprint(w, `[{"id":"a1","success":false,"error":"not_found"}]`)
				return
			}
			fmt.Fprint(w, `[{"id":"x","success":false,"error":"duplicate"}]`)
		case r.Method == "PUT" && r.URL.Path == "/api/assets":
			if failArchive {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, "invalid ids")
				return
			}
			var b map[string]any
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
				t.Error(err)
			}
			if b["visibility"] != "archive" {
				t.Errorf("bad archive body %v", b)
			}
			rawIDs, _ := b["ids"].([]any)
			archiveBatches = append(archiveBatches, len(rawIDs))
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	c, ctx := New(srv.URL, "k"), context.Background()

	if id, err := c.EnsureAlbum(ctx, "IA - Memes"); err != nil || id != "1" {
		t.Fatalf("%v %s", err, id)
	}
	if id, err := c.EnsureAlbum(ctx, "new"); err != nil || id != "2" {
		t.Fatalf("%v %s", err, id)
	}
	ids := make([]string, 1200)
	if err := c.AddToAlbum(ctx, "1", ids); err != nil || fmt.Sprint(addBatches) != "[500 500 200]" {
		t.Fatalf("%v %v", err, addBatches)
	}
	failAddResp = true
	if err := c.AddToAlbum(ctx, "1", ids[:2]); err == nil || !strings.Contains(err.Error(), "not_found") {
		t.Fatalf("expected non-duplicate AddToAlbum error, got %v", err)
	}
	if err := c.Archive(ctx, ids); err != nil || fmt.Sprint(archiveBatches) != "[500 500 200]" {
		t.Fatalf("%v %v", err, archiveBatches)
	}
	failArchive = true
	err := c.Archive(ctx, ids[:2])
	var se *StatusError
	if !errors.As(err, &se) || se.StatusCode != 400 || se.Body != "invalid ids" {
		t.Fatalf("expected Archive StatusError 400, got %v", err)
	}
}
