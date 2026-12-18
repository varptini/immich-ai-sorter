// Package vision classifies images with an OpenAI-compatible chat completions API.
package vision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/varptini/immich-ai-sorter/internal/httpx"
)

const promptHeader = `Classify this image into exactly one category:
- keep: real photos, memories, family, portraits, landscapes, pets, everyday photography
- meme: memes, reaction images, stickers, edited jokes, image macros with text
- screenshot: phone/desktop screenshots, chat logs, app screens, social feeds
- document: receipts, invoices, tickets, notes, IDs, whiteboards, QR codes, bank transfers
- trash: extremely blurry/unusable images, accidental pocket/black frames`

const promptFooter = `Reply with strict JSON only, no markdown: {"category":"...","confidence":0.0,"reason":"short reason"}
confidence is a number between 0 and 1.`

const promptVersion = "v1"

// Category is an extra user-defined label added to the classification prompt.
type Category struct {
	ID          string
	Description string
}

var categories = map[string]bool{"keep": true, "meme": true, "screenshot": true, "document": true, "trash": true}

// Result is a validated model verdict.
type Result struct {
	Category   string  `json:"category"`
	Confidence float64 `json:"confidence"`
	Reason     string  `json:"reason"`
}

// Provider is one OpenAI-compatible endpoint in the fallback chain.
type Provider struct {
	Name    string // label for logs (e.g. "opencode-free")
	BaseURL string
	APIKey  string
	Model   string
}

// providerCooldown is how long a failed provider is skipped before being tried again.
const providerCooldown = 10 * time.Minute

type endpoint struct {
	name, url, key, model string
	noResponseFormat      atomic.Bool
	mu                    sync.Mutex
	cooldownUntil         time.Time
}

func (e *endpoint) coolingDown() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return time.Now().Before(e.cooldownUntil)
}

func (e *endpoint) fail(d time.Duration) {
	if d <= 0 {
		return
	}
	e.mu.Lock()
	e.cooldownUntil = time.Now().Add(d)
	e.mu.Unlock()
}

// StatusError is an HTTP error response from a provider.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("vision status %d: %.200s", e.Status, e.Body)
}

// TransportError is a network/transport failure talking to a provider.
type TransportError struct{ Err error }

func (e *TransportError) Error() string { return "vision request: " + e.Err.Error() }
func (e *TransportError) Unwrap() error { return e.Err }

// cooldownFor decides how long a failed provider should be skipped. Per-asset errors
// (e.g. 400 invalid image) do NOT cool down the provider.
func cooldownFor(err error) time.Duration {
	var se *StatusError
	if errors.As(err, &se) {
		switch {
		case se.Status == 400 || se.Status == 404 || se.Status == 409 || se.Status == 422:
			return 0 // per-request problem: keep using the provider for other assets
		case se.Status == 401 || se.Status == 402 || se.Status == 403 || se.Status == 429:
			return providerCooldown // auth/quota: long cooldown
		default:
			return time.Minute // 5xx and others
		}
	}
	var te *TransportError
	if errors.As(err, &te) {
		if errors.Is(te.Err, context.Canceled) {
			return 0
		}
		return time.Minute
	}
	return 0 // invalid response content etc.: do not take the provider down
}

// Client calls <baseURL>/chat/completions, trying providers in priority order.
type Client struct {
	providers   []*endpoint
	prompt      string
	promptHash  string
	cats        map[string]bool
	http        *http.Client
	temperature *float64
}

// New creates a single-provider client. baseURL must include the API version prefix
// (e.g. https://api.openai.com/v1). An empty apiKey omits the Authorization header.
// Extra categories extend the prompt.
func New(baseURL, apiKey, model string, timeout time.Duration, extra ...Category) *Client {
	return NewChain([]Provider{{BaseURL: baseURL, APIKey: apiKey, Model: model}}, timeout, extra...)
}

// NewChain creates a client that tries providers in order, falling back to the next one
// when a provider fails (quota, auth, 5xx, timeout, invalid response...). A failed provider
// is skipped for providerCooldown.
func NewChain(providers []Provider, timeout time.Duration, extra ...Category) *Client {
	var sb strings.Builder
	sb.WriteString(promptHeader)
	cats := make(map[string]bool, len(categories)+len(extra))
	for k, v := range categories {
		cats[k] = v
	}
	for _, c := range extra {
		cats[c.ID] = true
		sb.WriteString("\n- ")
		sb.WriteString(c.ID)
		sb.WriteString(": ")
		sb.WriteString(c.Description)
	}
	sb.WriteString("\n")
	sb.WriteString(promptFooter)
	p := sb.String()
	sum := sha256.Sum256([]byte(promptVersion + "\x00" + p))
	eps := make([]*endpoint, 0, len(providers))
	for i, pr := range providers {
		name := strings.TrimSpace(pr.Name)
		if name == "" {
			name = fmt.Sprintf("provider %d", i+1)
		}
		eps = append(eps, &endpoint{
			name: name, url: strings.TrimRight(strings.TrimSpace(pr.BaseURL), "/") + "/chat/completions",
			key: pr.APIKey, model: pr.Model,
		})
	}
	zero := 0.0
	return &Client{
		providers: eps, prompt: p, promptHash: fmt.Sprintf("%x", sum[:8]), cats: cats,
		http: &http.Client{Timeout: timeout}, temperature: &zero,
	}
}

// SetTemperature sets the sampling temperature sent to the model. Passing nil omits the
// field entirely (some reasoning models reject it).
func (c *Client) SetTemperature(t *float64) { c.temperature = t }

// Model returns the primary model name (used to detect model changes).
func (c *Client) Model() string {
	if len(c.providers) == 0 {
		return ""
	}
	return c.providers[0].model
}

// PromptHash identifies the active prompt (including custom categories).
func (c *Client) PromptHash() string { return c.promptHash }

// Classify asks the model to categorize one image, falling back through the provider chain.
func (c *Client) Classify(ctx context.Context, img []byte, mime string) (Result, error) {
	if len(c.providers) == 0 {
		return Result{}, errors.New("vision: no providers configured")
	}
	var errs []error
	for _, ep := range c.providers {
		if ep.coolingDown() {
			errs = append(errs, fmt.Errorf("%s: skipped (cooldown)", ep.name))
			continue
		}
		res, err := c.classifyWith(ctx, ep, img, mime)
		if err == nil {
			return res, nil
		}
		ep.fail(cooldownFor(err))
		errs = append(errs, fmt.Errorf("%s (%s): %w", ep.name, ep.model, err))
		slog.Warn("vision provider failed, trying next", "provider", ep.name, "model", ep.model, "err", err)
		if ctx.Err() != nil {
			break
		}
	}
	return Result{}, errors.Join(errs...)
}

func (c *Client) classifyWith(ctx context.Context, ep *endpoint, img []byte, mime string) (Result, error) {
	useFormat := !ep.noResponseFormat.Load()
	status, raw, err := c.call(ctx, ep, img, mime, useFormat)
	if err != nil {
		return Result{}, err
	}
	// Some OpenAI-compatible servers (e.g. Ollama/vLLM/proxies) reject response_format; remember and retry once without it.
	if useFormat && (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) &&
		strings.Contains(strings.ToLower(string(raw)), "response_format") {
		ep.noResponseFormat.Store(true)
		status, raw, err = c.call(ctx, ep, img, mime, false)
		if err != nil {
			return Result{}, err
		}
	}
	if status/100 != 2 {
		return Result{}, &StatusError{Status: status, Body: string(raw)}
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
	return parseWith(out.Choices[0].Message.Content, c.cats)
}

func (c *Client) call(ctx context.Context, ep *endpoint, img []byte, mime string, responseFormat bool) (int, []byte, error) {
	payload := map[string]any{
		// 2048 leaves headroom for hybrid reasoning models whose thinking tokens share max_tokens.
		"model": ep.model, "max_tokens": 2048,
		"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]string{"type": "text", "text": c.prompt},
			// no "detail" key: some compatible servers reject unknown image_url fields
			map[string]any{"type": "image_url", "image_url": map[string]string{
				"url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(img)}},
		}}},
	}
	if c.temperature != nil {
		payload["temperature"] = *c.temperature
	}
	if responseFormat {
		payload["response_format"] = map[string]string{"type": "json_object"}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	// Single attempt per provider: the fallback chain decides what to do on failure.
	resp, err := httpx.DoOnce(ctx, c.http, func() (*http.Request, error) {
		req, err := http.NewRequest(http.MethodPost, ep.url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "immich-ai-sorter")
		if ep.key != "" {
			req.Header.Set("Authorization", "Bearer "+ep.key)
		}
		return req, nil
	})
	if err != nil {
		return 0, nil, &TransportError{Err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("vision read: %w", err)
	}
	return resp.StatusCode, raw, nil
}

// parse extracts and validates the JSON verdict against the built-in categories.
func parse(content string) (Result, error) {
	return parseWith(content, categories)
}

// flexFloat accepts a JSON number or a numeric string (models sometimes quote numbers).
type flexFloat float64

func (f *flexFloat) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	*f = flexFloat(v)
	return nil
}

// parseWith extracts and validates the JSON verdict, tolerating ```json fences, surrounding prose,
// trailing JSON objects, and numeric strings for confidence.
func parseWith(content string, allowed map[string]bool) (Result, error) {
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
		var raw struct {
			Category   string    `json:"category"`
			Confidence flexFloat `json:"confidence"`
			Reason     string    `json:"reason"`
		}
		if err := json.Unmarshal([]byte(obj), &raw); err == nil {
			r = Result{Category: raw.Category, Confidence: float64(raw.Confidence), Reason: raw.Reason}
			break
		} else if parseErr == nil {
			parseErr = err
		}
		rest = rest[nextIdx:]
	}
	r.Category = strings.ToLower(strings.TrimSpace(r.Category))
	if !allowed[r.Category] {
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
