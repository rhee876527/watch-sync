package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Stremio client using the official client's datastore protocol (PRD §6.2 —
// the single documented exception). Reads via datastoreGet, writes are
// whole-item upserts via datastorePut with _mtime = now and merged state.
type Stremio struct {
	AuthKey string

	// Store lets Pull resolve a series' Cinemeta episode ordering from cache,
	// so a watched series can be expanded into its per-episode rows.
	Store  *Store
	client *http.Client
	lib    map[string]*stLibItem
}

type stLibItem struct {
	ID      string  `json:"_id"`
	Name    string  `json:"name"`
	Type    string  `json:"type"` // movie | series | other
	Removed bool    `json:"removed"`
	Temp    bool    `json:"temp"`
	Poster  string  `json:"poster"`
	CTime   string  `json:"_ctime"`
	MTime   string  `json:"_mtime"`
	State   stState `json:"state"`
}

type stState struct {
	Watched            string   `json:"watched"` // movie: ISO-8601; series: bitfield
	LastWatched        string   `json:"lastWatched"`
	VideoID            string   `json:"video_id"`
	TimeWatched        int64    `json:"timeWatched"`
	OverallTimeWatched int64    `json:"overallTimeWatched"`
	Duration           int64    `json:"duration"`
	TimesWatched       int      `json:"timesWatched"`
	FlaggedWatched     flexBool `json:"flaggedWatched"`
	TimeOffset         int64    `json:"timeOffset"`
	LastVidReleased    string   `json:"last_vid_released"`
	NoNotif            bool     `json:"noNotif"`
}

// flexBool accepts both real booleans and Stremio's 0/1 integers (the live
// datastore emits flaggedWatched as a number).
type flexBool bool

func (f *flexBool) UnmarshalJSON(b []byte) error {
	switch string(b) {
	case "true", "1":
		*f = true
	case "false", "0", "null":
		*f = false
	default:
		return fmt.Errorf("flexBool: unexpected value %s", b)
	}
	return nil
}

// MarshalJSON emits flaggedWatched as the number the Stremio datastorePut
// schema requires (0/1). Writing a JSON boolean makes the server's typed
// unmarshal fail with "JSON unmarshal err"/HTTP 400 and the whole put is
// rejected (see the live datastore, which also stores it as a number).
func (f flexBool) MarshalJSON() ([]byte, error) {
	if f {
		return []byte("1"), nil
	}
	return []byte("0"), nil
}

func (s *Stremio) Name() string { return "stremio" }
func (s *Stremio) Configured() bool {
	return s.AuthKey != ""
}

func (s *Stremio) Health(ctx context.Context) error {
	// datastoreMeta is the cheapest endpoint that proves the authKey works.
	req := map[string]any{"authKey": s.AuthKey, "collection": "libraryItem", "all": true}
	return s.call(ctx, "datastoreMeta", req, nil)
}

const stremioAPI = "https://api.strem.io/api"

func (s *Stremio) call(ctx context.Context, endpoint string, req, out any) error {
	if s.client == nil {
		s.client = &http.Client{Timeout: 30 * time.Second}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	resp, err := doWithRetry(ctx, s.client, RetryConfig{Min: time.Second}, func() (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
			stremioAPI+"/"+endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		return httpReq, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("stremio %s: HTTP %d", endpoint, resp.StatusCode)
	}
	// The datastore always answers with an "error" field; surface it.
	var wrapped struct {
		Result json.RawMessage `json:"result"`
		Error  any             `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&wrapped); err != nil {
		return fmt.Errorf("stremio %s: %w", endpoint, err)
	}
	if wrapped.Error != nil {
		return fmt.Errorf("stremio %s: %v", endpoint, wrapped.Error)
	}
	if out != nil {
		return json.Unmarshal(wrapped.Result, out)
	}
	return nil
}

// load fetches the whole library and indexes it by _id. datastoreGet may
// return the result in several shapes, so we decode defensively:
//   - a bare array of items          -> [ {_id:.., ...}, ... ]
//   - a flat array of [key, value]   -> [ "_id", {..}, "_id", {..}, ... ]
//   - an object                      -> { library: {...} } or { library: [...] }
func (s *Stremio) load(ctx context.Context) error {
	if s.lib != nil {
		return nil
	}
	s.lib = map[string]*stLibItem{}
	req := map[string]any{"authKey": s.AuthKey, "collection": "libraryItem", "all": true}
	var raw json.RawMessage
	if err := s.call(ctx, "datastoreGet", req, &raw); err != nil {
		return err
	}
	items, err := decodeLibItems(raw)
	if err != nil {
		return err
	}
	for _, it := range items {
		if it == nil {
			continue
		}
		if it.ID == "" {
			continue
		}
		s.lib[it.ID] = it
	}
	return nil
}

// decodeLibItems turns the raw datastoreGet result (in any of the shapes the
// protocol produces) into a flat slice of library items.
func decodeLibItems(raw json.RawMessage) ([]*stLibItem, error) {
	// Shape 1: bare array of items.
	var arr []*stLibItem
	if err := json.Unmarshal(raw, &arr); err == nil {
		return arr, nil
	}
	// Shape 2: wrapper object with a "library" field (map and/or array).
	var obj struct {
		Library json.RawMessage `json:"library"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && len(obj.Library) > 0 {
		var inner []*stLibItem
		if json.Unmarshal(obj.Library, &inner) == nil {
			return inner, nil
		}
		var m map[string]*stLibItem
		if json.Unmarshal(obj.Library, &m) == nil {
			out := make([]*stLibItem, 0, len(m))
			for _, it := range m {
				out = append(out, it)
			}
			return out, nil
		}
	}
	// Shape 3: flat array of [key, value] pairs.
	var pairs []json.RawMessage
	if err := json.Unmarshal(raw, &pairs); err == nil {
		out := make([]*stLibItem, 0, len(pairs)/2+1)
		for _, el := range pairs {
			var it *stLibItem
			if err := json.Unmarshal(el, &it); err != nil || it == nil {
				continue
			}
			out = append(out, it)
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	return nil, fmt.Errorf("stremio: unsupported library result shape: %s", truncateJSON(raw))
}

func truncateJSON(raw json.RawMessage) string {
	s := string(raw)
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}

func (s *Stremio) Pull(ctx context.Context) ([]Item, error) {
	if err := s.load(ctx); err != nil {
		return nil, err
	}
	var out []Item
	for id, it := range s.lib {
		if it.Type != "movie" && it.Type != "series" {
			continue
		}
		// Watched ≠ played. timesWatched only counts play/resume events; a
		// movie is only marked watched when Stremio flags it (flaggedWatched),
		// and a series when its watched bitfield marks ≥1 episode. Ignoring
		// this would report mere plays as fully watched.
		//
		// Presence is explicit, like Jellyfin: emit the item when it is
		// genuinely watched (even if Stremio marks it removed/temp after the
		// fact) or still in the library (removed=false and temp=false). An
		// in-library-but-unwatched item comes through as Watched=false so the
		// snapshot keeps it, dimmed, instead of dropping it.
		watched := watchedState(it)
		inLibrary := !it.Removed && !it.Temp
		if !watched && !inLibrary {
			continue
		}
		item := Item{
			ProviderID: id,
			Type:       MediaType(it.Type),
			Title:      s.seriesName(it),
			PosterURL:  posterOrMetahub(it.Poster, id),
		}
		item.Watched = watched
		if it.State.TimeOffset > 0 {
			item.PositionMS = &it.State.TimeOffset
		}
		if t := firstTime(it.State.LastWatched, it.State.Watched); !t.IsZero() {
			item.LastPlayedAt = t
			if item.Watched {
				item.WatchedAt = t
			}
		}
		out = append(out, item)
		// A watched series is stored by Stremio as one whole-show item with a
		// per-episode watched bitmask — no per-episode records exist. Recover
		// the watched episodes so the show renders as an expandable card, the
		// same way Jellyfin episode rows already make it one.
		if it.Type == "series" {
			out = append(out, s.seriesEpisodes(it)...)
		}
	}
	return out, nil
}

// watchedState reports whether the live library item is genuinely marked
// watched: flaggedWatched for movies, a non-empty watched bitfield for series.
func watchedState(it *stLibItem) bool {
	if it.Type == "movie" {
		return bool(it.State.FlaggedWatched)
	}
	return watchedBitCount(it.State.Watched) > 0
}

// watchedBitCount decodes the Stremio watched bitmask ({key}:{season}:{startEp}:
// {maxEp}:{zlib bitfield}) and returns how many episodes it marks as watched.
func watchedBitCount(w string) int {
	if w == "" || strings.HasPrefix(w, "undefined:") {
		return 0
	}
	bits := strings.Split(w, ":")
	if len(bits) < 5 {
		return 0
	}
	decoded, err := zlib_decodeBase64(bits[len(bits)-1])
	if err != nil {
		return 0
	}
	n := 0
	for _, b := range decoded {
		for i := 0; i < 8; i++ {
			if b&(1<<uint(i)) != 0 {
				n++
			}
		}
	}
	return n
}

// get finds the stored library item (loading if needed) or returns a
// minimal skeleton for items we must never auto-create.
func (s *Stremio) get(ctx context.Context, it Item) (*stLibItem, error) {
	if s.lib == nil {
		if err := s.load(ctx); err != nil {
			return nil, err
		}
	}
	lib, ok := s.lib[it.ProviderID]
	if !ok {
		return nil, ErrNotInLibrary
	}
	return lib, nil
}

// seriesName returns the library item's own name, falling back to the cached
// Cinemeta title when the Stremio datastore record carries no name (library
// items are keyed by _id and "name" is not always populated). Episodes carry
// the show's name, matching how Jellyfin/trakt rows are titled. Cache-only —
// a cold cache leaves the title empty rather than blocking the pull on a
// network fetch, and the merge in UpsertLibrary will never overwrite a known
// title with an empty one anyway.
func (s *Stremio) seriesName(it *stLibItem) string {
	if it.Name != "" {
		return it.Name
	}
	if s.Store == nil {
		return ""
	}
	key := itemMetaKey(Item{ProviderID: it.ID, Type: MediaType(it.Type)})
	if m, _, ok, err := s.Store.GetMeta(key); err == nil && ok && m.Name != "" {
		return m.Name
	}
	return ""
}

func (s *Stremio) put(ctx context.Context, it *stLibItem) error {
	it.MTime = time.Now().UTC().Format(time.RFC3339)
	req := map[string]any{
		"authKey":    s.AuthKey,
		"collection": "libraryItem",
		"changes":    []*stLibItem{it},
	}
	return s.call(ctx, "datastorePut", req, nil)
}

func (s *Stremio) MarkWatched(ctx context.Context, it Item) error {
	lib, err := s.get(ctx, it)
	if err != nil {
		return err
	}
	// Per-episode series writes are bitfield surgery: the datastore keeps one
	// series item whose state.watched bitmask marks individually watched
	// episodes, so a jellyfin episode mark lands on the exact episode. Only
	// when the show's Cinemeta ordering is cached — otherwise fall through to
	// the whole-show path below.
	if it.Type == Episode && lib.Type == "series" && it.Season != nil && it.Episode != nil &&
		s.seriesEpisodeIDs(it.ProviderID) != nil {
		return s.markSeriesEpisode(ctx, lib, it)
	}
	if !it.Watched {
		// Unwatch only happens via mirror pushes; handled here defensively
		// by clearing the watched indicator (timesWatched=0).
		lib.State.TimesWatched = 0
		lib.State.Watched = ""
		lib.State.LastWatched = ""
		return s.put(ctx, lib)
	}
	// Idempotency: never re-put an item that already reflects the watched
	// state we would write. Re-pushing would re-stamp the timestamp and
	// inflate timesWatched on every sync (see fix-watch-date-loop.md).
	if watchedState(lib) && it.PositionMS == nil {
		return nil
	}
	// Genuine unwatched→watched transition: carry the date reported by the
	// source server (it.LastPlayedAt) — never create one here.
	lib.State.TimesWatched++
	if !it.LastPlayedAt.IsZero() {
		t := it.LastPlayedAt.UTC().Format(time.RFC3339)
		lib.State.LastWatched = t
		if lib.Type == "movie" {
			lib.State.Watched = t
		}
	}
	if it.PositionMS != nil {
		lib.State.TimeOffset = 0 // Stremio convention: fully watched resets resume
	}
	return s.put(ctx, lib)
}

func (s *Stremio) WriteProgress(ctx context.Context, it Item) error {
	lib, err := s.get(ctx, it)
	if err != nil {
		return err
	}
	if it.PositionMS == nil {
		return nil
	}
	if *it.PositionMS < lib.State.TimeOffset {
		return nil // never regress
	}
	lib.State.TimeOffset = *it.PositionMS
	if it.Type == Series || it.Type == Episode {
		// Last-watched episode: video_id {imdbId}:{season}:{episode}
		if it.Season != nil && it.Episode != nil {
			lib.State.VideoID = fmt.Sprintf("%s:%d:%d", it.ProviderID, *it.Season, *it.Episode)
		} else if lib.State.VideoID == "" {
			lib.State.VideoID = it.ProviderID
		}
	}
	if !it.LastPlayedAt.IsZero() {
		lib.State.LastWatched = it.LastPlayedAt.UTC().Format(time.RFC3339)
	}
	return s.put(ctx, lib)
}

func zlib_decodeBase64(s string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	zr, err := zlib.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}

func firstTime(ss ...string) time.Time {
	var best time.Time
	for _, s := range ss {
		if s == "" {
			continue
		}
		// Stremio watched bitfields are not timestamps. Match the bitfield
		// markers explicitly ("0b...", "undefined:1:..."); RFC3339 parsing
		// already rejects everything else. Do NOT match on digits — every
		// real timestamp contains "0"/"1" and would be wrongly skipped.
		if strings.HasPrefix(s, "0b") || strings.HasPrefix(s, "undefined:") {
			continue
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil && t.After(best) {
			best = t
		}
	}
	return best
}
