package main

import (
	"strings"
	"testing"
)

func epRow(pid string, s, e int) LibraryRow {
	return libraryRowFor(Item{ProviderID: pid, Type: Episode, Title: "Show", Season: &s, Episode: &e})
}

func seriesRow(pid string) LibraryRow {
	return libraryRowFor(Item{ProviderID: pid, Type: Series, Title: "Show"})
}

func TestCollapseDisabledPassesThrough(t *testing.T) {
	rows := []LibraryRow{epRow("tt1", 1, 1), epRow("tt1", 1, 2)}
	out := collapseEpisodes(rows, false)
	if len(out) != 2 {
		t.Fatalf("filtered pass-through returned %d rows, want 2", len(out))
	}
	for _, d := range out {
		if d.IsGroup {
			t.Fatalf("filtered view must not collapse, got group %+v", d)
		}
	}
}

func TestCollapseGroupsEpisodes(t *testing.T) {
	rows := []LibraryRow{
		epRow("tt1", 1, 1),
		epRow("tt1", 1, 2),
		epRow("tt1", 2, 1),
		libraryRowFor(Item{ProviderID: "ttmx", Type: Movie, Title: "A Movie"}),
	}
	out := collapseEpisodes(rows, true)
	if len(out) != 2 {
		t.Fatalf("got %d rows, want 2 (series group + movie)", len(out))
	}
	if out[0].Row.ProviderID != "tt1" || !out[0].IsGroup {
		t.Fatalf("expected tt1 group first, got %+v", out[0])
	}
	if out[0].Count != 3 {
		t.Fatalf("group count=%d, want 3", out[0].Count)
	}
	// Group position preserved: first occurrence (S1E1) sorts first in title order.
	if out[0].Episodes[0].Key() != "episode:tt1:1:1" {
		t.Fatalf("members not numerically sorted, first=%s", out[0].Episodes[0].Key())
	}
	if out[0].Episodes[2].Key() != "episode:tt1:2:1" {
		t.Fatalf("member season order wrong, third=%s", out[0].Episodes[2].Key())
	}
	if out[1].Row.ProviderID != "ttmx" || out[1].IsGroup {
		t.Fatalf("movie should pass through, got %+v", out[1])
	}
}

func TestCollapseLoneEpisodeNotGrouped(t *testing.T) {
	rows := []LibraryRow{epRow("tt1", 5, 3)}
	out := collapseEpisodes(rows, true)
	if len(out) != 1 || out[0].IsGroup {
		t.Fatalf("lone episode must render as a normal row, got %+v", out)
	}
}

func TestCollapseAcrossFilteredQueries(t *testing.T) {
	rows := []LibraryRow{epRow("tt1", 1, 1), epRow("tt1", 1, 2)}
	for _, enable := range []bool{false, true} {
		out := collapseEpisodes(rows, enable)
		if enable && len(out) != 1 {
			t.Fatalf("enabled got %d rows, want 1 group", len(out))
		}
		if !enable && len(out) != 2 {
			t.Fatalf("disabled got %d rows, want 2", len(out))
		}
	}
}

func TestCollapseMergesSeriesIntoGroup(t *testing.T) {
	rows := []LibraryRow{
		seriesRow("tt1"),
		epRow("tt1", 5, 1),
		epRow("tt1", 5, 2),
	}
	out := collapseEpisodes(rows, true)
	if len(out) != 1 {
		t.Fatalf("series + episodes must collapse to one row, got %d", len(out))
	}
	g := out[0]
	if !g.IsGroup {
		t.Fatalf("expected a group, got %+v", g)
	}
	if g.Row.Type != Series {
		t.Fatalf("series row should be the representative, got %+v", g.Row)
	}
	if g.Count != 2 {
		t.Fatalf("count=%d, want 2 (series must not be counted)", g.Count)
	}
	if g.Episodes[0].Key() != "episode:tt1:5:1" || g.Episodes[1].Key() != "episode:tt1:5:2" {
		t.Fatalf("members not numerically sorted: %v", g.Episodes)
	}
}

func TestCollapseSeriesBeforeAndAfterEpisodes(t *testing.T) {
	// Series row preceding the episodes.
	pre := collapseEpisodes([]LibraryRow{seriesRow("tt1"), epRow("tt1", 1, 1), epRow("tt1", 1, 2)}, true)
	if len(pre) != 1 || !pre[0].IsGroup {
		t.Fatalf("series-before must collapse, got %+v", pre)
	}
	// Series row trailing the episodes (different order in the title-sorted list).
	post := collapseEpisodes([]LibraryRow{epRow("tt1", 1, 1), epRow("tt1", 1, 2), seriesRow("tt1")}, true)
	if len(post) != 1 || !post[0].IsGroup {
		t.Fatalf("series-after must collapse, got %+v", post)
	}
	if post[0].Row.Type != Series {
		t.Fatalf("series-after representative should be series, got %+v", post[0].Row)
	}
}

func TestCollapseSeriesPlusSingleEpisodeIsOneGroup(t *testing.T) {
	// A series with exactly one episode must be a single (grouped) item, not a
	// series card plus a lone-episode card.
	out := collapseEpisodes([]LibraryRow{seriesRow("tt1"), epRow("tt1", 1, 1)}, true)
	if len(out) != 1 || !out[0].IsGroup {
		t.Fatalf("series + one episode must be one group, got %+v", out)
	}
	if out[0].Count != 1 {
		t.Fatalf("count=%d, want 1", out[0].Count)
	}
}

func TestCollapseSeriesWithoutEpisodesStandsAlone(t *testing.T) {
	out := collapseEpisodes([]LibraryRow{seriesRow("tt1")}, true)
	if len(out) != 1 || out[0].IsGroup {
		t.Fatalf("series with no episodes stays a standalone card, got %+v", out)
	}
}
func TestCollapseAggregates(t *testing.T) {
	row := func(s, e int, w, jf bool, res string) LibraryRow {
		r := libraryRowFor(Item{ProviderID: "tt1", Type: Episode, Title: "Show", Season: &s, Episode: &e, Watched: w})
		r.InJellyfin, r.InStremio, r.LastResolution = jf, true, res
		return r
	}
	w1 := row(1, 1, true, true, "")
	r2 := row(1, 2, true, false, "")
	r3 := row(3, 1, false, false, "source")
	w1.LastPlayedAt = mustT(t, "2026-03-01T10:00:00Z")
	r2.LastPlayedAt = mustT(t, "2026-01-02T09:00:00Z")
	r3.LastPlayedAt = mustT(t, "2025-12-31T23:00:00Z")
	out := collapseEpisodes([]LibraryRow{w1, r2, r3}, true)
	if len(out) != 1 || !out[0].IsGroup {
		t.Fatalf("expected one group, got %+v", out)
	}
	g := out[0]
	if g.Count != 3 || g.WatchedCount != 2 {
		t.Fatalf("count=%d watched=%d, want 3/2", g.Count, g.WatchedCount)
	}
	if !g.AnyStremio || !g.AnyJellyfin {
		t.Fatalf("source presence should aggregate to any, got %+v", g)
	}
	if g.SyncedCount != 1 {
		t.Fatalf("synced aggregate=%d, want 1", g.SyncedCount)
	}
	if g.Seasons != "S1, S3" {
		t.Fatalf("Seasons=%q, want \"S1, S3\"", g.Seasons)
	}
	// The group keeps the newest member activity for recently-watched sorting.
	if !g.Row.LastPlayedAt.Equal(w1.LastPlayedAt) || !g.Row.WatchedAt.Equal(w1.LastPlayedAt) {
		t.Fatalf("group rep should carry newest member activity, got %v", g.Row.WatchedAt)
	}
}

func TestCollapseGroupRecencyIncludesSeriesRow(t *testing.T) {
	t1 := mustT(t, "2026-01-01T00:00:00Z")
	t2 := mustT(t, "2026-06-01T00:00:00Z")
	t3 := mustT(t, "2026-07-01T00:00:00Z")

	series := seriesRow("tt1")
	series.Watched = true
	series.WatchedAt, series.LastPlayedAt = t2, t2
	e1 := epRow("tt1", 1, 1)
	e1.Watched = true
	e1.WatchedAt, e1.LastPlayedAt = t1, t1
	e2 := epRow("tt1", 1, 2)
	e2.Watched = true
	e2.WatchedAt, e2.LastPlayedAt = t1, t1

	out := collapseEpisodes([]LibraryRow{series, e1, e2}, true)
	if len(out) != 1 || !out[0].IsGroup {
		t.Fatalf("expected one group, got %+v", out)
	}
	if !out[0].Row.LastPlayedAt.Equal(t2) || !out[0].Row.WatchedAt.Equal(t2) {
		t.Fatalf("group recency = %v, want series activity %v", out[0].Row.LastPlayedAt, t2)
	}

	// A member newer than the series row still wins.
	e2.WatchedAt, e2.LastPlayedAt = t3, t3
	out = collapseEpisodes([]LibraryRow{series, e1, e2}, true)
	if !out[0].Row.LastPlayedAt.Equal(t3) || !out[0].Row.WatchedAt.Equal(t3) {
		t.Fatalf("group recency = %v, want newest member %v", out[0].Row.LastPlayedAt, t3)
	}
}

func TestSortByRecency(t *testing.T) {
	mk := func(title string, year string, watched bool, at string) displayRow {
		d := displayRow{Row: libraryRowFor(Item{Type: Movie, Title: title, Watched: watched})}
		d.Row.Year = year
		if watched {
			d.Row.WatchedAt = mustT(t, at)
			d.Row.LastPlayedAt = d.Row.WatchedAt
		}
		return d
	}
	rows := []displayRow{
		mk("Band of Brothers", "", true, "2026-02-02T00:00:00Z"),
		mk("The Godfather", "1972", false, ""),
		mk("A Very New Movie", "2024", false, ""),
		mk("Old Film", "", true, "2026-01-01T00:00:00Z"),
		mk("No Year Series", "", false, ""),
		mk("Older Sun", "1960", false, ""),
	}
	sorted := append([]displayRow(nil), rows...)
	sortByRecency(sorted)
	got := make([]string, 0, len(sorted))
	for _, d := range sorted {
		got = append(got, d.Row.Title)
	}
	want := []string{"Band of Brothers", "Old Film", "A Very New Movie", "The Godfather", "Older Sun", "No Year Series"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("sort order %v, want %v", got, want)
	}
}

func TestSeasonRange(t *testing.T) {
	cases := []struct {
		in   []int
		want string
	}{
		{[]int{1}, "S1"},
		{[]int{1, 2, 3}, "S1–S3"},
		{[]int{1, 3}, "S1, S3"},
		{[]int{3, 1, 2}, "S1–S3"},
		{[]int{1, 2, 5, 6}, "S1–S2, S5–S6"},
		{nil, ""},
	}
	for _, c := range cases {
		if got := seasonRange(append([]int(nil), c.in...)); got != c.want {
			t.Fatalf("seasonRange(%v)=%q, want %q", c.in, got, c.want)
		}
	}
}
