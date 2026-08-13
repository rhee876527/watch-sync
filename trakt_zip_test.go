package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

// writeTraktZip builds an in-memory export ZIP on disk from a name→content
// map and returns its path (cleaned up with the test tempdir).
func writeTraktZip(t *testing.T, files map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "trakt-export.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return p
}

// TestImportTraktZipHistory parses the /sync/history event shape: a flat
// history-*.json combining movies and per-episode shows.
func TestImportTraktZipHistory(t *testing.T) {
	history := `[
		{"id":1,"watched_at":"2024-03-02T20:00:00.000Z","action":"scrobble","type":"movie",
		 "movie":{"title":"Fight Club","ids":{"imdb":"tt0137523"}}},
		{"id":2,"watched_at":"2022-08-17T21:30:00.000Z","action":"watch","type":"episode",
		 "show":{"title":"Breaking Bad","ids":{"imdb":"tt0903747"}},
		 "episode":{"season":1,"number":1,"title":"Pilot","ids":{"imdb":"tt0959621"}}},
		{"id":3,"watched_at":"2022-08-18T21:30:00.000Z","action":"watch","type":"episode",
		 "show":{"title":"Breaking Bad","ids":{"imdb":"tt0903747"}},
		 "episode":{"season":1,"number":2,"title":"Cat's in the Bag...","ids":{"imdb":"tt0959625"}}}
	]`
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	z := writeTraktZip(t, map[string]string{
		"history-1.json": history,
		"ratings.json":   `[{"rating":9}]`,
	})
	n, err := importTraktZip(z, st)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if n != 3 {
		t.Fatalf("want 3 items, got %d", n)
	}

	movie, ok, err := st.GetLibrary("movie:tt0137523")
	if err != nil || !ok {
		t.Fatalf("movie row: ok=%v err=%v", ok, err)
	}
	if movie.Title != "Fight Club" || !movie.Watched || !movie.OnTrakt {
		t.Fatalf("movie row wrong: %+v", movie)
	}

	ep, ok, err := st.GetLibrary("episode:tt0903747:1:1")
	if err != nil || !ok {
		t.Fatalf("episode row: ok=%v err=%v", ok, err)
	}
	if ep.Title != "Breaking Bad" || ep.Season == nil || ep.Episode == nil ||
		*ep.Season != 1 || *ep.Episode != 1 || !ep.Watched {
		t.Fatalf("episode row wrong: %+v", ep)
	}
	if got := ep.WatchedAt.Format("2006-01-02"); got != "2022-08-17" {
		t.Fatalf("episode watched_at wrong: %s", got)
	}
}

// TestImportTraktZipWatchedShows parses the /sync/watched/shows shape: an
// aggregated entry whose episodes live under seasons[].episodes[].
func TestImportTraktZipWatchedShows(t *testing.T) {
	shows := `[
		{"plays":3,"last_watched_at":"2026-07-02T19:11:00.000Z","last_updated_at":"2026-07-02T19:11:20.000Z",
		 "show":{"title":"Alien: Earth","ids":{"imdb":"tt13623632"}},
		 "seasons":[
		   {"number":1,"episodes":[
		     {"number":1,"plays":1,"last_watched_at":"2026-07-02T19:11:00.000Z"},
		     {"number":2,"plays":1,"last_watched_at":"2026-07-03T20:00:00.000Z"}
		   ]}
		 ]}
	]`
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	z := writeTraktZip(t, map[string]string{"watched-shows.json": shows})
	n, err := importTraktZip(z, st)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if n != 2 {
		t.Fatalf("want 2 episodes, got %d", n)
	}

	ep, ok, err := st.GetLibrary("episode:tt13623632:1:2")
	if err != nil || !ok {
		t.Fatalf("episode row: ok=%v err=%v", ok, err)
	}
	if ep.Season == nil || ep.Episode == nil || *ep.Season != 1 || *ep.Episode != 2 {
		t.Fatalf("episode row wrong: %+v", ep)
	}
	if got := ep.WatchedAt.Format("2006-01-02 15:04"); got != "2026-07-03 20:00" {
		t.Fatalf("episode watched_at wrong: %s", got)
	}
}

// TestImportTraktZipIdempotent imports the same ZIP twice; UpsertLibrary keeps
// the row count flat, and the most recent rewatch date wins.
func TestImportTraktZipIdempotent(t *testing.T) {
	history := `[
		{"id":1,"watched_at":"2024-03-02T20:00:00.000Z","type":"movie",
		 "movie":{"title":"Fight Club","ids":{"imdb":"tt0137523"}}}
	]`
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	z := writeTraktZip(t, map[string]string{"watched_history/movies.json": history})
	if _, err := importTraktZip(z, st); err != nil {
		t.Fatalf("import: %v", err)
	}
	if _, err := importTraktZip(z, st); err != nil {
		t.Fatalf("reimport: %v", err)
	}
	rows, err := st.ListLibrary("", "", "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("want 1 row after double import, got %d", len(rows))
	}
}

// TestImportTraktZipRewatchCollapses two plays of one movie (folder-shaped
// export) into a single row stamped with the later date.
func TestImportTraktZipRewatchCollapses(t *testing.T) {
	history := `[
		{"id":1,"watched_at":"2018-03-01T12:00:00.000Z","type":"movie",
		 "movie":{"title":"Pulp Fiction","ids":{"imdb":"tt0110912"}}},
		{"id":2,"watched_at":"2025-12-25T22:00:00.000Z","type":"movie",
		 "movie":{"title":"Pulp Fiction","ids":{"imdb":"tt0110912"}}}
	]`
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	z := writeTraktZip(t, map[string]string{"history/movies.json": history})
	n, err := importTraktZip(z, st)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if n != 1 {
		t.Fatalf("want 1 row after rewatch, got %d", n)
	}
	m, ok, err := st.GetLibrary("movie:tt0110912")
	if err != nil || !ok {
		t.Fatalf("row: ok=%v err=%v", ok, err)
	}
	if got := m.WatchedAt.Format("2006-01-02"); got != "2025-12-25" {
		t.Fatalf("want latest play date, got %s", got)
	}
}

// TestImportTraktZipSkipsUnmatachable entries without an IMDb id are dropped
// and non-history files (ratings, watchlist) are ignored entirely.
func TestImportTraktZipSkipsUnmatchable(t *testing.T) {
	history := `[
		{"id":1,"watched_at":"2024-03-02T20:00:00.000Z","type":"movie",
		 "movie":{"title":"No Imdb Movie","ids":{"trakt":1}}},
		{"id":2,"watched_at":"2024-03-03T20:00:00.000Z","type":"episode",
		 "show":{"title":"Unknown","ids":{}},
		 "episode":{"season":1,"number":3}}
	]`
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	z := writeTraktZip(t, map[string]string{
		"history-1.json":  history,
		"ratings.json":    `[{"rating":10}]`,
		"watchlist.json":  `[{"type":"movie"}]`,
		"lists/list1.json": `[{"name":"x"}]`,
	})
	n, err := importTraktZip(z, st)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if n != 0 {
		t.Fatalf("want 0 imported items, got %d", n)
	}
	rows, err := st.ListLibrary("", "", "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("want empty library, got %d rows", len(rows))
	}
}

// TestImportTraktZipNotAZip rejects a non-zip file.
func TestImportTraktZipNotAZip(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	p := filepath.Join(t.TempDir(), "not-a-zip.zip")
	if err := os.WriteFile(p, []byte("definitely not a zip"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := importTraktZip(p, st); err == nil {
		t.Fatal("want error for non-zip file, got nil")
	}
}

// TestImportTraktZipShowWithoutEpisodes: a watched-shows entry with plays>0
// but no seasons[] breakdown must not mark the show watched — there is no
// per-episode metadata to import, so nothing is added to the library.
func TestImportTraktZipShowWithoutEpisodes(t *testing.T) {
	shows := `[
		{"plays":37,"last_watched_at":"2026-07-24T19:10:00.000Z","last_updated_at":"2026-07-24T19:10:00.000Z",
		 "reset_at":null,
		 "show":{"title":"Power Book III: Raising Kanan","ids":{"imdb":"tt11761176"}}}
	]`
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	z := writeTraktZip(t, map[string]string{"watched-shows.json": shows})
	n, err := importTraktZip(z, st)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if n != 0 {
		t.Fatalf("want 0 imported items, got %d", n)
	}
	rows, err := st.ListLibrary("", "", "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("want empty library, got %d rows", len(rows))
	}
	if _, ok, err := st.GetLibrary("episode:tt11761176:1:1"); err != nil || ok {
		t.Fatalf("show must not appear: ok=%v err=%v", ok, err)
	}
}

// TestImportTraktZipShowUnusableEpisodes: seasons[] that resolve to no usable
// episode (missing episode number / missing show IMDb id) produce nothing.
func TestImportTraktZipShowUnusableEpisodes(t *testing.T) {
	shows := `[
		{"plays":3,"last_watched_at":"2026-07-02T19:11:00.000Z","last_updated_at":"2026-07-02T19:11:20.000Z",
		 "show":{"title":"Alien: Earth","ids":{"imdb":"tt13623632"}},
		 "seasons":[
		   {"number":1,"episodes":[
		     {"number":0,"last_watched_at":"2026-07-02T19:11:00.000Z"},
		     {"number":2,"last_watched_at":"2026-07-03T20:00:00.000Z"}
		   ]},
		   {"number":2,"episodes":[
		     {"number":1,"last_watched_at":"2026-07-04T20:00:00.000Z"}
		   ]}
		 ]}
	]`
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	z := writeTraktZip(t, map[string]string{"watched-shows.json": shows})
	n, err := importTraktZip(z, st)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if n != 2 {
		t.Fatalf("want 2 episodes, got %d", n)
	}
	if _, ok, _ := st.GetLibrary("episode:tt13623632:1:0"); ok {
		t.Fatal("episode with number 0 must not be imported")
	}
	ep, ok, err := st.GetLibrary("episode:tt13623632:1:2")
	if err != nil || !ok {
		t.Fatalf("episode 1:2 row: ok=%v err=%v", ok, err)
	}
	if ep.Season == nil || *ep.Season != 1 || ep.Episode == nil || *ep.Episode != 2 {
		t.Fatalf("episode 1:2 wrong: %+v", ep)
	}
	ep2, ok, err := st.GetLibrary("episode:tt13623632:2:1")
	if err != nil || !ok {
		t.Fatalf("episode 2:1 row: ok=%v err=%v", ok, err)
	}
	if ep2.Season == nil || *ep2.Season != 2 || ep2.Episode == nil || *ep2.Episode != 1 {
		t.Fatalf("episode 2:1 wrong: %+v", ep2)
	}
}

// TestImportTraktZipRealExportNames uses the file names and shapes of an
// actual trakt.tv data export (trakt-export-*.zip): watched-history-N.json
// holds per-event movies+episodes, watched-movies-N.json holds aggregated
// movies, watched-shows.json is show-level only (no seasons[] in this export),
// watched-playback.json carries paused state without watched_at, and
// hidden-progress-*.json are empty arrays. Only history + movies import.
func TestImportTraktZipRealExportNames(t *testing.T) {
	hist := `[
		{"id":1,"watched_at":"2026-07-24T19:10:00.000Z","action":"scrobble","type":"episode",
		 "episode":{"ids":{"imdb":"tt40447291"},"title":"DARK MATTER","number":6,"season":5},
		 "show":{"ids":{"imdb":"tt11761176"},"title":"Power Book III: Raising Kanan"}},
		{"id":2,"watched_at":"2026-06-12T17:43:00.000Z","action":"scrobble","type":"movie",
		 "movie":{"ids":{"imdb":"tt32490110"},"title":"Slanted","year":2026}}
	]`
	movies := `[
		{"plays":1,"last_watched_at":"2026-07-05T05:30:00.000Z","last_updated_at":"2026-07-05T05:30:40.000Z",
		 "movie":{"title":"Tuner","year":2026,"ids":{"imdb":"tt33296751"}},"total_count":605}
	]`
	shows := `[
		{"plays":128,"last_watched_at":"2026-07-22T08:01:00.000Z","last_updated_at":"2026-07-22T08:01:00.000Z",
		 "reset_at":null,"show":{"title":"Rick and Morty","ids":{"imdb":"tt2861424"}}}
	]`
	playback := `[
		{"progress":62.08,"paused_at":"2026-05-05T15:32:47.000Z","id":1747271507,"type":"movie",
		 "movie":{"title":"Ready or Not 2: Here I Come","ids":{"imdb":"tt33978029"}}}
	]`
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	z := writeTraktZip(t, map[string]string{
		"watched-history-1.json":        hist,
		"watched-movies-1.json":         movies,
		"watched-shows.json":            shows,
		"watched-playback.json":         playback,
		"hidden-progress-watched.json":  `[]`,
		"hidden-progress-watched-reset.json": `[]`,
		"collection-movies-1.json":      `[{"collected_at":"2020-01-01T00:00:00.000Z"}]`,
	})
	n, err := importTraktZip(z, st)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if n != 3 {
		t.Fatalf("want 3 items (2 history + 1 movies), got %d", n)
	}

	// History episode + movie, plus the watched-movies aggregation.
	for _, key := range []string{"episode:tt11761176:5:6", "movie:tt32490110", "movie:tt33296751"} {
		if _, ok, err := st.GetLibrary(key); err != nil || !ok {
			t.Fatalf("want %s in library: ok=%v err=%v", key, ok, err)
		}
	}
	// Show-level aggregation (no episodes) and paused playback must NOT appear.
	for _, key := range []string{"episode:tt2861424:1:1", "movie:tt33978029"} {
		if _, ok, err := st.GetLibrary(key); err != nil || ok {
			t.Fatalf("%s must NOT be in library: ok=%v err=%v", key, ok, err)
		}
	}
	rows, err := st.ListLibrary("", "", "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("want exactly 3 library rows, got %d", len(rows))
	}
}