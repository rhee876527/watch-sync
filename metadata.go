package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// All metadata sources are overridable in tests.
var (
	cinemetaAPI      = "https://v3-cinemeta.strem.io"
	tvmazeAPI        = "https://api.tvmaze.com"
	wikidataQueryAPI = "https://query.wikidata.org"
	agregarrAPI      = "https://api.agregarr.org"
)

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
}

func itemMetaType(it Item) string {
	if it.Type == Movie {
		return "movie"
	}
	return "series" // episodes and series share the series record
}

func itemMetaKey(it Item) string { return itemMetaType(it) + ":" + it.ProviderID }

// fetchCinemeta GETs v3-cinemeta.strem.io/meta/{type}/{id}.json (public, no
// auth) and flattens cast to names. Per the Stremio addon protocol, the
// "meta" field may be a single object or an array, so both are accepted.
func fetchCinemeta(ctx context.Context, mtype, id string) (CinMeta, error) {
	u := fmt.Sprintf("%s/meta/%s/%s.json", cinemetaAPI, url.PathEscape(mtype), url.PathEscape(id))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return CinMeta{}, err
	}
	resp, err := newClient(15 * time.Second).Do(req)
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
	// and {name} objects in some mirrors, so both are accepted.
	type castMeta struct {
		CinMeta
		Cast json.RawMessage `json:"cast"`
	}
	apply := func(cm castMeta) (CinMeta, error) {
		if cm.ID == "" && cm.Name == "" {
			return CinMeta{}, errors.New("cinemeta: empty meta")
		}
		m := cm.CinMeta
		m.Cast = flattenCinemetaCast(cm.Cast)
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
		return apply(arr[0])
	}
	var cm castMeta
	if err := json.Unmarshal(trimmed, &cm); err != nil {
		return CinMeta{}, err
	}
	return apply(cm)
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

// fetchMetadata tries Cinemeta first, then TVmaze (series only), then
// Wikidata, returning the first source that yields usable data. Every source
// is public and keyless, so nothing depends on optional clients or keys.
// Wikidata lacks an IMDb rating, so that one field is filled afterwards from
// the keyless agregarr ratings proxy when it is empty.
func fetchMetadata(ctx context.Context, it Item) (CinMeta, error) {
	mtype := itemMetaType(it)
	m, err := fetchCinemeta(ctx, mtype, it.ProviderID)
	if err != nil || m.empty() {
		if mtype == "series" {
			m, err = fetchTVmaze(ctx, it.ProviderID)
		}
		if err != nil || m.empty() {
			m, err = fetchWikidata(ctx, mtype, it.ProviderID)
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
	// which is richer than Wikidata's P170/P50 tagging, so map that onto
	// Creator first. When Cinemeta has no writer, fall back to the Wikidata
	// creator lookup (best effort — the detail view just omits the line if both
	// are empty). Movies keep Director from Cinemeta instead.
	if mtype == "series" {
		if len(m.Creator) == 0 && len(m.Writer) > 0 {
			m.Creator = m.Writer
		}
		if len(m.Creator) == 0 {
			if c, cerr := fetchWikidataCreator(ctx, it.ProviderID); cerr == nil {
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
	return m, nil
}

// fetchAgregarrRating asks the keyless agregarr proxy (backed by IMDb's
// official title.ratings dataset) for an item's IMDb rating.
func fetchAgregarrRating(ctx context.Context, imdbID string) (string, error) {
	u := fmt.Sprintf("%s/api/ratings?id=%s", agregarrAPI, url.QueryEscape(imdbID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := newClient(15 * time.Second).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("agregarr: HTTP %d", resp.StatusCode)
	}
	var out []struct {
		ImdbID string   `json:"imdbId"`
		Rating *float64 `json:"rating"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	for _, r := range out {
		if r.ImdbID == imdbID && r.Rating != nil && *r.Rating > 0 {
			return fmt.Sprintf("%.1f", *r.Rating), nil
		}
	}
	return "", errors.New("agregarr: no rating for " + imdbID)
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return tvmazeShow{}, err
	}
	req.Header.Set("User-Agent", userAgent)
	client := newClient(15 * time.Second)
	var resp *http.Response
	for attempt := 0; attempt < 2; attempt++ {
		resp, err = client.Do(req)
		if err == nil && resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			time.Sleep(2 * time.Second)
			continue
		}
		break
	}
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := newClient(15 * time.Second).Do(req)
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
	// Keep the primary source's order first, then append TVmaze names that
	// aren't already present.
	seen := make(map[string]bool, len(m.Cast)+len(cast))
	merged := make([]string, 0, len(m.Cast)+len(cast))
	for _, n := range m.Cast {
		if n != "" && !seen[n] {
			seen[n] = true
			merged = append(merged, n)
		}
	}
	for _, n := range cast {
		if n != "" && !seen[n] {
			seen[n] = true
			merged = append(merged, n)
		}
	}
	m.Cast = merged
}

// fetchWikidata looks an item up by IMDb ID (property P345) via Wikidata's
// public SPARQL endpoint. Keyless and very stable, but Wikidata carries no
// IMDb rating, so ImdbRating stays empty here.
func fetchWikidata(ctx context.Context, mtype, imdbID string) (CinMeta, error) {
	q := `SELECT ?item ?itemLabel ?desc ?releasedate ?runtime ?runtimeUnit ?poster
  (GROUP_CONCAT(DISTINCT ?genreLabel; SEPARATOR="|") AS ?genres)
  (GROUP_CONCAT(DISTINCT ?actorLabel; SEPARATOR="|") AS ?cast)
WHERE {
  ?item wdt:P345 "` + imdbID + `" .
  OPTIONAL { ?item wdt:P577 ?releasedate . }
  OPTIONAL {
    ?item p:P2047 ?durStmt .
    ?durStmt ps:P2047 ?runtime .
    ?durStmt psv:P2047/wikibase:quantityUnit ?runtimeUnit .
  }
  OPTIONAL { ?item rdfs:label ?itemLabel . FILTER(LANG(?itemLabel) = "en") }
  OPTIONAL { ?item schema:description ?desc . FILTER(LANG(?desc) = "en") }
  OPTIONAL { ?item wdt:P136 ?genre . OPTIONAL { ?genre rdfs:label ?genreLabel . FILTER(LANG(?genreLabel) = "en") } }
  OPTIONAL { ?item wdt:P161 ?actor . OPTIONAL { ?actor rdfs:label ?actorLabel . FILTER(LANG(?actorLabel) = "en") } }
  OPTIONAL { ?item wdt:P18 ?poster . }
}
GROUP BY ?item ?itemLabel ?desc ?releasedate ?runtime ?runtimeUnit ?poster
LIMIT 1`
	u := fmt.Sprintf("%s/sparql?query=%s&format=json", wikidataQueryAPI, url.QueryEscape(q))
	rows, err := sparqlQuery(ctx, u)
	if err != nil {
		return CinMeta{}, err
	}
	if len(rows) == 0 {
		return CinMeta{}, errors.New("wikidata: no item for " + imdbID)
	}
	row := rows[0]
	val := func(k string) string {
		if v, ok := row[k]; ok {
			return v.Value
		}
		return ""
	}
	m := CinMeta{
		ID:          imdbID,
		Type:        mtype,
		Name:        val("itemLabel"),
		Description: val("desc"),
	}
	if m.Name == "" {
		return CinMeta{}, errors.New("wikidata: empty item")
	}
	m.ReleaseInfo = yearOf(val("releasedate"))
	m.Runtime = formatRuntime(val("runtime"), val("runtimeUnit"))
	m.Genres = splitPipe(val("genres"))
	m.Cast = splitPipe(val("cast"))
	if len(m.Cast) > 12 {
		m.Cast = m.Cast[:12]
	}
	// No poster from Wikidata: P18 is "an image of the subject" (often a
	// graffiti shot, a logo, or a double-escaped Special:FilePath URL), not
	// a reliable movie poster. Renderers fall back to the deterministic
	// metahub URL derived from the IMDb id instead.
	return m, nil
}

// sparqlQuery runs a GET against the Wikidata SPARQL endpoint and decodes the
// result bindings. Used by the metadata and series-creator lookups.
func sparqlQuery(ctx context.Context, u string) ([]map[string]struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/sparql-results+json")
	req.Header.Set("User-Agent", userAgent)
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("wikidata: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Results struct {
			Bindings []map[string]struct {
				Type  string `json:"type"`
				Value string `json:"value"`
			} `json:"bindings"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Results.Bindings, nil
}

// fetchWikidataCreator looks up the creators of a series by IMDb ID via
// Wikidata. Series have no single director, so we use the creator properties
// P170 (creator) and P50 (author) — not P57 (director), which lists per-episode
// directors for a series. TVmaze's created_by is empty for most shows, so
// Wikidata is the reliable source. Movies are never called here: they carry
// Director (Cinemeta) instead.
func fetchWikidataCreator(ctx context.Context, imdbID string) ([]string, error) {
	q := `SELECT ?item (GROUP_CONCAT(DISTINCT ?creatorLabel; SEPARATOR="|") AS ?creators)
WHERE {
  ?item wdt:P345 "` + imdbID + `" .
  { ?item wdt:P170 ?creator . } UNION { ?item wdt:P50 ?creator . }
  ?creator rdfs:label ?creatorLabel . FILTER(LANG(?creatorLabel) = "en")
}
GROUP BY ?item
LIMIT 1`
	u := fmt.Sprintf("%s/sparql?query=%s&format=json", wikidataQueryAPI, url.QueryEscape(q))
	rows, err := sparqlQuery(ctx, u)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("wikidata: no creator for " + imdbID)
	}
	return splitPipe(rows[0]["creators"].Value), nil
}

var tagRe = regexp.MustCompile(`<[^>]*>`)

func stripHTML(s string) string {
	s = tagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return strings.TrimSpace(strings.Join(strings.Fields(s), " "))
}

func base(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// metahubPoster returns the deterministic Cinemeta poster URL for an IMDb id
// (the same images.metahub.space scheme Stremio items carry). It is the
// last-resort poster fallback when neither metadata nor the library row
// provides one, so every card reliably loads a real image.
func metahubPoster(imdbID string) string {
	return "https://images.metahub.space/poster/medium/" + imdbID + "/img"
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

// formatRuntime converts a Wikidata P2047 duration to "Xh YYm". The property
// allows a wide range of units (second/minute/hour/day/week/month/year/...,
// see the property's allowed-units constraint), so the unit QID returned by
// the SPARQL query is used; unknown units yield no runtime.
func formatRuntime(value, unit string) string {
	n, err := strconv.ParseFloat(value, 64)
	if err != nil || n <= 0 {
		return ""
	}
	var min float64
	switch base(unit) {
	case "Q11574": // second
		min = n / 60
	case "Q7727": // minute
		min = n
	case "Q25235": // hour
		min = n * 60
	default:
		return ""
	}
	return fmt.Sprintf("%dh %02dm", int(min)/60, int(min)%60)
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

func splitPipe(s string) []string {
	var out []string
	for _, p := range strings.Split(s, "|") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
