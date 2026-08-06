package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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

func testTMDBServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	oldAPI, oldKey := tmdbAPI, tmdbKey()
	srv := httptest.NewServer(handler)
	tmdbAPI = srv.URL
	SetTMDBKey("test-key")
	t.Cleanup(func() {
		srv.Close()
		tmdbAPI = oldAPI
		SetTMDBKey(oldKey)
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
	oldCine, oldTmdb := cinemetaAPI, tmdbAPI
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", 500)
	}))
	cinemetaAPI = down.URL
	tmdbAPI = down.URL // movies skip TVmaze but hit TMDB
	defer func() { down.Close(); cinemetaAPI, tmdbAPI = oldCine, oldTmdb }()

	// Insert a stale cache entry directly (1 day + 1s old).
	stale := CinMeta{ID: "tt0068646", Name: "The Godfather", ReleaseInfo: "1972"}
	if err := st.SetMeta(itemMetaKey(Item{ProviderID: "tt0068646", Type: Movie}), stale); err != nil {
		t.Fatalf("seed cache: %v", err)
	}
	// Backdate fetched_at so the entry is stale.
	_, _ = st.db.Exec(`UPDATE cache SET fetched_at = ? WHERE kind = 'meta' AND cache_key = ?`,
		time.Now().Add(-25*time.Hour).UTC().Format(time.RFC3339), itemMetaKey(Item{ProviderID: "tt0068646", Type: Movie}))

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

func TestFetchTMDB(t *testing.T) {
	testTMDBServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api_key") == "" {
			t.Errorf("missing api_key")
		}
		if r.URL.Path == "/find/tt0111161" && r.URL.Query().Get("external_source") != "imdb_id" {
			// The live TMDB /find endpoint 404s without external_source=imdb_id.
			t.Errorf("find request missing external_source=imdb_id")
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/find/tt0111161":
			_, _ = w.Write([]byte(`{"movie_results":[{"id":207,"title":"The Shawshank Redemption",
				"overview":"Two imprisoned men bond over a number of years.",
				"poster_path":"/9O7gLzmreU0GhGJkfyvZ3rlbiBV.jpg","backdrop_path":"/o9GqrAyoRhs0h2a9hFrVkuULaFU.jpg",
				"release_date":"1994-09-23","vote_average":8.7}],"tv_results":[]}`))
		case r.URL.Path == "/movie/207":
			_, _ = w.Write([]byte(`{"runtime":142,"release_date":"1994-09-23",
				"genres":[{"id":18,"name":"Drama"},{"id":80,"name":"Crime"}]}`))
		case r.URL.Path == "/movie/207/videos":
			_, _ = w.Write([]byte(`{"results":[{"key":"PLl99DlL6b4","site":"YouTube","type":"Trailer"},
				{"key":"SHOWCASE","site":"YouTube","type":"Clip"}]}`))
		case r.URL.Path == "/movie/207/credits":
			_, _ = w.Write([]byte(`{"cast":[{"name":"Tim Robbins"},{"name":"Morgan Freeman"}],
				"crew":[{"job":"Director","name":"Frank Darabont"},{"job":"Writer","name":"Stephen King"}]}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.Error(w, "not found", 404)
		}
	})
	m, err := fetchTMDB(context.Background(), "movie", "tt0111161")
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
	if len(m.Cast) != 2 || m.Cast[0] != "Tim Robbins" {
		t.Fatalf("cast: %v", m.Cast)
	}
	if len(m.Director) != 1 || m.Director[0] != "Frank Darabont" {
		t.Fatalf("director: %v", m.Director)
	}
	// Posters are absolute TMDB image URLs built from poster_path.
	if !strings.HasPrefix(m.Poster, "https://image.tmdb.org/t/p/") || !strings.Contains(m.Poster, "/9O7gLzmreU0GhGJkfyvZ3rlbiBV.jpg") {
		t.Fatalf("poster: %q", m.Poster)
	}
	if m.TrailerURL != "https://www.youtube.com/watch?v=PLl99DlL6b4" {
		t.Fatalf("trailer: %q", m.TrailerURL)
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

func TestCachedMetaFallsBackToTMDB(t *testing.T) {
	st := mustOpen(t)
	defer st.Close()
	testCinemetaServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", 500)
	})
	testTMDBServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/find/tt0059578":
			_, _ = w.Write([]byte(`{"movie_results":[{"id":1,"title":"For a Few Dollars More","release_date":"1965-12-30"}],"tv_results":[]}`))
		case r.URL.Path == "/movie/1":
			_, _ = w.Write([]byte(`{"runtime":132,"release_date":"1965-12-30","genres":[]}`))
		case strings.HasSuffix(r.URL.Path, "/videos") || strings.HasSuffix(r.URL.Path, "/credits"):
			_, _ = w.Write([]byte(`{"results":[]}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.Error(w, "not found", 404)
		}
	})
	testAgregarrServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"imdbId":"tt0059578","rating":7.5,"votes":90000}]`))
	})
	m, err := cachedMeta(context.Background(), st, Item{ProviderID: "tt0059578", Type: Movie})
	if err != nil {
		t.Fatalf("expected tmdb fallback, got %v", err)
	}
	if m.Name != "For a Few Dollars More" {
		t.Fatalf("expected tmdb meta, got %+v", m)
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

func TestFetchRatingsBatch(t *testing.T) {
	calls := 0
	testAgregarrServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls != 1 {
			t.Errorf("expected a single batched request, got %d", calls)
		}
		got := r.URL.Query()["id"]
		if len(got) != 3 {
			t.Fatalf("expected 3 ids in one request, got %v", got)
		}
		seen := map[string]bool{}
		for _, id := range got {
			seen[id] = true
		}
		for _, id := range []string{"tt0111161", "tt0068646", "tt0468569"} {
			if !seen[id] {
				t.Errorf("missing id %q in batch %v", id, got)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"imdbId":"tt0111161","rating":9.3,"votes":2800000},
			{"imdbId":"tt0068646","rating":9.2,"votes":1900000},
			{"imdbId":"tt9999999","rating":null,"votes":null}
		]`))
	})
	m, err := fetchRatingsBatch(context.Background(), []string{"tt0111161", "tt0068646", "tt0068646", "tt0468569"})
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	if m["tt0111161"] != "9.3" || m["tt0068646"] != "9.2" {
		t.Fatalf("batch ratings: %v", m)
	}
	if _, ok := m["tt0468569"]; ok {
		t.Fatalf("expected missing/absent id omitted, got %v", m)
	}
}

func TestPrewarmRatings(t *testing.T) {
	st := mustOpen(t)
	defer st.Close()
	calls := 0
	testAgregarrServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		ids := r.URL.Query()["id"]
		w.Header().Set("Content-Type", "application/json")
		var out []string
		for _, id := range ids {
			out = append(out, `{"imdbId":"`+id+`","rating":9.1,"votes":100}`)
		}
		_, _ = w.Write([]byte("[" + strings.Join(out, ",") + "]"))
	})
	items := []Item{
		{ProviderID: "tt0111161", Type: Movie},
		{ProviderID: "tt0068646", Type: Movie},
		{ProviderID: "tt0903747", Type: Episode}, // episodes share the series key
	}
	st.prewarmRatings(context.Background(), items)
	if calls != 1 {
		t.Fatalf("expected 1 batched prewarm request, got %d", calls)
	}
	// All rows cached: fresh entries mean a second prewarm is a no-op.
	st.prewarmRatings(context.Background(), items)
	if calls != 1 {
		t.Fatalf("expected no refetch on fresh cache, got %d calls", calls)
	}
	if b, _, ok, _ := st.GetCache(string(KindRating), itemMetaKey(items[0])); !ok || string(b) != "9.1" {
		t.Fatalf("rating not cached for movie: %q ok=%v", b, ok)
	}
	if b, _, ok, _ := st.GetCache(string(KindRating), itemMetaKey(items[2])); !ok || string(b) != "9.1" {
		t.Fatalf("rating not cached for episode (series key): %q ok=%v", b, ok)
	}
}

func TestFormatTMDBRuntime(t *testing.T) {
	cases := []struct {
		minutes int
		want    string
	}{
		{142, "2h 22m"},
		{120, "2h"},
		{62, "1h 2m"},
		{60, "1h"},
		{45, "45m"},
		{0, ""},
		{-5, ""},
	}
	for _, c := range cases {
		if got := formatTMDBRuntime(c.minutes); got != c.want {
			t.Errorf("formatTMDBRuntime(%d) = %q, want %q", c.minutes, got, c.want)
		}
	}
}

func TestFetchTMDBCreator(t *testing.T) {
	testTMDBServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/find/tt0903747":
			_, _ = w.Write([]byte(`{"tv_results":[{"id":1418,"name":"Breaking Bad"}],"movie_results":[]}`))
		case "/tv/1418":
			_, _ = w.Write([]byte(`{"created_by":[{"id":17012,"name":"Vince Gilligan"},{"id":17012,"name":"Peter Gould"}]}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.Error(w, "not found", 404)
		}
	})
	creators, err := fetchTMDBCreator(context.Background(), "tt0903747")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(creators) != 2 || creators[0] != "Vince Gilligan" || creators[1] != "Peter Gould" {
		t.Fatalf("creators: %v", creators)
	}
}

func TestFetchCinemetaCapturesVideos(t *testing.T) {
	testCinemetaServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"meta":{"id":"tt0903747","name":"Breaking Bad","type":"series",
			"videos":[{"id":"tt0903747:1:1","season":1,"episode":1,"name":"Pilot",
			"overview":"A high school chemistry teacher turns to a life of crime.",
			"released":"2008-01-21T05:00:00.000Z"}]}}`))
	})
	m, err := fetchCinemeta(context.Background(), "series", "tt0903747")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(m.Videos) != 1 {
		t.Fatalf("videos not captured: %+v", m.Videos)
	}
	v := m.Videos[0]
	if v.Season != 1 || v.Episode != 1 || v.Title != "Pilot" || v.Overview == "" {
		t.Fatalf("video not normalized: %+v", v)
	}
	if v.Aired != "2008-01-21T05:00:00.000Z" {
		t.Fatalf("aired not captured: %+v", v)
	}
}

func TestEpisodeSynopsisCinemetaFromCache(t *testing.T) {
	st := mustOpen(t)
	defer st.Close()
	it := Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(1)}
	if err := st.SetMeta(itemMetaKey(it), CinMeta{ID: "tt0903747", Name: "Breaking Bad",
		Videos: []CinVideo{{Season: 1, Episode: 1, Title: "Pilot", Overview: "Walt turns to cooking meth."}}}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	title, syn, aired, ok := episodeSynopsisCinemeta(st, it)
	if !ok || title != "Pilot" || syn == "" {
		t.Fatalf("got ok=%v title=%q syn=%q", ok, title, syn)
	}
	if aired != "" {
		t.Fatalf("unexpected aired %q (seed has no released)", aired)
	}
	// An episode absent from the Videos map falls through.
	if _, _, _, ok := episodeSynopsisCinemeta(st, Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(9), Episode: iptr(9)}); ok {
		t.Fatal("expected miss for unknown episode")
	}
}

func TestResolveEpisodeSynopsisCinemetaAfterTVmazeMiss(t *testing.T) {
	it := Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(2)}
	// Cinemeta's cached Videos map answers the synopsis/title for free, but it
	// carries no runtime, so the runtime is resolved separately from TVmaze.
	m := CinMeta{ID: "tt0903747", Name: "Breaking Bad",
		Videos: []CinVideo{{Season: 1, Episode: 2, Title: "Cat's in the Bag...", Overview: "Walt and Jesse clean up."}}}
	testTVmazeServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/lookup/shows":
			_, _ = w.Write([]byte(`{"id":169,"name":"Breaking Bad"}`))
		case r.URL.Path == "/shows/169/episodebynumber":
			_, _ = w.Write([]byte(`{"name":"Cat's in the Bag...","summary":"x","runtime":58}`))
		default:
			http.Error(w, "not found", 404)
		}
	})
	title, syn, rt, aired, ok := resolveEpisodeSynopsis(context.Background(), it, m, nil)
	if !ok || title != "Cat's in the Bag..." || syn == "" {
		t.Fatalf("got ok=%v title=%q", ok, title)
	}
	if rt != "58m" {
		t.Fatalf("cinemeta has no runtime, expected TVmaze fallback, got %q", rt)
	}
	if aired != "" {
		t.Fatalf("unexpected aired %q (seed has no released)", aired)
	}
}

func TestResolveEpisodeSynopsisFallsThroughToTVmaze(t *testing.T) {
	// The loaded Cinemeta blob has no Videos for this episode → the chain
	// moves on to tvmaze.
	it := Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(1)}
	m := CinMeta{ID: "tt0903747", Name: "Breaking Bad"}
	testTVmazeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/lookup/shows":
			_, _ = w.Write([]byte(`{"id":169,"name":"Breaking Bad"}`))
		case r.URL.Path == "/shows/169/episodebynumber":
			if r.URL.Query().Get("season") != "1" || r.URL.Query().Get("number") != "1" {
				t.Errorf("episodebynumber query wrong: %v", r.URL.Query())
			}
			_, _ = w.Write([]byte(`{"name":"Pilot","summary":"<p>Walter White turns to a life of crime.</p>","runtime":58,"airdate":"2008-01-20"}`))
		default:
			http.Error(w, "not found", 404)
		}
	})
	title, syn, rt, aired, ok := resolveEpisodeSynopsis(context.Background(), it, m, nil)
	if !ok || title != "Pilot" || syn != "Walter White turns to a life of crime." {
		t.Fatalf("got ok=%v title=%q syn=%q", ok, title, syn)
	}
	if rt != "58m" {
		t.Fatalf("got runtime %q, want 58m", rt)
	}
	if aired != "2008-01-20" {
		t.Fatalf("got aired %q, want 2008-01-20", aired)
	}
}

func TestResolveEpisodeSynopsisFallsThroughToTMDB(t *testing.T) {
	it := Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(1)}
	testTVmazeServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", 500)
	})
	testTMDBServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/find/tt0903747":
			_, _ = w.Write([]byte(`{"tv_results":[{"id":1418,"name":"Breaking Bad"}],"movie_results":[]}`))
		case r.URL.Path == "/tv/1418/season/1/episode/1":
			_, _ = w.Write([]byte(`{"name":"Pilot","overview":"Walt enters the drug trade.","runtime":60,"air_date":"2008-01-20"}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.Error(w, "not found", 404)
		}
	})
	title, syn, rt, aired, ok := resolveEpisodeSynopsis(context.Background(), it, CinMeta{ID: "tt0903747", Name: "Breaking Bad"}, nil)
	if !ok || title != "Pilot" || syn != "Walt enters the drug trade." {
		t.Fatalf("got ok=%v title=%q syn=%q", ok, title, syn)
	}
	if rt != "1h" {
		t.Fatalf("got runtime %q, want 1h", rt)
	}
	if aired != "2008-01-20" {
		t.Fatalf("got aired %q, want 2008-01-20", aired)
	}
}

func TestAiredDate(t *testing.T) {
	cases := []struct{ in, want string }{
		{"2008-01-20", "2008-01-20"},                       // TVmaze/TMDB plain date
		{"2008-01-21T05:00:00.000Z", "2008-01-21"},         // Cinemeta/Jellyfin RFC3339 (UTC)
		{"", ""},                                           // unset
		{"  2008-01-20  ", "2008-01-20"},                  // trimmed
		{"not-a-date", "not-a-date"},                       // unrecognized passes through
	}
	for _, c := range cases {
		if got := airedDate(c.in); got != c.want {
			t.Errorf("airedDate(%q) = %q, want %q", c.in, got, c.want)
		}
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
	testTMDBServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/find/tt0944947":
			_, _ = w.Write([]byte(`{"tv_results":[{"id":1399,"name":"Game of Thrones"}],"movie_results":[]}`))
		case "/tv/1399":
			_, _ = w.Write([]byte(`{"created_by":[{"id":1,"name":"David Benioff"}]}`))
		case "/tv/1399/videos", "/tv/1399/credits":
			_, _ = w.Write([]byte(`{"results":[]}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.Error(w, "not found", 404)
		}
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

func TestNoCacheAlwaysRefetchesButUpdatesCache(t *testing.T) {
	// With -no-cache (metaCacheDisabled), cachedBytes must never serve a fresh
	// entry (always refetches) yet must still write the result back, so a
	// later run without the flag reuses the updated value rather than seeing
	// the old one.
	old := metaCacheDisabled
	metaCacheDisabled = true
	defer func() { metaCacheDisabled = old }()

	st := mustOpen(t)
	defer st.Close()
	fetches := 0
	fetch := func() ([]byte, error) {
		fetches++
		return []byte("fresh"), nil
	}

	if b, err := st.cachedBytes(KindStaticMeta, "series:tt0096697", fetch); err != nil || string(b) != "fresh" {
		t.Fatalf("first read: b=%q err=%v", b, err)
	}
	if fetches != 1 {
		t.Fatalf("first read should fetch, got %d fetches", fetches)
	}

	// A cached value exists now, but the flag forces another fetch anyway.
	if b, err := st.cachedBytes(KindStaticMeta, "series:tt0096697", fetch); err != nil || string(b) != "fresh" {
		t.Fatalf("second read: b=%q err=%v", b, err)
	}
	if fetches != 2 {
		t.Fatalf("cache disabled should refetch every read, got %d fetches", fetches)
	}

	// The write still landed, so turning the flag off reuses the fresh value.
	metaCacheDisabled = false
	if b, err := st.cachedBytes(KindStaticMeta, "series:tt0096697", fetch); err != nil || string(b) != "fresh" {
		t.Fatalf("flag off should serve cache: b=%q err=%v", b, err)
	}
	if fetches != 2 {
		t.Fatalf("flag off should not refetch, got %d fetches", fetches)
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
	// still-running series' release info must read "1989-∞". (The TMDB
	// created_by fallback stays untested by this path.)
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

func TestTMDBTrailerFiltersClips(t *testing.T) {
	// TMDB /videos sorts clips and featurettes before trailers; only a YouTube
	// "Trailer" entry is acceptable.
	testTMDBServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/find/tt0111161":
			_, _ = w.Write([]byte(`{"movie_results":[{"id":207,"title":"Shawshank"}],"tv_results":[]}`))
		case r.URL.Path == "/movie/207/videos":
			_, _ = w.Write([]byte(`{"results":[
				{"key":"AAAAA","site":"YouTube","type":"Clip"},
				{"key":"BBBBB","site":"Vimeo","type":"Trailer"},
				{"key":"PLl99DlL6b4","site":"YouTube","type":"Trailer"}]}`))
		default:
			_, _ = w.Write([]byte(`{"results":[],"runtime":0,"genres":[],"cast":[],"crew":[]}`))
		}
	})
	m, err := fetchTMDB(context.Background(), "movie", "tt0111161")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if m.TrailerURL != "https://www.youtube.com/watch?v=PLl99DlL6b4" {
		t.Fatalf("trailer should skip the clip and the Vimeo trailer, got %q", m.TrailerURL)
	}
}

func TestCinemetaTrailerParsing(t *testing.T) {
	// Cinemeta trails its "trailers" with non-trailer types; the first real
	// trailer must win, and the deprecated {url} form must be accepted.
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"source-form", `{"meta":{"id":"tt0111161","name":"Shawshank","type":"movie",
			"trailers":[{"source":"CLIPKEY","type":"Clip"},{"source":"TRAILERKEY","type":"Trailer"},
			{"source":"SHOWKEY","type":"Opening Credits"}]}}`, "https://www.youtube.com/watch?v=TRAILERKEY"},
		{"deprecated-url-form", `{"meta":{"id":"tt0111161","name":"Shawshank","type":"movie",
			"trailers":[{"url":"https://www.youtube.com/watch?v=PLl99DlL6b4"}]}}`, "https://www.youtube.com/watch?v=PLl99DlL6b4"},
		{"none", `{"meta":{"id":"tt0111161","name":"Shawshank","type":"movie","trailers":[]}}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			testCinemetaServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(c.raw))
			})
			m, err := fetchCinemeta(context.Background(), "movie", "tt0111161")
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			if m.TrailerURL != c.want {
				t.Fatalf("trailer = %q, want %q", m.TrailerURL, c.want)
			}
		})
	}
}

func TestFetchTMDBNoKey(t *testing.T) {
	// No key injected → the TMDB step reports an error so the chain treats it
	// as "no source" rather than crashing.
	oldKey := tmdbKey()
	SetTMDBKey("")
	defer SetTMDBKey(oldKey)
	if _, err := fetchTMDB(context.Background(), "movie", "tt0111161"); err == nil {
		t.Fatal("expected error when no TMDB key is set")
	}
}

func TestMergeCastCapsAtMax(t *testing.T) {
	// Both the TV and movie cast paths funnel through mergeCast; the merged
	// result must never exceed maxCast, primary-source order first.
	var primary, add []string
	for i := 0; i < maxCast; i++ {
		primary = append(primary, "Primary"+itoa(i))
	}
	for i := 0; i < maxCast; i++ {
		add = append(add, "Extra"+itoa(i))
	}
	got := mergeCast(primary, add)
	if len(got) != maxCast {
		t.Fatalf("mergeCast length = %d, want %d", len(got), maxCast)
	}
	// The primary 20 win; no extras should leak past the cap.
	if got[0] != "Primary0" || got[maxCast-1] != "Primary"+itoa(maxCast-1) {
		t.Fatalf("cap should keep primary order first, got %q..%q", got[0], got[maxCast-1])
	}
	// Fewer than maxCast is untouched and deduped.
	short := mergeCast([]string{"A", "B"}, []string{"B", "C"})
	if len(short) != 3 || short[2] != "C" {
		t.Fatalf("mergeCast under cap wrong: %v", short)
	}
}

func TestEnrichTMDBFillsMovieDirectorAndTrailer(t *testing.T) {
	// Cinemeta covered a movie but left Director and Trailer empty; enrichTMDB
	// backfills both from TMDB.
	m := CinMeta{ID: "tt0111161", Name: "The Shawshank Redemption", Type: "movie"}
	testTMDBServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/find/tt0111161":
			_, _ = w.Write([]byte(`{"movie_results":[{"id":207,"title":"The Shawshank Redemption"}],"tv_results":[]}`))
		case r.URL.Path == "/movie/207/videos":
			_, _ = w.Write([]byte(`{"results":[{"key":"PLl99DlL6b4","site":"YouTube","type":"Trailer"}]}`))
		case r.URL.Path == "/movie/207/credits":
			_, _ = w.Write([]byte(`{"cast":[],"crew":[{"job":"Director","name":"Frank Darabont"}]}`))
		default:
			http.Error(w, "not found", 404)
		}
	})
	enrichTMDB(context.Background(), "tt0111161", &m)
	if m.TrailerURL != "https://www.youtube.com/watch?v=PLl99DlL6b4" {
		t.Fatalf("trailer not filled: %q", m.TrailerURL)
	}
	if len(m.Director) != 1 || m.Director[0] != "Frank Darabont" {
		t.Fatalf("director not filled: %v", m.Director)
	}
}

func TestMergeTMDBCastMovie(t *testing.T) {
	// Cinemeta yields a thin cast (3) for a movie; TMDB supplies the full
	// credits cast. fetchMetadata should merge the two, TMDB order following
	// Cinemeta's, with no duplicates, and still fill the director.
	testCinemetaServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"meta":{"id":"tt0111161","name":"The Shawshank Redemption","type":"movie",
			"cast":["Tim Robbins","Morgan Freeman","Bob Gunton"]}}`))
	})
	testTMDBServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/find/tt0111161":
			_, _ = w.Write([]byte(`{"movie_results":[{"id":207,"title":"The Shawshank Redemption"}],"tv_results":[]}`))
		case r.URL.Path == "/movie/207/videos":
			_, _ = w.Write([]byte(`{"results":[]}`))
		case r.URL.Path == "/movie/207/credits":
			_, _ = w.Write([]byte(`{"cast":[{"name":"Tim Robbins"},{"name":"Morgan Freeman"},
				{"name":"Bob Gunton"},{"name":"William Sadler"}],
				"crew":[{"job":"Director","name":"Frank Darabont"}]}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.Error(w, "not found", 404)
		}
	})
	testAgregarrServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"imdbId":"tt0111161","rating":9.3,"votes":2800000}]`))
	})

	m, err := fetchMetadata(context.Background(), Item{ProviderID: "tt0111161", Type: Movie})
	if err != nil {
		t.Fatalf("fetchMetadata: %v", err)
	}
	want := []string{"Tim Robbins", "Morgan Freeman", "Bob Gunton", "William Sadler"}
	if len(m.Cast) != len(want) {
		t.Fatalf("merged cast = %v, want %v", m.Cast, want)
	}
	for i := range want {
		if m.Cast[i] != want[i] {
			t.Fatalf("merged cast[%d] = %q, want %q (full: %v)", i, m.Cast[i], want[i], m.Cast)
		}
	}
	if len(m.Director) != 1 || m.Director[0] != "Frank Darabont" {
		t.Fatalf("director not filled: %v", m.Director)
	}
}

func TestMergeTMDBCastSkipsRichCast(t *testing.T) {
	// When the primary source already gives a rich cast (>= 8) and a director,
	// enrichTMDB should leave the cast alone and skip the credits request.
	m := CinMeta{ID: "tt0111161", Name: "The Shawshank Redemption", Type: "movie",
		Director: []string{"Frank Darabont"}, TrailerURL: "https://youtube.com/watch?v=x"}
	for i := 0; i < 8; i++ {
		m.Cast = append(m.Cast, "Actor")
	}
	before := append([]string(nil), m.Cast...)
	testTMDBServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/find/tt0111161":
			_, _ = w.Write([]byte(`{"movie_results":[{"id":207,"title":"The Shawshank Redemption"}],"tv_results":[]}`))
		case r.URL.Path == "/movie/207/credits":
			t.Errorf("credits should not be fetched with a rich cast")
			http.Error(w, "not found", 404)
		default:
			http.Error(w, "not found", 404)
		}
	})
	enrichTMDB(context.Background(), "tt0111161", &m)
	if len(m.Cast) != len(before) {
		t.Fatalf("cast should be unchanged with a rich cast, got %d", len(m.Cast))
	}
	for i := range before {
		if m.Cast[i] != before[i] {
			t.Fatalf("cast[%d] = %q, want %q", i, m.Cast[i], before[i])
		}
	}
}

func TestEnrichTMDBKeepsCastOnCreditsError(t *testing.T) {
	// TMDB resolves the movie but its credits endpoint fails; the Cinemeta
	// cast must be preserved so the detail view still shows something.
	m := CinMeta{ID: "tt0111161", Name: "The Shawshank Redemption", Type: "movie",
		Cast: []string{"Tim Robbins", "Morgan Freeman"}}
	before := append([]string(nil), m.Cast...)
	testTMDBServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/find/tt0111161":
			_, _ = w.Write([]byte(`{"movie_results":[{"id":207,"title":"The Shawshank Redemption"}],"tv_results":[]}`))
		case r.URL.Path == "/movie/207/credits":
			http.Error(w, "boom", 500)
		default:
			http.Error(w, "not found", 404)
		}
	})
	enrichTMDB(context.Background(), "tt0111161", &m)
	if len(m.Cast) != len(before) {
		t.Fatalf("cast changed on credits error: %v, want %v", m.Cast, before)
	}
	for i := range before {
		if m.Cast[i] != before[i] {
			t.Fatalf("cast[%d] = %q, want %q", i, m.Cast[i], before[i])
		}
	}
}

func TestEnrichTMDBKeepsCastOnEmptyCredits(t *testing.T) {
	// TMDB resolves the movie but its credits endpoint returns no cast; the
	// Cinemeta cast must still be preserved.
	m := CinMeta{ID: "tt0111161", Name: "The Shawshank Redemption", Type: "movie",
		Cast: []string{"Tim Robbins", "Morgan Freeman"}}
	before := append([]string(nil), m.Cast...)
	testTMDBServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/find/tt0111161":
			_, _ = w.Write([]byte(`{"movie_results":[{"id":207,"title":"The Shawshank Redemption"}],"tv_results":[]}`))
		case r.URL.Path == "/movie/207/credits":
			_, _ = w.Write([]byte(`{"cast":[],"crew":[]}`))
		default:
			http.Error(w, "not found", 404)
		}
	})
	enrichTMDB(context.Background(), "tt0111161", &m)
	if len(m.Cast) != len(before) {
		t.Fatalf("cast lost on empty TMDB cast: %v, want %v", m.Cast, before)
	}
	for i := range before {
		if m.Cast[i] != before[i] {
			t.Fatalf("cast[%d] = %q, want %q", i, m.Cast[i], before[i])
		}
	}
}
