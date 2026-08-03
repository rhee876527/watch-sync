package main

import (
	"context"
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

func iptr(n int) *int { return &n }

func mustT(t *testing.T, s string) time.Time {
	t.Helper()
	tt, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return tt
}
