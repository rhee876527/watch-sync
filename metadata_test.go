package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func mustOpen(t *testing.T) *Store {
	t.Helper()
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func testCinemetaServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	old := cinemetaAPI
	srv := httptest.NewServer(handler)
	cinemetaAPI = srv.URL
	t.Cleanup(func() {
		srv.Close()
		cinemetaAPI = old
	})
}

func testTVmazeServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	old := tvmazeAPI
	srv := httptest.NewServer(handler)
	tvmazeAPI = srv.URL
	t.Cleanup(func() {
		srv.Close()
		tvmazeAPI = old
	})
}

func testWikidataServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	old := wikidataQueryAPI
	srv := httptest.NewServer(handler)
	wikidataQueryAPI = srv.URL
	t.Cleanup(func() {
		srv.Close()
		wikidataQueryAPI = old
	})
}

func testAgregarrServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	old := agregarrAPI
	srv := httptest.NewServer(handler)
	agregarrAPI = srv.URL
	t.Cleanup(func() {
		srv.Close()
		agregarrAPI = old
	})
}

func TestFetchCinemeta(t *testing.T) {
	testCinemetaServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/meta/movie/tt0111161.json" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"meta":{"id":"tt0111161","name":"The Shawshank Redemption","type":"movie",
			"description":"Two imprisoned men bond over a number of years.",
			"releaseInfo":"1994","imdbRating":"9.3","runtime":"2h 22min",
			"genres":["Drama"],"poster":"https://x/p.jpg","background":"https://x/b.jpg",
			"cast":["Tim Robbins","Morgan Freeman"],"director":["Frank Darabont"]}}`))
	})
	m, err := fetchCinemeta(context.Background(), "movie", "tt0111161")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if m.Name != "The Shawshank Redemption" || m.ReleaseInfo != "1994" || m.ImdbRating != "9.3" {
		t.Fatalf("unexpected meta: %+v", m)
	}
	if len(m.Cast) != 2 || m.Cast[0] != "Tim Robbins" {
		t.Fatalf("cast not flattened: %v", m.Cast)
	}
	if len(m.Genres) != 1 || m.Genres[0] != "Drama" {
		t.Fatalf("genres: %v", m.Genres)
	}
}

func TestCachedMetaUsesFreshCache(t *testing.T) {
	st := mustOpen(t)
	defer st.Close()
	calls := 0
	testCinemetaServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"meta":{"id":"tt0111161","name":"Live","type":"movie"}}`))
	})
	testAgregarrServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"imdbId":"tt0111161","rating":null,"votes":null}]`))
	})
	it := Item{ProviderID: "tt0111161", Type: Movie}

	if _, err := cachedMeta(context.Background(), st, it); err != nil {
		t.Fatalf("first: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 live fetch, got %d", calls)
	}
	// Fresh cache (fetched just now) → no second fetch.
	if _, err := cachedMeta(context.Background(), st, it); err != nil {
		t.Fatalf("second: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected no second live fetch, got %d", calls)
	}
}

func TestCachedMetaFallsBackToStale(t *testing.T) {
	st := mustOpen(t)
	defer st.Close()
	oldCine, oldWiki := cinemetaAPI, wikidataQueryAPI
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", 500)
	}))
	cinemetaAPI = down.URL
	wikidataQueryAPI = down.URL // movies skip TVmaze but hit Wikidata
	defer func() { down.Close(); cinemetaAPI, wikidataQueryAPI = oldCine, oldWiki }()

	// Insert a stale cache entry directly (1 day + 1s old).
	stale := CinMeta{ID: "tt0068646", Name: "The Godfather", ReleaseInfo: "1972"}
	if err := st.SetMeta(itemMetaKey(Item{ProviderID: "tt0068646", Type: Movie}), stale); err != nil {
		t.Fatalf("seed cache: %v", err)
	}
	// Backdate fetched_at so the entry is stale.
	_, _ = st.db.Exec(`UPDATE cache SET fetched_at = ? WHERE kind = 'meta' AND cache_key = 'movie:tt0068646'`,
		time.Now().Add(-25*time.Hour).UTC().Format(time.RFC3339))

	m, err := cachedMeta(context.Background(), st, Item{ProviderID: "tt0068646", Type: Movie})
	if err != nil {
		t.Fatalf("expected stale fallback, got err %v", err)
	}
	if m.Name != "The Godfather" {
		t.Fatalf("expected stale meta, got %+v", m)
	}
}

func TestFetchTVmaze(t *testing.T) {
	testTVmazeServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lookup/shows":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":169,"name":"Breaking Bad","summary":"<p><b>Breaking Bad</b> follows Walter White.</p>",
				"genres":["Drama","Crime","Thriller"],"premiered":"2008-01-20","ended":"2013-09-29",
				"rating":{"average":9.3},"image":{"medium":"https://tvmaze.com/m.jpg","original":"https://tvmaze.com/o.jpg"}}`))
		case "/shows/169/cast":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"person":{"name":"Bryan Cranston"}},{"person":{"name":"Aaron Paul"}}]`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.Error(w, "not found", 404)
		}
	})
	m, err := fetchTVmaze(context.Background(), "tt0903747")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if m.Name != "Breaking Bad" {
		t.Fatalf("name: %+v", m)
	}
	if m.Description != "Breaking Bad follows Walter White." {
		t.Fatalf("description not stripped: %q", m.Description)
	}
	if m.ReleaseInfo != "2008-2013" || m.ImdbRating != "9.3" {
		t.Fatalf("release/rating: %+v", m)
	}
	if m.Poster != "https://tvmaze.com/m.jpg" {
		t.Fatalf("poster: %q", m.Poster)
	}
	if len(m.Cast) != 2 || m.Cast[0] != "Bryan Cranston" {
		t.Fatalf("cast: %v", m.Cast)
	}
}

func TestFetchWikidata(t *testing.T) {
	testWikidataServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sparql" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"head":{"vars":["itemLabel","desc","releasedate","runtime","runtimeUnit","poster","genres","cast"]},
			"results":{"bindings":[{
			"item":{"type":"uri","value":"http://www.wikidata.org/entity/Q1378"},
			"itemLabel":{"type":"literal","value":"The Shawshank Redemption"},
			"desc":{"type":"literal","value":"1994 film by Frank Darabont"},
			"releasedate":{"type":"literal","value":"1994-09-23"},
			"runtime":{"type":"literal","value":"142"},
			"runtimeUnit":{"type":"uri","value":"http://www.wikidata.org/entity/Q7727"},
			"poster":{"type":"uri","value":"http://commons.wikimedia.org/wiki/Special:FilePath/The_Shawshank_Redemption_poster.jpg"},
			"genres":{"type":"literal","value":"Drama|Crime film"},
			"cast":{"type":"literal","value":"Tim Robbins|Morgan Freeman|Bob Gunton"}}]}}`))
	})
	m, err := fetchWikidata(context.Background(), "movie", "tt0111161")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if m.Name != "The Shawshank Redemption" {
		t.Fatalf("name: %+v", m)
	}
	if m.ReleaseInfo != "1994" || m.Runtime != "2h 22m" {
		t.Fatalf("release/runtime: %+v", m)
	}
	if len(m.Genres) != 2 || m.Genres[0] != "Drama" {
		t.Fatalf("genres: %v", m.Genres)
	}
	if len(m.Cast) != 3 || m.Cast[0] != "Tim Robbins" {
		t.Fatalf("cast: %v", m.Cast)
	}
	// Wikidata never supplies a poster (P18 is unreliable: graffiti shots,
	// logos, double-escaped URLs). The UI falls back to the metahub URL.
	if m.Poster != "" {
		t.Fatalf("expected empty poster from Wikidata, got %q", m.Poster)
	}
}

func TestCachedMetaFallsBackToTVmaze(t *testing.T) {
	st := mustOpen(t)
	defer st.Close()
	testCinemetaServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", 500)
	})
	testTVmazeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":169,"name":"Breaking Bad","premiered":"2008-01-20","ended":"2013-09-29"}`))
	})
	testAgregarrServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"imdbId":"tt0903747","rating":8.9,"votes":1200000}]`))
	})
	it := Item{ProviderID: "tt0903747", Type: Episode}
	m, err := cachedMeta(context.Background(), st, it)
	if err != nil {
		t.Fatalf("expected tvmaze fallback, got %v", err)
	}
	if m.Name != "Breaking Bad" {
		t.Fatalf("expected tvmaze meta, got %+v", m)
	}
	// TVmaze supplied no rating, so the chain should have filled it from agregarr.
	if m.ImdbRating != "8.9" {
		t.Fatalf("expected agregarr rating fill, got %q", m.ImdbRating)
	}
	// Fallback result is cached, so a second call doesn't refetch.
	m, err = cachedMeta(context.Background(), st, it)
	if err != nil || m.Name != "Breaking Bad" {
		t.Fatalf("cached fallback: %v %+v", err, m)
	}
}

func TestCachedMetaFallsBackToWikidata(t *testing.T) {
	st := mustOpen(t)
	defer st.Close()
	testCinemetaServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", 500)
	})
	testWikidataServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"head":{"vars":["itemLabel"]},
			"results":{"bindings":[{"itemLabel":{"type":"literal","value":"For a Few Dollars More"}}]}}`))
	})
	testAgregarrServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"imdbId":"tt0059578","rating":7.5,"votes":90000}]`))
	})
	m, err := cachedMeta(context.Background(), st, Item{ProviderID: "tt0059578", Type: Movie})
	if err != nil {
		t.Fatalf("expected wikidata fallback, got %v", err)
	}
	if m.Name != "For a Few Dollars More" {
		t.Fatalf("expected wikidata meta, got %+v", m)
	}
	if m.ImdbRating != "7.5" {
		t.Fatalf("expected agregarr rating fill, got %q", m.ImdbRating)
	}
}

func TestFetchAgregarrRating(t *testing.T) {
	testAgregarrServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ratings" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if got := r.URL.Query().Get("id"); got != "tt0111161" {
			t.Errorf("unexpected id %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"imdbId":"tt0111161","rating":9.3,"votes":2800000}]`))
	})
	r, err := fetchAgregarrRating(context.Background(), "tt0111161")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if r != "9.3" {
		t.Fatalf("rating: %q", r)
	}
}

func TestFetchAgregarrRatingNull(t *testing.T) {
	testAgregarrServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"imdbId":"tt9999999","rating":null,"votes":null}]`))
	})
	if _, err := fetchAgregarrRating(context.Background(), "tt9999999"); err == nil {
		t.Fatal("expected error for null rating")
	}
}

func TestFormatRuntime(t *testing.T) {
	cases := []struct {
		value, unit string
		want        string
	}{
		{"142", "http://www.wikidata.org/entity/Q7727", "2h 22m"},   // minutes
		{"8520", "http://www.wikidata.org/entity/Q11574", "2h 22m"}, // seconds
		{"2", "http://www.wikidata.org/entity/Q25235", "2h 00m"},    // hours
		{"45", "http://www.wikidata.org/entity/Q7727", "0h 45m"},
		{"142", "", ""}, // unit unknown
		{"142", "http://www.wikidata.org/entity/Q99999", ""}, // unsupported unit
		{"abc", "http://www.wikidata.org/entity/Q7727", ""},
		{"0", "http://www.wikidata.org/entity/Q7727", ""},
	}
	for _, c := range cases {
		if got := formatRuntime(c.value, c.unit); got != c.want {
			t.Errorf("formatRuntime(%q, %q) = %q, want %q", c.value, c.unit, got, c.want)
		}
	}
}

func TestFetchWikidataCreator(t *testing.T) {
	testWikidataServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sparql" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"head":{"vars":["creators"]},
			"results":{"bindings":[{
			"creators":{"type":"literal","value":"Vince Gilligan|Peter Gould"}}]}}`))
	})
	creators, err := fetchWikidataCreator(context.Background(), "tt0903747")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(creators) != 2 || creators[0] != "Vince Gilligan" || creators[1] != "Peter Gould" {
		t.Fatalf("creators: %v", creators)
	}
}

func TestFetchCinemetaArrayForm(t *testing.T) {
	testCinemetaServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"meta":[{"id":"tt0111161","name":"Array Form","type":"movie"}]}`))
	})
	m, err := fetchCinemeta(context.Background(), "movie", "tt0111161")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if m.Name != "Array Form" {
		t.Fatalf("array form not handled: %+v", m)
	}
}

func TestFetchCinemetaCastObjectForm(t *testing.T) {
	testCinemetaServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"meta":{"id":"tt0111161","name":"Object Cast","type":"movie",
			"cast":[{"name":"Tim Robbins"},{"name":"Morgan Freeman"}]}}`))
	})
	m, err := fetchCinemeta(context.Background(), "movie", "tt0111161")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(m.Cast) != 2 || m.Cast[0] != "Tim Robbins" {
		t.Fatalf("object cast not flattened: %v", m.Cast)
	}
}

func TestMergeTVmazeCast(t *testing.T) {
	// Cinemeta yields a thin cast (3) for a series; TVmaze supplies the full
	// regular cast. fetchMetadata should merge the two, TVmaze order following
	// Cinemeta's, with no duplicates. Movies skip the merge entirely.
	testCinemetaServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"meta":{"id":"tt0944947","name":"Game of Thrones","type":"series",
			"cast":["Emilia Clarke","Peter Dinklage","Kit Harington"]}}`))
	})
	testTVmazeServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lookup/shows":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":82,"name":"Game of Thrones"}`))
		case "/shows/82/cast":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"person":{"name":"Peter Dinklage"}},
				{"person":{"name":"Sophie Turner"}},{"person":{"name":"Kit Harington"}}]`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.Error(w, "not found", 404)
		}
	})
	testWikidataServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"head":{"vars":["creators"]},
			"results":{"bindings":[{"creators":{"type":"literal","value":"David Benioff"}}]}}`))
	})
	testAgregarrServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"imdbId":"tt0944947","rating":8.9,"votes":1200000}]`))
	})

	m, err := fetchMetadata(context.Background(), Item{ProviderID: "tt0944947", Type: Series})
	if err != nil {
		t.Fatalf("fetchMetadata: %v", err)
	}
	want := []string{"Emilia Clarke", "Peter Dinklage", "Kit Harington", "Sophie Turner"}
	if len(m.Cast) != len(want) {
		t.Fatalf("merged cast = %v, want %v", m.Cast, want)
	}
	for i := range want {
		if m.Cast[i] != want[i] {
			t.Fatalf("merged cast[%d] = %q, want %q (full: %v)", i, m.Cast[i], want[i], m.Cast)
		}
	}
	if len(m.Creator) != 1 || m.Creator[0] != "David Benioff" {
		t.Fatalf("creator not filled: %v", m.Creator)
	}
}

func TestMergeTVmazeCastSkipsRichCast(t *testing.T) {
	// When the primary source already gives a rich cast, no TVmaze merge
	// should occur (no lookup/cast requests are made).
	cine := CinMeta{ID: "tt0944947", Name: "Game of Thrones", Type: "series"}
	for i := 0; i < 8; i++ {
		cine.Cast = append(cine.Cast, "Actor")
	}
	before := append([]string(nil), cine.Cast...)
	mergeTVmazeCast(context.Background(), "tt0944947", &cine)
	if len(cine.Cast) != len(before) {
		t.Fatalf("merge should be skipped with rich cast, got %d", len(cine.Cast))
	}
}

func TestMergeTVmazeCastFallsBackToCinemeta(t *testing.T) {
	// Cinemeta supplies the only cast; TVmaze fails (lookup 404). The Cinemeta
	// cast must be kept unchanged so the detail view still shows something.
	cine := CinMeta{ID: "tt0944947", Name: "Game of Thrones", Type: "series",
		Cast: []string{"Emilia Clarke", "Peter Dinklage", "Kit Harington"}}
	before := append([]string(nil), cine.Cast...)

	testTVmazeServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", 404)
	})
	mergeTVmazeCast(context.Background(), "tt0944947", &cine)
	if len(cine.Cast) != len(before) {
		t.Fatalf("fallback cast changed: %v, want %v", cine.Cast, before)
	}
	for i := range before {
		if cine.Cast[i] != before[i] {
			t.Fatalf("fallback cast[%d] = %q, want %q", i, cine.Cast[i], before[i])
		}
	}
}

func TestMergeTVmazeCastEmptyCastFallsBackToCinemeta(t *testing.T) {
	// TVmaze resolves the show but its cast endpoint returns nothing; the
	// Cinemeta cast must still be preserved.
	cine := CinMeta{ID: "tt0944947", Name: "Game of Thrones", Type: "series",
		Cast: []string{"Emilia Clarke", "Peter Dinklage"}}
	before := append([]string(nil), cine.Cast...)

	testTVmazeServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lookup/shows":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":82,"name":"Game of Thrones"}`))
		case "/shows/82/cast":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.Error(w, "not found", 404)
		}
	})
	mergeTVmazeCast(context.Background(), "tt0944947", &cine)
	if len(cine.Cast) != len(before) {
		t.Fatalf("cast lost on empty TVmaze cast: %v, want %v", cine.Cast, before)
	}
}

func TestClearMetaCache(t *testing.T) {
	st := mustOpen(t)
	defer st.Close()
	if err := st.SetMeta("series:tt0096697", CinMeta{ID: "tt0096697", Name: "The Simpsons"}); err != nil {
		t.Fatalf("seed meta: %v", err)
	}
	if err := st.SetCache(string(KindRating), "series:tt0096697", []byte("8.6")); err != nil {
		t.Fatalf("seed rating: %v", err)
	}
	if err := st.ClearMetaCache(); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if _, _, ok, err := st.GetMeta("series:tt0096697"); err != nil || ok {
		t.Fatalf("meta cache should be cleared: ok=%v err=%v", ok, err)
	}
	// Rating cache is a different kind and must survive.
	if b, _, ok, err := st.GetCache(string(KindRating), "series:tt0096697"); err != nil || !ok || string(b) != "8.6" {
		t.Fatalf("rating cache should survive: ok=%v b=%q err=%v", ok, b, err)
	}
}

func TestSeriesReleaseInfo(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"1989–", "1989-∞"},        // Cinemeta: continuing series, trailing en dash
		{"1994-", "1994-∞"},        // TVmaze: continuing series, trailing hyphen
		{"2011–2019", "2011–2019"}, // ended series unchanged
		{"2008-2013", "2008-2013"}, // ended series unchanged
		{"1994", "1994"},           // plain year (movie or unknown) unchanged
		{"", ""},
	}
	for _, c := range cases {
		if got := seriesReleaseInfo(c.in); got != c.want {
			t.Errorf("seriesReleaseInfo(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestCinemetaWriterFillsCreator(t *testing.T) {
	// Cinemeta carries a series' creators in "writer" (not "creator"); that
	// must map onto Creator so the detail view shows "Created by", and a
	// still-running series' release info must read "1989-∞". (GoT never
	// happens here — the wikidata fallback stays untested by this path.)
	testCinemetaServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"meta":{"id":"tt0096697","name":"The Simpsons","type":"series",
			"releaseInfo":"1989–","writer":["James L. Brooks","Matt Groening","Sam Simon"]}}`))
	})
	testAgregarrServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"imdbId":"tt0096697","rating":8.6,"votes":2800000}]`))
	})
	testTVmazeServer(t, func(w http.ResponseWriter, r *http.Request) {
		// Cast is thin (empty here); tvmaze lookup may be attempted for the
		// merge. Return a valid show so the merge path succeeds quietly.
		switch r.URL.Path {
		case "/lookup/shows":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":456,"name":"The Simpsons"}`))
		case "/shows/456/cast":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"person":{"name":"Dan Castellaneta"}}]`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.Error(w, "not found", 404)
		}
	})

	m, err := fetchMetadata(context.Background(), Item{ProviderID: "tt0096697", Type: Series})
	if err != nil {
		t.Fatalf("fetchMetadata: %v", err)
	}
	want := []string{"James L. Brooks", "Matt Groening", "Sam Simon"}
	if len(m.Creator) != len(want) {
		t.Fatalf("creator = %v, want %v", m.Creator, want)
	}
	for i := range want {
		if m.Creator[i] != want[i] {
			t.Fatalf("creator[%d] = %q, want %q", i, m.Creator[i], want[i])
		}
	}
	if m.ReleaseInfo != "1989-∞" {
		t.Fatalf("releaseInfo = %q, want %q", m.ReleaseInfo, "1989-∞")
	}
}
