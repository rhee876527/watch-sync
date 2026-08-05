package main

import (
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
	frag := renderFrag(t, "items", itemsData{Rows: []LibraryRow{
		libraryRowFor(Item{ProviderID: "tt0111161", Title: "Shawshank", PosterURL: "https://jellyfin.local/img.jpg"}),
	}})
	if !strings.Contains(frag, `data-fb="`+metahubPoster("tt0111161")+`"`) {
		t.Fatalf("expected data-fb fallback, got:\n%s", frag)
	}

	// Library poster already the metahub URL → no data-fb attribute.
	frag = renderFrag(t, "items", itemsData{Rows: []LibraryRow{
		libraryRowFor(Item{ProviderID: "tt0111161", Title: "Shawshank", PosterURL: metahubPoster("tt0111161")}),
	}})
	if strings.Contains(frag, "data-fb=") {
		t.Fatalf("did not expect data-fb for metahub-only poster, got:\n%s", frag)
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
