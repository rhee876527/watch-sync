package main

import "time"

// metaCacheDisabled is a global on/off switch for the whole content cache.
// When true, nothing is ever considered fresh, so every read refetches from
// the live sources (stale values still serve as the last-resort fallback on a
// fetch error). It's a dev tool — the -no-cache flag turns it on; leave it
// off in normal operation so the TTLs below apply.
var metaCacheDisabled bool

// Kind identifies a distinct content category in the cache. Each kind has its
// own TTL, defined centrally in ttlFor below — the single place to tune how
// fresh any given piece of content must be.
type Kind string

const (
	// KindStaticMeta covers near-immutable details: description, cast,
	// director, genres, runtime, release, backdrop, poster.
	KindStaticMeta Kind = "meta"
	// KindRating covers the IMDb rating, which drifts occasionally.
	KindRating Kind = "rating"
	// KindTMDbPoster holds a single image.tmdb.org poster URL per IMDb id,
	// fetched lazily only when a metahub poster has failed (serve_db.go's
	// tmdbPosterFallback). No prewarm: it is populated on first use.
	KindTMDbPoster Kind = "tmdbposter"
)

// ttlFor returns how long a cache entry of the given kind is considered
// fresh. Content that must always reflect live DB state (sync/presence) is
// never stored here at all.
func (s *Store) ttlFor(k Kind) time.Duration {
	if metaCacheDisabled {
		return 0
	}
	switch k {
	case KindStaticMeta:
		return 15 * 24 * time.Hour
	case KindRating:
		return 24 * time.Hour
	case KindTMDbPoster:
		return 15 * 24 * time.Hour
	}
	return 0
}

// cachedBytes serves a value from the cache when it is fresh (< ttlFor), else
// fetches and stores it. If the fetch fails, a stale cached value is returned
// as the last-resort fallback so the UI degrades gracefully offline.
func (s *Store) cachedBytes(kind Kind, key string, fetch func() ([]byte, error)) ([]byte, error) {
	if b, t, ok, err := s.GetCache(string(kind), key); err == nil && ok && time.Since(t) < s.ttlFor(kind) {
		return b, nil
	}
	b, err := fetch()
	if err != nil {
		if old, _, ok, _ := s.GetCache(string(kind), key); ok {
			return old, nil
		}
		return nil, err
	}
	_ = s.SetCache(string(kind), key, b)
	return b, nil
}
