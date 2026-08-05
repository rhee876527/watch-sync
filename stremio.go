package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Stremio client using the official client's datastore protocol (PRD §6.2 —
// the single documented exception). Reads via datastoreGet, writes are
// whole-item upserts via datastorePut with _mtime = now and merged state.
type Stremio struct {
	AuthKey string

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
	Watched            string `json:"watched"` // movie: ISO-8601; series: bitfield
	LastWatched        string `json:"lastWatched"`
	VideoID            string `json:"video_id"`
	TimeWatched        int64  `json:"timeWatched"`
	OverallTimeWatched int64  `json:"overallTimeWatched"`
	Duration           int64  `json:"duration"`
	TimesWatched       int    `json:"timesWatched"`
	FlaggedWatched     bool   `json:"flaggedWatched"`
	TimeOffset         int64  `json:"timeOffset"`
	LastVidReleased    string `json:"last_vid_released"`
	NoNotif            bool   `json:"noNotif"`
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
// return result as an array or as result.library (object) — handle both.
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
	var arr []*stLibItem
	if err := json.Unmarshal(raw, &arr); err == nil {
		for _, it := range arr {
			if it != nil {
				s.lib[it.ID] = it
			}
		}
		return nil
	}
	var obj struct {
		Library map[string]*stLibItem `json:"library"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return err
	}
	for id, it := range obj.Library {
		s.lib[id] = it
	}
	return nil
}

func (s *Stremio) Pull(ctx context.Context) ([]Item, error) {
	if err := s.load(ctx); err != nil {
		return nil, err
	}
	var out []Item
	for id, it := range s.lib {
		if it.Removed || it.Temp {
			continue
		}
		if it.Type != "movie" && it.Type != "series" {
			continue
		}
		item := Item{
			ProviderID: id,
			Type:       MediaType(it.Type),
			Title:      it.Name,
			PosterURL:  it.Poster,
		}
		item.Watched = it.State.TimesWatched > 0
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
	}
	return out, nil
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
		return nil, fmt.Errorf("item not in Stremio library")
	}
	return lib, nil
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
	if !it.Watched {
		// Unwatch only happens via mirror pushes; handled here defensively
		// by clearing the watched indicator (timesWatched=0).
		lib.State.TimesWatched = 0
		lib.State.Watched = ""
		lib.State.LastWatched = ""
		return s.put(ctx, lib)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	lib.State.TimesWatched++
	lib.State.LastWatched = now
	if lib.Type == "movie" && lib.State.Watched == "" {
		lib.State.Watched = now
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

func firstTime(ss ...string) time.Time {
	var best time.Time
	for _, s := range ss {
		if s == "" {
			continue
		}
		// Stremio watched bitfields are not timestamps.
		if strings.HasPrefix(s, "0b") || strings.ContainsAny(s, "01_") {
			continue
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil && t.After(best) {
			best = t
		}
	}
	return best
}
