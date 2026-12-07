package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Jellyfin client (PRD §6.1). Read via /Users/{id}/Items with
// Fields=ProviderIds,UserData; write via PlayedItems + UpdateItemUserData.
// An internal index (imdb key → Jellyfin item id) is built on Pull and used
// by writes; it lazy-loads if a push runs without a preceding pull.
type Jellyfin struct {
	URL, APIKey, UserID string

	client  *http.Client
	idx     map[string]jfItem
	watched map[string]bool // Jellyfin item ids already marked Played
	playing map[string]bool // Jellyfin item ids with an active session
	shows   map[string]showInfo
}

type jfItem struct {
	id     string
	kind   MediaType
	season int
	ep     int
}

type showInfo struct {
	imdb  string
	title string
}

func (j *Jellyfin) Name() string { return "jellyfin" }
func (j *Jellyfin) Configured() bool {
	return j.URL != "" && j.APIKey != ""
}

func (j *Jellyfin) Health(ctx context.Context) error {
	var info struct {
		Version string `json:"Version"`
	}
	_, err := j.do(ctx, http.MethodGet, "/System/Info/Public", &info)
	return err
}

// jellyfinAuth sets the modern Jellyfin authorization header. Legacy
// transports (X-Emby-Token / X-MediaBrowser-Token headers, lowercase
// ?api_key=) are disabled by default since server 10.12 and rejected by
// 12.x with HTTP 401, so every API call must use this.
func (j *Jellyfin) setAuth(req *http.Request) {
	req.Header.Set("Authorization", `MediaBrowser Token="`+j.APIKey+`"`)
}

func (j *Jellyfin) do(ctx context.Context, method, path string, out any) (*http.Response, error) {
	if j.client == nil {
		j.client = &http.Client{Timeout: 30 * time.Second}
	}
	// Self-hosted, so there are no third-party rate limits, but retry transient
	// 5xx too (a server mid-restart) on top of 429s.
	resp, err := doWithRetry(ctx, j.client, RetryConfig{Min: time.Second, Retry5xx: true}, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, method, j.URL+path, nil)
		if err != nil {
			return nil, err
		}
		j.setAuth(req)
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		resp.Body.Close()
		return resp, fmt.Errorf("jellyfin %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if out != nil {
		defer resp.Body.Close()
		return resp, json.NewDecoder(resp.Body).Decode(out)
	}
	return resp, nil
}

func (j *Jellyfin) resolveUser(ctx context.Context) error {
	if j.UserID != "" {
		return nil
	}
	// /Users/Me requires a user-scoped token and returns 400 for dashboard
	// API keys (jellyfin/jellyfin#14559). Resolve the acting user from the
	// /Users list instead: a single-user server auto-resolves, otherwise the
	// operator must set user_id so we never silently scrobble the wrong account.
	var users []struct {
		ID string `json:"Id"`
	}
	if _, err := j.do(ctx, http.MethodGet, "/Users", &users); err != nil {
		return err
	}
	if len(users) != 1 {
		return fmt.Errorf("jellyfin: %d users found; set jellyfin.user_id", len(users))
	}
	j.UserID = users[0].ID
	return nil
}

// postUserData writes user data for one item. Jellyfin resolves the acting
// user from the token, and a dashboard API key has no user, so the user must
// be named explicitly or the server rejects the request with HTTP 400.
func (j *Jellyfin) postUserData(ctx context.Context, id string, body []byte) error {
	if err := j.resolveUser(ctx); err != nil {
		return err
	}
	q := url.Values{}
	q.Set("userId", j.UserID)
	return j.postJSON(ctx, "/UserItems/"+id+"/UserData?"+q.Encode(), body)
}

// load builds the imdb→item index, the session guard, and returns all items.
func (j *Jellyfin) load(ctx context.Context) ([]Item, error) {
	if j.idx == nil {
		j.idx = map[string]jfItem{}
		j.watched = map[string]bool{}
		j.shows = map[string]showInfo{}
	}
	if j.playing == nil {
		j.playing = map[string]bool{}
	}

	if err := j.resolveUser(ctx); err != nil {
		return nil, err
	}

	// Session guard: any item currently playing is skipped for progress writes.
	var sessions []struct {
		NowPlayingItem struct {
			ID string `json:"Id"`
		} `json:"NowPlayingItem"`
	}
	if _, err := j.do(ctx, http.MethodGet,
		"/Sessions?ActiveWithinSeconds=0", &sessions); err == nil {
		for _, s := range sessions {
			if s.NowPlayingItem.ID != "" {
				j.playing[s.NowPlayingItem.ID] = true
			}
		}
	}

	var items []Item
	startIndex := 0
	for {
		q := url.Values{}
		q.Set("Recursive", "true")
		q.Set("IncludeItemTypes", "Movie,Series,Episode")
		q.Set("Fields", "ProviderIds,UserData")
		q.Set("Limit", "200")
		q.Set("StartIndex", strconv.Itoa(startIndex))
		var page struct {
			Items            []jfEntry `json:"Items"`
			TotalRecordCount int       `json:"TotalRecordCount"`
		}
		if _, err := j.do(ctx, http.MethodGet, "/Users/"+j.UserID+"/Items?"+q.Encode(), &page); err != nil {
			return items, err
		}
		for _, e := range page.Items {
			if it, ok := j.entryToItem(ctx, e); ok {
				items = append(items, it)
			}
		}
		startIndex += len(page.Items)
		if len(page.Items) == 0 || startIndex >= page.TotalRecordCount {
			break
		}
	}
	return items, nil
}

func (j *Jellyfin) Pull(ctx context.Context) ([]Item, error) {
	return j.load(ctx)
}

type jfEntry struct {
	ID                string `json:"Id"`
	Type              string `json:"Type"`
	Name              string `json:"Name"`
	SeriesName        string `json:"SeriesName"`
	SeriesID          string `json:"SeriesId"`
	IndexNumber       *int   `json:"IndexNumber"`
	ParentIndexNumber *int   `json:"ParentIndexNumber"`
	RunTimeTicks      *int64 `json:"RunTimeTicks"`
	ProviderIds       struct {
		Imdb string `json:"Imdb"`
	} `json:"ProviderIds"`
	UserData struct {
		Played                bool   `json:"Played"`
		PlaybackPositionTicks int64  `json:"PlaybackPositionTicks"`
		LastPlayedDate        string `json:"LastPlayedDate"`
	} `json:"UserData"`
}

// entryToItem converts a Jellyfin entry to the common model, resolving the
// IMDb id (episodes need the show's IMDb id) and indexing the item for writes.
func (j *Jellyfin) entryToItem(ctx context.Context, e jfEntry) (Item, bool) {
	title := e.Name
	var key string
	var it Item
	var jfid jfItem

	switch e.Type {
	case "Movie":
		if e.ProviderIds.Imdb == "" {
			return it, false
		}
		key = "movie:" + e.ProviderIds.Imdb
		jfid = jfItem{id: e.ID, kind: Movie}
		it = Item{ProviderID: e.ProviderIds.Imdb, Type: Movie, Title: title}
	case "Series":
		if e.ProviderIds.Imdb == "" {
			return it, false
		}
		key = "series:" + e.ProviderIds.Imdb
		jfid = jfItem{id: e.ID, kind: Series}
		it = Item{ProviderID: e.ProviderIds.Imdb, Type: Series, Title: title}
		j.shows[e.ID] = showInfo{imdb: e.ProviderIds.Imdb, title: title}
	case "Episode":
		show, ok := j.showImdb(ctx, e.SeriesID)
		if !ok {
			return it, false
		}
		if e.IndexNumber == nil || e.ParentIndexNumber == nil {
			return it, false
		}
		s, ep := *e.ParentIndexNumber, *e.IndexNumber
		key = "episode:" + show.imdb + ":" + itoa(s) + ":" + itoa(ep)
		jfid = jfItem{id: e.ID, kind: Episode, season: s, ep: ep}
		it = Item{ProviderID: show.imdb, Type: Episode, Title: show.title,
			Season: &s, Episode: &ep}
	default:
		return it, false
	}

	it.Watched = e.UserData.Played
	j.watched[e.ID] = e.UserData.Played
	if e.UserData.LastPlayedDate != "" {
		if t, err := time.Parse(time.RFC3339, e.UserData.LastPlayedDate); err == nil {
			it.LastPlayedAt = t
			if it.Watched {
				it.WatchedAt = t
			}
		}
	}
	if e.UserData.PlaybackPositionTicks > 0 {
		ms := e.UserData.PlaybackPositionTicks / 10000 // 1 tick = 100ns
		it.PositionMS = &ms
	}
	if e.RunTimeTicks != nil {
		ms := *e.RunTimeTicks / 10000
		it.DurationMS = &ms
	}
	it.PosterURL = j.URL + "/Items/" + e.ID + "/Images/Primary?ApiKey=" + url.QueryEscape(j.APIKey) + "&maxWidth=256"

	j.idx[key] = jfid
	return it, true
}

func (j *Jellyfin) showImdb(ctx context.Context, seriesID string) (showInfo, bool) {
	if s, ok := j.shows[seriesID]; ok {
		return s, true
	}
	var se struct {
		ID          string `json:"Id"`
		Name        string `json:"Name"`
		ProviderIds struct {
			Imdb string `json:"Imdb"`
		} `json:"ProviderIds"`
	}
	if _, err := j.do(ctx, http.MethodGet, "/Users/"+j.UserID+"/Items/"+seriesID+"?Fields=ProviderIds", &se); err != nil {
		return showInfo{}, false
	}
	if se.ProviderIds.Imdb == "" {
		return showInfo{}, false
	}
	si := showInfo{imdb: se.ProviderIds.Imdb, title: se.Name}
	j.shows[seriesID] = si
	return si, true
}

// find locates the Jellyfin item id for a library item, loading the index if
// needed (standalone push without a preceding pull).
func (j *Jellyfin) find(ctx context.Context, it Item) (string, bool) {
	if j.idx == nil {
		if _, err := j.load(ctx); err != nil {
			return "", false
		}
	}
	if v, ok := j.idx[it.Key()]; ok {
		return v.id, true
	}
	// Episodes/series stored under different keys could still be missing;
	// strict skip (PRD §6.2-like): absent items are logged and retried.
	return "", false
}

func (j *Jellyfin) MarkWatched(ctx context.Context, it Item) error {
	id, ok := j.find(ctx, it)
	if !ok {
		return ErrNotInLibrary
	}
	// Unwatch mirror: fresh data wins. Clear the played flag only if Jellyfin
	// currently reports the item played — never re-stamp or invent dates.
	if !it.Watched {
		if !j.watched[id] {
			return nil
		}
		body := map[string]any{"Played": false, "PlaybackPositionTicks": 0}
		raw, _ := json.Marshal(body)
		return j.postUserData(ctx, id, raw)
	}
	// Idempotency: never re-stamp an item Jellyfin already reports as
	// played. Marking it again re-stamps LastPlayedDate to the write time on
	// every sync (see fix-watch-date-loop.md).
	if j.watched[id] {
		return nil
	}
	body := map[string]any{"Played": true}
	if !it.LastPlayedAt.IsZero() {
		body["LastPlayedDate"] = it.LastPlayedAt.UTC().Format(time.RFC3339)
	}
	raw, _ := json.Marshal(body)
	return j.postUserData(ctx, id, raw)
}

func (j *Jellyfin) WriteProgress(ctx context.Context, it Item) error {
	id, ok := j.find(ctx, it)
	if !ok {
		return ErrNotInLibrary
	}
	if j.playing[id] {
		return fmt.Errorf("item is playing in an active Jellyfin session")
	}
	var posTicks int64
	if it.PositionMS != nil {
		posTicks = *it.PositionMS * 10000
	}
	body := map[string]any{
		"Played":                it.Watched,
		"PlaybackPositionTicks": posTicks,
	}
	if !it.LastPlayedAt.IsZero() {
		body["LastPlayedDate"] = it.LastPlayedAt.UTC().Format(time.RFC3339)
	}
	raw, _ := json.Marshal(body)
	return j.postUserData(ctx, id, raw)
}

func (j *Jellyfin) postJSON(ctx context.Context, path string, body []byte) error {
	if j.client == nil {
		j.client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := doWithRetry(ctx, j.client, RetryConfig{Min: time.Second, Retry5xx: true}, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, j.URL+path, strings.NewReader(string(body)))
		if err != nil {
			return nil, err
		}
		j.setAuth(req)
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		detail := strings.TrimSpace(string(raw))
		contentType := resp.Header.Get("Content-Type")
		switch {
		case detail != "" && contentType != "":
			return fmt.Errorf("jellyfin POST %s: HTTP %d [%s]: %s", path, resp.StatusCode, contentType, detail)
		case detail != "":
			return fmt.Errorf("jellyfin POST %s: HTTP %d: %s", path, resp.StatusCode, detail)
		default:
			return fmt.Errorf("jellyfin POST %s: HTTP %d", path, resp.StatusCode)
		}
	}
	return nil
}
