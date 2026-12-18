package config

import (
	"slices"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

var base = map[string]string{"IMMICH_URL": "http://i", "IMMICH_API_KEY": "k", "AI_BASE_URL": "http://a/v1", "AI_MODEL": "m"}

func with(overrides map[string]string) map[string]string {
	m := make(map[string]string, len(base)+len(overrides))
	for k, v := range base {
		m[k] = v
	}
	for k, v := range overrides {
		m[k] = v
	}
	return m
}

func TestDefaults(t *testing.T) {
	c, err := Load(env(base))
	if err != nil {
		t.Fatal(err)
	}
	wantCats := []string{"meme", "screenshot", "trash", "document"}
	if c.ImmichURL != "http://i" || c.ImmichAPIKey != "k" || c.AIBaseURL != "http://a/v1" || c.AIAPIKey != "" ||
		c.AIModel != "m" || c.AITimeout != 45*time.Second || c.AlbumPrefix != "IA - " ||
		!slices.Equal(c.SortCategories, wantCats) || c.ArchiveDetected || c.ConfidenceThreshold != 0.85 ||
		c.ImageSize != "preview" || c.Workers != 3 || c.PageSize != 250 || c.ScanInterval != 15*time.Minute ||
		!c.FullOnStart || c.DryRun || c.DataDir != "/data" {
		t.Fatalf("bad defaults: %+v", c)
	}
}

func TestOverrides(t *testing.T) {
	m := with(map[string]string{
		"AI_API_KEY":           "sk-test",
		"AI_TIMEOUT":           "10s",
		"ALBUM_PREFIX":         "  AI: ",
		"SORT_CATEGORIES":      "meme,meme,document",
		"ARCHIVE_DETECTED":     "true",
		"CONFIDENCE_THRESHOLD": "0",
		"IMMICH_IMAGE_SIZE":    "thumbnail",
		"WORKERS":              "1",
		"PAGE_SIZE":            "1000",
		"SCAN_INTERVAL":        "0",
		"SCAN_FULL_ON_START":   "false",
		"DRY_RUN":              "true",
		"DATA_DIR":             "/tmp/sorter",
	})
	c, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if c.AIAPIKey != "sk-test" || c.AITimeout != 10*time.Second || c.AlbumPrefix != "  AI: " ||
		!slices.Equal(c.SortCategories, []string{"meme", "document"}) || !c.ArchiveDetected ||
		c.ConfidenceThreshold != 0 || c.ImageSize != "thumbnail" || c.Workers != 1 || c.PageSize != 1000 ||
		c.ScanInterval != 0 || c.FullOnStart || !c.DryRun || c.DataDir != "/tmp/sorter" {
		t.Fatalf("bad overrides: %+v", c)
	}
	// Boundary values on the other end.
	c2, err := Load(env(with(map[string]string{"CONFIDENCE_THRESHOLD": "1", "PAGE_SIZE": "1"})))
	if err != nil || c2.ConfidenceThreshold != 1 || c2.PageSize != 1 {
		t.Fatalf("boundary override failed: err=%v cfg=%+v", err, c2)
	}
}

func TestInvalid(t *testing.T) {
	if _, err := Load(env(nil)); err == nil {
		t.Fatal("expected missing required vars error")
	}
	cases := []struct{ k, v string }{
		{"SORT_CATEGORIES", "meme,keep"},
		{"SORT_CATEGORIES", ","},
		{"SORT_CATEGORIES", "meme,"},
		{"SORT_CATEGORIES", `""`},
		{"PAGE_SIZE", "0"},
		{"PAGE_SIZE", "1001"},
		{"PAGE_SIZE", "5000"},
		{"WORKERS", "0"},
		{"IMMICH_IMAGE_SIZE", "full"},
		{"CONFIDENCE_THRESHOLD", "NaN"},
		{"CONFIDENCE_THRESHOLD", "Inf"},
		{"CONFIDENCE_THRESHOLD", "+Inf"},
		{"CONFIDENCE_THRESHOLD", "-Inf"},
		{"CONFIDENCE_THRESHOLD", "-0.1"},
		{"CONFIDENCE_THRESHOLD", "2"},
		{"AI_TIMEOUT", "0"},
		{"AI_TIMEOUT", "-1s"},
		{"AI_TIMEOUT", "bad"},
		{"SCAN_INTERVAL", "-1s"},
		{"SCAN_INTERVAL", "abc"},
		{"ARCHIVE_DETECTED", "maybe"},
		{"SCAN_FULL_ON_START", "nope"},
		{"DRY_RUN", "2"},
		{"MAX_ASSETS", "-1"},
		{"MAX_ASSETS_PER_DAY", "-5"},
		{"AI_TEMPERATURE", "abc"},
		{"AI_TEMPERATURE", "NaN"},
	}
	for _, tc := range cases {
		if _, err := Load(env(with(map[string]string{tc.k: tc.v}))); err == nil {
			t.Errorf("%s=%q should fail", tc.k, tc.v)
		}
	}
}

func TestNewOptions(t *testing.T) {
	c, err := Load(env(with(map[string]string{
		"HEALTH_ADDR":                "127.0.0.1:9090",
		"RECLASSIFY_ON_MODEL_CHANGE": "true",
		"DRY_RUN_REPORT":             "/tmp/r.csv",
		"CUSTOM_CATEGORIES":          "recibo=Recibos|facturas y comprobantes; paisaje=Paisajes|fotos de paisajes",
		"CONFIDENCE_CATEGORIES":      "trash=0.95,recibo=0.7",
	})))
	if err != nil {
		t.Fatal(err)
	}
	if c.HealthAddr != "127.0.0.1:9090" || !c.ReclassifyOnModelChange || c.DryRunReport != "/tmp/r.csv" {
		t.Fatalf("bad new options: %+v", c)
	}
	if len(c.CustomCategories) != 2 || c.CustomCategories[0] != (Category{ID: "recibo", Album: "Recibos", Description: "facturas y comprobantes"}) ||
		c.CustomCategories[1].ID != "paisaje" {
		t.Fatalf("bad custom categories: %+v", c.CustomCategories)
	}
	if !slices.Contains(c.SortCategories, "recibo") || !slices.Contains(c.SortCategories, "paisaje") {
		t.Fatalf("custom categories should be sortable by default: %v", c.SortCategories)
	}
	if c.ThresholdFor("trash") != 0.95 || c.ThresholdFor("recibo") != 0.7 || c.ThresholdFor("meme") != 0.85 {
		t.Fatalf("bad thresholds: %+v / %v", c.ConfidenceByCategory, c.ConfidenceThreshold)
	}
	off, err := Load(env(with(map[string]string{"HEALTH_ADDR": "off"})))
	if err != nil || off.HealthAddr != "" {
		t.Fatalf("HEALTH_ADDR=off should disable the server: %+v err=%v", off.HealthAddr, err)
	}
	for _, bad := range []map[string]string{
		{"CUSTOM_CATEGORIES": "SinIgual"},
		{"CUSTOM_CATEGORIES": "recibo=soloalbum"},
		{"CUSTOM_CATEGORIES": "keep=Keep|x"},
		{"CUSTOM_CATEGORIES": "recibo=Recibos|uno;recibo=Recibos|dos"},
		{"CUSTOM_CATEGORIES": "1recibo=Recibos|almohadilla"},
		{"CONFIDENCE_CATEGORIES": "meme=2"},
		{"CONFIDENCE_CATEGORIES": "meme=NaN"},
		{"CONFIDENCE_CATEGORIES": "desconocida=0.5"},
		{"CONFIDENCE_CATEGORIES": "meme"},
		{"RECLASSIFY_ON_MODEL_CHANGE": "quizas"},
	} {
		if _, err := Load(env(with(bad))); err == nil {
			t.Errorf("%v should fail validation", bad)
		}
	}
}

func TestAITemperature(t *testing.T) {
	c, err := Load(env(with(map[string]string{"AI_TEMPERATURE": "0.2"})))
	if err != nil || c.AITemperature != 0.2 || c.OmitTemperature {
		t.Fatalf("bad temperature: %+v err=%v", c, err)
	}
	c, err = Load(env(with(map[string]string{"AI_TEMPERATURE": "off"})))
	if err != nil || !c.OmitTemperature {
		t.Fatalf("AI_TEMPERATURE=off should omit: %+v err=%v", c, err)
	}
}

func TestAlbumOverrides(t *testing.T) {
	c, err := Load(env(with(map[string]string{
		"ALBUM_PREFIX":      "none",
		"CATEGORY_ALBUMS":   "screenshot=Capturas de pantalla, meme=Memes",
		"CUSTOM_CATEGORIES": "recibo=Recibos|facturas",
	})))
	if err != nil {
		t.Fatal(err)
	}
	if c.AlbumPrefix != "" {
		t.Fatalf("ALBUM_PREFIX=none should disable prefix, got %q", c.AlbumPrefix)
	}
	if c.AlbumName("screenshot") != "Capturas de pantalla" || c.AlbumName("meme") != "Memes" ||
		c.AlbumName("document") != "Documentos" || c.AlbumName("recibo") != "Recibos" {
		t.Fatalf("bad album names: %v", c.AlbumName("screenshot"))
	}
	def, err := Load(env(base))
	if err != nil || def.AlbumPrefix != "IA - " || def.AlbumName("meme") != "Memes" {
		t.Fatalf("defaults broken: prefix=%q name=%q err=%v", def.AlbumPrefix, def.AlbumName("meme"), err)
	}
	for _, bad := range []string{"keep=Keep", "unknown=Algo", "meme=", "sinigual"} {
		if _, err := Load(env(with(map[string]string{"CATEGORY_ALBUMS": bad}))); err == nil {
			t.Errorf("CATEGORY_ALBUMS=%q should fail", bad)
		}
	}
}

func TestAIProviderChain(t *testing.T) {
	c, err := Load(env(with(map[string]string{
		"AI_NAME":                "opencode-free",
		"AI_FALLBACK_1_NAME":     "alibaba",
		"AI_FALLBACK_1_BASE_URL": "https://al/v1",
		"AI_FALLBACK_1_API_KEY":  "sk-al",
		"AI_FALLBACK_1_MODEL":    "qwen3.6-plus",
		"AI_FALLBACK_2_BASE_URL": "https://ds/v1",
		"AI_FALLBACK_2_API_KEY":  "sk-ds",
		"AI_FALLBACK_2_MODEL":    "deepseek-chat",
	})))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.AIProviders) != 3 {
		t.Fatalf("providers = %+v", c.AIProviders)
	}
	want := []AIProvider{
		{Name: "opencode-free", BaseURL: "http://a/v1", APIKey: "", Model: "m"},
		{Name: "alibaba", BaseURL: "https://al/v1", APIKey: "sk-al", Model: "qwen3.6-plus"},
		{Name: "fallback 2", BaseURL: "https://ds/v1", APIKey: "sk-ds", Model: "deepseek-chat"},
	}
	for i := range want {
		if c.AIProviders[i] != want[i] {
			t.Errorf("provider %d = %+v, want %+v", i, c.AIProviders[i], want[i])
		}
	}
	if _, err := Load(env(with(map[string]string{"AI_FALLBACK_1_BASE_URL": "https://x/v1"}))); err == nil {
		t.Fatal("incomplete fallback should fail validation")
	}
}
