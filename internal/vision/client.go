// Package vision classifies images with an OpenAI-compatible chat completions API.
package vision

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/varptini/immich-ai-sorter/internal/httpx"
)

const prompt = `Classify this image into exactly one category:
- keep: real photos, memories, family, portraits, landscapes, pets, everyday photography
- meme: memes, reaction images, stickers, edited jokes, image macros with text
- screenshot: phone/desktop screenshots, chat logs, app screens, social feeds
- document: receipts, invoices, tickets, notes, IDs, whiteboards, QR codes, bank transfers
- trash: extremely blurry/unusable images, accidental pocket/black frames
Reply with strict JSON only, no markdown: {"category":"...","confidence":0.0,"reason":"short reason"}
confidence is a number between 0 and 1.`

var categories = map[string]bool{"keep": true, "meme": true, "screenshot": true, "document": true, "trash": true}

// Result is a validated model verdict.
type Result struct {
	Category   string  `json:"category"`
	Confidence float64 `json:"confidence"`
	Reason     string  `json:"reason"`
}

// Client calls <baseURL>/chat/completions.
type Client struct {
	url, key, model  string
	http             *http.Client
	noResponseFormat atomic.Bool
}

// New creates a client. baseURL must include the API version prefix (e.g. https://api.openai.com/v1).
// An empty apiKey omits the Authorization header.
func New(baseURL, apiKey, model string, timeout time.Duration) *Client {
	return &Client{
		url: strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/chat/completions",
		key: apiKey, model: model, http: &http.Client{Timeout: timeout},
	}
}

// Classify asks the model to categorize one image.
func (c *Client) Classify(ctx context.Context, img []byte, mime string) (Result, error) {
	useFormat := !c.noResponseFormat.Load()
	status, raw, err := c.call(ctx, img, mime, useFormat)
	if err != nil {
		return Result{}, err
	}
	// Some OpenAI-compatible servers (e.g. Ollama/vLLM/proxies) reject response_format; remember and retry once without it.
	if useFormat && (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) &&
		strings.Contains(strings.ToLower(string(raw)), "response_format") {
		c.noResponseFormat.Store(true)
		status, raw, err = c.call(ctx, img, mime, false)
		if err != nil {
			return Result{}, err
		}
	}
	if status/100 != 2 {
		return Result{}, fmt.Errorf("vision status %d: %.200s", status, raw)
	}
	var out struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
		return Result{}, fmt.Errorf("vision: unexpected response: %.200s", raw)
	}
	if strings.TrimSpace(out.Choices[0].Message.Content) == "" && out.Choices[0].FinishReason == "length" {
		return Result{}, errors.New("vision: empty content (finish_reason=length)")
	}
	return parse(out.Choices[0].Message.Content)
}

func (c *Client) call(ctx context.Context, img []byte, mime string, responseFormat bool) (int, []byte, error) {
	payload := map[string]any{
		// 2048 leaves headroom for hybrid reasoning models whose thinking tokens share max_tokens.
		"model": c.model, "temperature": 0, "max_tokens": 2048,
		"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]string{"type": "text", "text": prompt},
			// no "detail" key: some compatible servers reject unknown image_url fields
			map[string]any{"type": "image_url", "image_url": map[string]string{
				"url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(img)}},
		}}},
	}
	if responseFormat {
		payload["response_format"] = map[string]string{"type": "json_object"}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	resp, err := httpx.Do(ctx, c.http, func() (*http.Request, error) {
		req, err := http.NewRequest(http.MethodPost, c.url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if c.key != "" {
			req.Header.Set("Authorization", "Bearer "+c.key)
		}
		return req, nil
	})
	if err != nil {
		return 0, nil, fmt.Errorf("vision request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("vision read: %w", err)
	}
	return resp.StatusCode, raw, nil
}

// parse extracts and validates the JSON verdict, tolerating ```json fences, surrounding prose,
// or trailing JSON objects.
func parse(content string) (Result, error) {
	var r Result
	var parseErr error
	for rest := content; ; {
		obj, nextIdx, ok := extractJSONObject(rest)
		if !ok {
			if parseErr != nil {
				return Result{}, fmt.Errorf("vision: bad JSON: %w", parseErr)
			}
			return Result{}, fmt.Errorf("vision: no JSON in %.200q", content)
		}
		if err := json.Unmarshal([]byte(obj), &r); err == nil {
			break
		} else if parseErr == nil {
			parseErr = err
		}
		rest = rest[nextIdx:]
	}
	r.Category = strings.ToLower(strings.TrimSpace(r.Category))
	if !categories[r.Category] {
		return Result{}, fmt.Errorf("vision: unknown category %q", r.Category)
	}
	if math.IsNaN(r.Confidence) || math.IsInf(r.Confidence, 0) || r.Confidence < 0 || r.Confidence > 1 {
		return Result{}, errors.New("vision: confidence out of [0,1]")
	}
	return r, nil
}

// extractJSONObject returns the first balanced {...} slice in s, respecting JSON strings and escapes.
func extractJSONObject(s string) (obj string, nextIdx int, ok bool) {
	start, depth := -1, 0
	inStr, esc := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			if start >= 0 {
				inStr = true
			}
		case '{':
			if start < 0 {
				start = i
			}
			depth++
		case '}':
			if start >= 0 {
				depth--
				if depth == 0 {
					return s[start : i+1], i + 1, true
				}
			}
		}
	}
	return "", 0, false
}
