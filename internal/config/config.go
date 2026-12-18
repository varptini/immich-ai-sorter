// Package config loads the service configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Category is a user-defined classification label.
type Category struct {
	ID          string // e.g. "recibo" (lowercase identifier returned by the model)
	Album       string // album name (without ALBUM_PREFIX), e.g. "Recibos"
	Description string // what belongs in this category, injected into the prompt
}

// AIProvider is one OpenAI-compatible endpoint in the priority chain.
type AIProvider struct {
	Name    string
	BaseURL string
	APIKey  string
	Model   string
}

// Config holds every runtime setting of the sorter.
type Config struct {
	ImmichURL, ImmichAPIKey string
	AIBaseURL, AIAPIKey     string
	AIModel                 string
	AIProviders             []AIProvider // primary first, then AI_FALLBACK_1..9
	AITimeout               time.Duration
	AITemperature           float64
	OmitTemperature         bool
	AlbumPrefix             string
	CategoryAlbums          map[string]string
	SortCategories          []string
	CustomCategories        []Category
	ArchiveDetected         bool
	ConfidenceThreshold     float64
	ConfidenceByCategory    map[string]float64
	ImageSize               string
	Workers, PageSize       int
	MaxAssets               int
	MaxAssetsPerDay         int
	ScanInterval            time.Duration
	FullOnStart, DryRun     bool
	ReclassifyOnModelChange bool
	DryRunReport            string
	DataDir                 string
	HealthAddr              string
}

var (
	// sortable contains the built-in categories that can be filed into albums.
	sortable = map[string]bool{"meme": true, "screenshot": true, "trash": true, "document": true}
	// builtinAll also includes "keep", which the model may answer but is never sorted.
	builtinAll    = map[string]bool{"keep": true, "meme": true, "screenshot": true, "trash": true, "document": true}
	builtinAlbums = map[string]string{"meme": "Memes", "screenshot": "Capturas", "trash": "Basura", "document": "Documentos"}
	categoryID    = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// AlbumName returns the album name (without ALBUM_PREFIX) for a category.
// CATEGORY_ALBUMS overrides win over the built-in names and custom categories.
func (c Config) AlbumName(category string) string {
	if v, ok := c.CategoryAlbums[category]; ok && v != "" {
		return v
	}
	if name, ok := builtinAlbums[category]; ok {
		return name
	}
	for _, cc := range c.CustomCategories {
		if cc.ID == category {
			return cc.Album
		}
	}
	return ""
}

// ThresholdFor returns the confidence threshold for a category (per-category override or global).
func (c Config) ThresholdFor(category string) float64 {
	if v, ok := c.ConfidenceByCategory[category]; ok {
		return v
	}
	return c.ConfidenceThreshold
}

// Load builds a Config using getenv (usually os.Getenv) and validates it.
func Load(getenv func(string) string) (Config, error) {
	var errs []error
	str := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	req := func(k string) string {
		v := str(k, "")
		if v == "" {
			errs = append(errs, fmt.Errorf("%s is required", k))
		}
		return v
	}
	parse := func(k, def string, f func(string) error) {
		if err := f(str(k, def)); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", k, err))
		}
	}
	dur := func(k, def string) (d time.Duration) {
		parse(k, def, func(s string) (err error) { d, err = time.ParseDuration(s); return })
		return
	}
	boolean := func(k, def string) (b bool) {
		parse(k, def, func(s string) (err error) { b, err = strconv.ParseBool(s); return })
		return
	}
	integer := func(k, def string) (n int) {
		parse(k, def, func(s string) (err error) { n, err = strconv.Atoi(s); return })
		return
	}
	parseUnit := func(k, raw string) (v float64, ok bool) {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
			errs = append(errs, fmt.Errorf("%s: %q must be a number in [0,1]", k, raw))
			return 0, false
		}
		return v, true
	}

	c := Config{
		ImmichURL: req("IMMICH_URL"), ImmichAPIKey: req("IMMICH_API_KEY"),
		AIBaseURL: req("AI_BASE_URL"), AIAPIKey: str("AI_API_KEY", ""), AIModel: req("AI_MODEL"),
		AITimeout:               dur("AI_TIMEOUT", "45s"),
		AlbumPrefix:             getenvDefault(getenv, "ALBUM_PREFIX", "IA - "),
		ArchiveDetected:         boolean("ARCHIVE_DETECTED", "false"),
		ImageSize:               str("IMMICH_IMAGE_SIZE", "preview"),
		Workers:                 integer("WORKERS", "3"),
		PageSize:                integer("PAGE_SIZE", "250"),
		MaxAssets:               integer("MAX_ASSETS", "0"),
		MaxAssetsPerDay:         integer("MAX_ASSETS_PER_DAY", "0"),
		ScanInterval:            dur("SCAN_INTERVAL", "15m"),
		FullOnStart:             boolean("SCAN_FULL_ON_START", "true"),
		DryRun:                  boolean("DRY_RUN", "false"),
		ReclassifyOnModelChange: boolean("RECLASSIFY_ON_MODEL_CHANGE", "false"),
		DryRunReport:            str("DRY_RUN_REPORT", ""),
		DataDir:                 str("DATA_DIR", "/data"),
		HealthAddr:              str("HEALTH_ADDR", ":8080"),
	}
	if c.HealthAddr == "-" || strings.EqualFold(c.HealthAddr, "off") {
		c.HealthAddr = ""
	}
	// Provider chain: primary (AI_BASE_URL/AI_API_KEY/AI_MODEL) then AI_FALLBACK_1..9_*.
	if c.AIBaseURL != "" && c.AIModel != "" {
		c.AIProviders = append(c.AIProviders, AIProvider{
			Name: str("AI_NAME", "primary"), BaseURL: c.AIBaseURL, APIKey: c.AIAPIKey, Model: c.AIModel,
		})
	}
	for i := 1; i <= 9; i++ {
		pre := fmt.Sprintf("AI_FALLBACK_%d_", i)
		base := str(pre+"BASE_URL", "")
		model := str(pre+"MODEL", "")
		key := str(pre+"API_KEY", "")
		if base == "" && model == "" && key == "" {
			break
		}
		if base == "" || model == "" {
			errs = append(errs, fmt.Errorf("%sBASE_URL and %sMODEL are both required", pre, pre))
			continue
		}
		c.AIProviders = append(c.AIProviders, AIProvider{
			Name: str(pre+"NAME", fmt.Sprintf("fallback %d", i)), BaseURL: base, APIKey: key, Model: model,
		})
	}
	// ALBUM_PREFIX=none disables the prefix entirely (use existing album names as-is).
	if strings.EqualFold(strings.TrimSpace(c.AlbumPrefix), "none") {
		c.AlbumPrefix = ""
	}
	parse("CONFIDENCE_THRESHOLD", "0.85", func(s string) (err error) {
		c.ConfidenceThreshold, err = strconv.ParseFloat(s, 64)
		// NaN comparisons evaluate false, so NaN/Inf must be rejected explicitly.
		if err == nil && (math.IsNaN(c.ConfidenceThreshold) || math.IsInf(c.ConfidenceThreshold, 0) ||
			c.ConfidenceThreshold < 0 || c.ConfidenceThreshold > 1) {
			err = errors.New("must be in [0,1]")
		}
		return
	})

	// CUSTOM_CATEGORIES="recibo=Recibos|recibos, facturas; paisaje=Paisajes|fotos de paisajes"
	if raw := strings.TrimSpace(getenv("CUSTOM_CATEGORIES")); raw != "" {
		seen := map[string]bool{}
		for _, entry := range strings.Split(raw, ";") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			idPart, rest, ok := strings.Cut(entry, "=")
			id := strings.ToLower(strings.TrimSpace(idPart))
			if !ok || !categoryID.MatchString(id) {
				errs = append(errs, fmt.Errorf("CUSTOM_CATEGORIES: %q must have the form id=Album|description (id lowercase)", entry))
				continue
			}
			if builtinAll[id] || seen[id] {
				errs = append(errs, fmt.Errorf("CUSTOM_CATEGORIES: duplicate or reserved category %q", id))
				continue
			}
			album, desc, hasDesc := strings.Cut(rest, "|")
			album, desc = strings.TrimSpace(album), strings.TrimSpace(desc)
			if !hasDesc || album == "" || desc == "" {
				errs = append(errs, fmt.Errorf("CUSTOM_CATEGORIES: %q needs Album and description separated by |", entry))
				continue
			}
			seen[id] = true
			c.CustomCategories = append(c.CustomCategories, Category{ID: id, Album: album, Description: desc})
		}
	}

	defaultCats := "meme,screenshot,trash,document"
	for _, cc := range c.CustomCategories {
		defaultCats += "," + cc.ID
	}
	seenCats := make(map[string]bool)
	for _, cat := range strings.Split(str("SORT_CATEGORIES", defaultCats), ",") {
		cat = strings.TrimSpace(cat)
		allowed := sortable[cat]
		if !allowed {
			for _, cc := range c.CustomCategories {
				if cc.ID == cat {
					allowed = true
					break
				}
			}
		}
		if !allowed {
			errs = append(errs, fmt.Errorf("SORT_CATEGORIES: unknown category %q", cat))
			continue
		}
		if seenCats[cat] {
			continue
		}
		seenCats[cat] = true
		c.SortCategories = append(c.SortCategories, cat)
	}

	// CATEGORY_ALBUMS="screenshot=Capturas de pantalla,meme=Memes" overrides built-in album names.
	if raw := strings.TrimSpace(getenv("CATEGORY_ALBUMS")); raw != "" {
		c.CategoryAlbums = map[string]string{}
		for _, pair := range strings.Split(raw, ",") {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			cat, album, ok := strings.Cut(pair, "=")
			cat, album = strings.ToLower(strings.TrimSpace(cat)), strings.TrimSpace(album)
			known := sortable[cat]
			if !known {
				for _, cc := range c.CustomCategories {
					if cc.ID == cat {
						known = true
						break
					}
				}
			}
			if !ok || !known || album == "" {
				errs = append(errs, fmt.Errorf("CATEGORY_ALBUMS: %q must be category=Album for a sortable category", pair))
				continue
			}
			c.CategoryAlbums[cat] = album
		}
	}

	// CONFIDENCE_CATEGORIES="trash=0.95,screenshot=0.7" overrides CONFIDENCE_THRESHOLD per category.
	if raw := strings.TrimSpace(getenv("CONFIDENCE_CATEGORIES")); raw != "" {
		c.ConfidenceByCategory = map[string]float64{}
		for _, pair := range strings.Split(raw, ",") {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			cat, val, ok := strings.Cut(pair, "=")
			cat, val = strings.ToLower(strings.TrimSpace(cat)), strings.TrimSpace(val)
			known := builtinAll[cat]
			if !known {
				known = seenCats[cat]
			}
			if !ok || !known {
				errs = append(errs, fmt.Errorf("CONFIDENCE_CATEGORIES: %q must be category=threshold with a known category", pair))
				continue
			}
			if v, ok := parseUnit("CONFIDENCE_CATEGORIES."+cat, val); ok {
				c.ConfidenceByCategory[cat] = v
			}
		}
	}

	if raw := strings.TrimSpace(getenv("AI_TEMPERATURE")); raw != "" {
		switch strings.ToLower(raw) {
		case "none", "off", "omit":
			c.OmitTemperature = true
		default:
			v, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				errs = append(errs, fmt.Errorf("AI_TEMPERATURE: %q must be a number or \"off\"", raw))
			} else {
				c.AITemperature = v
			}
		}
	}
	if c.AITimeout <= 0 {
		errs = append(errs, errors.New("AI_TIMEOUT must be > 0"))
	}
	if c.ImageSize != "preview" && c.ImageSize != "thumbnail" {
		errs = append(errs, errors.New("IMMICH_IMAGE_SIZE must be preview or thumbnail"))
	}
	if c.Workers < 1 {
		errs = append(errs, errors.New("WORKERS must be >= 1"))
	}
	if c.PageSize < 1 || c.PageSize > 1000 {
		errs = append(errs, errors.New("PAGE_SIZE must be in 1..1000"))
	}
	if c.MaxAssets < 0 {
		errs = append(errs, errors.New("MAX_ASSETS must be >= 0"))
	}
	if c.MaxAssetsPerDay < 0 {
		errs = append(errs, errors.New("MAX_ASSETS_PER_DAY must be >= 0"))
	}
	if c.ScanInterval < 0 {
		errs = append(errs, errors.New("SCAN_INTERVAL must be >= 0"))
	}
	return c, errors.Join(errs...)
}

// getenvDefault differs from str: unlike str, it preserves intentional leading/trailing
// whitespace (e.g. "IA - "), falling back to def when empty.
func getenvDefault(getenv func(string) string, k, def string) string {
	if v := getenv(k); v != "" {
		return v
	}
	return def
}
