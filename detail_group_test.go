package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
	fresh := "http://jf.test/Items/aaa/Images/Primary?api_key=k&maxWidth=256"
	stale := "http://jf.test/Items/dead/Images/Primary?api_key=k&maxWidth=256"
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
	if row.FallbackPoster != "" {
		t.Fatalf("known item: no tmdb fallback tier expected, got %q", row.FallbackPoster)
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
	if want := "/poster/tmdb?imdb=tt0903747"; row.FallbackPoster != want {
		t.Fatalf("deleted item: want tmdb fallback %q, got %q", want, row.FallbackPoster)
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

func TestEnsurePoster(t *testing.T) {
	sv := &Server{}
	// No stored poster: the row gains the deterministic metahub URL with the
	// lazy TMDB image endpoint as its fallback tier.
	row := LibraryRow{Item: Item{ProviderID: "tt0111161", Type: Movie}}
	sv.ensurePoster(&row)
	if want := metahubPoster("tt0111161"); row.PosterURL != want {
		t.Fatalf("empty poster: want metahub %q, got %q", want, row.PosterURL)
	}
	if want := "/poster/tmdb?imdb=tt0111161"; row.FallbackPoster != want {
		t.Fatalf("empty poster: want tmdb fallback %q, got %q", want, row.FallbackPoster)
	}
	// A row that already carries artwork is left alone, without a fallback tier.
	row = LibraryRow{Item: Item{ProviderID: "tt0111161", Type: Movie, PosterURL: "http://x/p.jpg"}}
	sv.ensurePoster(&row)
	if row.PosterURL != "http://x/p.jpg" || row.FallbackPoster != "" {
		t.Fatalf("non-empty poster should be untouched, got %q / %q", row.PosterURL, row.FallbackPoster)
	}
	// An already-metahub poster is likewise left alone (its TMDB tier, when
	// wanted, comes from the rebase path rather than ensurePoster).
	row = LibraryRow{Item: Item{ProviderID: "tt0111161", Type: Movie, PosterURL: metahubPoster("tt0111161")}}
	sv.ensurePoster(&row)
	if row.PosterURL != metahubPoster("tt0111161") || row.FallbackPoster != "" {
		t.Fatalf("rebase-filled poster should keep its value, got %q / %q", row.PosterURL, row.FallbackPoster)
	}
}

func TestPersistJellyfinPosters(t *testing.T) {
	live := "http://jf.test/Items/live/Images/Primary?api_key=k&maxWidth=256"
	db := filepath.Join(t.TempDir(), "test.db")
	st, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	st.SetJellyfinPosters([]Item{
		{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(1), PosterURL: live},
		{ProviderID: "tt0111161", Type: Movie, PosterURL: "http://jf.test/Items/dead/Images/Primary?api_key=k&maxWidth=256"},
	})
	// A later pull drops one item; the snapshot must obey that deletion.
	st.SetJellyfinPosters([]Item{
		{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(1), PosterURL: live},
	})
	st.Close()

	// A reopened process keeps the last pull's snapshot armed from the first render.
	st2, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	got, pulled := st2.JellyfinPosters()
	if !pulled {
		t.Fatal("reopened store should have the poster snapshot armed")
	}
	if got["episode:tt0903747:1:1"] != live {
		t.Fatalf("live item lost across reopen: %+v", got)
	}
	if _, ok := got["movie:tt0111161"]; ok {
		t.Fatalf("deleted item must stay dropped after reopen: %+v", got)
	}

	// A brand-new store has never pulled: snapshot stays unarmed.
	st3, err := OpenStore(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st3.Close()
	if _, pulled := st3.JellyfinPosters(); pulled {
		t.Fatal("fresh store should report no jellyfin pull yet")
	}
}

func TestTmdbPosterFallback(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sv := &Server{store: st}

	// Non-IMDb id: rejected without touching any source.
	rec := httptest.NewRecorder()
	sv.tmdbPosterFallback(rec, httptest.NewRequest("GET", "/poster/tmdb?imdb=abc", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid imdb: want 400, got %d", rec.Code)
	}

	// Cached TMDB URL: served as a redirect, no network beyond the cache.
	const img = "https://image.tmdb.org/t/p/w500/a.jpg"
	_ = st.SetCache(string(KindTMDbPoster), "tt0000001", []byte(img))
	rec = httptest.NewRecorder()
	sv.tmdbPosterFallback(rec, httptest.NewRequest("GET", "/poster/tmdb?imdb=tt0000001", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("cached poster: want 302, got %d", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != img {
		t.Fatalf("cached poster: want redirect %q, got %q", img, got)
	}

	// Absent from cache and no TMDB key configured: the lookup fails into a
	// not-found so the client's image loader gives up cleanly.
	prev := tmdbKey()
	SetTMDBKey("")
	rec = httptest.NewRecorder()
	sv.tmdbPosterFallback(rec, httptest.NewRequest("GET", "/poster/tmdb?imdb=tt0000002", nil))
	SetTMDBKey(prev)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("uncached/no-key poster: want 404, got %d", rec.Code)
	}
}
