package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// displayRow is one rendered row in the Items view: either a single library
// row (movie / series / a lone episode) or a collapsed series group holding
// every episode that shares a provider id. Purely presentational — the
// underlying library_items rows, synced_items ledger and the metadata caches
// (already keyed per provider id, metadata.go) are left untouched.
type displayRow struct {
	Row          LibraryRow // representative member (for title/poster/meta)
	IsGroup      bool
	Count        int // episodes collapsed into this row
	WatchedCount int
	Seasons      string // e.g. "S1–S3" or "S1, S3"
	AnyJellyfin  bool   // any collapsed episode present in each source
	AnyStremio   bool
	AnyTrakt     bool
	// Ledger summary across collapsed episodes (failed counts win).
	FailedCount int
	SyncedCount int
	Episodes    []LibraryRow
}

// collapseEpisodes groups a show into a single row: episodes that share a
// provider id collapse together, and a Series row for that show is folded in as
// the representative (so one show = one card, not a series card plus a duplicate
// episode card). enable=false (any status/type/query filter active) passes every
// row through unchanged, so filtering stays exact. A lone episode with no series
// row renders as a normal row, preserving the click-to-detail UX. Groups keep
// the position of their first member; movies and each group's members are
// ordered numerically by season → episode.
func collapseEpisodes(rows []LibraryRow, enable bool) []displayRow {
	out := make([]displayRow, 0, len(rows))
	if !enable {
		for _, r := range rows {
			out = append(out, displayRow{Row: r})
		}
		return out
	}
	for i := 0; i < len(rows); {
		r := rows[i]
		// A Series row is treated like its episodes so a show merges into one
		// card; films and everything else pass through untouched.
		if r.Type != Episode && r.Type != Series {
			out = append(out, displayRow{Row: r})
			i++
			continue
		}
		// The library is title-sorted, and a show's series + episodes share
		// both the title and the provider id, so they sit in one contiguous
		// run. Collect the whole run (series row may come before or amid the
		// episodes).
		j := i + 1
		for j < len(rows) && (rows[j].Type == Episode || rows[j].Type == Series) && rows[j].ProviderID == r.ProviderID {
			j++
		}
		block := rows[i:j]
		i = j

		var rep LibraryRow
		var members []LibraryRow
		for _, b := range block {
			if b.Type == Series {
				if rep.ProviderID == "" {
					rep = b
				}
				continue
			}
			members = append(members, b)
		}

		if len(members) == 0 {
			// A series with no episodes on display stays a standalone card.
			out = append(out, displayRow{Row: block[0]})
			continue
		}
		// Group only when the show has multiple episodes or a series card to
		// represent it; a lone episode with no series remains a normal row.
		if len(members) < 2 && rep.ProviderID == "" {
			out = append(out, displayRow{Row: members[0]})
			continue
		}
		if rep.ProviderID == "" {
			rep = members[0]
		}
		sort.SliceStable(members, func(a, b int) bool {
			sa, ea := members[a].Season, members[a].Episode
			sb, eb := members[b].Season, members[b].Episode
			if sa != nil && sb != nil && *sa != *sb {
				return *sa < *sb
			}
			return ea != nil && eb != nil && *ea < *eb
		})
		out = append(out, aggregate(rep, members))
	}
	return out
}

// aggregate folds a series' episode rows into one summary displayRow: counts,
// season span, any-present source flags, and a ledger tallied across members.
// rep is the representative row for title/poster/type (the Series row when one
// was folded in, otherwise the first episode); it is not counted as an episode.
func aggregate(rep LibraryRow, members []LibraryRow) displayRow {
	g := displayRow{Row: rep, IsGroup: true, Count: len(members), Episodes: members}
	// The folded series row can carry newer activity than any episode row
	// (e.g. a Stremio rewatch updates the series-level lastWatched), so seed
	// recency from it before scanning members.
	last := rep.LastPlayedAt
	var seasons []int
	seenSeason := map[int]bool{}
	for _, m := range members {
		if m.Watched {
			g.WatchedCount++
		}
		if m.LastError != "" {
			g.FailedCount++
		} else if m.LastResolution == "source" {
			g.SyncedCount++
		}
		g.AnyJellyfin = g.AnyJellyfin || m.InJellyfin
		g.AnyStremio = g.AnyStremio || m.InStremio
		g.AnyTrakt = g.AnyTrakt || m.OnTrakt
		if m.LastPlayedAt.After(last) {
			last = m.LastPlayedAt
		}
		if m.Season != nil && !seenSeason[*m.Season] {
			seenSeason[*m.Season] = true
			seasons = append(seasons, *m.Season)
		}
	}
	g.Seasons = seasonRange(seasons)
	// The group's recency is its newest watched episode, so the default view's
	// recently-watched sort ranks the whole group by that (same reconciliation
	// as aggregateLibraryRow for the detail modal).
	g.Row.WatchedAt, g.Row.LastPlayedAt = last, last
	return g
}

// sortByRecency orders display rows for the default /all view (no filter
// active): items with watch activity first, most recent on top; then never-
// played items by release year, newest first; and anything without a year
// falls back to a title-ordered tail. Stable, so equal keys keep their
// previous (title) relative order.
func sortByRecency(display []displayRow) {
	sort.SliceStable(display, func(a, b int) bool {
		ra, rb := display[a].Row, display[b].Row
		aw := !ra.WatchedAt.IsZero()
		bw := !rb.WatchedAt.IsZero()
		if aw != bw {
			return aw
		}
		if aw && !ra.WatchedAt.Equal(rb.WatchedAt) {
			return ra.WatchedAt.After(rb.WatchedAt)
		}
		ya, yb := releaseYearStart(ra.Year), releaseYearStart(rb.Year)
		switch {
		case (ya > 0) != (yb > 0):
			return ya > 0
		case ya > 0 && ya != yb:
			return ya > yb
		}
		return titleKey(ra.Title) < titleKey(rb.Title)
	})
}

// releaseYearStart parses the leading release year out of a ReleaseInfo string
// ("1994", "2008-2013"), returning 0 when there is no parseable year.
func releaseYearStart(s string) int {
	if len(s) < 4 {
		return 0
	}
	for i := 0; i < 4; i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0
		}
	}
	y, err := strconv.Atoi(s[:4])
	if err != nil {
		return 0
	}
	return y
}

func titleKey(s string) string {
	return strings.ToLower(s)
}

// seasonRange renders a sorted, de-duplicated season list compactly: a
// contiguous run becomes "S1–S3", separate seasons join by comma ("S1, S3"),
// and a single season is just "S1".
func seasonRange(seasons []int) string {
	if len(seasons) == 0 {
		return ""
	}
	sort.Ints(seasons)
	var runs [][]int
	for _, v := range seasons {
		if n := len(runs); n > 0 && v == runs[n-1][len(runs[n-1])-1]+1 {
			runs[n-1] = append(runs[n-1], v)
		} else {
			runs = append(runs, []int{v})
		}
	}
	parts := make([]string, 0, len(runs))
	for _, r := range runs {
		if len(r) == 1 {
			parts = append(parts, fmt.Sprintf("S%d", r[0]))
		} else {
			parts = append(parts, fmt.Sprintf("S%d–S%d", r[0], r[len(r)-1]))
		}
	}
	return strings.Join(parts, ", ")
}
