package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

type fakeSvc struct {
	name  string
	items []Item
}

func (f *fakeSvc) Name() string     { return f.name }
func (f *fakeSvc) Configured() bool { return true }
func (f *fakeSvc) Pull(ctx context.Context) ([]Item, error) {
	return f.items, nil
}
func (f *fakeSvc) MarkWatched(ctx context.Context, it Item) error { return nil }
func (f *fakeSvc) WriteProgress(ctx context.Context, it Item) error {
	return nil
}

// absentSvc simulates a target whose library lacks every item being pushed.
type absentSvc struct{ fakeSvc }

func (a *absentSvc) MarkWatched(ctx context.Context, it Item) error { return ErrNotInLibrary }
func (a *absentSvc) WriteProgress(ctx context.Context, it Item) error {
	return ErrNotInLibrary
}

func testEngine(t *testing.T) (*Engine, map[string]*fakeSvc) {
	t.Helper()
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fakes := map[string]*fakeSvc{
		"jellyfin": {
			name: "jellyfin",
			items: []Item{
				{ProviderID: "tt1234567", Type: Movie, Title: "A Movie", Watched: true,
					WatchedAt: mustT(t, "2026-01-01T12:00:00Z"), LastPlayedAt: mustT(t, "2026-01-01T12:00:00Z")},
				{ProviderID: "tt0903747", Type: Series, Title: "A Series", Watched: false,
					Season: iptr(1), Episode: iptr(1)},
			},
		},
		"stremio": {
			name: "stremio",
			items: []Item{
				{ProviderID: "tt1234567", Type: Movie, Title: "A Movie", Watched: false},
			},
		},
	}
	eng := &Engine{Store: st}
	eng.Client = func(name string) (Service, bool) {
		if f, ok := fakes[name]; ok {
			return f, true
		}
		return nil, false
	}
	return eng, fakes
}

func TestRunMergesProvenance(t *testing.T) {
	eng, _ := testEngine(t)
	res := eng.Run(context.Background(), true)

	if res.Pulled != 3 {
		t.Fatalf("pulled=%d, want 3", res.Pulled)
	}
	rows, err := eng.Store.ListLibrary("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("merged rows=%d, want 2", len(rows))
	}
	// Provenance: jellyfin pulled first, stremio second → stremio overwrites
	// the watched flag for the movie (last writer wins per-source column).
	for _, r := range rows {
		switch r.ProviderID {
		case "tt1234567":
			if !r.InJellyfin || !r.InStremio {
				t.Fatalf("movie should be in both, got %+v", r)
			}
		case "tt0903747":
			if !r.InJellyfin || r.InStremio {
				t.Fatalf("series should be jellyfin-only, got %+v", r)
			}
		}
	}
}

func TestRunRecordsBaselineWithoutPushing(t *testing.T) {
	eng, _ := testEngine(t)
	res := eng.Run(context.Background(), false)

	if res.Pushed != 0 {
		t.Fatalf("first run pushed=%d, want 0 (baseline only)", res.Pushed)
	}
	ledger, err := eng.Store.SyncedKeys("stremio")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ledger["stremio:movie:tt1234567"]; !ok {
		t.Fatalf("baseline not recorded for movie")
	}
}

func TestRunPushesAfterChange(t *testing.T) {
	eng, fakes := testEngine(t)
	eng.Run(context.Background(), false)

	// The Jellyfin source now reports the movie as watched later — a
	// fingerprint change that must trigger a forward-only sync push.
	fakes["jellyfin"].items[0].Watched = true
	fakes["jellyfin"].items[0].WatchedAt = mustT(t, "2026-01-02T00:00:00Z")
	fakes["jellyfin"].items[0].LastPlayedAt = mustT(t, "2026-01-02T00:00:00Z")

	res := eng.Run(context.Background(), false)
	if res.Pushed == 0 {
		t.Fatalf("expected a push after fingerprint change, got %+v", res)
	}
	ledger, _ := eng.Store.SyncedKeys("stremio")
	row := ledger["stremio:movie:tt1234567"]
	if row.LastResolution != "source" {
		t.Fatalf("resolution=%q, want source", row.LastResolution)
	}
	if *row.SrcWatched != 1 {
		t.Fatalf("baseline updated src_watched=%d, want 1", *row.SrcWatched)
	}
}

func TestRunTreatsNotInLibraryAsOptimisticSkip(t *testing.T) {
	eng, fakes := testEngine(t)
	// Only jellyfin's service exists; its library lacks the items, so any
	// push to it resolves to ErrNotInLibrary and is optimistically skipped.
	eng.Client = func(name string) (Service, bool) {
		if name == "jellyfin" {
			return &absentSvc{fakeSvc{name: "jellyfin", items: fakes["jellyfin"].items}}, true
		}
		return nil, false
	}

	// First run records a baseline; then the movie moves later, which
	// triggers a push the second run — optimistically skipped, not failed.
	eng.Run(context.Background(), false)
	fakes["jellyfin"].items[0].WatchedAt = mustT(t, "2026-01-02T00:00:00Z")
	fakes["jellyfin"].items[0].LastPlayedAt = mustT(t, "2026-01-02T00:00:00Z")
	res := eng.Run(context.Background(), false)

	if res.Failed != 0 {
		t.Fatalf("failed=%d, want 0", res.Failed)
	}
	if res.Pushed != 0 {
		t.Fatalf("pushed=%d, want 0 (optimistic skip)", res.Pushed)
	}
	if res.Skipped == 0 {
		t.Fatalf("skipped=%d, want > 0", res.Skipped)
	}
	for _, l := range res.Lines {
		if strings.HasPrefix(l, "✗") {
			t.Fatalf("optimistic skip must be silent, got line: %q", l)
		}
	}

	// Ledger records the skip as an optimistic resolution, never retried.
	ledger, err := eng.Store.SyncedKeys("jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	row := ledger["jellyfin:movie:tt1234567"]
	if row.LastResolution != "absent" {
		t.Fatalf("resolution=%q, want absent", row.LastResolution)
	}
	if row.LastError != "" {
		t.Fatalf("LastError=%q, want empty", row.LastError)
	}
	if row.Retries != 0 {
		t.Fatalf("retries=%d, want 0", row.Retries)
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	eng, _ := testEngine(t)
	if err := eng.Store.SetSetting("jellyfin.push", true); err != nil {
		t.Fatal(err)
	}
	if err := eng.Store.SetSetting("interval", 300); err != nil {
		t.Fatal(err)
	}
	v, ok, err := eng.Store.GetSetting("interval")
	if err != nil || !ok {
		t.Fatal("interval missing")
	}
	var n int
	if err := unmarshal(v, &n); err != nil || n != 300 {
		t.Fatalf("interval=%v want 300", n)
	}
}

// TestRunKeepsWatchedRowsAfterSourceDeletion verifies that deleting an item
// from a source's library no longer removes it from ours: the snapshot is a
// history archive, not a mirror.
func TestRunKeepsWatchedRowsAfterSourceDeletion(t *testing.T) {
	eng, fakes := testEngine(t)
	eng.Run(context.Background(), true)

	// Jellyfin drops the movie from its library entirely.
	fakes["jellyfin"].items = []Item{}
	eng.Run(context.Background(), true)

	rows, err := eng.Store.ListLibrary("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows after source deletion=%d, want 2 (nothing pruned)", len(rows))
	}
	var movie *LibraryRow
	for i := range rows {
		if rows[i].ProviderID == "tt1234567" {
			movie = &rows[i]
		}
	}
	if movie == nil {
		t.Fatal("watched movie vanished after source deletion")
	}
	if !movie.InJellyfin || !movie.Watched {
		t.Fatalf("watched movie provenance lost after deletion: %+v", *movie)
	}
}

// TestRunDoesNotPruneStremioUnwatchedRow confirms that an item present in the
// Stremio library but not yet watched survives a run (dimmed, never pruned).
func TestRunDoesNotPruneStremioUnwatchedRow(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	stremio := &fakeSvc{name: "stremio", items: []Item{
		{ProviderID: "tt1234567", Type: Movie, Title: "A Movie", Watched: false},
	}}
	eng := &Engine{Store: st}
	eng.Client = func(name string) (Service, bool) {
		if name == "stremio" {
			return stremio, true
		}
		return nil, false
	}

	eng.Run(context.Background(), true)
	if res := eng.Run(context.Background(), true); res.Pulled != 1 {
		t.Fatalf("pulled=%d, want 1", res.Pulled)
	}

	rows, err := eng.Store.ListLibrary("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var movie LibraryRow
	found := false
	for _, rr := range rows {
		if rr.ProviderID == "tt1234567" {
			movie = rr
			found = true
		}
	}
	if !found {
		t.Fatal("unwatched Stremio row was pruned")
	}
	if movie.Watched {
		t.Fatalf("movie should stay unwatched (dim), got %+v", movie)
	}
	if !movie.InStremio {
		t.Fatalf("movie should still be in Stremio, got %+v", movie)
	}
}

func iptr(n int) *int { return &n }

func mustT(t *testing.T, s string) time.Time {
	t.Helper()
	tt, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return tt
}
