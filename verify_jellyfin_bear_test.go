package main

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// TestVerifyJellyfinBearMarkWatched drives only the real Jellyfin client to
// mark "The Bear" S05E08 watched (does NOT touch the engine/ledger and does
// not run the Stremio client).
func TestVerifyJellyfinBearMarkWatched(t *testing.T) {
	st, err := OpenStore(defaultDB())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	settings, err := st.AllSettings()
	if err != nil {
		t.Fatalf("settings: %v", err)
	}

	var jf *Jellyfin
	for _, c := range ClientsFromSettings(settings, st) {
		if j, ok := c.(*Jellyfin); ok {
			jf = j
		}
	}
	if jf == nil {
		t.Fatal("jellyfin not configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	if err := jf.Health(ctx); err != nil {
		t.Fatalf("jellyfin health: %v", err)
	}
	fmt.Println("jellyfin health: OK (api_key valid)")

	season, ep := 5, 8
	items, err := jf.Pull(ctx)
	if err != nil {
		t.Fatalf("jellyfin pull: %v", err)
	}

	// Derive The Bear's series IMDb id from the pulled items.
	seriesID := ""
	for _, it := range items {
		if it.ProviderID != "" && (it.Type == Series || it.Type == Episode) &&
			it.Title == "The Bear" {
			seriesID = it.ProviderID
			break
		}
	}
	if seriesID == "" {
		fmt.Println("jellyfin: The Bear not found in live library; cannot build key")
		return
	}
	fmt.Printf("jellyfin: The Bear series imdb=%s\n", seriesID)

	var found *Item
	for i := range items {
		it := items[i]
		if it.Type == Episode && it.Season != nil && it.Episode != nil &&
			*it.Season == season && *it.Episode == ep && it.ProviderID == seriesID {
			c := it
			found = &c
			break
		}
	}
	if found == nil {
		fmt.Println("jellyfin: The Bear S05E08 NOT present in live library; mark skipped (absent)")
		return
	}
	fmt.Printf("jellyfin before: title=%s S%02dE%02d watched=%v pos=%v lastPlayed=%v\n",
		found.Title, season, ep, found.Watched, found.PositionMS, found.LastPlayedAt)

	it := Item{ProviderID: seriesID, Type: Episode, Season: &season, Episode: &ep,
		Title: "The Bear", Watched: true}
	if err := jf.MarkWatched(ctx, it); err != nil {
		fmt.Printf("jellyfin mark-watched: FAIL (%v)\n", err)
		return
	}
	fmt.Println("jellyfin mark-watched: OK")

	// Read back, rebuilding the index to reflect the write.
	jf.idx = nil
	jf.playing = nil
	jf.shows = nil
	fresh, err := jf.Pull(ctx)
	if err != nil {
		fmt.Printf("jellyfin readback pull err: %v\n", err)
		return
	}
	for _, f := range fresh {
		if f.Type == Episode && f.Season != nil && f.Episode != nil &&
			*f.Season == season && *f.Episode == ep && f.ProviderID == seriesID {
			fmt.Printf("jellyfin readback: S%02dE%02d now watched=%v lastPlayed=%v\n",
				*f.Season, *f.Episode, f.Watched, f.LastPlayedAt)
			return
		}
	}
	fmt.Println("jellyfin readback: The Bear S05E08 not found after write")
}