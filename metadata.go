package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// All metadata sources are overridable in tests.
var (
	cinemetaAPI = "https://v3-cinemeta.strem.io"
	tvmazeAPI   = "https://api.tvmaze.com"
	tmdbAPI     = "https://api.themoviedb.org/3"
	agregarrAPI = "https://api.agregarr.org"
)

// tmdbKeyVal holds the TMDB API key loaded from the settings table (never
// hard-coded or logged). Empty means TMDB is disabled and its metadata steps
// are skipped, not an error.
var tmdbKeyVal string

// SetTMDBKey wires the TMDB API key. The serve path calls it once at startup
// from settings["tmdb.api_key"]; tests inject a key directly.
func SetTMDBKey(k string) { tmdbKeyVal = k }

func tmdbKey() string { return tmdbKeyVal }

// sharedTransport reuses connections across requests so per-source clients
// don't leave idle sockets open (the TVmaze docs explicitly ask for this).
var sharedTransport = &http.Transport{
	Proxy:               http.ProxyFromEnvironment,
	MaxIdleConns:        10,
	MaxIdleConnsPerHost: 4,
	IdleConnTimeout:     60 * time.Second,
}

func newClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: sharedTransport}
}

// userAgent is sent to public APIs that require a meaningful one.
const userAgent = "scrobble/0.1 (local personal scrobble app)"

// CinMeta is a slice of Stremio's public Cinemeta metadata (movie or series).
// It is purely cosmetic: sync correctness never depends on it.
type CinMeta struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Poster      string   `json:"poster"`
	Background  string   `json:"background"`
	Logo        string   `json:"logo"`
	Description string   `json:"description"`
	ReleaseInfo string   `json:"releaseInfo"` // "1994" or "2008-2013"
	Released    string   `json:"released"`
	Runtime     string   `json:"runtime"`
	ImdbRating  string   `json:"imdbRating"`
	Genres      []string `json:"genres"`
	Cast        []string `json:"cast"`
	Director    []string `json:"director"`
	Creator     []string `json:"creator"` // series creators
	Writer      []string `json:"writer"`  // Cinemeta's creator list for series ("created by")
	// Trailers is Cinemeta's raw trailer list ({source,type} objects; the
	// deprecation warning says these may become stream objects with a "url").
	TrailerURL string `json:"trailer"` // final trailer, a watchable URL
	Trailers   []struct {
		Source string `json:"source"`
		Type   string `json:"type"`
		URL    string `json:"url"`
	} `json:"trailers"`
	// Videos is Cinemeta's per-episode catalog for a series (its "videos[]").
	// It rides along in the cached series blob — episodes share the series
	// cache key — so an episode's own title/synopsis costs no extra request in
	// the common case.
	Videos []CinVideo `json:"videos"`
}

// CinVideo is one episode in Cinemeta's "videos" array: the per-episode title,
// synopsis, air date, keyed by season + episode number.
type CinVideo struct {
	Season   int    `json:"season"`
	Episode  int    `json:"episode"`
	Title    string `json:"name"`
	Overview string `json:"overview"`
	Aired    string `json:"released"`
}

// normalizeCinemetaVideos decodes Cinemeta's raw "videos" array (snake_case
// season / episode / name / overview) into CinVideo entries. A missing or
// malformed array yields nil so callers fall through to the next provider.
func normalizeCinemetaVideos(raw json.RawMessage) []CinVideo {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil
	}
	var out []CinVideo
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return nil
	}
	return out
}

// cinemetaTrailer extracts the first real trailer from Cinemeta's "trailers"
// list. Cinemeta ships clips/featurettes first, so only entries whose type is
// "Trailer" qualify; a "url" field is accepted as a fallback for the
// deprecated stream-object form.
func cinemetaTrailer(ts []struct {
	Source string `json:"source"`
	Type   string `json:"type"`
	URL    string `json:"url"`
}) string {
	for _, t := range ts {
		if t.Type != "" && t.Type != "Trailer" {
			continue
		}
		if t.Source != "" {
			return "https://www.youtube.com/watch?v=" + t.Source
		}
		if t.URL != "" {
			return t.URL
		}
	}
	return ""
}

func itemMetaType(it Item) string {
	if it.Type == Movie {
		return "movie"
	}
	return "series" // episodes and series share the series record
}

// itemMetaKey is the static cache key for an item's metadata. It is stable —
// no per-feature versioning. Cache invalidation is a single global on/off
// switch (metaCacheDisabled in cache.go), so keys never need to change.
func itemMetaKey(it Item) string {
	return "meta:" + itemMetaType(it) + ":" + it.ProviderID
}

// fetchCinemeta GETs v3-cinemeta.strem.io/meta/{type}/{id}.json (public, no
// auth) and flattens cast to names. Per the Stremio addon protocol, the
// "meta" field may be a single object or an array, so both are accepted.
func fetchCinemeta(ctx context.Context, mtype, id string) (CinMeta, error) {
	u := fmt.Sprintf("%s/meta/%s/%s.json", cinemetaAPI, url.PathEscape(mtype), url.PathEscape(id))
	resp, err := doWithRetry(ctx, newClient(15*time.Second), RetryConfig{}, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	})
	if err != nil {
		return CinMeta{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return CinMeta{}, fmt.Errorf("cinemeta %s: HTTP %d", mtype, resp.StatusCode)
	}
	var raw struct {
		Meta json.RawMessage `json:"meta"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return CinMeta{}, err
	}
	// Cinemeta's cast field varies in shape: plain strings on the live API,
	// and {name} objects in some mirrors, so both are accepted. The videos[]
	// catalog is also captured raw here (shadowing CinMeta.Videos) so it can be
	// decoded and normalized into CinVideo after the shaped decode.
	type castMeta struct {
		CinMeta
		Cast   json.RawMessage `json:"cast"`
		Videos json.RawMessage `json:"videos"`
	}
	apply := func(cm *castMeta) (CinMeta, error) {
		if cm.ID == "" && cm.Name == "" {
			return CinMeta{}, errors.New("cinemeta: empty meta")
		}
		m := cm.CinMeta
		m.Cast = flattenCinemetaCast(cm.Cast)
		m.TrailerURL = cinemetaTrailer(m.Trailers)
		m.Videos = normalizeCinemetaVideos(cm.Videos)
		return m, nil
	}
	trimmed := bytes.TrimSpace(raw.Meta)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var arr []castMeta
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return CinMeta{}, err
		}
		if len(arr) == 0 {
			return CinMeta{}, errors.New("cinemeta: empty meta")
		}
		return apply(&arr[0])
	}
	var cm castMeta
	if err := json.Unmarshal(trimmed, &cm); err != nil {
		return CinMeta{}, err
	}
	return apply(&cm)
}

// cachedMeta returns metadata for an item. Static details (description, cast,
// genres, runtime, …) are cached under KindStaticMeta (15 days); the IMDb
// rating is cached separately under KindRating (24h). Each refreshes on its
// own schedule, coordinated centrally in cache.go, and a stale cached value
// is the last-resort fallback if every source fails, so the UI degrades
// gracefully offline.
func cachedMeta(ctx context.Context, st *Store, it Item) (CinMeta, error) {
	key := itemMetaKey(it)
	b, err := st.cachedBytes(KindStaticMeta, key, func() ([]byte, error) {
		m, e := fetchMetadata(ctx, it)
		if e != nil {
			return nil, e
		}
		return json.Marshal(m)
	})
	if err != nil {
		return CinMeta{}, err
	}
	var m CinMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return CinMeta{}, err
	}
	if rb, rerr := st.cachedBytes(KindRating, key, func() ([]byte, error) {
		r, e := fetchAgregarrRating(ctx, it.ProviderID)
		if e != nil {
			return nil, e
		}
		return []byte(r), nil
	}); rerr == nil {
		m.ImdbRating = string(rb)
	}
	return m, nil
}

// fetchMetadata tries Cinemeta first, then TVmaze (series only), then TMDB,
// returning the first source that yields usable data. Every source is
// keyless except TMDB, which needs the settings-stored key; an empty key makes
// the TMDB step report "no source" so the chain degrades gracefully instead of
// crashing. TMDB lacks an IMDb rating (its vote_average is a different scale),
// so that one field is filled afterwards from the keyless agregarr ratings
// proxy when it is empty.
func fetchMetadata(ctx context.Context, it Item) (CinMeta, error) {
	mtype := itemMetaType(it)
	m, err := fetchCinemeta(ctx, mtype, it.ProviderID)
	if err != nil || m.empty() {
		if mtype == "series" {
			m, err = fetchTVmaze(ctx, it.ProviderID)
		}
		if err != nil || m.empty() {
			m, err = fetchTMDB(ctx, mtype, it.ProviderID)
			if err != nil || m.empty() {
				if err != nil {
					return CinMeta{}, err
				}
				return CinMeta{}, errors.New("metadata: no source returned data")
			}
		}
	}
	if m.ImdbRating == "" {
		if r, rerr := fetchAgregarrRating(ctx, it.ProviderID); rerr == nil {
			m.ImdbRating = r
		}
	}
	// Series have no director. Cinemeta carries their creators in its "writer"
	// field (e.g. The Simpsons → James L. Brooks, Matt Groening, Sam Simon),
	// which is richer than TMDB's created_by for most shows, so map that onto
	// Creator first. When Cinemeta has no writer, fall back to the TMDB
	// created_by lookup (best effort — the detail view just omits the line if
	// both are empty). Movies keep Director from Cinemeta, falling back to the
	// TMDB credits Director role below.
	if mtype == "series" {
		if len(m.Creator) == 0 && len(m.Writer) > 0 {
			m.Creator = m.Writer
		}
		if len(m.Creator) == 0 {
			if c, cerr := fetchTMDBCreator(ctx, it.ProviderID); cerr == nil {
				m.Creator = c
			}
		}
		// Continuing series are marked open-ended ("1989–" from Cinemeta);
		// render them with an explicit "∞" end.
		m.ReleaseInfo = seriesReleaseInfo(m.ReleaseInfo)
		// Cinemeta carries only a handful of cast for series (often 3), while
		// TVmaze lists the full regular cast. When the primary source yielded
		// a thin cast, merge in TVmaze's so the detail view stays rich.
		mergeTVmazeCast(ctx, it.ProviderID, &m)
	}
	// Trailer: Cinemeta's trailers[] is the primary source; TMDB's /videos
	// covers the rest. Movie director falls back to TMDB credits when Cinemeta
	// lacked one, and a movie's thin cast (Cinemeta often yields ~3) is
	// enriched with TMDB's full credits cast.
	if m.TrailerURL == "" || (mtype == "movie" && (len(m.Director) == 0 || len(m.Cast) < 8)) {
		enrichTMDB(ctx, it.ProviderID, &m)
	}
	return m, nil
}

// resolveEpisodeSynopsis resolves one episode's own title and synopsis (and,
// when a provider exposes them, runtime and air date). The series' Cinemeta
// blob (m) — already loaded and cached by cachedMeta before the detail renders
// — is consulted first: its Videos map is the only source that costs no
// network, so the common case resolves instantly. Only when it lacks the exact
// episode does the chain fall through to jellyfin (warm index only, never a
// full load) → tvmaze → tmdb.
func resolveEpisodeSynopsis(ctx context.Context, it Item, m CinMeta, jf *Jellyfin) (title, overview, runtime, aired string, ok bool) {
	if t, o, a, found := episodeSynopsisFromMeta(m, it); found && o != "" {
		// Cinemeta's Videos map is free but carries no runtime, so the
		// runtime is filled from a provider that has it.
		return t, o, resolveEpisodeRuntime(ctx, it, jf), airedDate(a), true
	}
	if jf != nil {
		if t, o, rt, a, found := episodeSynopsisJellyfin(ctx, jf, it); found && o != "" {
			return t, o, rt, a, true
		}
	}
	if t, o, rt, a, found := episodeSynopsisTVmaze(ctx, it.ProviderID, it.Season, it.Episode); found && o != "" {
		return t, o, rt, a, true
	}
	if t, o, rt, a, found := episodeSynopsisTMDB(ctx, it.ProviderID, it.Season, it.Episode); found && o != "" {
		return t, o, rt, a, true
	}
	return "", "", "", "", false
}

// resolveEpisodeRuntime returns an episode's runtime in "Xh YYm" form (or ""
// if no source supplies one). It is only reached when the cached Cinemeta
// blob already answered the synopsis, since Cinemeta carries no runtime.
func resolveEpisodeRuntime(ctx context.Context, it Item, jf *Jellyfin) string {
	if jf != nil {
		if _, _, rt, _, found := episodeSynopsisJellyfin(ctx, jf, it); found && rt != "" {
			return rt
		}
	}
	if _, _, rt, _, found := episodeSynopsisTVmaze(ctx, it.ProviderID, it.Season, it.Episode); found && rt != "" {
		return rt
	}
	if _, _, rt, _, found := episodeSynopsisTMDB(ctx, it.ProviderID, it.Season, it.Episode); found && rt != "" {
		return rt
	}
	return ""
}

// airedDate normalizes a provider's air-date into "2006-01-02" (or returns ""
// when unset). Sources differ: TVmaze/TMDB send "2006-01-02", while Cinemeta
// and Jellyfin send a full RFC3339 timestamp.
func airedDate(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.Format("2006-01-02")
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Format("2006-01-02")
	}
	return s
}

// episodeSynopsisFromMeta looks an episode up in an already-loaded Cinemeta
// blob's Videos map. Pure map scan, no network, no store read.
func episodeSynopsisFromMeta(m CinMeta, it Item) (string, string, string, bool) {
	if it.Season == nil || it.Episode == nil {
		return "", "", "", false
	}
	for _, v := range m.Videos {
		if v.Season == *it.Season && v.Episode == *it.Episode {
			return v.Title, v.Overview, v.Aired, true
		}
	}
	return "", "", "", false
}

// episodeSynopsisJellyfin reads the episode's Overview straight from the
// server (episode items expose it). It only serves from an already-warm index:
// building the index on a single detail click means a full paginated library
// pull, which is never worth one synopsis, so a cold index falls through.
func episodeSynopsisJellyfin(ctx context.Context, jf *Jellyfin, it Item) (string, string, string, string, bool) {
	if it.Season == nil || it.Episode == nil {
		return "", "", "", "", false
	}
	if jf.idx == nil || jf.UserID == "" {
		return "", "", "", "", false
	}
	v, ok := jf.idx[it.Key()]
	if !ok {
		return "", "", "", "", false
	}
	var ep struct {
		Name         string `json:"Name"`
		Overview     string `json:"Overview"`
		RunTimeTicks *int64 `json:"RunTimeTicks"`
		PremiereDate string `json:"PremiereDate"`
	}
	if _, err := jf.do(ctx, http.MethodGet, "/Users/"+jf.UserID+"/Items/"+v.id+"?Fields=Overview,RunTimeTicks,PremiereDate", &ep); err != nil {
		return "", "", "", "", false
	}
	var rt string
	if ep.RunTimeTicks != nil {
		rt = formatTMDBRuntime(int(*ep.RunTimeTicks / 10000 / 60000)) // 1 tick = 100ns
	}
	return ep.Name, strings.TrimSpace(ep.Overview), rt, airedDate(ep.PremiereDate), true
}

// episodeSynopsisTVmaze looks a single episode up via /shows/{id}/episodebynumber.
func episodeSynopsisTVmaze(ctx context.Context, imdbID string, season, episode *int) (string, string, string, string, bool) {
	if season == nil || episode == nil {
		return "", "", "", "", false
	}
	show, err := tvmazeLookup(ctx, imdbID)
	if err != nil {
		return "", "", "", "", false
	}
	u := fmt.Sprintf("%s/shows/%d/episodebynumber?season=%d&number=%d", tvmazeAPI, show.ID, *season, *episode)
	resp, err := doWithRetry(ctx, newClient(15*time.Second), RetryConfig{Min: 2 * time.Second}, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		return req, nil
	})
	if err != nil {
		return "", "", "", "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", "", "", false
	}
	var ep struct {
		Name    string `json:"name"`
		Summary string `json:"summary"`
		Runtime int    `json:"runtime"`
		Airdate string `json:"airdate"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ep); err != nil {
		return "", "", "", "", false
	}
	return ep.Name, stripHTML(ep.Summary), formatTMDBRuntime(ep.Runtime), ep.Airdate, true
}

// episodeSynopsisCinemeta reads an episode's title/synopsis/air date from the
// cached series blob's Videos map. Used where only the store is at hand; the
// detail modal prefers episodeSynopsisFromMeta on the already-loaded blob.
func episodeSynopsisCinemeta(st *Store, it Item) (string, string, string, bool) {
	m, _, ok, _ := st.GetMeta(itemMetaKey(it))
	if !ok {
		return "", "", "", false
	}
	return episodeSynopsisFromMeta(m, it)
}

// cinemetaEpisodeTitle looks up one episode's title from a series' cached
// Cinemeta Videos map, for the collapsible group's mini-rows.
func cinemetaEpisodeTitle(m CinMeta, season, episode int) string {
	for _, v := range m.Videos {
		if v.Season == season && v.Episode == episode {
			return v.Title
		}
	}
	return ""
}

// episodeSynopsisTMDB reads /tv/{id}/season/{s}/episode/{e} for its overview,
// runtime and air date.
func episodeSynopsisTMDB(ctx context.Context, imdbID string, season, episode *int) (string, string, string, string, bool) {
	if season == nil || episode == nil {
		return "", "", "", "", false
	}
	f, err := tmdbFind(ctx, imdbID)
	if err != nil || f.Kind != "series" {
		return "", "", "", "", false
	}
	b, err := tmdbGet(ctx, fmt.Sprintf("/tv/%d/season/%d/episode/%d", f.ID, *season, *episode))
	if err != nil {
		return "", "", "", "", false
	}
	var ep struct {
		Name     string `json:"name"`
		Overview string `json:"overview"`
		Runtime  int    `json:"runtime"`
		AirDate  string `json:"air_date"`
	}
	if err := json.Unmarshal(b, &ep); err != nil {
		return "", "", "", "", false
	}
	return ep.Name, strings.TrimSpace(ep.Overview), formatTMDBRuntime(ep.Runtime), ep.AirDate, true
}

// agregarrMaxIDs is the API's documented cap on IMDb ids per request
// (github.com/agregarr/imdb-ratings-api).
const agregarrMaxIDs = 100

// fetchAgregarrRating asks the keyless agregarr proxy (backed by IMDb's
// official title.ratings dataset) for a single item's IMDb rating. It is a
// batch-of-one wrapper over fetchRatingsBatch.
func fetchAgregarrRating(ctx context.Context, imdbID string) (string, error) {
	m, err := fetchRatingsBatch(ctx, []string{imdbID})
	if err != nil {
		return "", err
	}
	r, ok := m[imdbID]
	if !ok {
		return "", errors.New("agregarr: no rating for " + imdbID)
	}
	return r, nil
}

// fetchRatingsBatch asks the keyless agregarr proxy for the IMDb ratings of
// many titles at once, up to agregarrMaxIDs per request (smart batching: one
// round trip per chunk instead of one per title). It returns an id → rating
// map, omitting ids the dataset has no positive rating for.
func fetchRatingsBatch(ctx context.Context, ids []string) (map[string]string, error) {
	uniq := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	out := make(map[string]string, len(uniq))
	for i := 0; i < len(uniq); i += agregarrMaxIDs {
		end := i + agregarrMaxIDs
		if end > len(uniq) {
			end = len(uniq)
		}
		q := url.Values{}
		for _, id := range uniq[i:end] {
			q.Add("id", id)
		}
		u := fmt.Sprintf("%s/api/ratings?%s", agregarrAPI, q.Encode())
		resp, err := doWithRetry(ctx, newClient(15*time.Second), RetryConfig{}, func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("User-Agent", userAgent)
			return req, nil
		})
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("agregarr: HTTP %d", resp.StatusCode)
		}
		var rows []struct {
			ImdbID string   `json:"imdbId"`
			Rating *float64 `json:"rating"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
			resp.Body.Close()
			return nil, err
		}
		resp.Body.Close()
		for _, r := range rows {
			if r.Rating != nil && *r.Rating > 0 {
				out[r.ImdbID] = fmt.Sprintf("%.1f", *r.Rating)
			}
		}
	}
	return out, nil
}

// prewarmRatings smart-batches IMDb ratings for a set of items (the library
// rows): only the ones whose 24h rating cache is stale or missing are
// requested, in chunks of up to agregarrMaxIDs per request, and each result is
// written back to the cache. Per-item metadata paths then become pure cache
// hits and never touch the network for ratings.
func (s *Store) prewarmRatings(ctx context.Context, items []Item) {
	type want struct{ key, id string }
	seen := make(map[string]bool, len(items))
	var wants []want
	for _, it := range items {
		key := itemMetaKey(it)
		if seen[key] {
			continue
		}
		seen[key] = true
		if _, t, ok, _ := s.GetCache(string(KindRating), key); ok && time.Since(t) < s.ttlFor(KindRating) {
			continue // still fresh
		}
		wants = append(wants, want{key: key, id: it.ProviderID})
	}
	if len(wants) == 0 {
		return
	}
	ids := make([]string, 0, len(wants))
	for _, w := range wants {
		ids = append(ids, w.id)
	}
	ratings, err := fetchRatingsBatch(ctx, ids)
	if err != nil {
		log.Printf("prewarm ratings: %v", err)
		return
	}
	for _, w := range wants {
		if r, ok := ratings[w.id]; ok {
			_ = s.SetCache(string(KindRating), w.key, []byte(r))
		}
	}
}

func (m CinMeta) empty() bool { return m.ID == "" && m.Name == "" }

// fetchTVmaze looks a series up by IMDb ID via api.tvmaze.com (public, no
// auth, rate-limited to "at least 20 calls every 10 seconds" per IP). TVmaze
// only covers TV, so movies skip this step. A 429 is retried once with a
// short pause, per the TVmaze API docs.
func fetchTVmaze(ctx context.Context, imdbID string) (CinMeta, error) {
	show, err := tvmazeLookup(ctx, imdbID)
	if err != nil {
		return CinMeta{}, err
	}
	m := CinMeta{
		ID:          imdbID,
		Name:        show.Name,
		Type:        "series",
		Genres:      show.Genres,
		Description: stripHTML(show.Summary),
		Poster:      show.Image.Medium,
	}
	if m.Poster == "" {
		m.Poster = show.Image.Original
	}
	if show.Rating.Average > 0 {
		m.ImdbRating = fmt.Sprintf("%.1f", show.Rating.Average)
	}
	if len(show.Premiered) >= 4 {
		if len(show.Ended) >= 4 {
			m.ReleaseInfo = show.Premiered[:4] + "-" + show.Ended[:4]
		} else {
			// Still airing (no end date yet): emit a trailing hyphen so
			// seriesReleaseInfo renders it as "1994-∞".
			m.ReleaseInfo = show.Premiered[:4] + "-"
		}
	}
	if cast, err := fetchTVmazeCast(ctx, show.ID); err == nil {
		m.Cast = cast
	}
	return m, nil
}

// tvmazeLookup resolves a series by IMDb id via TVmaze's lookup endpoint. It
// returns the parsed show (whose ID is needed to fetch the cast). Shared by
// fetchTVmaze and the Cinemeta cast-merge path.
type tvmazeShow struct {
	ID        int      `json:"id"`
	Name      string   `json:"name"`
	Summary   string   `json:"summary"`
	Genres    []string `json:"genres"`
	Premiered string   `json:"premiered"`
	Ended     string   `json:"ended"`
	Rating    struct {
		Average float64 `json:"average"`
	} `json:"rating"`
	Image struct {
		Medium   string `json:"medium"`
		Original string `json:"original"`
	} `json:"image"`
}

func tvmazeLookup(ctx context.Context, imdbID string) (tvmazeShow, error) {
	u := fmt.Sprintf("%s/lookup/shows?imdb=%s", tvmazeAPI, url.QueryEscape(imdbID))
	// TVmaze rate limits to ~20 calls / 10s per IP and tells clients to simply
	// back off a couple of seconds on 429, so Min matches that cadence.
	resp, err := doWithRetry(ctx, newClient(15*time.Second), RetryConfig{Min: 2 * time.Second}, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		return req, nil
	})
	if err != nil {
		return tvmazeShow{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return tvmazeShow{}, fmt.Errorf("tvmaze lookup: HTTP %d", resp.StatusCode)
	}
	var show tvmazeShow
	if err := json.NewDecoder(resp.Body).Decode(&show); err != nil {
		return tvmazeShow{}, err
	}
	if show.ID == 0 && show.Name == "" {
		return tvmazeShow{}, errors.New("tvmaze: empty show")
	}
	return show, nil
}

func fetchTVmazeCast(ctx context.Context, showID int) ([]string, error) {
	u := fmt.Sprintf("%s/shows/%d/cast", tvmazeAPI, showID)
	resp, err := doWithRetry(ctx, newClient(15*time.Second), RetryConfig{Min: 2 * time.Second}, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tvmaze cast: HTTP %d", resp.StatusCode)
	}
	var cast []struct {
		Person struct {
			Name string `json:"name"`
		} `json:"person"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&cast); err != nil {
		return nil, err
	}
	var names []string
	for _, c := range cast {
		if c.Person.Name != "" {
			names = append(names, c.Person.Name)
		}
	}
	return names, nil
}

// mergeTVmazeCast enriches a series' cast with TVmaze's fuller regular cast
// when the primary source returned only a thin list (Cinemeta typically
// yields ~3 names for a series). Best effort: any failure leaves m.Cast as-is,
// so the detail view never regresses below what the primary source gave.
func mergeTVmazeCast(ctx context.Context, imdbID string, m *CinMeta) {
	if len(m.Cast) >= 8 {
		return
	}
	show, err := tvmazeLookup(ctx, imdbID)
	if err != nil {
		return
	}
	cast, err := fetchTVmazeCast(ctx, show.ID)
	if err != nil || len(cast) == 0 {
		return
	}
	m.Cast = mergeCast(m.Cast, cast)
}

// maxCast is the largest cast list rendered in a detail view. TV series and
// movies both funnel their merged cast through here so the cap is enforced in
// one place.
const maxCast = 20

// mergeCast keeps the primary source's order first, then appends names from
// add that aren't already present, capped at maxCast. Shared by the TVmaze
// series merge and the TMDB movie cast enrichment.
func mergeCast(primary, add []string) []string {
	seen := make(map[string]bool, len(primary)+len(add))
	merged := make([]string, 0, min(len(primary)+len(add), maxCast))
	for _, n := range primary {
		if n != "" && !seen[n] {
			seen[n] = true
			merged = append(merged, n)
		}
	}
	for _, n := range add {
		if n != "" && !seen[n] && len(merged) < maxCast {
			seen[n] = true
			merged = append(merged, n)
		}
	}
	return merged
}

// ---- TMDB metadata source ----

const (
	tmdbPosterBase = "https://image.tmdb.org/t/p/w500"
	tmdbBackBase   = "https://image.tmdb.org/t/p/original"
)

// tmdbGet runs a GET against the TMDB API for a path like "/movie/{id}" and
// returns the raw JSON body. It errors when no key is set so callers treat a
// missing key as "TMDB disabled", and it returns the HTTP error on failure.
func tmdbGet(ctx context.Context, path string) ([]byte, error) {
	if tmdbKey() == "" {
		return nil, errors.New("tmdb: no api key")
	}
	u := tmdbAPI + path
	resp, err := doWithRetry(ctx, newClient(15*time.Second), RetryConfig{Min: time.Second}, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		q := req.URL.Query()
		q.Set("api_key", tmdbKey())
		req.URL.RawQuery = q.Encode()
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tmdb %s: HTTP %d", path, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// tmdbFind looks up a title by IMDb ID via /find (external_source=imdb_id). The
// endpoint returns up to one movie and one TV result, never both; tv_results
// wins for a series, movie_results otherwise. It returns the TMDB id and kind
// plus the basics shared by both result shapes.
func tmdbFind(ctx context.Context, imdbID string) (tmdbFindResult, error) {
	var out struct {
		MovieResults []struct {
			ID           int64   `json:"id"`
			Title        string  `json:"title"`
			Overview     string  `json:"overview"`
			PosterPath   string  `json:"poster_path"`
			BackdropPath string  `json:"backdrop_path"`
			ReleaseDate  string  `json:"release_date"`
			VoteAverage  float64 `json:"vote_average"`
		} `json:"movie_results"`
		TVResults []struct {
			ID           int64   `json:"id"`
			Name         string  `json:"name"`
			Overview     string  `json:"overview"`
			PosterPath   string  `json:"poster_path"`
			BackdropPath string  `json:"backdrop_path"`
			FirstAirDate string  `json:"first_air_date"`
			VoteAverage  float64 `json:"vote_average"`
		} `json:"tv_results"`
	}
	b, err := tmdbGet(ctx, "/find/"+url.PathEscape(imdbID)+"?external_source=imdb_id")
	if err != nil {
		return tmdbFindResult{}, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return tmdbFindResult{}, err
	}
	if len(out.TVResults) > 0 {
		t := out.TVResults[0]
		return tmdbFindResult{Kind: "series", ID: t.ID, Name: t.Name,
			Overview: t.Overview, PosterPath: t.PosterPath, BackdropPath: t.BackdropPath,
			ReleaseInfo: t.FirstAirDate}, nil
	}
	if len(out.MovieResults) > 0 {
		m := out.MovieResults[0]
		return tmdbFindResult{Kind: "movie", ID: m.ID, Name: m.Title,
			Overview: m.Overview, PosterPath: m.PosterPath, BackdropPath: m.BackdropPath,
			ReleaseInfo: m.ReleaseDate}, nil
	}
	return tmdbFindResult{}, errors.New("tmdb: no result for " + imdbID)
}

// tmdbPosterURL resolves the image.tmdb.org poster URL for an IMDb id. It is
// only used by the lazy fallback endpoint (tmdbPosterFallback), never by any
// prewarm path, and requires the TMDB key.
func tmdbPosterURL(ctx context.Context, imdbID string) (string, error) {
	f, err := tmdbFind(ctx, imdbID)
	if err != nil {
		return "", err
	}
	if f.PosterPath == "" {
		return "", errors.New("tmdb: no poster for " + imdbID)
	}
	return tmdbPosterBase + f.PosterPath, nil
}

// tmdbFindResult is the shared output of tmdbFind: the TMDB id, its kind, and
// the basics that don't need a follow-up details call.
type tmdbFindResult struct {
	Kind         string // "movie" or "series"
	ID           int64
	Name         string
	Overview     string
	PosterPath   string
	BackdropPath string
	ReleaseInfo  string
}

// tmdbDetails fetches /movie/{id} or /tv/{id} for the fields absent from the
// find result: genre names and runtime (movie) or created_by (series).
func tmdbDetails(ctx context.Context, f tmdbFindResult) (tmdbDetailsResult, error) {
	var r tmdbDetailsResult
	path := "/movie/" + strconv.FormatInt(f.ID, 10)
	if f.Kind == "series" {
		path = "/tv/" + strconv.FormatInt(f.ID, 10)
	}
	b, err := tmdbGet(ctx, path)
	if err != nil {
		return r, err
	}
	// Split decoding so each kind only demands its own fields.
	if f.Kind == "series" {
		var tv struct {
			FirstAirDate string `json:"first_air_date"`
			LastAirDate  string `json:"last_air_date"`
			Genres       []struct {
				Name string `json:"name"`
			} `json:"genres"`
			EpisodeRuntime []int `json:"episode_run_time"`
			CreatedBy      []struct {
				Name string `json:"name"`
			} `json:"created_by"`
		}
		if err := json.Unmarshal(b, &tv); err != nil {
			return r, err
		}
		r.Genres = genreNames(tv.Genres)
		for _, c := range tv.CreatedBy {
			if c.Name != "" {
				r.CreatedBy = append(r.CreatedBy, c.Name)
			}
		}
		if len(tv.EpisodeRuntime) > 0 {
			r.RuntimeMin = tv.EpisodeRuntime[0]
		}
		if tv.FirstAirDate != "" && tv.LastAirDate != "" {
			r.ReleaseInfo = yearOf(tv.FirstAirDate) + "-" + yearOf(tv.LastAirDate)
		} else if tv.FirstAirDate != "" {
			r.ReleaseInfo = yearOf(tv.FirstAirDate)
		}
		return r, nil
	}
	var movie struct {
		Runtime     int    `json:"runtime"`
		ReleaseDate string `json:"release_date"`
		Genres      []struct {
			Name string `json:"name"`
		} `json:"genres"`
	}
	if err := json.Unmarshal(b, &movie); err != nil {
		return r, err
	}
	r.Genres = genreNames(movie.Genres)
	r.RuntimeMin = movie.Runtime
	r.ReleaseInfo = yearOf(movie.ReleaseDate)
	return r, nil
}

type tmdbDetailsResult struct {
	Genres      []string
	RuntimeMin  int
	CreatedBy   []string
	ReleaseInfo string
}

// tmdbTrailer returns the first trailer in /{movie|tv}/{id}/videos that is a
// YouTube "Trailer" (clips/featurettes sort first, so they must be filtered).
func tmdbTrailer(ctx context.Context, f tmdbFindResult) (string, error) {
	media := "movie"
	if f.Kind == "series" {
		media = "tv"
	}
	b, err := tmdbGet(ctx, "/"+media+"/"+strconv.FormatInt(f.ID, 10)+"/videos")
	if err != nil {
		return "", err
	}
	var out struct {
		Results []struct {
			Key  string `json:"key"`
			Site string `json:"site"`
			Type string `json:"type"`
		} `json:"results"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return "", err
	}
	for _, v := range out.Results {
		if v.Type == "Trailer" && v.Site == "YouTube" && v.Key != "" {
			return "https://www.youtube.com/watch?v=" + v.Key, nil
		}
	}
	return "", errors.New("tmdb: no trailer")
}

// tmdbCredits returns the cast names plus, for movies, the director crew
// role. Series crew has no reliable director, so Director is only set for
// movies.
func tmdbCredits(ctx context.Context, f tmdbFindResult) (cast []string, director []string, err error) {
	media := "movie"
	if f.Kind == "series" {
		media = "tv"
	}
	b, err := tmdbGet(ctx, "/"+media+"/"+strconv.FormatInt(f.ID, 10)+"/credits")
	if err != nil {
		return nil, nil, err
	}
	var out struct {
		Cast []struct {
			Name string `json:"name"`
		} `json:"cast"`
		Crew []struct {
			Name string `json:"name"`
			Job  string `json:"job"`
		} `json:"crew"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, nil, err
	}
	for _, c := range out.Cast {
		if c.Name != "" {
			cast = append(cast, c.Name)
		}
	}
	if f.Kind == "movie" {
		for _, c := range out.Crew {
			if c.Job == "Director" && c.Name != "" {
				director = append(director, c.Name)
			}
		}
	}
	return cast, director, nil
}

func genreNames(genres []struct {
	Name string `json:"name"`
}) []string {
	var out []string
	for _, g := range genres {
		if g.Name != "" {
			out = append(out, g.Name)
		}
	}
	return out
}

// tmdbReleaseInfo folds a find-level release/air date into "yyyy" (or
// "yyyy-yyyy" when details provided both bounds).
func (f tmdbFindResult) tmdbReleaseInfo(details tmdbDetailsResult) string {
	if details.ReleaseInfo != "" {
		return details.ReleaseInfo
	}
	return yearOf(f.ReleaseInfo)
}

// fetchTMDB assembles a full CinMeta from TMDB (find + details + videos +
// credits). It is the last-resort fallback when Cinemeta and TVmaze both
// fail, so it packs in the rich fields. Returns an error when the key is
// empty (treated by the chain as "no source", not a crash).
func fetchTMDB(ctx context.Context, mtype, imdbID string) (CinMeta, error) {
	f, err := tmdbFind(ctx, imdbID)
	if err != nil {
		return CinMeta{}, err
	}
	m := CinMeta{
		ID:          imdbID,
		Type:        mtype,
		Name:        f.Name,
		Description: f.Overview,
		Poster:      f.PosterPath,
		Background:  f.BackdropPath,
	}
	if m.Name == "" {
		return CinMeta{}, errors.New("tmdb: empty result for " + imdbID)
	}
	if f.PosterPath != "" {
		m.Poster = tmdbPosterBase + f.PosterPath
	}
	if f.BackdropPath != "" {
		m.Background = tmdbBackBase + f.BackdropPath
	}
	details, err := tmdbDetails(ctx, f)
	if err == nil {
		m.Genres = details.Genres
		m.ReleaseInfo = f.tmdbReleaseInfo(details)
		if f.Kind == "movie" && details.RuntimeMin > 0 {
			m.Runtime = formatTMDBRuntime(details.RuntimeMin)
		}
		if len(details.CreatedBy) > 0 {
			m.Creator = details.CreatedBy
		}
	}
	if trailer, terr := tmdbTrailer(ctx, f); terr == nil {
		m.TrailerURL = trailer
	}
	if cast, director, cerr := tmdbCredits(ctx, f); cerr == nil {
		m.Cast = cast
		if len(m.Cast) > maxCast {
			m.Cast = m.Cast[:maxCast]
		}
		if f.Kind == "movie" && len(director) > 0 {
			m.Director = director
		}
	}
	return m, nil
}

// fetchTMDBCreator looks up a series' creators via TMDB's /tv/{id} created_by,
// the reliable creator source (TV credits have no Creator job). Movies are
// never called here.
func fetchTMDBCreator(ctx context.Context, imdbID string) ([]string, error) {
	f, err := tmdbFind(ctx, imdbID)
	if err != nil {
		return nil, err
	}
	if f.Kind != "series" {
		return nil, errors.New("tmdb: not a series")
	}
	d, err := tmdbDetails(ctx, f)
	if err != nil {
		return nil, err
	}
	if len(d.CreatedBy) == 0 {
		return nil, errors.New("tmdb: no creators")
	}
	return d.CreatedBy, nil
}

// enrichTMDB fills the TMDB-backed fields Cinemeta/TVmaze left empty: the
// trailer (/videos) and, for movies, the director (credits) plus a fuller
// cast when the primary source returned only a thin one. Best effort — any
// failure leaves m unchanged so the detail view keeps the primary data.
func enrichTMDB(ctx context.Context, imdbID string, m *CinMeta) {
	f, err := tmdbFind(ctx, imdbID)
	if err != nil {
		return
	}
	if m.TrailerURL == "" {
		if trailer, terr := tmdbTrailer(ctx, f); terr == nil {
			m.TrailerURL = trailer
		}
	}
	if f.Kind == "movie" && (len(m.Director) == 0 || len(m.Cast) < 8) {
		cast, director, cerr := tmdbCredits(ctx, f)
		if cerr != nil {
			return
		}
		if len(m.Director) == 0 && len(director) > 0 {
			m.Director = director
		}
		// Cinemeta carries only a handful of cast for movies (often 3) while
		// TMDB lists the full cast. When the primary source yielded a thin
		// cast, merge in TMDB's so the detail view stays rich.
		if len(m.Cast) < 8 {
			m.Cast = mergeCast(m.Cast, cast)
		}
	}
}

// formatTMDBRuntime renders a runtime in minutes compactly: "1h 2m" for an
// hour or more (bare "2h" when on the hour), and bare minutes ("51m") below
// that.
func formatTMDBRuntime(minutes int) string {
	if minutes <= 0 {
		return ""
	}
	if h, m := minutes/60, minutes%60; h > 0 {
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh %dm", h, m)
	}
	return fmt.Sprintf("%dm", minutes)
}

var tagRe = regexp.MustCompile(`<[^>]*>`)

func stripHTML(s string) string {
	s = tagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return strings.TrimSpace(strings.Join(strings.Fields(s), " "))
}

// metahubPoster returns the deterministic Cinemeta poster URL for an IMDb id
// (the same images.metahub.space scheme Stremio items carry). It is the
// last-resort poster fallback when neither metadata nor the library row
// provides one, so every card reliably loads a real image.
func metahubPoster(imdbID string) string {
	return "https://images.metahub.space/poster/medium/" + imdbID + "/img"
}

// posterOrMetahub returns the artwork a source actually carried, else the
// deterministic metahub poster for the (IMDb) id, so pulls never write an
// empty poster_url into the library snapshot (Stremio datastore records
// often omit "poster"; Trakt exports never carry one).
func posterOrMetahub(poster, imdbID string) string {
	if poster != "" {
		return poster
	}
	return metahubPoster(imdbID)
}

// metahubBackground mirrors metahubPoster for the modal backdrop.
func metahubBackground(imdbID string) string {
	return "https://images.metahub.space/background/medium/" + imdbID + "/img"
}

// legacyWikimediaPoster matches the old, broken Wikidata poster URLs
// (commons.wikimedia.org/wiki/Special:FilePath/…) that older caches may hold.
// They double-escape spaces and point at non-poster images, so they 500/404;
// renderers strip them so the metahub fallback applies.
var legacyWikimediaPoster = regexp.MustCompile(`(^|/)commons\.wikimedia\.org/wiki/Special:FilePath`)

// sanitizeMeta drops known-unusable image URLs from cached metadata so the
// modal's fallback chain can supply a working image instead.
func sanitizeMeta(m *CinMeta) {
	if m.Poster != "" && legacyWikimediaPoster.MatchString(m.Poster) {
		m.Poster = ""
	}
	if m.Background != "" && legacyWikimediaPoster.MatchString(m.Background) {
		m.Background = ""
	}
}

func yearOf(iso string) string {
	if len(iso) >= 4 {
		return iso[:4]
	}
	return ""
}

// seriesReleaseInfo renders a continuing series' year range with an explicit
// open end ("1989-∞"). Cinemeta marks still-running series with a trailing en
// dash ("1989–") and TVmaze with a trailing hyphen ("1994-"), since neither
// has an end date; both normalize here. Ended series and movies pass through
// unchanged.
func seriesReleaseInfo(ri string) string {
	t := strings.TrimSpace(ri)
	if t == "" {
		return ri
	}
	if strings.HasSuffix(t, "–") {
		return t[:len(t)-len("–")] + "-∞"
	}
	if strings.HasSuffix(t, "-") {
		return t[:len(t)-1] + "-∞"
	}
	return ri
}

// flattenCinemetaCast normalizes Cinemeta's cast field, which is either an
// array of plain names or an array of {name} objects, into a name list.
func flattenCinemetaCast(raw json.RawMessage) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var one string
		if json.Unmarshal(trimmed, &one) == nil && one != "" {
			return []string{one}
		}
		return nil
	}
	var names []string
	if err := json.Unmarshal(trimmed, &names); err == nil {
		return names
	}
	names = nil
	var objects []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(trimmed, &objects); err == nil {
		for _, o := range objects {
			if o.Name != "" {
				names = append(names, o.Name)
			}
		}
	}
	return names
}
