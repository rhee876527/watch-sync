package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Trakt read-only import source (PRD §6.3). Paginated pull (page/limit,
// stop on empty page), per-episode for shows, additive only, idempotent via
// the locally cached last_updated_at. Never a push target.
type Trakt struct {
	ClientID    string
	AccessToken string
	Store       *Store
	client      *http.Client
}

func (t *Trakt) Name() string { return "trakt" }
func (t *Trakt) Configured() bool {
	return t.ClientID != "" && t.AccessToken != ""
}

const traktAPI = "https://api.trakt.tv"

func (t *Trakt) do(ctx context.Context, path string, out any) error {
	if t.client == nil {
		t.client = &http.Client{Timeout: 30 * time.Second}
	}
	// Trakt's documented GET limit is 1000 calls per 5 minutes; on 429 it
	// returns the authoritative Retry-After header, which doWithRetry honors
	// (capped so a request path never blocks on a long window).
	resp, err := doWithRetry(ctx, t.client, RetryConfig{Min: time.Second, Max: 30 * time.Second}, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, traktAPI+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("trakt-api-version", "2")
		req.Header.Set("trakt-api-key", t.ClientID)
		req.Header.Set("Authorization", "Bearer "+t.AccessToken)
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("trakt %s: HTTP %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type traktMovie struct {
	LastWatchedAt string `json:"last_watched_at"`
	LastUpdatedAt string `json:"last_updated_at"`
	Movie         struct {
		Title string `json:"title"`
		IDs   struct {
			Imdb string `json:"imdb"`
		} `json:"ids"`
	} `json:"movie"`
}

type traktShow struct {
	LastUpdatedAt string `json:"last_updated_at"`
	Show          struct {
		Title string `json:"title"`
		IDs   struct {
			Imdb string `json:"imdb"`
		} `json:"ids"`
	} `json:"show"`
	Seasons []struct {
		Number   int `json:"number"`
		Episodes []struct {
			Number        int    `json:"number"`
			LastWatchedAt string `json:"last_watched_at"`
			LastUpdatedAt string `json:"last_updated_at"`
		} `json:"episodes"`
	} `json:"seasons"`
}

// Pull imports watched history since the cached last_updated_at.
func (t *Trakt) Pull(ctx context.Context) ([]Item, error) {
	cached := t.lastUpdated()
	var out []Item
	var latest string

	page := 1
	for {
		movs := []traktMovie{}
		path := fmt.Sprintf("/sync/watched/movies?limit=250&page=%d", page)
		if err := t.do(ctx, path, &movs); err != nil {
			return out, err
		}
		if len(movs) == 0 {
			break
		}
		for _, m := range movs {
			if m.Movie.IDs.Imdb == "" {
				continue // no usable id → log and skip
			}
			up := m.LastUpdatedAt
			if up > cached {
				it := Item{ProviderID: m.Movie.IDs.Imdb, Type: Movie, Title: m.Movie.Title, Watched: true}
				if w := parseRFC(up); !w.IsZero() {
					it.LastPlayedAt, it.WatchedAt = w, w
				} else if w2 := parseRFC(m.LastWatchedAt); !w2.IsZero() {
					it.LastPlayedAt, it.WatchedAt = w2, w2
				}
				out = append(out, it)
				if up > latest {
					latest = up
				}
			}
		}
		if len(movs) < 250 {
			break
		}
		page++
	}

	page = 1
	for {
		shows := []traktShow{}
		path := fmt.Sprintf("/sync/watched/shows?limit=250&page=%d", page)
		if err := t.do(ctx, path, &shows); err != nil {
			return out, err
		}
		if len(shows) == 0 {
			break
		}
		for _, sh := range shows {
			showImdb := sh.Show.IDs.Imdb
			if showImdb == "" {
				continue
			}
			for _, s := range sh.Seasons {
				for _, e := range s.Episodes {
					if e.LastUpdatedAt > cached {
						sn, en := s.Number, e.Number
						it := Item{ProviderID: showImdb, Type: Episode, Title: sh.Show.Title,
							Season: &sn, Episode: &en, Watched: true}
						if w := parseRFC(e.LastWatchedAt); !w.IsZero() {
							it.LastPlayedAt, it.WatchedAt = w, w
						}
						out = append(out, it)
						if e.LastUpdatedAt > latest {
							latest = e.LastUpdatedAt
						}
					}
				}
			}
		}
		if len(shows) < 250 {
			break
		}
		page++
	}

	if latest != "" && t.Store != nil {
		_ = t.Store.SetSetting("trakt.last_updated_at", latest)
	}
	return out, nil
}

func (t *Trakt) lastUpdated() string {
	if t.Store == nil {
		return ""
	}
	v, ok, _ := t.Store.GetSetting("trakt.last_updated_at")
	if !ok {
		return ""
	}
	var s string
	_ = json.Unmarshal(v, &s)
	return s
}

func (t *Trakt) MarkWatched(ctx context.Context, it Item) error {
	return fmt.Errorf("trakt is read-only: %w", ErrNotImplemented)
}
func (t *Trakt) WriteProgress(ctx context.Context, it Item) error {
	return fmt.Errorf("trakt is read-only: %w", ErrNotImplemented)
}

func parseRFC(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}
