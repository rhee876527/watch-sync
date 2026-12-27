package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const schemaDDL = `
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;

CREATE TABLE IF NOT EXISTS settings (
  key        TEXT PRIMARY KEY,
  value      TEXT NOT NULL,
  updated_at TEXT NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS synced_items (
  sync_key          TEXT PRIMARY KEY,
  item_key          TEXT,
  target            TEXT NOT NULL,
  provider_id       TEXT NOT NULL,
  media_type        TEXT NOT NULL CHECK (media_type IN ('movie','series','episode')),
  season            INTEGER,
  episode           INTEGER,
  push_kind         TEXT NOT NULL DEFAULT 'sync'
                    CHECK (push_kind IN ('sync','force_monotonic','mirror')),
  last_push_at      TEXT,
  src_watched       INTEGER,
  src_played_at     TEXT,
  src_position_ms   INTEGER,
  stremio_watched_bf TEXT,
  order_fp          TEXT,
  last_resolution   TEXT CHECK (last_resolution IN ('source','target','none','absent')),
  resolved_at       TEXT,
  retries           INTEGER NOT NULL DEFAULT 0,
  last_error        TEXT,
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_synced_target ON synced_items(target);

-- Plain index backing the per-item ledger lookups in libraryBaseQ. The
-- item_key column is the sync_key with its "{target}:" prefix stripped
-- (model.go SyncKey), populated by UpsertSynced and backfilled at startup
-- (OpenStore). An expression index on the substr() form is NOT used by the
-- planner inside correlated subqueries, so we materialize the key instead.
CREATE INDEX IF NOT EXISTS idx_synced_item_key ON synced_items(item_key);

CREATE TABLE IF NOT EXISTS library_items (
  item_key             TEXT PRIMARY KEY,
  provider_id          TEXT NOT NULL,
  media_type           TEXT NOT NULL CHECK (media_type IN ('movie','series','episode')),
  season               INTEGER,
  episode              INTEGER,
  title                TEXT NOT NULL,
  poster_url           TEXT,
  jellyfin_watched     INTEGER,
  jellyfin_position_ms INTEGER,
  jellyfin_played_at   TEXT,
  stremio_watched      INTEGER,
  stremio_position_ms  INTEGER,
  stremio_played_at    TEXT,
  trakt_watched        INTEGER,
  trakt_played_at      TEXT,
  updated_at           TEXT NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_library_type ON library_items(media_type);

-- Generic content cache. Each row is one independently-versioned piece of
-- content (e.g. static metadata vs. IMDb rating) with its own freshness/ TTL,
-- chosen centrally in cache.go via ttlFor(). Type names are "meta" and
-- "rating"; sync/presence state is never cached (it reads the live DB rows).
CREATE TABLE IF NOT EXISTS cache (
  kind       TEXT NOT NULL,
  cache_key  TEXT NOT NULL,
  payload    BLOB NOT NULL,
  fetched_at TEXT NOT NULL,
  PRIMARY KEY (kind, cache_key)
) STRICT;

-- Per-series baseline for forward-only per-episode Stremio watch dates
-- (stremio_episodes.go): the watched-set, series-level lastWatched, and last
-- video_id of the previous pull sweep, so newly-appeared watched bits and
-- replays of already-watched episodes can be stamped with the timestamp
-- Stremio reported, instead of giving every episode the one series-level date.
CREATE TABLE IF NOT EXISTS stremio_baseline (
  series_id  TEXT PRIMARY KEY,
  payload    TEXT NOT NULL,   -- JSON {mask:[episode video ids], ts:RFC3339|"", video_id:string}
  updated_at TEXT NOT NULL
) STRICT;

-- Jellyfin's last successful pull's item key → poster URL snapshot, persisted
-- so the render-time poster rebase stays armed across restarts instead of being
-- forgotten (and re-earned only after the first pull) on every process start.
CREATE TABLE IF NOT EXISTS jellyfin_posters (
  item_key   TEXT PRIMARY KEY,
  poster_url TEXT NOT NULL
) STRICT;
`

type Store struct {
	db *sql.DB

	// snapshot of the last successful Jellyfin pull's item key → poster URL
	// map, used to rebase stale Jellyfin-hosted posters at render time (an
	// item deleted from the Jellyfin library leaves its old id 404ing).
	// Clients are rebuilt per pull, so the snapshot lives here on the one
	// shared instance instead of on a short-lived Jellyfin client.
	postersMu sync.RWMutex
	jfPosters map[string]string
	jfPulled  bool
}

func OpenStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schemaDDL); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	// Legacy-cleanup transition (single release only): fold the retired
	// `metadata` table into the generic `cache` (treated as static meta), then
	// drop it. Fresh installs never create `metadata`, so the fold is guarded
	// by table existence; the trakt_zip.go OAuth keys were retired long ago.
	// Remove this block once no install carries the legacy `metadata` table.
	if tableExists(db, "metadata") {
		_, _ = db.Exec(`INSERT OR IGNORE INTO cache(kind, cache_key, payload, fetched_at)
			SELECT 'meta', meta_key, CAST(payload AS BLOB), fetched_at FROM metadata`)
		_, _ = db.Exec(`DROP TABLE IF EXISTS metadata`)
	}
	// Poster backfill: rows whose snapshot never received a poster — or had one
	// wiped by the pre-NULLIF upsert (Stremio/Trakt pulls with empty artwork) —
	// get the deterministic metahub URL, so the items view never renders a blank
	// poster cell. Idempotent and self-healing: the WHERE clause leaves any row
	// that already carries artwork alone, and a later Jellyfin pull overwrites.
	if _, err := db.Exec(`UPDATE library_items
		SET poster_url = 'https://images.metahub.space/poster/medium/' || provider_id || '/img'
		WHERE poster_url IS NULL OR poster_url = ''`); err != nil {
		db.Close()
		return nil, fmt.Errorf("backfill posters: %w", err)
	}
	// Jellyfin 12 rejects the legacy lowercase ?api_key= query param with
	// HTTP 401 (legacy auth disabled by default since 10.12). The client now
	// emits ?ApiKey=, so rewrite stored poster URLs eagerly — otherwise
	// cached rows and the persisted poster snapshot keep 401ing until the
	// next successful pull overwrites them. Idempotent.
	if _, err := db.Exec(`UPDATE library_items
		SET poster_url = REPLACE(poster_url, '?api_key=', '?ApiKey=')
		WHERE poster_url LIKE '%?api_key=%'`); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate jellyfin posters: %w", err)
	}
	if _, err := db.Exec(`UPDATE jellyfin_posters
		SET poster_url = REPLACE(poster_url, '?api_key=', '?ApiKey=')
		WHERE poster_url LIKE '%?api_key=%'`); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate jellyfin posters: %w", err)
	}
	st := &Store{db: db, jfPosters: map[string]string{}}
	n, err := st.loadJellyfinPosters()
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("load jellyfin posters: %w", err)
	}
	if n > 0 {
		st.jfPulled = true
	}
	return st, nil
}

func (s *Store) Close() error { return s.db.Close() }

// CloneForDryRun returns an isolated copy of the database for simulating a run
// without touching live state. The run may still write baselines, guards, and
// pulled library rows, but only inside the clone. The caller must call cleanup
// when done with the clone.
func (s *Store) CloneForDryRun() (*Store, func(), error) {
	dir, err := os.MkdirTemp("", "watch-sync-dry-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "dry.db")
	if _, err := s.db.Exec(`VACUUM INTO ?`, path); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("clone: %w", err)
	}
	clone, err := OpenStore(path)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return clone, func() {
		_ = clone.Close()
		cleanup()
	}, nil
}

// loadJellyfinPosters reads the persisted poster snapshot back at startup so
// the render-time rebase is armed from the first render. jfPulled is derived
// from row presence: an empty table still means "no successful pull on record".
func (s *Store) loadJellyfinPosters() (int, error) {
	rows, err := s.db.Query(`SELECT item_key, poster_url FROM jellyfin_posters`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return 0, err
		}
		s.jfPosters[k] = v
		n++
	}
	return n, rows.Err()
}

// SetJellyfinPosters stores the item key → poster URL snapshot of one Jellyfin
// pull, both in memory and in the jellyfin_posters table (so it survives
// restarts). Items deleted from the Jellyfin library drop out of the map, so
// their stored poster URLs can be rebased to fallback artwork at render time.
func (s *Store) SetJellyfinPosters(items []Item) {
	m := make(map[string]string, len(items))
	for _, it := range items {
		if it.PosterURL != "" {
			m[it.Key()] = it.PosterURL
		}
	}
	if err := s.replaceJellyfinPosters(m); err != nil {
		log.Printf("jellyfin posters persist: %v", err)
	}
	s.postersMu.Lock()
	s.jfPosters = m
	s.jfPulled = true
	s.postersMu.Unlock()
}

// replaceJellyfinPosters replaces the persisted snapshot in one transaction.
func (s *Store) replaceJellyfinPosters(m map[string]string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM jellyfin_posters`); err != nil {
		return err
	}
	st, err := tx.Prepare(`INSERT INTO jellyfin_posters(item_key, poster_url) VALUES(?,?)`)
	if err != nil {
		return err
	}
	defer st.Close()
	for k, v := range m {
		if _, err := st.Exec(k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// JellyfinPosters returns the last pull's poster snapshot and whether any pull
// has run yet. ok is false only before the first successful Jellyfin pull;
// missing keys in the returned map mean the item is no longer in the library.
func (s *Store) JellyfinPosters() (map[string]string, bool) {
	s.postersMu.RLock()
	defer s.postersMu.RUnlock()
	return s.jfPosters, s.jfPulled
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// ---- settings ----

func (s *Store) GetSetting(key string) (json.RawMessage, bool, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return json.RawMessage(v), true, nil
}

func (s *Store) SetSetting(key string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO settings(key,value,updated_at) VALUES(?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		key, string(b), now())
	return err
}

func (s *Store) AllSettings() (map[string]json.RawMessage, error) {
	rows, err := s.db.Query(`SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]json.RawMessage{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = json.RawMessage(v)
	}
	return out, rows.Err()
}

// ---- library_items ----

// UpsertLibrary merges items pulled from one source into the snapshot,
// touching only that source's columns so provenance is preserved (PRD §7,
// schema.md).
func (s *Store) UpsertLibrary(src string, items []Item) error {
	switch src {
	case "jellyfin", "stremio", "trakt":
	default:
		return fmt.Errorf("unknown source %q", src)
	}
	col := func(name string) string { return src + "_" + name }
	// Trakt tracks watch state only (no position), so its columns are
	// trakt_watched/trakt_played_at — no *_position_ms column exists.
	hasPosition := src != "trakt"
	insertCols, updateCols, placeholders := "", "", ""
	if hasPosition {
		insertCols = "item_key, provider_id, media_type, season, episode, title, poster_url, " +
			col("watched") + ", " + col("position_ms") + ", " + col("played_at") + ", updated_at"
		updateCols = "title=COALESCE(NULLIF(excluded.title, ''), title), " +
			"poster_url=COALESCE(NULLIF(excluded.poster_url, ''), poster_url), " +
			col("watched") + "=excluded." + col("watched") + ", " +
			col("position_ms") + "=excluded." + col("position_ms") + ", " +
			col("played_at") + "=excluded." + col("played_at") + ", updated_at=excluded.updated_at"
		placeholders = "?,?,?,?,?,?,?,?,?,?,?"
	} else {
		insertCols = "item_key, provider_id, media_type, season, episode, title, poster_url, " +
			col("watched") + ", " + col("played_at") + ", updated_at"
		updateCols = "title=COALESCE(NULLIF(excluded.title, ''), title), " +
			"poster_url=COALESCE(NULLIF(excluded.poster_url, ''), poster_url), " +
			col("watched") + "=excluded." + col("watched") + ", " +
			col("played_at") + "=excluded." + col("played_at") + ", updated_at=excluded.updated_at"
		placeholders = "?,?,?,?,?,?,?,?,?,?"
	}
	q := fmt.Sprintf(`INSERT INTO library_items(%s) VALUES(%s)
		ON CONFLICT(item_key) DO UPDATE SET %s`, insertCols, placeholders, updateCols)

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	st, err := tx.Prepare(q)
	if err != nil {
		return err
	}
	defer st.Close()
	ts := now()
	for _, it := range items {
		var watched any
		if it.Watched {
			watched = 1
		} else {
			watched = 0
		}
		args := []any{it.Key(), it.ProviderID, string(it.Type),
			nullInt(it.Season), nullInt(it.Episode), it.Title, strOrNull(it.PosterURL),
			watched, strOrNull(timeStr(it.LastPlayedAt)), ts}
		if hasPosition {
			args = []any{it.Key(), it.ProviderID, string(it.Type),
				nullInt(it.Season), nullInt(it.Episode), it.Title, strOrNull(it.PosterURL),
				watched, it.PositionMS, strOrNull(timeStr(it.LastPlayedAt)), ts}
		}
		if _, err := st.Exec(args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UnwatchKeys scans a freshly pulled batch against the source's own stored
// column before merging, and returns the item keys that flipped watched→
// unwatched (fresh data wins). Called before UpsertLibrary so the previous
// state is still visible. Items not yet in the library are not "flips". The
// stored watched set is loaded with one query per source and intersected in
// memory, instead of issuing a per-item SELECT.
func (s *Store) UnwatchKeys(src string, items []Item) (map[string]bool, error) {
	out := map[string]bool{}
	candidates := make([]string, 0, len(items))
	for _, it := range items {
		if it.Watched {
			continue
		}
		candidates = append(candidates, it.Key())
	}
	if len(candidates) == 0 {
		return out, nil
	}
	rows, err := s.db.Query(`SELECT item_key FROM library_items WHERE ` + src + `_watched = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	watched := map[string]bool{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		watched[k] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, k := range candidates {
		if watched[k] {
			out[k] = true
		}
	}
	return out, nil
}

// LibraryRow represents one merged row in the watch-history snapshot.
// library_items is an archive: rows are written by pulls and imports and are
// never pruned — once an item is seen it stays, so a show deleted from a
// source library keeps its history here. watch-sync reset is the only eraser.
type LibraryRow struct {
	Item
	InJellyfin bool
	InStremio  bool
	// Per-source watched flags, for the engine sync-guard: a sync push is a
	// no-op when the target already reports the state we would write.
	JellyfinWatched bool
	StremioWatched  bool
	OnTrakt         bool
	// Status derived from the per-target ledger.
	LastResolution string
	LastError      string
	// FallbackPoster is the client-side fallback tier for the row's poster,
	// set at render time when the primary URL is a dead-stick (deleted Jellyfin
	// item). Not persisted.
	FallbackPoster string
	// Cached Cinemeta enrichment (set by the items handler, not the scan).
	Year   string
	Rating string
	Genres string
}

const libraryBaseQ = `SELECT li.item_key, li.provider_id, li.media_type, li.season, li.episode,
  li.title, li.poster_url,
  li.jellyfin_watched, li.jellyfin_position_ms, li.jellyfin_played_at,
  li.stremio_watched, li.stremio_position_ms, li.stremio_played_at,
  li.trakt_watched, li.trakt_played_at,
  (SELECT last_resolution FROM synced_items s WHERE s.item_key = li.item_key ORDER BY s.updated_at DESC LIMIT 1) AS last_resolution,
  (SELECT last_error FROM synced_items s WHERE s.item_key = li.item_key AND s.last_error IS NOT NULL ORDER BY s.updated_at DESC LIMIT 1) AS last_error
FROM library_items li`

func (s *Store) ListLibrary(status, mtype, query string) ([]LibraryRow, error) {
	q := libraryBaseQ
	var args []any
	var conds []string
	if mtype != "" {
		conds = append(conds, `li.media_type = ?`)
		args = append(args, mtype)
	}
	if query != "" {
		conds = append(conds, `li.title LIKE '%'||?||'%'`)
		args = append(args, query)
	}
	if status != "" {
		// pending / synced / failed / skipped — derived from the per-target
		// ledger (sync_key = "{target}:"||item_key).
		match := `s.item_key = li.item_key`
		switch status {
		case "pending":
			conds = append(conds, `NOT EXISTS (SELECT 1 FROM synced_items s WHERE `+match+`)`)
		case "failed":
			conds = append(conds, `EXISTS (SELECT 1 FROM synced_items s WHERE `+match+` AND s.last_error IS NOT NULL)`)
		case "synced":
			conds = append(conds, `EXISTS (SELECT 1 FROM synced_items s WHERE `+match+` AND s.last_resolution = 'source')`)
		case "skipped":
			conds = append(conds, `EXISTS (SELECT 1 FROM synced_items s WHERE `+match+` AND s.last_resolution IN ('target','none','absent'))`)
		}
	}
	if len(conds) > 0 {
		q += ` WHERE ` + join(conds, " AND ")
	}
	q += ` ORDER BY li.title COLLATE NOCASE`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanLibraryRows(rows)
}

// GetLibrary returns one library row by item_key (for the detail view).
func (s *Store) GetLibrary(key string) (LibraryRow, bool, error) {
	rows, err := s.db.Query(libraryBaseQ+` WHERE li.item_key = ?`, key)
	if err != nil {
		return LibraryRow{}, false, err
	}
	defer rows.Close()
	list, err := scanLibraryRows(rows)
	if err != nil {
		return LibraryRow{}, false, err
	}
	if len(list) == 0 {
		return LibraryRow{}, false, nil
	}
	return list[0], true, nil
}

// LibraryRowsByProvider returns every library row sharing a provider id
// (the series' episodes, ordered season → episode) — the basis for the
// series-level detail modal of a collapsed group.
func (s *Store) LibraryRowsByProvider(provider string) ([]LibraryRow, error) {
	rows, err := s.db.Query(libraryBaseQ+` WHERE li.provider_id = ?
		ORDER BY li.season, li.episode`, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanLibraryRows(rows)
}

func scanLibraryRows(rows *sql.Rows) ([]LibraryRow, error) {
	var out []LibraryRow
	for rows.Next() {
		var r LibraryRow
		var jw, sw, tw sql.NullInt64
		var jpos, spos sql.NullInt64
		var jp, sp, tp sql.NullString
		var poster sql.NullString
		var res, lerr sql.NullString
		var itemKey string
		if err := rows.Scan(&itemKey, &r.ProviderID, &r.Type, nullScan(&r.Season), nullScan(&r.Episode),
			&r.Title, &poster, &jw, &jpos, &jp, &sw, &spos, &sp, &tw, &tp, &res, &lerr); err != nil {
			return nil, err
		}
		r.PosterURL = poster.String
		r.InJellyfin = jw.Valid
		r.InStremio = sw.Valid
		r.JellyfinWatched = jw.Valid && jw.Int64 == 1
		r.StremioWatched = sw.Valid && sw.Int64 == 1
		r.OnTrakt = tw.Valid
		r.LastResolution = res.String
		r.LastError = lerr.String

		// Reconcile a single item state for push (PRD §7, freshest-wins):
		// watched if any source reports watched; latest activity timestamp
		// and furthest progress win.
		w := (jw.Valid && jw.Int64 == 1) || (sw.Valid && sw.Int64 == 1) || (tw.Valid && tw.Int64 == 1)
		r.Watched = w
		r.WatchedAt = maxTime(jp.String, sp.String, tp.String)
		r.LastPlayedAt = r.WatchedAt
		r.PositionMS = maxPos(jpos.Int64, jpos.Valid, spos.Int64, spos.Valid)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- generic content cache ----

// GetCache returns the raw payload + when it was stored for (kind, key).
func (s *Store) GetCache(kind, key string) ([]byte, time.Time, bool, error) {
	var payload, fetched []byte
	err := s.db.QueryRow(`SELECT payload, fetched_at FROM cache WHERE kind = ? AND cache_key = ?`, kind, key).Scan(&payload, &fetched)
	if err == sql.ErrNoRows {
		return nil, time.Time{}, false, nil
	}
	if err != nil {
		return nil, time.Time{}, false, err
	}
	t, _ := time.Parse(time.RFC3339, string(fetched))
	return payload, t, true, nil
}

func (s *Store) SetCache(kind, key string, payload []byte) error {
	_, err := s.db.Exec(`INSERT INTO cache(kind, cache_key, payload, fetched_at) VALUES(?,?,?,?)
		ON CONFLICT(kind, cache_key) DO UPDATE SET
			payload = excluded.payload, fetched_at = excluded.fetched_at`,
		kind, key, payload, now())
	return err
}

// GetMeta/SetMeta are thin static-meta wrappers so existing callers (and the
// demo priming) keep working against the generic cache.
func (s *Store) GetMeta(key string) (CinMeta, time.Time, bool, error) {
	b, t, ok, err := s.GetCache(string(KindStaticMeta), key)
	if err != nil || !ok {
		return CinMeta{}, t, ok, err
	}
	var m CinMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return CinMeta{}, t, false, err
	}
	return m, t, true, nil
}

// BatchMeta is the batched form of GetMeta + GetCache(KindRating): it loads the
// static-meta and rating cache payloads for a set of item keys with two bulk
// IN queries instead of two round-trips per key. Entries missing from the cache
// are simply absent from the returned maps (same semantics as per-key reads).
// Used by the Items render so a full-library refresh is a handful of queries
// rather than thousands.
func (s *Store) BatchMeta(keys []string) (map[string]CinMeta, map[string]string, error) {
	meta := map[string]CinMeta{}
	ratings := map[string]string{}
	if len(keys) == 0 {
		return meta, ratings, nil
	}
	var err error
	for _, chunk := range chunkStrs(keys, 500) {
		if err = s.scanCacheChunk(string(KindStaticMeta), chunk, func(k string, b []byte) {
			var m CinMeta
			if json.Unmarshal(b, &m) == nil {
				meta[k] = m
			}
		}); err != nil {
			return nil, nil, err
		}
	}
	for _, chunk := range chunkStrs(keys, 500) {
		if err = s.scanCacheChunk(string(KindRating), chunk, func(k string, b []byte) {
			ratings[k] = string(b)
		}); err != nil {
			return nil, nil, err
		}
	}
	return meta, ratings, nil
}

// scanCacheChunk runs one SELECT over a cache kind restricted to the chunk's
// keys and calls fn for every row.
func (s *Store) scanCacheChunk(kind string, keys []string, fn func(key string, payload []byte)) error {
	ph := make([]string, len(keys))
	args := make([]any, 0, len(keys)+1)
	args = append(args, kind)
	for i, k := range keys {
		ph[i] = "?"
		args = append(args, k)
	}
	rows, err := s.db.Query(`SELECT cache_key, payload FROM cache WHERE kind = ? AND cache_key IN (`+join(ph, ",")+`)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var b []byte
		if err := rows.Scan(&k, &b); err != nil {
			return err
		}
		fn(k, b)
	}
	return rows.Err()
}

func (s *Store) SetMeta(key string, m CinMeta) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return s.SetCache(string(KindStaticMeta), key, b)
}

// ClearMetaCache drops every static-meta cache row. -dev runs call it at
// startup so metadata always refetches from live sources instead of serving
// entries up to 15 days old (e.g. after a metadata shape or source change).
func (s *Store) ClearMetaCache() error {
	_, err := s.db.Exec(`DELETE FROM cache WHERE kind = ?`, string(KindStaticMeta))
	return err
}

// ---- stremio pull baseline ----

// stremioBaselineState is what a watched series' pull sweep remembers: the set
// of watched episode ids as-of that sweep, the series-level lastWatched value
// Stremio reported then, and the series' last-watched video id (identifies
// which already-watched episode was replayed). ts is RFC3339 or "" when
// Stremio reported no timestamp that sweep; video_id is optional (legacy
// payloads omit it).
type stremioBaselineState struct {
	Mask    []string `json:"mask"`
	TS      string   `json:"ts"`
	VideoID string   `json:"video_id,omitempty"`
}

// GetStremioBaselineState returns the full last-sweep baseline for a series.
// ok=false when no baseline exists yet (the sweep that first sees the show
// hands off today's shared-date behavior).
func (s *Store) GetStremioBaselineState(pid string) (stremioBaselineState, bool, error) {
	var b stremioBaselineState
	var payload string
	err := s.db.QueryRow(`SELECT payload FROM stremio_baseline WHERE series_id = ?`, pid).Scan(&payload)
	if err == sql.ErrNoRows {
		return b, false, nil
	}
	if err != nil {
		return b, false, err
	}
	if err := json.Unmarshal([]byte(payload), &b); err != nil {
		return b, false, err
	}
	return b, true, nil
}

// GetStremioBaseline returns the last sweep's watched-set and series
// lastWatched for a series. ok=false when no baseline exists yet (the sweep
// that first sees the show hands off today's shared-date behavior).
func (s *Store) GetStremioBaseline(pid string) (mask []string, ts string, ok bool, err error) {
	b, ok, err := s.GetStremioBaselineState(pid)
	if err != nil || !ok {
		return nil, "", ok, err
	}
	return b.Mask, b.TS, true, nil
}

// SetStremioBaselineState records the current sweep's watched state for a
// series. Persisted on every sweep even when nothing changed — Stremio bumps
// lastWatched on plain replays without adding watched bits, so ts/video_id
// must track the latest activity or the next new/replayed episode would be
// stamped with stale state.
func (s *Store) SetStremioBaselineState(pid string, b stremioBaselineState) error {
	payload, err := json.Marshal(b)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO stremio_baseline(series_id, payload, updated_at) VALUES(?,?,?)
		ON CONFLICT(series_id) DO UPDATE SET payload=excluded.payload, updated_at=excluded.updated_at`,
		pid, string(payload), now())
	return err
}

// SetStremioBaseline records the current sweep's watched state for a series
// without a video id (legacy convenience wrapper).
func (s *Store) SetStremioBaseline(pid string, mask []string, ts string) error {
	return s.SetStremioBaselineState(pid, stremioBaselineState{Mask: mask, TS: ts})
}

// StremioEpisodeDates returns, keyed by Stremio video id "{pid}:{season}:{ep}",
// the stremio_played_at currently stored for each watched episode of the
// series. seriesEpisodes re-emits these when an episode was already known to
// the baseline, so the snapshot upsert preserves a previously diffed date
// instead of overwriting it with the shared series-level timestamp.
func (s *Store) StremioEpisodeDates(provider string) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT season, episode, stremio_played_at FROM library_items
		WHERE provider_id = ? AND media_type = 'episode' AND stremio_watched = 1`, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	var season, episode sql.NullInt64
	var played sql.NullString
	for rows.Next() {
		if err := rows.Scan(&season, &episode, &played); err != nil {
			return nil, err
		}
		if !season.Valid || !episode.Valid {
			continue
		}
		out[provider+":"+strconv.Itoa(int(season.Int64))+":"+strconv.Itoa(int(episode.Int64))] = played.String
	}
	return out, rows.Err()
}

// ---- synced_items ledger ----

type SyncedRow struct {
	SyncKey         string
	Target          string
	ProviderID      string
	MediaType       string
	Season, Episode *int
	PushKind        string
	LastPushAt      string
	SrcWatched      *int
	SrcPlayedAt     string
	SrcPositionMs   *int64
	LastResolution  string
	ResolvedAt      string
	Retries         int
	LastError       string
	UpdatedAt       string
}

func (s *Store) UpsertSynced(r SyncedRow) error {
	_, err := s.db.Exec(`INSERT INTO synced_items(
		sync_key, item_key, target, provider_id, media_type, season, episode, push_kind,
		last_push_at, src_watched, src_played_at, src_position_ms,
		last_resolution, resolved_at, retries, last_error, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(sync_key) DO UPDATE SET
		push_kind=excluded.push_kind, last_push_at=excluded.last_push_at,
		src_watched=excluded.src_watched, src_played_at=excluded.src_played_at,
		src_position_ms=excluded.src_position_ms,
		last_resolution=excluded.last_resolution, resolved_at=excluded.resolved_at,
		retries=excluded.retries, last_error=excluded.last_error, updated_at=excluded.updated_at`,
		r.SyncKey, itemKeyOf(r.SyncKey), r.Target, r.ProviderID, r.MediaType,
		nullInt(r.Season), nullInt(r.Episode), r.PushKind,
		strOrNull(r.LastPushAt), r.SrcWatched, strOrNull(r.SrcPlayedAt), r.SrcPositionMs,
		strOrNull(r.LastResolution), strOrNull(r.ResolvedAt), r.Retries, strOrNull(r.LastError),
		now(), now())
	return err
}

func (s *Store) SyncedKeys(target string) (map[string]SyncedRow, error) {
	rows, err := s.db.Query(`SELECT sync_key, push_kind, last_push_at, src_watched,
		src_played_at, src_position_ms, last_resolution, retries, last_error, updated_at
		FROM synced_items WHERE target = ?`, target)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]SyncedRow{}
	for rows.Next() {
		var r SyncedRow
		var played, res, lerr, pushed, updated sql.NullString
		if err := rows.Scan(&r.SyncKey, &r.PushKind, &pushed, &r.SrcWatched,
			&played, &r.SrcPositionMs, &res, &r.Retries, &lerr, &updated); err != nil {
			return nil, err
		}
		r.LastPushAt, r.SrcPlayedAt, r.LastResolution, r.LastError = pushed.String, played.String, res.String, lerr.String
		r.UpdatedAt = updated.String
		out[r.SyncKey] = r
	}
	return out, rows.Err()
}

func (s *Store) Reset() error {
	_, err := s.db.Exec(`DELETE FROM synced_items; DELETE FROM library_items; DELETE FROM stremio_baseline;`)
	return err
}

// helpers

// itemKeyOf strips the "{target}:" prefix from a ledger sync_key
// (model.go SyncKey), yielding the library item_key it belongs to.
func itemKeyOf(syncKey string) string {
	if i := strings.Index(syncKey, ":"); i >= 0 {
		return syncKey[i+1:]
	}
	return syncKey
}

// tableExists reports whether a table is present (for the legacy `metadata`
// fold-and-drop transition in OpenStore).
func tableExists(db *sql.DB, table string) bool {
	rows, err := db.Query(`SELECT 1 FROM sqlite_master WHERE type='table' AND name=?`, table)
	if err != nil {
		return false
	}
	defer rows.Close()
	return rows.Next()
}

func nullInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullScan(p **int) any {
	return &sqlScanner{ptr: p}
}

type sqlScanner struct{ ptr **int }

func (s *sqlScanner) Scan(v any) error {
	switch t := v.(type) {
	case int64:
		n := int(t)
		*s.ptr = &n
	case nil:
		*s.ptr = nil
	}
	return nil
}

func strOrNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func timeStr(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func maxTime(ss ...string) time.Time {
	var best time.Time
	for _, s := range ss {
		if s == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil && t.After(best) {
			best = t
		}
	}
	return best
}

func maxPos(av int64, avOK bool, bv int64, bvOK bool) *int64 {
	var best *int64
	for _, c := range []struct {
		v  int64
		ok bool
	}{{av, avOK}, {bv, bvOK}} {
		if !c.ok {
			continue
		}
		if best == nil || c.v > *best {
			v := c.v
			best = &v
		}
	}
	return best
}

// chunkStrs splits ss into runs of at most n elements (SQLite's per-statement
// variable cap, kept comfortably under SQLITE_MAX_VARIABLE_NUMBER).
func chunkStrs(ss []string, n int) [][]string {
	var out [][]string
	for i := 0; i < len(ss); i += n {
		end := i + n
		if end > len(ss) {
			end = len(ss)
		}
		out = append(out, ss[i:end])
	}
	return out
}

func join(ss []string, sep string) string {
	out := ""
	for i, s := range ss {
		if i > 0 {
			out += sep
		}
		out += s
	}
	return out
}
