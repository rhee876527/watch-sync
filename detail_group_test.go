package main

import (
	"net/http/httptest"
	"testing"
)

func TestAggregateLibraryRow(t *testing.T) {
	t1 := mustT(t, "2026-07-10T20:15:00Z")
	t2 := mustT(t, "2026-07-11T21:00:00Z")
	rows := []LibraryRow{
		{Item: Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(1), Watched: true, WatchedAt: t1, LastPlayedAt: t1}, InJellyfin: true},
		{Item: Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(2)}, InStremio: true, LastError: "boom"},
	}
	sum := aggregateLibraryRow(rows)
	if !sum.InJellyfin || !sum.InStremio {
		t.Fatalf("aggregate should union source presence, got %+v", sum)
	}
	if !sum.Watched {
		t.Fatalf("aggregate should be watched if any episode is, got %+v", sum)
	}
	if !sum.LastPlayedAt.Equal(t2) && !sum.LastPlayedAt.Equal(t1) {
		t.Fatalf("aggregate should keep latest activity, got %v", sum.LastPlayedAt)
	}
	if sum.Season != nil || sum.Episode != nil {
		t.Fatalf("aggregate should clear per-episode season/episode, got %+v", sum)
	}
	if sum.LastError != "" {
		t.Fatalf("aggregate should clear per-episode errors, got %q", sum.LastError)
	}
}

func TestDetailProviderPath(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.UpsertLibrary("jellyfin", []Item{
		{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(1), Title: "Breaking Bad", Watched: true},
		{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(2), Title: "Breaking Bad"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LibraryRowsByProvider("tt0903747"); err != nil {
		t.Fatal(err)
	}
	// A grouped series detail resolves via provider and reports the aggregate.
	sv := NewServer(st, false)
	req := httptest.NewRequest("GET", "/partials/detail?provider=tt0903747", nil)
	data, found, err := sv.detailDataFor(req)
	if err != nil || !found {
		t.Fatalf("detailDataFor provider: found=%v err=%v", found, err)
	}
	if !data.IsGroup || data.GroupCount != 2 || data.GroupWatched != 1 {
		t.Fatalf("group aggregate wrong: IsGroup=%v count=%d watched=%d", data.IsGroup, data.GroupCount, data.GroupWatched)
	}
// The grouped series detail resolves to the same metadata key as the plain
	// series record would — the group path must not change it.
	got := itemMetaKey(data.Row.Item)
	want := itemMetaKey(Item{ProviderID: "tt0903747", Type: Series})
	if got != want {
		t.Fatalf("group meta key=%q, want the shared series key %q", got, want)
	}
}

func TestRebasePoster(t *testing.T) {
	fresh := "http://jf.test/Items/aaa/Images/Primary?api_key=k"
	stale := "http://jf.test/Items/dead/Images/Primary?api_key=k"
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.SetJellyfinPosters([]Item{
		{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(1), PosterURL: fresh},
	})
	sv := &Server{store: st}

	ep := Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(1)}
	rowWith := func(it Item, poster string) LibraryRow {
		it.PosterURL = poster
		return LibraryRow{Item: it}
	}

	// Pull has run and the item is known: the stale stored URL gets the fresh one.
	row := rowWith(ep, stale)
	sv.rebasePoster(&row)
	if row.PosterURL != fresh {
		t.Fatalf("known item: want fresh %q, got %q", fresh, row.PosterURL)
	}

	// Already-fresh poster is untouched.
	row = rowWith(ep, fresh)
	sv.rebasePoster(&row)
	if row.PosterURL != fresh {
		t.Fatalf("fresh item: want %q, got %q", fresh, row.PosterURL)
	}

	// Item absent from the last pull (deleted): fall back to metahub.
	row = rowWith(Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(9)}, stale)
	sv.rebasePoster(&row)
	if want := metahubPoster("tt0903747"); row.PosterURL != want {
		t.Fatalf("deleted item: want metahub %q, got %q", want, row.PosterURL)
	}

	// No poster stored: untouched.
	row = rowWith(ep, "")
	sv.rebasePoster(&row)
	if row.PosterURL != "" {
		t.Fatalf("empty poster: want unchanged, got %q", row.PosterURL)
	}

	// No pull has run yet (snapshot empty): leave the URL alone, do not rebase.
	st2, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	sv2 := &Server{store: st2}
	row = rowWith(ep, stale)
	sv2.rebasePoster(&row)
	if row.PosterURL != stale {
		t.Fatalf("no pull yet: want unchanged %q, got %q", stale, row.PosterURL)
	}
}
