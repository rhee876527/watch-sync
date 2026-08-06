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
