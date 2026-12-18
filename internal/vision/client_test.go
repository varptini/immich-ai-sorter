package vision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	ok := map[string]struct {
		in   string
		want Result
	}{
		"plain": {
			in:   `{"category":"meme","confidence":0.9,"reason":"funny text"}`,
			want: Result{Category: "meme", Confidence: 0.9, Reason: "funny text"},
		},
		"fenced uppercase": {
			in:   "```json\n{\"category\":\"Screenshot\",\"confidence\":1,\"reason\":\"chat app\"}\n```",
			want: Result{Category: "screenshot", Confidence: 1, Reason: "chat app"},
		},
		"multiple json objects": {
			in:   `{"category":"document","confidence":0.88,"reason":"invoice"} {"extra":"ignored"}`,
			want: Result{Category: "document", Confidence: 0.88, Reason: "invoice"},
		},
		"braces inside strings and prose": {
			in:   `Note {1}: {"category":" Trash ","confidence":0.75,"reason":"dark {frame} \"}\" \\"} {tail}`,
			want: Result{Category: "trash", Confidence: 0.75, Reason: `dark {frame} "}" \`},
		},
	}
	for n, tc := range ok {
		got, err := parse(tc.in)
		if err != nil {
			t.Errorf("%s: %v", n, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: got %+v, want %+v", n, got, tc.want)
		}
	}
	for _, in := range []string{
		`nope`,
		`{"category":"cat","confidence":.5}`,
		`{"category":"meme","confidence":1.5}`,
		`{"category":"meme","confidence":-0.1}`,
		`{"category":"meme","confidence":0.9`,
		`{"category":"meme","confidence":0.9,"reason":"unterminated`,
	} {
		if _, err := parse(in); err == nil {
			t.Errorf("%q should fail", in)
		}
	}
}

func TestClassify(t *testing.T) {
	var auth string
	var req map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path %s", r.URL.Path)
		}
		auth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"category\":\"document\",\"confidence\":0.95,\"reason\":\"receipt\"}"}}]}`)
	}))
	defer srv.Close()

	c := New(srv.URL+"/v1/", "", "m", time.Second)
	res, err := c.Classify(context.Background(), []byte("img"), "image/jpeg")
	if err != nil || res.Category != "document" || res.Confidence != 0.95 || res.Reason != "receipt" {
		t.Fatalf("%v %+v", err, res)
	}
	if auth != "" || req["temperature"] != 0.0 || req["max_tokens"] != 2048.0 || req["response_format"] == nil {
		t.Fatalf("auth=%q req=%v", auth, req)
	}
	if !strings.Contains(fmt.Sprint(req["messages"]), "data:image/jpeg;base64,") {
		t.Fatal("missing data URL")
	}
	if _, err := New(srv.URL+"/v1", "sk", "m", time.Second).Classify(context.Background(), nil, "image/png"); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer sk" {
		t.Fatalf("auth=%q", auth)
	}
}

func TestClassifyErrorsAndResponseFormatFallback(t *testing.T) {
	t.Run("http non-2xx", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"invalid model"}`)
		}))
		defer srv.Close()
		_, err := New(srv.URL, "k", "m", time.Second).Classify(context.Background(), []byte("img"), "image/jpeg")
		if err == nil || !strings.Contains(err.Error(), "vision status 400") {
			t.Fatalf("expected 400 error, got %v", err)
		}
	})

	t.Run("empty choices", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"choices":[]}`)
		}))
		defer srv.Close()
		_, err := New(srv.URL, "k", "m", time.Second).Classify(context.Background(), []byte("img"), "image/jpeg")
		if err == nil || !strings.Contains(err.Error(), "unexpected response") {
			t.Fatalf("expected empty choices error, got %v", err)
		}
	})

	t.Run("truncated empty content", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"choices":[{"finish_reason":"length","message":{"content":""}}]}`)
		}))
		defer srv.Close()
		_, err := New(srv.URL, "k", "m", time.Second).Classify(context.Background(), []byte("img"), "image/jpeg")
		if err == nil || !strings.Contains(err.Error(), "finish_reason=length") {
			t.Fatalf("expected finish_reason=length error, got %v", err)
		}
	})

	t.Run("response_format 400 fallback", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			if _, has := req["response_format"]; has {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":"Unsupported parameter: Response_Format"}`)
				return
			}
			fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"category\":\"keep\",\"confidence\":0.9,\"reason\":\"photo\"}"}}]}`)
		}))
		defer srv.Close()

		c := New(srv.URL, "", "m", time.Second)
		res, err := c.Classify(context.Background(), []byte("img"), "image/jpeg")
		if err != nil || res.Category != "keep" || calls.Load() != 2 {
			t.Fatalf("first call: err=%v res=%+v calls=%d", err, res, calls.Load())
		}
		// Subsequent calls remember noResponseFormat and send only 1 request.
		res, err = c.Classify(context.Background(), []byte("img2"), "image/jpeg")
		if err != nil || res.Category != "keep" || calls.Load() != 3 {
			t.Fatalf("second call: err=%v res=%+v calls=%d", err, res, calls.Load())
		}
	})
}

func TestCustomCategoriesAndFingerprint(t *testing.T) {
	c := New("http://x/v1", "", "m", time.Second, Category{ID: "recibo", Description: "facturas y tickets de compra"})
	if !strings.Contains(c.prompt, "- recibo: facturas y tickets de compra") {
		t.Fatalf("prompt missing custom category:\n%s", c.prompt)
	}
	if c.Model() != "m" || c.PromptHash() == "" {
		t.Fatalf("bad fingerprint: model=%q hash=%q", c.Model(), c.PromptHash())
	}
	if _, err := parseWith(`{"category":"recibo","confidence":0.9}`, c.cats); err != nil {
		t.Fatalf("custom category should be accepted by the client parser: %v", err)
	}
	if _, err := parse(`{"category":"recibo","confidence":0.9}`); err == nil {
		t.Fatal("built-in parser must reject unknown categories")
	}
	plain := New("http://x/v1", "", "m", time.Second)
	if plain.PromptHash() == c.PromptHash() {
		t.Fatal("prompt hash must differ when custom categories are added")
	}
	if plain.PromptHash() != New("http://x/v1", "", "m", time.Second).PromptHash() {
		t.Fatal("prompt hash must be deterministic")
	}
}

func TestConfidenceStringAndTemperature(t *testing.T) {
	r, err := parse(`{"category":"meme","confidence":"0.87","reason":"x"}`)
	if err != nil || r.Confidence != 0.87 {
		t.Fatalf("numeric string confidence should parse: r=%+v err=%v", r, err)
	}
	if _, err := parse(`{"category":"meme","confidence":"abc","reason":"x"}`); err == nil {
		t.Fatal("non-numeric string confidence should fail")
	}

	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		got = nil
		_ = json.NewDecoder(req.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"{\"category\":\"keep\",\"confidence\":0.9,\"reason\":\"ok\"}"}}]}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "", "m", time.Second)
	if _, err := c.Classify(context.Background(), []byte("img"), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	if got["temperature"] != 0.0 {
		t.Fatalf("default temperature should be 0: %v", got["temperature"])
	}
	c.SetTemperature(nil)
	if _, err := c.Classify(context.Background(), []byte("img"), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	if _, present := got["temperature"]; present {
		t.Fatalf("nil temperature should be omitted: %v", got["temperature"])
	}
	custom := 0.2
	c.SetTemperature(&custom)
	if _, err := c.Classify(context.Background(), []byte("img"), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	if got["temperature"] != 0.2 {
		t.Fatalf("custom temperature not sent: %v", got["temperature"])
	}
}

func TestProviderChainFallback(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"quota"}`))
	}))
	defer bad.Close()
	goodCalls := 0
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodCalls++
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] != "model-b" {
			t.Errorf("unexpected model: %v", body["model"])
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"{\"category\":\"meme\",\"confidence\":0.9,\"reason\":\"ok\"}"}}]}`))
	}))
	defer good.Close()

	c := NewChain([]Provider{
		{Name: "free", BaseURL: bad.URL, Model: "model-a"},
		{Name: "paid", BaseURL: good.URL, Model: "model-b"},
	}, time.Second)
	res, err := c.Classify(context.Background(), []byte("img"), "image/jpeg")
	if err != nil || res.Category != "meme" || res.Confidence != 0.9 {
		t.Fatalf("expected fallback result, got res=%+v err=%v", res, err)
	}
	if goodCalls != 1 {
		t.Fatalf("second provider calls = %d, want 1", goodCalls)
	}
	// The failed provider is cooling down: next call goes straight to the good one.
	if _, err := c.Classify(context.Background(), []byte("img"), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	if goodCalls != 2 {
		t.Fatalf("expected cooldown to skip failed provider, goodCalls=%d", goodCalls)
	}
}

func TestProviderChainAllFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := NewChain([]Provider{{Name: "a", BaseURL: srv.URL, Model: "m"}, {Name: "b", BaseURL: srv.URL, Model: "m"}}, time.Second)
	if _, err := c.Classify(context.Background(), []byte("img"), "image/jpeg"); err == nil {
		t.Fatal("expected error when every provider fails")
	}
	if c.Model() != "m" {
		t.Fatalf("Model() should report the primary model, got %q", c.Model())
	}
}

func TestPerAssetErrorsDoNotCoolDownProvider(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"Download multimodal file timed out"}}`))
	}))
	defer srv.Close()
	c := NewChain([]Provider{{Name: "alibaba", BaseURL: srv.URL, Model: "m"}}, time.Second)
	for range 3 {
		if _, err := c.Classify(context.Background(), []byte("img"), "image/jpeg"); err == nil {
			t.Fatal("expected error")
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("400 must NOT put the provider on cooldown: calls=%d, want 3", calls.Load())
	}
}

func TestCooldownDurationByErrorKind(t *testing.T) {
	if d := cooldownFor(&StatusError{Status: 400}); d != 0 {
		t.Fatalf("400 cooldown = %v, want 0", d)
	}
	if d := cooldownFor(&StatusError{Status: 429}); d != providerCooldown {
		t.Fatalf("429 cooldown = %v, want %v", d, providerCooldown)
	}
	if d := cooldownFor(&StatusError{Status: 503}); d != time.Minute {
		t.Fatalf("503 cooldown = %v, want 1m", d)
	}
	if d := cooldownFor(&TransportError{Err: context.DeadlineExceeded}); d != time.Minute {
		t.Fatalf("timeout cooldown = %v, want 1m", d)
	}
	if d := cooldownFor(errors.New("bad json")); d != 0 {
		t.Fatalf("parse error cooldown = %v, want 0", d)
	}
}
