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

func testClients(st *Store, fn func(string) (Service, bool)) *Engine {
	return &Engine{Store: st, Services: func(*Store) func(string) (Service, bool) {
		return fn
	}}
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
	eng := testClients(st, func(name string) (Service, bool) {
		if f, ok := fakes[name]; ok {
			return f, true
		}
		return nil, false
	})
	return eng, fakes
}

func TestRunMergesProvenance(t *testing.T) {
	eng, _ := testEngine(t)
	res := eng.Run(context.Background(), false)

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

// A dry run previews the pull/push cycle against an isolated clone; it must
// not write library rows or ledger baselines to the live store.
func TestDryRunDoesNotChangeStore(t *testing.T) {
	eng, _ := testEngine(t)
	res := eng.Run(context.Background(), true)
	if res.Pulled != 3 {
		t.Fatalf("pulled=%d, want 3", res.Pulled)
	}

	rows, err := eng.Store.ListLibrary("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("dry run wrote %d library rows, want 0", len(rows))
	}
	ledger, err := eng.Store.SyncedKeys("stremio")
	if err != nil {
		t.Fatal(err)
	}
	if len(ledger) != 0 {
		t.Fatalf("dry run wrote %d ledger rows, want 0", len(ledger))
	}
}

// writingSvc simulates a service whose Pull persists state through its Store
// reference (like Stremio's per-series baseline), so a dry run must build its
// clients against the clone, not just swap the engine's store.
type writingSvc struct {
	name  string
	store *Store
}

func (s *writingSvc) Name() string                            { return s.name }
func (s *writingSvc) Configured() bool                        { return true }
func (s *writingSvc) MarkWatched(context.Context, Item) error { return nil }
func (s *writingSvc) WriteProgress(context.Context, Item) error {
	return nil
}
func (s *writingSvc) Pull(context.Context) ([]Item, error) {
	if err := s.store.SetSetting("_pull_write", true); err != nil {
		return nil, err
	}
	return nil, nil
}

func TestDryRunBuildsClientsForCloneStore(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	var builtFor *Store
	eng := &Engine{Store: st, Services: func(s *Store) func(string) (Service, bool) {
		builtFor = s
		return func(name string) (Service, bool) {
			if name == "stremio" {
				return &writingSvc{name: name, store: s}, true
			}
			return nil, false
		}
	}}

	eng.Run(context.Background(), true)
	if builtFor == nil || builtFor == st {
		t.Fatal("dry run built clients for the live store, not the clone")
	}
	if _, ok, err := st.GetSetting("_pull_write"); err != nil {
		t.Fatal(err)
	} else if ok {
		t.Fatal("dry run let a client write to the live store")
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

// A dry run must preview the same would-push set as a real run while leaving
// the live library on its old state.
func TestDryRunPreviewsWouldPushWithoutWritingLibrary(t *testing.T) {
	eng, fakes := testEngine(t)
	eng.Run(context.Background(), false)

	fakes["jellyfin"].items[0].Watched = true
	fakes["jellyfin"].items[0].WatchedAt = mustT(t, "2026-01-02T00:00:00Z")
	fakes["jellyfin"].items[0].LastPlayedAt = mustT(t, "2026-01-02T00:00:00Z")

	dry := eng.Run(context.Background(), true)
	if !dry.DryRun {
		t.Fatal("DryRun flag not set")
	}
	if dry.Pushed != 0 {
		t.Fatalf("dry pushed=%d, want 0", dry.Pushed)
	}
	if len(dry.PushedList) == 0 {
		t.Fatal("dry run should preview at least one would-push")
	}

	rows, err := eng.Store.ListLibrary("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ProviderID == "tt1234567" {
			if !r.LastPlayedAt.Equal(mustT(t, "2026-01-01T12:00:00Z")) {
				t.Fatalf("dry run wrote library played_at=%s", r.LastPlayedAt)
			}
			break
		}
	}

	real := eng.Run(context.Background(), false)
	if real.Pushed != len(dry.PushedList) {
		t.Fatalf("real pushed=%d, dry would-push=%d", real.Pushed, len(dry.PushedList))
	}
}

// TestRunTreatsNotInLibraryAsOptimisticSkip verifies that a push to a target
// whose library lacks the item resolves to ErrNotInLibrary and is optimistically
// skipped (resolution "absent"), never counted as a failure or retried. The
// target's own pull reports the item as unwatched, so the sync-guard lets the
// write through and it surfaces the missing-item case.
func TestRunTreatsNotInLibraryAsOptimisticSkip(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	// Jellyfin is the source (reports the movie watched); Stremio is the
	// absent target: its pull has the item dimmed (not watched) and any
	// write to it fails with ErrNotInLibrary.
	fakes := map[string]*fakeSvc{
		"jellyfin": {
			name: "jellyfin",
			items: []Item{
				{ProviderID: "tt1234567", Type: Movie, Title: "A Movie", Watched: true,
					WatchedAt: mustT(t, "2026-01-01T12:00:00Z"), LastPlayedAt: mustT(t, "2026-01-01T12:00:00Z")},
			},
		},
		"stremio": {
			name: "stremio",
			items: []Item{
				{ProviderID: "tt1234567", Type: Movie, Title: "A Movie", Watched: false},
			},
		},
	}
	eng := testClients(st, func(name string) (Service, bool) {
		switch name {
		case "jellyfin":
			return fakes["jellyfin"], true
		case "stremio":
			return &absentSvc{fakeSvc{name: "stremio", items: fakes["stremio"].items}}, true
		}
		return nil, false
	})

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
	ledger, err := eng.Store.SyncedKeys("stremio")
	if err != nil {
		t.Fatal(err)
	}
	row := ledger["stremio:movie:tt1234567"]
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

// recSvc records the watched values it receives from MarkWatched, so tests
// can assert that an unwatch was actually mirrored to a target.
type recSvc struct {
	fakeSvc
	unwatched []string
	watched   []string
}

func (r *recSvc) MarkWatched(ctx context.Context, it Item) error {
	if it.Watched {
		r.watched = append(r.watched, it.Key())
	} else {
		r.unwatched = append(r.unwatched, it.Key())
	}
	return nil
}

// TestRunMirrorsFreshUnwatchToOtherSource verifies the fresh-data-wins rule:
// when Stremio's fresh pull flips an item watched→unwatched (compared to its
// own stored column), the engine pushes that unwatch to Jellyfin — regardless
// of what Jellyfin reports.
func TestRunMirrorsFreshUnwatchToOtherSource(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	movie := func(watched bool) Item {
		return Item{ProviderID: "tt1234567", Type: Movie, Title: "A Movie", Watched: watched,
			WatchedAt: mustT(t, "2026-01-01T12:00:00Z"), LastPlayedAt: mustT(t, "2026-01-01T12:00:00Z")}
	}
	stremio := &fakeSvc{name: "stremio", items: []Item{movie(true)}}
	jellyfin := &recSvc{fakeSvc: fakeSvc{name: "jellyfin", items: []Item{movie(true)}}}
	eng := testClients(st, func(name string) (Service, bool) {
		switch name {
		case "stremio":
			return stremio, true
		case "jellyfin":
			return jellyfin, true
		}
		return nil, false
	})

	// Run 1: everything watched → baselines, nothing pushed.
	if res := eng.Run(context.Background(), false); res.Pushed != 0 {
		t.Fatalf("first run pushed=%d, want 0 (baseline only)", res.Pushed)
	}

	// Stremio now reports the movie unwatched — a fresh watched→unwatched flip.
	// Jellyfin still reports it watched.
	stremio.items = []Item{movie(false)}

	res := eng.Run(context.Background(), false)
	if res.Pushed != 1 {
		t.Fatalf("expected exactly one unwatch push, got %+v", res.Lines)
	}
	if len(jellyfin.unwatched) != 1 || jellyfin.unwatched[0] != "movie:tt1234567" {
		t.Fatalf("jellyfin should have received the unwatch, got unwatched=%v watched=%v",
			jellyfin.unwatched, jellyfin.watched)
	}
	if len(jellyfin.watched) != 0 {
		t.Fatalf("jellyfin should not be re-watched, got %v", jellyfin.watched)
	}
	// Ledger records the mirrored unwatch as resolved and unwatched.
	ledger, _ := eng.Store.SyncedKeys("jellyfin")
	row := ledger["jellyfin:movie:tt1234567"]
	if row.LastResolution != "source" {
		t.Fatalf("resolution=%q, want source", row.LastResolution)
	}
	if *row.SrcWatched != 0 {
		t.Fatalf("baseline src_watched=%d, want 0 (mirrored unwatch)", *row.SrcWatched)
	}

	// A third identical run must not re-push or re-watch: the flip is gone
	// (both sources now report unwatched consistently) and the guard absorbs
	// Jellyfin's own watched-column lingering date.
	jellyfin.watched = nil
	jellyfin.unwatched = nil
	res3 := eng.Run(context.Background(), false)
	if res3.Pushed != 0 {
		t.Fatalf("third run pushed=%d, want 0 (no loop)", res3.Pushed)
	}
	if len(jellyfin.unwatched) != 0 || len(jellyfin.watched) != 0 {
		t.Fatalf("third run must not write to jellyfin, got unwatched=%v watched=%v",
			jellyfin.unwatched, jellyfin.watched)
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

// TestEngine_PushSkipsWhenTargetAlreadyHasState verifies the sync-guard
// (fix-watch-date-loop.md §4): when the target's own library already reports
// the item as watched, a source-only timestamp change must not trigger a
// push — the write is skipped silently (no log line), and the current
// fingerprint becomes the new baseline (resolution "target").
func TestEngine_PushSkipsWhenTargetAlreadyHasState(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	// Both sources already report the movie watched; Stremio is the push
	// target and already has the state.
	fakes := map[string]*fakeSvc{
		"jellyfin": {
			name: "jellyfin",
			items: []Item{
				{ProviderID: "tt1234567", Type: Movie, Title: "A Movie", Watched: true,
					WatchedAt: mustT(t, "2026-01-01T12:00:00Z"), LastPlayedAt: mustT(t, "2026-01-01T12:00:00Z")},
			},
		},
		"stremio": {
			name: "stremio",
			items: []Item{
				{ProviderID: "tt1234567", Type: Movie, Title: "A Movie", Watched: true,
					WatchedAt: mustT(t, "2026-01-01T12:00:00Z"), LastPlayedAt: mustT(t, "2026-01-01T12:00:00Z")},
			},
		},
	}
	eng := testClients(st, func(name string) (Service, bool) {
		if f, ok := fakes[name]; ok {
			return f, true
		}
		return nil, false
	})

	// First run: baseline recorded for both targets, nothing pushed.
	if res := eng.Run(context.Background(), false); res.Pushed != 0 {
		t.Fatalf("first run pushed=%d, want 0 (baseline only)", res.Pushed)
	}

	// The source's timestamp moves forward — the only fingerprint change.
	fakes["jellyfin"].items[0].WatchedAt = mustT(t, "2026-01-02T00:00:00Z")
	fakes["jellyfin"].items[0].LastPlayedAt = mustT(t, "2026-01-02T00:00:00Z")

	res := eng.Run(context.Background(), false)
	if res.Pushed != 0 {
		t.Fatalf("second run pushed=%d, want 0 (target already has state)", res.Pushed)
	}
	if res.Failed != 0 {
		t.Fatalf("failed=%d, want 0", res.Failed)
	}
	if res.Skipped == 0 {
		t.Fatalf("skipped=%d, want > 0", res.Skipped)
	}
	for _, l := range res.Lines {
		if strings.Contains(l, "unchanged") {
			t.Fatalf("unchanged items must not emit log lines, got %q", l)
		}
	}

	// The guard records the new fingerprint as the baseline with resolution
	// "target" — so a third run sees no change at all.
	ledger, _ := eng.Store.SyncedKeys("stremio")
	row := ledger["stremio:movie:tt1234567"]
	if row.LastResolution != "target" {
		t.Fatalf("resolution=%q, want target", row.LastResolution)
	}
	if *row.SrcWatched != 1 {
		t.Fatalf("baseline src_watched=%d, want 1", *row.SrcWatched)
	}
	if row.SrcPlayedAt != "2026-01-02T00:00:00Z" {
		t.Fatalf("baseline src_played_at=%q, want the moved source date", row.SrcPlayedAt)
	}

	if res3 := eng.Run(context.Background(), false); res3.Pushed != 0 {
		t.Fatalf("third run pushed=%d, want 0", res3.Pushed)
	}
}

func TestRunKeepsWatchedRowsAfterSourceDeletion(t *testing.T) {
	eng, fakes := testEngine(t)
	eng.Run(context.Background(), false)

	// Jellyfin drops the movie from its library entirely.
	fakes["jellyfin"].items = []Item{}
	eng.Run(context.Background(), false)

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
	eng := testClients(st, func(name string) (Service, bool) {
		if name == "stremio" {
			return stremio, true
		}
		return nil, false
	})

	eng.Run(context.Background(), false)
	if res := eng.Run(context.Background(), false); res.Pulled != 1 {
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
