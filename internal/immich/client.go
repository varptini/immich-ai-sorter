// Package immich is a minimal client for the Immich REST API.
package immich

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/varptini/immich-ai-sorter/internal/httpx"
)

const (
	maxImageBytes = 15 << 20
	// BatchSize is the maximum number of IDs sent per album/archive call.
	BatchSize = 500
)

// Asset is the subset of Immich asset fields used by the sorter.
type Asset struct {
	ID               string `json:"id"`
	OriginalFileName string `json:"originalFileName"`
	Type             string `json:"type"`
	IsFavorite       bool   `json:"isFavorite"`
	IsTrashed        bool   `json:"isTrashed"`
	IsOffline        bool   `json:"isOffline"`
	Visibility       string `json:"visibility"`
}

// StatusError reports a non-2xx HTTP response from Immich.
type StatusError struct {
	StatusCode   int
	Method, Path string
	Body         string
}

// Error implements error.
func (e *StatusError) Error() string {
	return fmt.Sprintf("immich %s %s: status %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

// Client talks to one Immich server.
type Client struct {
	root, key string
	http      *http.Client
}

// New creates a client; a trailing "/" or "/api" in baseURL is tolerated.
func New(baseURL, apiKey string) *Client {
	root := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(baseURL), "/"), "/api")
	return &Client{root: root + "/api", key: apiKey, http: &http.Client{Timeout: 60 * time.Second}}
}

// do performs an authenticated request with an optional JSON body and returns the open response on 2xx.
func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	resp, err := httpx.Do(ctx, c.http, func() (*http.Request, error) {
		req, err := http.NewRequest(method, c.root+path, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("x-api-key", c.key)
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, nil
	})
	if err != nil {
		return nil, fmt.Errorf("immich %s %s: %w", method, path, err)
	}
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Method:     method,
			Path:       path,
			Body:       string(bytes.TrimSpace(msg)),
		}
	}
	return resp, nil
}

// doJSON is do plus JSON decoding of the response into out (if non-nil).
func (c *Client) doJSON(ctx context.Context, method, path string, body, out any) error {
	resp, err := c.do(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("immich %s %s: decode: %w", method, path, err)
	}
	return nil
}

// Search returns one page of timeline images and the next page ("" at the end).
// createdAfter is ignored when zero.
func (c *Client) Search(ctx context.Context, page, size int, createdAfter time.Time) ([]Asset, string, error) {
	req := map[string]any{
		"type": "IMAGE", "visibility": "timeline", "isFavorite": false, "withDeleted": false,
		"order": "desc", "page": page, "size": size,
	}
	if !createdAfter.IsZero() {
		req["createdAfter"] = createdAfter.UTC().Format(time.RFC3339)
	}
	var out struct {
		Assets struct {
			Items    []Asset `json:"items"`
			NextPage *string `json:"nextPage"`
		} `json:"assets"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/search/metadata", req, &out); err != nil {
		return nil, "", err
	}
	next := ""
	if out.Assets.NextPage != nil {
		next = *out.Assets.NextPage
	}
	return out.Assets.Items, next, nil
}

// Thumbnail fetches the resized image bytes (size: "preview" or "thumbnail") and their MIME type.
func (c *Client) Thumbnail(ctx context.Context, id, size string) ([]byte, string, error) {
	resp, err := c.do(ctx, http.MethodGet, "/assets/"+url.PathEscape(id)+"/thumbnail?size="+url.QueryEscape(size), nil)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("immich thumbnail %s: %w", id, err)
	}
	if len(data) > maxImageBytes {
		return nil, "", fmt.Errorf("immich thumbnail %s: larger than %d bytes", id, maxImageBytes)
	}
	mime, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	mime = strings.TrimSpace(mime)
	if mime == "" {
		mime = http.DetectContentType(data)
	}
	return data, mime, nil
}

type album struct {
	ID   string `json:"id"`
	Name string `json:"albumName"`
}

// EnsureAlbum returns the ID of the album called name, creating it if missing.
func (c *Client) EnsureAlbum(ctx context.Context, name string) (string, error) {
	var albums []album
	if err := c.doJSON(ctx, http.MethodGet, "/albums", nil, &albums); err != nil {
		return "", err
	}
	for _, a := range albums {
		if a.Name == name {
			return a.ID, nil
		}
	}
	var a album
	if err := c.doJSON(ctx, http.MethodPost, "/albums", map[string]string{"albumName": name}, &a); err != nil {
		return "", err
	}
	return a.ID, nil
}

// AddToAlbum adds assets in batches; "duplicate" (already present) is not an error.
func (c *Client) AddToAlbum(ctx context.Context, albumID string, ids []string) error {
	return chunk(ids, func(part []string) error {
		var res []struct {
			ID      string `json:"id"`
			Success bool   `json:"success"`
			Error   string `json:"error"`
		}
		if err := c.doJSON(ctx, http.MethodPut, "/albums/"+url.PathEscape(albumID)+"/assets", map[string]any{"ids": part}, &res); err != nil {
			return err
		}
		var errs []error
		for _, r := range res {
			if !r.Success && r.Error != "duplicate" {
				errs = append(errs, fmt.Errorf("asset %s: %s", r.ID, r.Error))
			}
		}
		return errors.Join(errs...)
	})
}

// Archive hides assets from the timeline (visibility "archive") in batches.
func (c *Client) Archive(ctx context.Context, ids []string) error {
	return chunk(ids, func(part []string) error {
		return c.doJSON(ctx, http.MethodPut, "/assets", map[string]any{"ids": part, "visibility": "archive"}, nil)
	})
}

// chunk calls f on consecutive slices of at most BatchSize elements.
func chunk(ids []string, f func([]string) error) error {
	for len(ids) > 0 {
		n := min(BatchSize, len(ids))
		if err := f(ids[:n]); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}
