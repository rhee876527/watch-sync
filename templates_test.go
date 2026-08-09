package main

import (
	"fmt"
	"strings"
	"testing"
)

func renderFrag(t *testing.T, name string, data any) string {
	t.Helper()
	var b strings.Builder
	if err := parseTemplates().ExecuteTemplate(&b, name, data); err != nil {
		t.Fatalf("render %s: %v", name, err)
	}
	return b.String()
}

func libraryRowFor(it Item) LibraryRow {
	return LibraryRow{Item: it}
}

func TestItemsPosterFallbackTier(t *testing.T) {
	fb := "/poster/tmdb?imdb=tt0903747"
	row := libraryRowFor(Item{ProviderID: "tt0903747", Title: "Breaking Bad", PosterURL: metahubPoster("tt0903747")})
	row.FallbackPoster = fb
	frag := renderFrag(t, "items", itemsData{Rows: []displayRow{{Row: row}}})
	want := fmt.Sprintf(`data-fb="%s"`, fb)
	if !strings.Contains(frag, want) {
		t.Fatalf("expected data-fb to carry the tmdb fallback tier %q, got:\n%s", want, frag)
	}
	if strings.Contains(frag, `data-fb="`+metahubPoster("tt0903747")+`"`) {
		t.Fatalf("tmdb fallback tier must shadow metahub, got:\n%s", frag)
	}
}

func TestOptFallback(t *testing.T) {
	if got := optFallback("https://x/p.jpg", metahubPoster("tt0111161")); got != metahubPoster("tt0111161") {
		t.Fatalf("distinct candidate not returned: %q", got)
	}
	if got := optFallback(metahubPoster("tt0111161"), metahubPoster("tt0111161")); got != "" {
		t.Fatalf("equal src/candidate should be empty, got %q", got)
	}
	if got := optFallback("", metahubPoster("tt0111161")); got != "" {
		t.Fatalf("empty src should yield empty fallback, got %q", got)
	}
	if got := optFallback("https://x/p.jpg", ""); got != "" {
		t.Fatalf("empty candidate should yield empty fallback, got %q", got)
	}
}

func TestItemsPosterFallbackAttr(t *testing.T) {
	// Library poster different from metahub → data-fb carries the metahub URL.
	frag := renderFrag(t, "items", itemsData{Rows: []displayRow{
		{Row: libraryRowFor(Item{ProviderID: "tt0111161", Title: "Shawshank", PosterURL: "https://jellyfin.local/img.jpg"})},
	}})
	if !strings.Contains(frag, `data-fb="`+metahubPoster("tt0111161")+`"`) {
		t.Fatalf("expected data-fb fallback, got:\n%s", frag)
	}

	// Library poster already the metahub URL → no data-fb attribute.
	frag = renderFrag(t, "items", itemsData{Rows: []displayRow{
		{Row: libraryRowFor(Item{ProviderID: "tt0111161", Title: "Shawshank", PosterURL: metahubPoster("tt0111161")})},
	}})
	if strings.Contains(frag, "data-fb=") {
		t.Fatalf("did not expect data-fb for metahub-only poster, got:\n%s", frag)
	}
}

func TestTypeIcon(t *testing.T) {
	frag := renderFrag(t, "items", itemsData{Rows: []displayRow{
		{Row: libraryRowFor(Item{ProviderID: "tt0111161", Type: Movie, Title: "The Shawshank Redemption"})},
		{Row: libraryRowFor(Item{ProviderID: "tt0903747", Type: Series, Title: "Breaking Bad"})},
		{Row: libraryRowFor(Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(1), Title: "Breaking Bad"})},
	}})
	for _, want := range []string{
		`class="type-icon"`,
		`<title>Movie</title>`,
		`<title>Series</title>`,
		`<title>Episode</title>`,
	} {
		if !strings.Contains(frag, want) {
			t.Fatalf("expected icon markup %q, got:\n%s", want, frag)
		}
	}
	if strings.Contains(frag, `<td>movie</td>`) || strings.Contains(frag, `<td>series</td>`) || strings.Contains(frag, `<td>episode</td>`) {
		t.Fatalf("type text must be replaced by icons, got:\n%s", frag)
	}
}

func TestItemsGroupRow(t *testing.T) {
	rep := libraryRowFor(Item{ProviderID: "tt0903747", Type: Episode, Title: "Breaking Bad", PosterURL: metahubPoster("tt0903747")})
	ep := libraryRowFor(Item{ProviderID: "tt0903747", Type: Episode, Title: "Breaking Bad", Season: iptr(1), Episode: iptr(2)})
	ep.InJellyfin = true
	frag := renderFrag(t, "items", itemsData{Rows: []displayRow{
		{Row: rep, IsGroup: true, Count: 2, WatchedCount: 1, Seasons: "S1", AnyJellyfin: true, Episodes: []LibraryRow{rep, ep}},
	}})
	if !strings.Contains(frag, `<tr class="clickable ep-group"`) {
		t.Fatalf("expected ep-group row, got:\n%s", frag)
	}
	if !strings.Contains(frag, `class="ep-toggle"`) {
		t.Fatalf("expected expander widget, got:\n%s", frag)
	}
	if !strings.Contains(frag, `<span class="badge">2 episodes</span>`) {
		t.Fatalf("expected episode-count badge, got:\n%s", frag)
	}
	if !strings.Contains(frag, `1/2 watched`) {
		t.Fatalf("expected watched-aggregate badge, got:\n%s", frag)
	}
	// The widget toggles the member rows below via the $open signal.
	if !strings.Contains(frag, `<tr class="clickable ep" data-show="$open['tt0903747']"`) {
		t.Fatalf("expected member row gated on $open, got:\n%s", frag)
	}
	if !strings.Contains(frag, "S1E2") {
		t.Fatalf("expected member episode S1E2, got:\n%s", frag)
	}
	// The group toggle must not also open the detail modal (stopPropagation).
	if !strings.Contains(frag, `data-on:click__stop="$open['tt0903747'] = !$open['tt0903747']"`) {
		t.Fatalf("expected stopPropagation on toggle, got:\n%s", frag)
	}
}

func TestItemsGroupEpisodeTitle(t *testing.T) {
	rep := libraryRowFor(Item{ProviderID: "tt0903747", Type: Episode, Title: "Breaking Bad"})
	named := libraryRowFor(Item{ProviderID: "tt0903747", Type: Episode, Title: "Pilot", Season: iptr(1), Episode: iptr(1)})
	// A miss clears the episode's Title (done by the items handler's
	// enrichment), so the row falls back to just "SxEy", never the show title.
	unnamed := libraryRowFor(Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(2)})
	frag := renderFrag(t, "items", itemsData{Rows: []displayRow{
		{Row: rep, IsGroup: true, Count: 2, Episodes: []LibraryRow{named, unnamed}},
	}})
	if !strings.Contains(frag, "S1E1 · Pilot") {
		t.Fatalf("expected titled episode in mini-row, got:\n%s", frag)
	}
	if strings.Contains(frag, "S1E2 · Breaking Bad") {
		t.Fatalf("untitled episode must not show the show title, got:\n%s", frag)
	}
}

func TestDetailEpisodeSynopsis(t *testing.T) {
	it := Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(5), Episode: iptr(2), Title: "Breaking Bad"}
	frag := renderFrag(t, "detail", detailData{
		Row: libraryRowFor(it), Meta: CinMeta{Type: "series", Name: "Breaking Bad"}, HasMeta: true,
		EpisodeTitle: "Lamb", EpisodeSynopsis: "Five years later, Walt is on the run.", HasEpisodeSynopsis: true,
	})
	if !strings.Contains(frag, "S5E2") {
		t.Fatalf("expected episode kicker S5E2, got:\n%s", frag)
	}
	if !strings.Contains(frag, `<h3 class="ep-title">Lamb</h3>`) {
		t.Fatalf("expected episode title, got:\n%s", frag)
	}
	if !strings.Contains(frag, `<p class="meta-desc">Five years later, Walt is on the run.</p>`) {
		t.Fatalf("expected episode synopsis, got:\n%s", frag)
	}
	// Without an episode synopsis the modal falls back to the series description.
	frag = renderFrag(t, "detail", detailData{
		Row: libraryRowFor(it), Meta: CinMeta{Description: "A chemistry teacher turns to crime."}, HasMeta: true,
	})
	if !strings.Contains(frag, "A chemistry teacher turns to crime.") {
		t.Fatalf("expected series description fallback, got:\n%s", frag)
	}
	if strings.Contains(frag, "ep-title") {
		t.Fatalf("did not expect episode title block without a synopsis, got:\n%s", frag)
	}
}

func TestItemsGroupDetailKicker(t *testing.T) {
	it := Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(1), Title: "Breaking Bad"}
	meta := CinMeta{Type: "series", Name: "Breaking Bad"}
	frag := renderFrag(t, "detail", detailData{Row: libraryRowFor(it), Meta: meta, HasMeta: true, IsGroup: true, GroupCount: 3, GroupWatched: 2})
	if strings.Contains(frag, "S1E1") {
		t.Fatalf("group modal should drop the S/E kicker, got:\n%s", frag)
	}
	if !strings.Contains(frag, "Watched: 2/3 episodes") {
		t.Fatalf("group modal should report aggregate watched, got:\n%s", frag)
	}
}

func TestDetailRuntimeBadge(t *testing.T) {
	// Movies keep their own runtime badge.
	frag := renderFrag(t, "detail", detailData{
		Row: libraryRowFor(Item{ProviderID: "tt0111161", Type: Movie, Title: "The Shawshank Redemption"}),
		Meta: CinMeta{Runtime: "2h 22m"}, HasMeta: true,
	})
	if !strings.Contains(frag, `>2h 22m</span>`) {
		t.Fatalf("movie card should show runtime, got:\n%s", frag)
	}

	// The series card (group modal) must not show the series-level runtime.
	frag = renderFrag(t, "detail", detailData{
		Row: libraryRowFor(Item{ProviderID: "tt0903747", Type: Episode, Title: "Breaking Bad"}),
		Meta: CinMeta{Runtime: "49 min"}, HasMeta: true, IsGroup: true,
	})
	if strings.Contains(frag, "49 min") {
		t.Fatalf("series card should drop runtime, got:\n%s", frag)
	}

	// Single-episode cards show the episode's own runtime and air date instead.
	frag = renderFrag(t, "detail", detailData{
		Row: libraryRowFor(Item{ProviderID: "tt0903747", Type: Episode, Season: iptr(1), Episode: iptr(1), Title: "Breaking Bad"}),
		Meta: CinMeta{Runtime: "49 min"}, HasMeta: true,
		EpisodeTitle: "Pilot", EpisodeRuntime: "0h 58m", EpisodeAired: "2008-01-20", HasEpisodeSynopsis: true,
	})
	if !strings.Contains(frag, `>0h 58m</span>`) {
		t.Fatalf("episode card should show its own runtime, got:\n%s", frag)
	}
	if !strings.Contains(frag, `>Aired 2008-01-20</span>`) {
		t.Fatalf("episode card should show its air date, got:\n%s", frag)
	}
	if strings.Contains(frag, "49 min") {
		t.Fatalf("episode card must not show the series runtime, got:\n%s", frag)
	}
}

func TestDetailImageFallback(t *testing.T) {
	it := Item{ProviderID: "tt0111161", Type: Movie, Title: "The Shawshank Redemption"}
	meta := CinMeta{
		Poster:     "https://x/p.jpg",
		Background: "https://x/b.jpg",
	}

	frag := renderFrag(t, "detail", detailData{Row: libraryRowFor(it), Meta: meta, HasMeta: true})

	// Backdrop renders as an <img> (error-event capable), not a CSS background.
	if strings.Contains(frag, "background-image:") {
		t.Fatalf("backdrop should not use CSS background-image, got:\n%s", frag)
	}
	if !strings.Contains(frag, `<img class="meta-backdrop" src="https://x/b.jpg"`) {
		t.Fatalf("backdrop img missing, got:\n%s", frag)
	}
	if !strings.Contains(frag, `data-fb="`+metahubBackground("tt0111161")+`"`) {
		t.Fatalf("backdrop should carry data-fb fallback, got:\n%s", frag)
	}
	if !strings.Contains(frag, `<img class="meta-poster" src="https://x/p.jpg"`) {
		t.Fatalf("poster src wrong, got:\n%s", frag)
	}
	if !strings.Contains(frag, `data-fb="`+metahubPoster("tt0111161")+`"`) {
		t.Fatalf("poster should carry data-fb fallback, got:\n%s", frag)
	}
}

func TestDetailImageNoFallbackWhenMetahub(t *testing.T) {
	// No Cinemeta poster/backdrop and no library poster → both fall back to
	// metahub deterministically, so there is no secondary tier and no data-fb.
	frag := renderFrag(t, "detail", detailData{
		Row:  libraryRowFor(Item{ProviderID: "tt0111161", Type: Movie, Title: "The Shawshank Redemption"}),
		Meta: CinMeta{},
	})
	if strings.Contains(frag, "data-fb=") {
		t.Fatalf("did not expect data-fb when already on metahub, got:\n%s", frag)
	}
	if !strings.Contains(frag, `<img class="meta-backdrop" src="`+metahubBackground("tt0111161")+`"`) {
		t.Fatalf("backdrop should be metahub fallback, got:\n%s", frag)
	}
	if !strings.Contains(frag, `<img class="meta-poster" src="`+metahubPoster("tt0111161")+`"`) {
		t.Fatalf("poster should be metahub fallback, got:\n%s", frag)
	}
}

func TestDetailCreatorLine(t *testing.T) {
	frag := renderFrag(t, "detail", detailData{
		Row:     libraryRowFor(Item{ProviderID: "tt0903747", Type: Episode, Title: "Breaking Bad"}),
		Meta:    CinMeta{Creator: []string{"Vince Gilligan", "Peter Gould"}},
		HasMeta: true,
	})
	if !strings.Contains(frag, "<strong>Created by:</strong> Vince Gilligan, Peter Gould") {
		t.Fatalf("expected created-by line, got:\n%s", frag)
	}
	// No creator supplied → no created-by line at all.
	frag = renderFrag(t, "detail", detailData{
		Row:     libraryRowFor(Item{ProviderID: "tt0111161", Type: Movie, Title: "The Shawshank Redemption"}),
		Meta:    CinMeta{Director: []string{"Frank Darabont"}},
		HasMeta: true,
	})
	if strings.Contains(frag, "Created by") {
		t.Fatalf("did not expect created-by for a movie, got:\n%s", frag)
	}
	if !strings.Contains(frag, "<strong>Director:</strong> Frank Darabont") {
		t.Fatalf("expected director line, got:\n%s", frag)
	}
}

func TestDetailLinks(t *testing.T) {
	it := Item{ProviderID: "tt0111161", Type: Movie, Title: "The Shawshank Redemption"}

	// IMDb link is deterministic from the stored id and always present.
	frag := renderFrag(t, "detail", detailData{
		Row: libraryRowFor(it), Meta: CinMeta{}, HasMeta: true,
	})
	if !strings.Contains(frag, `href="https://www.imdb.com/title/tt0111161/"`) {
		t.Fatalf("expected IMDb link, got:\n%s", frag)
	}

	// Trailer link only renders when a trailer URL is present.
	if strings.Contains(frag, "Trailer") {
		t.Fatalf("did not expect trailer link without a trailer, got:\n%s", frag)
	}
	frag = renderFrag(t, "detail", detailData{
		Row: libraryRowFor(it), HasMeta: true,
		Meta: CinMeta{TrailerURL: "https://www.youtube.com/watch?v=PLl99DlL6b4"},
	})
	if !strings.Contains(frag, `href="https://www.youtube.com/watch?v=PLl99DlL6b4"`) {
		t.Fatalf("expected trailer link, got:\n%s", frag)
	}
}
