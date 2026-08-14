package main

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"strings"
	"time"
)

// One-shot Trakt history import from a manual data export ZIP
// (trakt.tv → Settings → Data → "Export now"). No API keys, no token, no
// incremental cursor: the operator downloads the ZIP once and imports it via
// `watch-sync import-trakt -file export.zip` or the Settings upload form.
//
// The export ZIP's exact file layout varies between Trakt versions, so the
// parser is name-tolerant (see isHistoryFile) and shape-tolerant: it accepts
// both the `/sync/history` event shape (`{watched_at, type, movie|show|episode}`)
// and the `/sync/watched/{type}` shape (`{plays, last_watched_at, show, seasons}`).
// Imports are additive and idempotent — UpsertLibrary keys everything by
// IMDb id + (season, episode), so re-importing the same ZIP is a no-op.
//
// Real export (validated Aug 2026 against trakt-export-*.zip):
//   - watched-history-N.json — per-event movies + episodes
//     `{id, watched_at, action, type, episode{season,number}, show{ids.imdb}}`
//   - watched-movies-N.json — aggregated movies
//     `{plays, last_watched_at, movie{ids.imdb}, total_count}`
//   - watched-shows.json — show-level aggregation ONLY (`plays`,
//     `last_watched_at`, `show`). No seasons[] in this export; per-episode
//     data lives entirely in watched-history-*.json, so watched-shows.json
//     contributes nothing on its own (see foldTraktItems — a show is never
//     marked watched without per-episode metadata).
//   - watched-playback.json — paused state; no watched_at, correctly ignored.
//   - hidden-progress-*.json, collection-*, ratings-*, lists-*, etc. — ignored
//     by isHistoryFile or empty arrays.
// Movies may appear in both watched-history and watched-movies files; the
// merge keeps the most recent date. Timestamps are RFC3339 with milliseconds.

type traktIDs struct {
	Imdb string `json:"imdb"`
}

type traktItemRef struct {
	Title string   `json:"title"`
	IDs   traktIDs `json:"ids"`
}

type traktEpisode struct {
	Number      int    `json:"number"`
	Season      int    `json:"season"`
	WatchedAt   string `json:"watched_at"`
	LastWatched string `json:"last_watched_at"`
}

type traktSeason struct {
	Number   int            `json:"number"`
	Episodes []traktEpisode `json:"episodes"`
}

type traktEvent struct {
	WatchedAt   string        `json:"watched_at"`
	LastWatched string        `json:"last_watched_at"`
	Type        string        `json:"type"`
	Movie       *traktItemRef `json:"movie"`
	Show        *traktItemRef `json:"show"`
	Episode     *traktEpisode `json:"episode"`
	Seasons     []traktSeason `json:"seasons"`
}

// importTraktZip reads a Trakt data-export ZIP from path and merges every
// watched movie/episode into the library under "trakt" provenance. It returns
// the number of items merged (library rows upserted). Entries without a usable
// IMDb id are counted but skipped — the rest of the app keys everything by IMDb
// id, so they could never match a Jellyfin/Stremio item anyway.
func importTraktZip(path string, st *Store) (int, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return 0, err
	}
	defer zr.Close()

	// item_key → Item. Merges duplicate plays of the same item within the
	// export, keeping the most recent watched date and the title that came
	// with it (rewatches and loose episode lists collapse onto one row).
	best := map[string]Item{}
	var skipped int

	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !isHistoryFile(f.Name) {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return 0, fmt.Errorf("open %s: %w", f.Name, err)
		}
		raw, err := io.ReadAll(io.LimitReader(rc, 512<<20))
		rc.Close()
		if err != nil {
			return 0, fmt.Errorf("read %s: %w", f.Name, err)
		}
		entries, err := decodeHistoryEntries(raw)
		if err != nil {
			log.Printf("trakt import: skipping %s: %v", f.Name, err)
			continue
		}
		if n := foldTraktItems(entries, best); n > 0 {
			skipped += n
		}
	}

	items := make([]Item, 0, len(best))
	for _, it := range best {
		items = append(items, it)
	}
	if err := st.UpsertLibrary("trakt", items); err != nil {
		return 0, err
	}
	if skipped > 0 {
		log.Printf("trakt import: %d entries skipped (no IMDb id)", skipped)
	}
	return len(items), nil
}

// decodeHistoryEntries parses one export JSON file into a flat list of history
// events. Files are arrays of entries. Returns an error when the file is not a
// JSON array (traktHistory then reported the file as non-history and we move on).
func decodeHistoryEntries(raw []byte) ([]traktEvent, error) {
	var entries []traktEvent
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// foldTraktItems converts history events into items and merges them into best
// (most recent play wins). Returns the number of entries skipped for want of a
// usable IMDb id.
func foldTraktItems(entries []traktEvent, best map[string]Item) int {
	skipped := 0
	for _, e := range entries {
		switch {
		case e.Movie != nil:
			it, ok := movieItem(e)
			if !ok {
				skipped++
				continue
			}
			mergeItem(best, it, parseTraktTime(e.changedAt()))
		case e.Show != nil:
			// A show is only ever imported through its episodes. A show-level
			// record with no per-episode breakdown (real exports' watched-shows.json
			// carries only plays/last_watched_at, no seasons[]) or with unusable
			// episodes must NOT mark the show watched — there is nothing to key.
			if e.Episode != nil {
				// /sync/history shape: one watched episode with its own date.
				it, ok := episodeItem(e.Show, *e.Episode, e.WatchedAt)
				if !ok {
					skipped++
					continue
				}
				mergeItem(best, it, parseTraktTime(e.WatchedAt))
				continue
			}
			// /sync/watched/shows shape: a show with loose per-episode lists.
			for _, s := range e.Seasons {
				for _, ep := range s.Episodes {
					at := ep.WatchedAt
					if at == "" {
						at = ep.LastWatched
					}
					if at == "" {
						at = e.LastWatched
					}
					if ep.Season == 0 {
						ep.Season = s.Number
					}
					it, ok := episodeItem(e.Show, ep, at)
					if !ok {
						skipped++
						continue
					}
					mergeItem(best, it, parseTraktTime(at))
				}
			}
		}
	}
	return skipped
}

// movieItem builds the movie Item for a movie watch entry (history or
// watched-movies shape). ok=false when there is no usable IMDb id.
func movieItem(e traktEvent) (Item, bool) {
	if e.Movie.IDs.Imdb == "" {
		return Item{}, false
	}
	it := Item{ProviderID: e.Movie.IDs.Imdb, Type: Movie, Title: e.Movie.Title, Watched: true,
		PosterURL: metahubPoster(e.Movie.IDs.Imdb)}
	t := parseTraktTime(e.changedAt())
	it.WatchedAt, it.LastPlayedAt = t, t
	return it, true
}

// episodeItem builds the episode Item for one watched episode. ok=false when
// the show carries no IMDb id or the episode number is missing.
func episodeItem(show *traktItemRef, ep traktEpisode, at string) (Item, bool) {
	if show.IDs.Imdb == "" || ep.Number <= 0 {
		return Item{}, false
	}
	season, number := ep.Season, ep.Number
	it := Item{ProviderID: show.IDs.Imdb, Type: Episode, Title: show.Title,
		Season: &season, Episode: &number, Watched: true, PosterURL: metahubPoster(show.IDs.Imdb)}
	t := parseTraktTime(at)
	it.WatchedAt, it.LastPlayedAt = t, t
	return it, true
}

// mergeItem folds one parsed item into best, keeping the entry whose watched
// date is most recent (rewatches and duplicate rows collapse onto the same
// item_key, and the latest play's title wins).
func mergeItem(best map[string]Item, it Item, t time.Time) {
	if t.IsZero() {
		return
	}
	if cur, ok := best[it.Key()]; ok && (cur.LastPlayedAt.After(t) || cur.LastPlayedAt.Equal(t)) {
		return
	}
	it.WatchedAt, it.LastPlayedAt = t, t
	best[it.Key()] = it
}

func (e traktEvent) changedAt() string {
	if e.WatchedAt != "" {
		return e.WatchedAt
	}
	return e.LastWatched
}

func parseTraktTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	// Trakt emits milliseconds (00.000Z); RFC3339 parsing accepts an optional
	// fractional part. Tolerate a bare date too.
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t
	}
	return time.Time{}
}

// isHistoryFile reports whether a ZIP entry looks like a watched-history JSON
// file. Exports mix history with ratings/watchlist/lists/stats so the file path
// is matched against both known history names and a blacklist of the non-watch
// folders/files Trakt bundles.
func isHistoryFile(name string) bool {
	p := strings.ToLower(name)
	if !strings.HasSuffix(p, ".json") {
		return false
	}
	for _, skip := range []string{
		"watchlist", "collection", "rating", "list", "stats", "comment",
		"notes", "profile", "follow", "likes", "recommend", "favorite",
		"search", "network", "requests",
	} {
		if strings.Contains(p, skip) {
			return false
		}
	}
	// A file is history if its own name mentions history/watched, or it sits
	// in a "history" folder (some exports nest under history/movies.json).
	base := p[strings.LastIndex(p, "/")+1:]
	if strings.Contains(base, "history") || strings.Contains(base, "watched") {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "history" || seg == "watched" ||
			strings.Contains(seg, "watched_history") ||
			strings.Contains(seg, "watched-history") {
			return true
		}
	}
	return false
}