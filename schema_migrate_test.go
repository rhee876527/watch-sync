package main

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// countRows counts rows in a table via one connection (QueryRow, so the
// single MaxOpenConns(1) handle is never left held open by an unclosed Rows).
func countRows(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func tableNames(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func hasTable(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	for _, n := range tableNames(t, db) {
		if n == name {
			return true
		}
	}
	return false
}

// legacySchemaDDL is the pre-crystallization DDL, still carrying the retired
// `metadata` table, used to fabricate a legacy install for the fold test.
const legacySchemaDDL = `
PRAGMA journal_mode = WAL;
CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL) STRICT;
CREATE TABLE synced_items (
  sync_key TEXT PRIMARY KEY, item_key TEXT, target TEXT NOT NULL, provider_id TEXT NOT NULL,
  media_type TEXT NOT NULL CHECK (media_type IN ('movie','series','episode')),
  season INTEGER, episode INTEGER, push_kind TEXT NOT NULL DEFAULT 'sync',
  last_push_at TEXT, src_watched INTEGER, src_played_at TEXT, src_position_ms INTEGER,
  stremio_watched_bf TEXT, order_fp TEXT, last_resolution TEXT, resolved_at TEXT,
  retries INTEGER NOT NULL DEFAULT 0, last_error TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL) STRICT;
CREATE INDEX idx_synced_target ON synced_items(target);
CREATE INDEX idx_synced_item_key ON synced_items(item_key);
CREATE TABLE library_items (
  item_key TEXT PRIMARY KEY, provider_id TEXT NOT NULL,
  media_type TEXT NOT NULL CHECK (media_type IN ('movie','series','episode')),
  season INTEGER, episode INTEGER, title TEXT NOT NULL, poster_url TEXT,
  jellyfin_watched INTEGER, jellyfin_position_ms INTEGER, jellyfin_played_at TEXT,
  stremio_watched INTEGER, stremio_position_ms INTEGER, stremio_played_at TEXT,
  trakt_watched INTEGER, trakt_played_at TEXT, updated_at TEXT NOT NULL) STRICT;
CREATE INDEX idx_library_type ON library_items(media_type);
CREATE TABLE metadata (meta_key TEXT PRIMARY KEY, payload TEXT NOT NULL, fetched_at TEXT NOT NULL) STRICT;
CREATE TABLE cache (kind TEXT NOT NULL, cache_key TEXT NOT NULL, payload BLOB NOT NULL,
  fetched_at TEXT NOT NULL, PRIMARY KEY (kind, cache_key)) STRICT;
CREATE TABLE stremio_baseline (series_id TEXT PRIMARY KEY, payload TEXT NOT NULL, updated_at TEXT NOT NULL) STRICT;
CREATE TABLE jellyfin_posters (item_key TEXT PRIMARY KEY, poster_url TEXT NOT NULL) STRICT;
`

// TestCrystallizedSchemaOpensLegacyDB proves the crystallized OpenStore can open
// a DB that still carries the legacy `metadata` table: rows are folded into the
// generic cache (as blobs, matching the STRICT BLOB column), the legacy table is
// dropped, and every other table keeps its rows with no data loss.
func TestCrystallizedSchemaOpensLegacyDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(legacySchemaDDL); err != nil {
		t.Fatal(err)
	}
	// Seed one legacy metadata row whose payload must survive as a cache blob,
	// plus one row in each unaffected table that must be preserved untouched.
	seed := []string{
		`INSERT INTO settings(key,value,updated_at) VALUES('theme','"dark"','2026-01-01T00:00:00Z')`,
		`INSERT INTO synced_items(sync_key,item_key,target,provider_id,media_type,retries,created_at,updated_at)
			VALUES('jellyfin:movie:tt0068646','movie:tt0068646','jellyfin','tt0068646','movie',0,'t','t')`,
		`INSERT INTO library_items(item_key,provider_id,media_type,title,updated_at)
			VALUES('movie:tt0068646','tt0068646','movie','The Godfather','t')`,
		`INSERT INTO metadata(meta_key,payload,fetched_at)
			VALUES('movie:tt0068646','{"id":"tt0068646","name":"The Godfather"}','2026-01-01T00:00:00Z')`,
		`INSERT INTO jellyfin_posters(item_key,poster_url) VALUES('movie:tt0068646','http://img/1.jpg')`,
	}
	for _, q := range seed {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	metaBefore := countRows(t, db, "metadata")
	if metaBefore != 1 {
		t.Fatalf("precondition: legacy DB must carry metadata rows")
	}
	_ = db.Close()

	st, err := OpenStore(path)
	if err != nil {
		t.Fatalf("OpenStore on legacy DB: %v", err)
	}

	// 1. legacy table gone; exactly six canonical tables remain.
	tables := tableNames(t, st.db)
	if hasTable(t, st.db, "metadata") {
		t.Errorf("legacy metadata table survived the open")
	}
	if len(tables) != 6 {
		t.Errorf("expected exactly 6 tables, got %v", tables)
	}
	for _, want := range []string{"settings", "synced_items", "library_items", "cache", "stremio_baseline", "jellyfin_posters"} {
		if !hasTable(t, st.db, want) {
			t.Errorf("canonical table %q missing after open", want)
		}
	}

	// 2. the legacy row was folded into the cache as a blob under kind='meta'.
	var cached int
	var typ string
	if err := st.db.QueryRow(`SELECT COUNT(*), typeof(payload) FROM cache
		WHERE kind='meta' AND cache_key='movie:tt0068646'`).Scan(&cached, &typ); err != nil {
		t.Fatal(err)
	}
	if cached != 1 {
		t.Errorf("folded legacy row not found in cache (count=%d)", cached)
	}
	if typ != "blob" {
		t.Errorf("folded payload type = %q, want blob (STRICT cache.payload)", typ)
	}

	// 3. unaffected tables kept every row, nothing lost.
	for _, table := range []string{"settings", "synced_items", "library_items", "jellyfin_posters"} {
		if got := countRows(t, st.db, table); got != 1 {
			t.Errorf("table %s: expected 1 row after open, got %d", table, got)
		}
	}

	// 4. active read paths still work against the migrated DB.
	if _, _, _, err := st.GetCache("meta", "movie:tt0068646"); err != nil {
		t.Errorf("GetCache failed: %v", err)
	}
	if rows, err := st.ListLibrary("", "", ""); err != nil || len(rows) != 1 {
		t.Errorf("ListLibrary = %d rows, err %v", len(rows), err)
	}
	cacheAfterFirst := countRows(t, st.db, "cache")
	_ = st.Close()

	// 5. reopening is a no-op (idempotent, cache unchanged).
	st2, err := OpenStore(path)
	if err != nil {
		t.Fatalf("re-open after migrate: %v", err)
	}
	if hasTable(t, st2.db, "metadata") {
		t.Errorf("metadata re-appeared on second open")
	}
	if got := countRows(t, st2.db, "cache"); got != cacheAfterFirst {
		t.Errorf("cache changed across reopen: after-migrate=%d reopen=%d", cacheAfterFirst, got)
	}
	_ = st2.Close()
}

// TestCrystallizedSchemaFreshDB proves a brand-new install never creates the
// legacy `metadata` table and ends with exactly the six canonical tables.
func TestCrystallizedSchemaFreshDB(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if hasTable(t, st.db, "metadata") {
		t.Errorf("fresh DB must not have a metadata table")
	}
	if got := len(tableNames(t, st.db)); got != 6 {
		t.Errorf("fresh DB expected 6 tables, got %v", tableNames(t, st.db))
	}

	// UpsertSynced must derive item_key from sync_key on a fresh DB too.
	s, e := 1, 1
	if err := st.UpsertSynced(SyncedRow{
		SyncKey: "jellyfin:episode:tt0903747:1:1", Target: "jellyfin",
		ProviderID: "tt0903747", MediaType: "episode", Season: &s, Episode: &e,
		PushKind: "sync", Retries: 0,
	}); err != nil {
		t.Fatalf("upsert on fresh DB failed: %v", err)
	}
	var ik string
	if err := st.db.QueryRow(`SELECT item_key FROM synced_items`).Scan(&ik); err != nil {
		t.Fatalf("item_key read on fresh DB: %v", err)
	}
	if ik != "episode:tt0903747:1:1" {
		t.Errorf("item_key derivation wrong on fresh DB: %q", ik)
	}
}