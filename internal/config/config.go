// Package config loads the service configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Config holds every runtime setting of the sorter.
type Config struct {
	ImmichURL, ImmichAPIKey string
	AIBaseURL, AIAPIKey     string
	AIModel                 string
	AITimeout               time.Duration
	AlbumPrefix             string
	SortCategories          []string
	ArchiveDetected         bool
	ConfidenceThreshold     float64
	ImageSize               string
	Workers, PageSize       int
	ScanInterval            time.Duration
	FullOnStart, DryRun     bool
	DataDir                 string
}

var sortable = map[string]bool{"meme": true, "screenshot": true, "trash": true, "document": true}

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

	c := Config{
		ImmichURL: req("IMMICH_URL"), ImmichAPIKey: req("IMMICH_API_KEY"),
		AIBaseURL: req("AI_BASE_URL"), AIAPIKey: str("AI_API_KEY", ""), AIModel: req("AI_MODEL"),
		AITimeout:       dur("AI_TIMEOUT", "45s"),
		AlbumPrefix:     getenvDefault(getenv, "ALBUM_PREFIX", "IA - "),
		ArchiveDetected: boolean("ARCHIVE_DETECTED", "false"),
		ImageSize:       str("IMMICH_IMAGE_SIZE", "preview"),
		Workers:         integer("WORKERS", "3"),
		PageSize:        integer("PAGE_SIZE", "250"),
		ScanInterval:    dur("SCAN_INTERVAL", "15m"),
		FullOnStart:     boolean("SCAN_FULL_ON_START", "true"),
		DryRun:          boolean("DRY_RUN", "false"),
		DataDir:         str("DATA_DIR", "/data"),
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
	seenCats := make(map[string]bool, len(sortable))
	for _, cat := range strings.Split(str("SORT_CATEGORIES", "meme,screenshot,trash,document"), ",") {
		cat = strings.TrimSpace(cat)
		if !sortable[cat] {
			errs = append(errs, fmt.Errorf("SORT_CATEGORIES: unknown category %q", cat))
			continue
		}
		if seenCats[cat] {
			continue
		}
		seenCats[cat] = true
		c.SortCategories = append(c.SortCategories, cat)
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
