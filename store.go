package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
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

CREATE TABLE IF NOT EXISTS metadata (
  meta_key   TEXT PRIMARY KEY,
  payload    TEXT NOT NULL,
  fetched_at TEXT NOT NULL
) STRICT;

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
`

type Store struct {
	db *sql.DB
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
	// One-time, forwards-compatible migration: seed the generic cache with
	// whatever the old 24h metadata table held (treated as static meta).
	_, _ = db.Exec(`INSERT OR IGNORE INTO cache(kind, cache_key, payload, fetched_at)
		SELECT 'meta', meta_key, payload, fetched_at FROM metadata`)
	st := &Store{db: db}
	if err := st.migrateAbsentResolution(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate absent resolution: %w", err)
	}
	return st, nil
}

const syncedItemsNewDDL = `CREATE TABLE synced_items_new (
	  sync_key          TEXT PRIMARY KEY,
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
	) STRICT;`

// migrateAbsentResolution widens the last_resolution CHECK on an existing DB
// (created before 'absent' existed) by rebuilding synced_items. Fresh DBs get
// the new constraint directly from schemaDDL and this is a no-op.
func (s *Store) migrateAbsentResolution() error {
	var def string
	if err := s.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='synced_items'`).Scan(&def); err != nil {
		return nil // no table yet — schemaDDL creates it with the new CHECK
	}
	if strings.Contains(def, "'absent'") {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	steps := []string{
		syncedItemsNewDDL,
		`INSERT INTO synced_items_new(sync_key, target, provider_id, media_type, season, episode,
		    push_kind, last_push_at, src_watched, src_played_at, src_position_ms,
		    stremio_watched_bf, order_fp, last_resolution, resolved_at, retries,
		    last_error, created_at, updated_at)
		  SELECT sync_key, target, provider_id, media_type, season, episode,
		    push_kind, last_push_at, src_watched, src_played_at, src_position_ms,
		    stremio_watched_bf, order_fp, last_resolution, resolved_at, retries,
		    last_error, created_at, updated_at FROM synced_items`,
		`DROP TABLE synced_items`,
		`ALTER TABLE synced_items_new RENAME TO synced_items`,
		`CREATE INDEX IF NOT EXISTS idx_synced_target ON synced_items(target)`,
	}
	for _, q := range steps {
		if _, err := tx.Exec(q); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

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
		updateCols = "title=excluded.title, poster_url=COALESCE(excluded.poster_url, poster_url), " +
			col("watched") + "=excluded." + col("watched") + ", " +
			col("position_ms") + "=excluded." + col("position_ms") + ", " +
			col("played_at") + "=excluded." + col("played_at") + ", updated_at=excluded.updated_at"
		placeholders = "?,?,?,?,?,?,?,?,?,?,?"
	} else {
		insertCols = "item_key, provider_id, media_type, season, episode, title, poster_url, " +
			col("watched") + ", " + col("played_at") + ", updated_at"
		updateCols = "title=excluded.title, poster_url=COALESCE(excluded.poster_url, poster_url), " +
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

// PruneLibrary deletes snapshot rows that left the live libraries
// (Jellyfin/Stremio). Trakt-only rows survive: they are refreshed only by
// re-import (schema.md).
func (s *Store) PruneLibrary(runStart time.Time) error {
	_, err := s.db.Exec(`DELETE FROM library_items
		WHERE updated_at < ? AND trakt_watched IS NULL`,
		runStart.UTC().Format(time.RFC3339))
	return err
}

type LibraryRow struct {
	Item
	InJellyfin bool
	InStremio  bool
	OnTrakt    bool
	// Status derived from the per-target ledger.
	LastResolution string
	LastError      string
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
  (SELECT last_resolution FROM synced_items s WHERE s.sync_key LIKE '%:'||li.item_key ORDER BY s.updated_at DESC LIMIT 1) AS last_resolution,
  (SELECT last_error FROM synced_items s WHERE s.sync_key LIKE '%:'||li.item_key AND s.last_error IS NOT NULL ORDER BY s.updated_at DESC LIMIT 1) AS last_error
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
		match := `s.sync_key LIKE '%:'||li.item_key`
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
}

func (s *Store) UpsertSynced(r SyncedRow) error {
	_, err := s.db.Exec(`INSERT INTO synced_items(
		sync_key, target, provider_id, media_type, season, episode, push_kind,
		last_push_at, src_watched, src_played_at, src_position_ms,
		last_resolution, resolved_at, retries, last_error, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(sync_key) DO UPDATE SET
		push_kind=excluded.push_kind, last_push_at=excluded.last_push_at,
		src_watched=excluded.src_watched, src_played_at=excluded.src_played_at,
		src_position_ms=excluded.src_position_ms,
		last_resolution=excluded.last_resolution, resolved_at=excluded.resolved_at,
		retries=excluded.retries, last_error=excluded.last_error, updated_at=excluded.updated_at`,
		r.SyncKey, r.Target, r.ProviderID, r.MediaType,
		nullInt(r.Season), nullInt(r.Episode), r.PushKind,
		strOrNull(r.LastPushAt), r.SrcWatched, strOrNull(r.SrcPlayedAt), r.SrcPositionMs,
		strOrNull(r.LastResolution), strOrNull(r.ResolvedAt), r.Retries, strOrNull(r.LastError),
		now(), now())
	return err
}

func (s *Store) SyncedKeys(target string) (map[string]SyncedRow, error) {
	rows, err := s.db.Query(`SELECT sync_key, push_kind, last_push_at, src_watched,
		src_played_at, src_position_ms, last_resolution, retries, last_error
		FROM synced_items WHERE target = ?`, target)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]SyncedRow{}
	for rows.Next() {
		var r SyncedRow
		var played, res, lerr, pushed sql.NullString
		if err := rows.Scan(&r.SyncKey, &r.PushKind, &pushed, &r.SrcWatched,
			&played, &r.SrcPositionMs, &res, &r.Retries, &lerr); err != nil {
			return nil, err
		}
		r.LastPushAt, r.SrcPlayedAt, r.LastResolution, r.LastError = pushed.String, played.String, res.String, lerr.String
		out[r.SyncKey] = r
	}
	return out, rows.Err()
}

func (s *Store) Reset() error {
	_, err := s.db.Exec(`DELETE FROM synced_items; DELETE FROM library_items;`)
	return err
}

// helpers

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
