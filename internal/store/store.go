// Package store persists classification results in an embedded bbolt database.
package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	bolt "go.etcd.io/bbolt"
)

var (
	assetsBucket = []byte("assets")
	metaBucket   = []byte("meta")
)

// Record is the stored outcome for one processed asset.
type Record struct {
	Category    string    `json:"category"`
	Confidence  float64   `json:"confidence"`
	Reason      string    `json:"reason"`
	Album       string    `json:"album"`
	Archived    bool      `json:"archived"`
	ProcessedAt time.Time `json:"processedAt"`
	Model       string    `json:"model,omitempty"`
	PromptHash  string    `json:"promptHash,omitempty"`
}

// Store wraps the bbolt database.
type Store struct{ db *bolt.DB }

// Open opens (creating if needed) <dir>/state.db.
func Open(dir string) (*Store, error) {
	db, err := bolt.Open(filepath.Join(dir, "state.db"), 0o600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open state db: %w", err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{assetsBucket, metaBucket} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("init buckets: %w", err)
	}
	return &Store{db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Has reports whether the asset was already processed.
func (s *Store) Has(id string) bool {
	var ok bool
	s.db.View(func(tx *bolt.Tx) error { ok = tx.Bucket(assetsBucket).Get([]byte(id)) != nil; return nil })
	return ok
}

// Get returns the record of an asset.
func (s *Store) Get(id string) (r Record, ok bool) {
	s.db.View(func(tx *bolt.Tx) error {
		if v := tx.Bucket(assetsBucket).Get([]byte(id)); v != nil {
			ok = json.Unmarshal(v, &r) == nil
		}
		return nil
	})
	return
}

// Put atomically saves a batch of records.
func (s *Store) Put(recs map[string]Record) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(assetsBucket)
		for id, r := range recs {
			v, err := json.Marshal(r)
			if err != nil {
				return err
			}
			if err := b.Put([]byte(id), v); err != nil {
				return err
			}
		}
		return nil
	})
}

// Meta returns a metadata value ("" if unset).
func (s *Store) Meta(key string) string {
	var v string
	s.db.View(func(tx *bolt.Tx) error { v = string(tx.Bucket(metaBucket).Get([]byte(key))); return nil })
	return v
}

// SetMeta stores a metadata value.
func (s *Store) SetMeta(key, val string) error {
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(metaBucket).Put([]byte(key), []byte(val)) })
}

const (
	metaDailyDate  = "daily_date"
	metaDailyCount = "daily_count"
)

// DailyCount returns how many assets were processed on date (YYYY-MM-DD).
// A stored date different from date counts as zero (the counter resets daily).
func (s *Store) DailyCount(date string) int {
	var n int
	s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(metaBucket)
		if string(b.Get([]byte(metaDailyDate))) != date {
			return nil
		}
		n, _ = strconv.Atoi(string(b.Get([]byte(metaDailyCount))))
		return nil
	})
	return n
}

// AddDailyCount adds delta assets to the daily counter for date, resetting it when the date changes.
func (s *Store) AddDailyCount(date string, delta int) error {
	if delta <= 0 {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(metaBucket)
		n := 0
		if string(b.Get([]byte(metaDailyDate))) == date {
			n, _ = strconv.Atoi(string(b.Get([]byte(metaDailyCount))))
		}
		if err := b.Put([]byte(metaDailyDate), []byte(date)); err != nil {
			return err
		}
		return b.Put([]byte(metaDailyCount), []byte(strconv.Itoa(n+delta)))
	})
}
