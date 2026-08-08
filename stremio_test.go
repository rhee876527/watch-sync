package main

import (
	"context"
	"testing"
)

// stLib of the same shape shared by the pull loop.
func TestStremioPullExplicitPresence(t *testing.T) {
	s := &Stremio{lib: map[string]*stLibItem{
		// Watched movie, then removed from the library: must still be emitted
		// (watched history survives removal, mirroring Jellyfin).
		"tt1111111": {ID: "tt1111111", Name: "Watched Then Removed", Type: "movie",
			Removed: true, Temp: false, State: stState{FlaggedWatched: true}},
		// In library but never watched: must be emitted as Watched=false (dim).
		"tt2222222": {ID: "tt2222222", Name: "Added Unwatched", Type: "movie",
			Removed: false, Temp: false, State: stState{FlaggedWatched: false}},
		// Temp, unwatched (e.g. continue-watching residue, never added): skip.
		"tt3333333": {ID: "tt3333333", Name: "Temp Unwatched", Type: "movie",
			Removed: false, Temp: true, State: stState{FlaggedWatched: false}},
		// Removed and unwatched: not a library item anymore, skip.
		"tt4444444": {ID: "tt4444444", Name: "Removed Unwatched", Type: "movie",
			Removed: true, Temp: false, State: stState{FlaggedWatched: false}},
	}}

	items, err := s.Pull(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, it := range items {
		got[it.ProviderID] = it.Watched
	}

	if v, ok := got["tt1111111"]; !ok || !v {
		t.Fatalf("watched-then-removed movie missing or unwatched (got %+v)", got)
	}
	if v, ok := got["tt2222222"]; !ok || v {
		t.Fatalf("in-library unwatched movie wrong: want present+unwatched, got %+v", got)
	}
	if _, ok := got["tt3333333"]; ok {
		t.Fatalf("temp unwatched item should not be emitted, got %+v", got)
	}
	if _, ok := got["tt4444444"]; ok {
		t.Fatalf("removed unwatched item should not be emitted, got %+v", got)
	}
}
