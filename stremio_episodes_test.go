package main

import (
	"context"
	"strconv"
	"testing"
	"time"
)

func TestStremioBitfieldRoundTrip(t *testing.T) {
	ids := make([]string, 0, 11)
	for e := 1; e <= 11; e++ {
		ids = append(ids, "tt0944947:1:"+strconv.Itoa(e))
	}
	watched := map[string]bool{ids[0]: true, ids[7]: true, ids[8]: true, ids[10]: true}
	serialized := encodeStremioBitfield(watched, ids)
	got := stremioWatchedBitfield(serialized, ids)
	if len(got) != 4 {
		t.Fatalf("decoded %d ids, want 4 (%s)", len(got), serialized)
	}
	for id := range watched {
		if !got[id] {
			t.Fatalf("missing watched id %s", id)
		}
	}
}

func TestStremioBitfieldKeepsAlignmentWhenEpisodesPrepended(t *testing.T) {
	old := []string{"tt1234567:1:2", "tt1234567:1:3"}
	serialized := encodeStremioBitfield(map[string]bool{old[1]: true}, old)
	current := []string{"tt1234567:1:1", old[0], old[1]}
	got := stremioWatchedBitfield(serialized, current)
	if !got["tt1234567:1:3"] || len(got) != 1 {
		t.Fatalf("decoded %+v, want {tt1234567:1:3}", got)
	}
}

func TestStremioBitfieldMalformedIgnored(t *testing.T) {
	for _, s := range []string{"", "invalid", "undefined:1:2:3:xyz", "tt1:abc:xyz"} {
		if got := stremioWatchedBitfield(s, []string{"tt1:1:1"}); len(got) != 0 {
			t.Fatalf("%q decoded to %+v, want none", s, got)
		}
	}
}

// seedStremioSeriesStore returns a Store with the show's Cinemeta ordering
// cached, and a Stremio client whose library holds the same show watched via a
// bitmask. watchedSe means which (season, episode) pairs the mask marks.
func seedStremioSeriesStore(t *testing.T, pid string, eps [][2]int, watchedSe map[[2]int]bool) *Stremio {
	t.Helper()
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	meta := CinMeta{ID: pid, Name: "Test Show"}
	var ids []string
	watched := map[string]bool{}
	for i, se := range eps {
		season, episode := se[0], se[1]
		id := pid + ":" + strconv.Itoa(season) + ":" + strconv.Itoa(episode)
		ids = append(ids, id)
		meta.Videos = append(meta.Videos, CinVideo{Season: season, Episode: episode,
			Aired: "2026-01-01T00:00:00Z", Title: "Ep" + strconv.Itoa(i+1)})
		if watchedSe[[2]int{season, episode}] {
			watched[id] = true
		}
	}
	if err := st.SetMeta(itemMetaKey(Item{ProviderID: pid, Type: Series}), meta); err != nil {
		t.Fatal(err)
	}
	return &Stremio{Store: st, lib: map[string]*stLibItem{
		pid: {ID: pid, Name: "Test Show", Type: "series",
			State: stState{Watched: encodeStremioBitfield(watched, ids),
				LastWatched: "2026-07-29T17:22:01Z"}},
	}}
}

func TestStremioPullExpandsWatchedSeries(t *testing.T) {
	pid := "tt9999999"
	eps := [][2]int{{1, 1}, {1, 2}, {1, 3}, {2, 1}, {2, 2}, {3, 1}}
	s := seedStremioSeriesStore(t, pid, eps, map[[2]int]bool{{1, 1}: true, {2, 2}: true})

	items, err := s.Pull(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var epsSeen [][2]int
	for _, it := range items {
		if it.Type == Episode {
			epsSeen = append(epsSeen, [2]int{*it.Season, *it.Episode})
		}
	}
	if len(epsSeen) != 2 || epsSeen[0] != [2]int{1, 1} || epsSeen[1] != [2]int{2, 2} {
		t.Fatalf("expanded episodes = %v, want [(1 1) (2 2)]", epsSeen)
	}
	// The series row itself is still emitted, and episodes carry watch state.
	var seriesSeen bool
	for _, it := range items {
		if it.Type == Series && it.ProviderID == pid {
			seriesSeen = true
		}
		if it.Type == Episode && it.ProviderID == pid {
			if !it.Watched {
				t.Fatalf("episode %v must be watched", epsSeen)
			}
			if it.WatchedAt.IsZero() || it.LastPlayedAt.IsZero() {
				t.Fatalf("episode %v missing last-watched timestamp", epsSeen)
			}
			if it.Title != "Test Show" || it.PosterURL != metahubPoster(pid) {
				t.Fatalf("episode %v wrong title/poster: %q %q", epsSeen, it.Title, it.PosterURL)
			}
		}
	}
	if !seriesSeen {
		t.Fatal("series row missing from pull")
	}
}

func TestStremioPullBackfillsMissingNameFromCache(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	pid := "tt0000001"
	// Stremio datastore items can arrive with an empty "name" (poster present,
	// title missing). The pull must fall back to the cached Cinemeta title so
	// it never upserts a blank title that could blank a known one.
	if err := st.SetMeta(itemMetaKey(Item{ProviderID: pid, Type: Series}), CinMeta{
		ID: pid, Name: "Power Book III: Raising Kanan",
		Videos: []CinVideo{{Season: 5, Episode: 1, Title: "Ep", Aired: "2026-01-01T00:00:00Z"}},
	}); err != nil {
		t.Fatal(err)
	}
	s := &Stremio{Store: st, lib: map[string]*stLibItem{
		pid: {ID: pid, Name: "", Type: "series", Poster: "https://img/p.jpg",
			State: stState{Watched: encodeStremioBitfield(map[string]bool{pid + ":5:1": true}, []string{pid + ":5:1"}),
				LastWatched: "2026-07-29T17:22:01Z"}},
	}}
	items, err := s.Pull(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("expected series + 1 episode, got %d", len(items))
	}
	for _, it := range items {
		if it.Title != "Power Book III: Raising Kanan" {
			t.Errorf("%s row title = %q, want backfilled show name", it.Type, it.Title)
		}
	}
}

func TestStremioPullBackfillsMissingPoster(t *testing.T) {
	pid := "tt0000002"
	eps := [][2]int{{1, 1}, {2, 2}}
	s := seedStremioSeriesStore(t, pid, eps, map[[2]int]bool{{1, 1}: true, {2, 2}: true})
	items, err := s.Pull(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 { // series + 2 watched episodes
		t.Fatalf("expected series + 2 episodes, got %d", len(items))
	}
	// The datastore record carries no poster (seed sets none); both the series
	// row and its episodes must fall back to the deterministic metahub artwork.
	for _, it := range items {
		if want := metahubPoster(pid); it.PosterURL != want {
			t.Errorf("%s row poster = %q, want backfilled %q", it.Type, it.PosterURL, want)
		}
	}
}

func TestStremioPullPosterBackfillNeverOverridesStoredOne(t *testing.T) {
	pid := "tt0000003"
	eps := [][2]int{{1, 1}}
	s := seedStremioSeriesStore(t, pid, eps, map[[2]int]bool{{1, 1}: true})
	s.lib[pid].Poster = "https://img/p.jpg"
	items, err := s.Pull(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.PosterURL != "https://img/p.jpg" {
			t.Errorf("%s row poster = %q, want the source poster", it.Type, it.PosterURL)
		}
	}
}

func TestStremioPullNoExpansionWithoutCache(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	// No meta cached for this show → expansion must be skipped, series only.
	s := &Stremio{Store: st, lib: map[string]*stLibItem{
		"tt1111111": {ID: "tt1111111", Name: "Uncached", Type: "series",
			State: stState{Watched: "tt1111111:1:2:5:eJxjYGBoYAAAARAAgQ=="}},
	}}
	items, err := s.Pull(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Type != Series {
		t.Fatalf("expected only the series row, got %+v", items)
	}
}

func TestStremioPullSeriesWithoutWatchedMaskStaysCard(t *testing.T) {
	s := seedStremioSeriesStore(t, "tt2222222", [][2]int{{1, 1}, {1, 2}}, map[[2]int]bool{})
	items, err := s.Pull(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Type != Series {
		t.Fatalf("unwatched series must stay a bare card, got %+v", items)
	}
}

func idsFor(pid string, eps [][2]int) []string {
	var ids []string
	for _, se := range eps {
		ids = append(ids, pid+":"+strconv.Itoa(se[0])+":"+strconv.Itoa(se[1]))
	}
	return ids
}

// pullAndSnapshot runs one Pull and persists its library rows, mirroring what
// the engine does each sweep. Returns the episodes (season, episode → date).
func pullAndSnapshot(t *testing.T, s *Stremio) map[[2]int]time.Time {
	t.Helper()
	items, err := s.Pull(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Store.UpsertLibrary("stremio", items); err != nil {
		t.Fatal(err)
	}
	dates := map[[2]int]time.Time{}
	for _, it := range items {
		if it.Type == Episode {
			dates[[2]int{*it.Season, *it.Episode}] = it.WatchedAt
		}
	}
	return dates
}

func TestStremioBaselineFirstSweepStampsEverything(t *testing.T) {
	pid := "tt7000001"
	eps := [][2]int{{1, 1}, {1, 2}, {2, 1}}
	s := seedStremioSeriesStore(t, pid, eps, map[[2]int]bool{{1, 1}: true, {1, 2}: true})
	dates := pullAndSnapshot(t, s)

	// No baseline yet: every watched episode inherits the sole series date.
	t1 := mustT(t, "2026-07-29T17:22:01Z")
	for se, d := range dates {
		if !d.Equal(t1) {
			t.Fatalf("first sweep episode %v date = %v, want %v", se, d, t1)
		}
	}
	if len(dates) != 2 {
		t.Fatalf("first sweep expanded %d episodes, want 2", len(dates))
	}
	// Baseline now records the set + timestamp for the next sweep.
	mask, ts, ok := s.baselineFor(pid)
	if !ok || len(mask) != 2 || ts != "2026-07-29T17:22:01Z" {
		t.Fatalf("baseline = %v %q %v, want 2 ids + first sweep ts", mask, ts, ok)
	}
}

func TestStremioBaselineNewEpisodeGetsNextSweepDate(t *testing.T) {
	pid := "tt7000002"
	eps := [][2]int{{1, 1}, {1, 2}, {2, 1}}
	s := seedStremioSeriesStore(t, pid, eps, map[[2]int]bool{{1, 1}: true})
	first := pullAndSnapshot(t, s)

	// Next sweep: ep 1:2 newly watched, series lastWatched advances.
	ids := idsFor(pid, eps)
	s.lib[pid].State.Watched = encodeStremioBitfield(map[string]bool{ids[0]: true, ids[1]: true}, ids)
	s.lib[pid].State.LastWatched = "2026-08-02T09:30:00Z"
	second := pullAndSnapshot(t, s)

	t1 := mustT(t, "2026-07-29T17:22:01Z")
	t2 := mustT(t, "2026-08-02T09:30:00Z")
	if !second[[2]int{1, 1}].Equal(t1) {
		t.Fatalf("known episode 1:1 re-stamped to %v, want %v", second[[2]int{1, 1}], t1)
	}
	if !second[[2]int{1, 2}].Equal(t2) {
		t.Fatalf("new episode 1:2 date = %v, want %v", second[[2]int{1, 2}], t2)
	}
	if first[[2]int{1, 1}].Equal(t2) {
		t.Fatalf("first-sweep date should stay %v, was re-stamped", t1)
	}
}

func TestStremioBaselineNoNewEpisodesNoRestamp(t *testing.T) {
	pid := "tt7000003"
	eps := [][2]int{{1, 1}, {1, 2}}
	s := seedStremioSeriesStore(t, pid, eps, map[[2]int]bool{{1, 1}: true})
	pullAndSnapshot(t, s)

	// Same mask, but the series lastWatched advanced (a plain replay).
	s.lib[pid].State.LastWatched = "2026-08-05T23:00:00Z"
	second := pullAndSnapshot(t, s)

	t1 := mustT(t, "2026-07-29T17:22:01Z")
	if d := second[[2]int{1, 1}]; !d.Equal(t1) {
		t.Fatalf("known episode date drifted to %v (via sweep lastWatched %v), want %v",
			d, "2026-08-05T23:00:00Z", t1)
	}
	// And the baseline timestamp itself tracked the replay.
	_, ts, _ := s.baselineFor(pid)
	if ts != "2026-08-05T23:00:00Z" {
		t.Fatalf("baseline ts = %q, want the replayed lastWatched", ts)
	}
}

func TestStremioBaselineRewatchUpdatesVideoEpisode(t *testing.T) {
	pid := "tt7000006"
	eps := [][2]int{{1, 1}, {1, 2}, {2, 1}}
	s := seedStremioSeriesStore(t, pid, eps, map[[2]int]bool{{1, 1}: true, {1, 2}: true})
	first := pullAndSnapshot(t, s)

	t1 := mustT(t, "2026-07-29T17:22:01Z")
	for _, se := range [][2]int{{1, 1}, {1, 2}} {
		if !first[se].Equal(t1) {
			t.Fatalf("first sweep episode %v date = %v, want %v", se, first[se], t1)
		}
	}

	// Rewatch ep 1:1: bitmask unchanged, lastWatched advances, video_id names
	// the replayed episode. Only that episode's date should move.
	s.lib[pid].State.VideoID = pid + ":1:1"
	s.lib[pid].State.LastWatched = "2026-08-05T23:00:00.500Z"
	second := pullAndSnapshot(t, s)

	t2Raw := mustT(t, "2026-08-05T23:00:00.500Z")
	t2 := mustT(t, "2026-08-05T23:00:00Z")
	if !second[[2]int{1, 1}].Equal(t2Raw) {
		t.Fatalf("replayed 1:1 date = %v, want %v", second[[2]int{1, 1}], t2Raw)
	}
	if !second[[2]int{1, 2}].Equal(t1) {
		t.Fatalf("unreplayed 1:2 date drifted to %v, want %v", second[[2]int{1, 2}], t1)
	}
	bl, ok, err := s.Store.GetStremioBaselineState(pid)
	if err != nil || !ok {
		t.Fatalf("baseline after rewatch: ok=%v err=%v", ok, err)
	}
	if bl.TS != "2026-08-05T23:00:00Z" || bl.VideoID != pid+":1:1" {
		t.Fatalf("baseline ts/video_id = %q/%q, want %q/%q", bl.TS, bl.VideoID, "2026-08-05T23:00:00Z", pid+":1:1")
	}

	// Fractional-second noise in the same second must not look like another
	// replay on the next sweep.
	s.lib[pid].State.LastWatched = "2026-08-05T23:00:00.900Z"
	third := pullAndSnapshot(t, s)
	if !third[[2]int{1, 1}].Equal(t2) {
		t.Fatalf("unchanged second re-stamped 1:1 to %v, want %v", third[[2]int{1, 1}], t2)
	}

	// A later replay of a different already-watched episode moves only it.
	s.lib[pid].State.VideoID = pid + ":1:2"
	s.lib[pid].State.LastWatched = "2026-08-06T10:15:30Z"
	fourth := pullAndSnapshot(t, s)
	t3 := mustT(t, "2026-08-06T10:15:30Z")
	if !fourth[[2]int{1, 2}].Equal(t3) {
		t.Fatalf("replayed 1:2 date = %v, want %v", fourth[[2]int{1, 2}], t3)
	}
	if !fourth[[2]int{1, 1}].Equal(t2) {
		t.Fatalf("earlier replayed 1:1 date drifted to %v, want %v", fourth[[2]int{1, 1}], t2)
	}
}

func TestStremioBaselineRewatchDoesNotRegressNewerStoredDate(t *testing.T) {
	pid := "tt7000007"
	eps := [][2]int{{1, 1}, {1, 2}}
	s := seedStremioSeriesStore(t, pid, eps, map[[2]int]bool{{1, 1}: true, {1, 2}: true})
	pullAndSnapshot(t, s)

	// Store a future date for 1:1 (e.g. from another prior activity), then
	// present an older lastWatched advance naming 1:1 as replay target.
	future := mustT(t, "2026-09-01T00:00:00Z")
	season, episode := 1, 1
	if err := s.Store.UpsertLibrary("stremio", []Item{{
		ProviderID: pid, Type: Episode, Title: "Test Show",
		Season: &season, Episode: &episode,
		Watched: true, WatchedAt: future, LastPlayedAt: future,
	}}); err != nil {
		t.Fatal(err)
	}
	s.lib[pid].State.VideoID = pid + ":1:1"
	s.lib[pid].State.LastWatched = "2026-08-05T23:00:00Z"
	second := pullAndSnapshot(t, s)
	if !second[[2]int{1, 1}].Equal(future) {
		t.Fatalf("replay regressed 1:1 date from %v to %v", future, second[[2]int{1, 1}])
	}
}

func TestStremioBaselineLegacyWithoutVideoIDRecoversReplay(t *testing.T) {
	pid := "tt7000008"
	eps := [][2]int{{1, 1}, {1, 2}}
	s := seedStremioSeriesStore(t, pid, eps, map[[2]int]bool{{1, 1}: true, {1, 2}: true})
	pullAndSnapshot(t, s)

	// Simulate an older binary that advanced the baseline ts without recording
	// the replay's video_id, leaving episode dates at t1.
	t2s := "2026-08-05T23:00:00.500Z"
	ids := idsFor(pid, eps)
	if err := s.Store.SetStremioBaseline(pid, ids, "2026-08-05T23:00:00Z"); err != nil {
		t.Fatal(err)
	}
	s.lib[pid].State.VideoID = pid + ":1:2"
	s.lib[pid].State.LastWatched = t2s

	second := pullAndSnapshot(t, s)
	t1 := mustT(t, "2026-07-29T17:22:01Z")
	t2Raw := mustT(t, t2s)
	t2 := mustT(t, "2026-08-05T23:00:00Z")
	if !second[[2]int{1, 2}].Equal(t2Raw) {
		t.Fatalf("legacy replay 1:2 date = %v, want %v", second[[2]int{1, 2}], t2Raw)
	}
	if !second[[2]int{1, 1}].Equal(t1) {
		t.Fatalf("legacy unreplayed 1:1 date = %v, want %v", second[[2]int{1, 1}], t1)
	}
	bl, ok, err := s.Store.GetStremioBaselineState(pid)
	if err != nil || !ok || bl.VideoID != pid+":1:2" {
		t.Fatalf("legacy baseline after upgrade = %+v ok=%v err=%v", bl, ok, err)
	}

	// Once video_id is recorded, the same second does not re-stamp again.
	s.lib[pid].State.LastWatched = "2026-08-05T23:00:00.900Z"
	third := pullAndSnapshot(t, s)
	if !third[[2]int{1, 2}].Equal(t2) {
		t.Fatalf("recorded replay re-stamped 1:2 to %v, want %v", third[[2]int{1, 2}], t2)
	}
}

func TestStremioBaselineListGrowthDatesByID(t *testing.T) {
	pid := "tt7000004"
	eps1 := [][2]int{{1, 1}, {1, 2}}
	s := seedStremioSeriesStore(t, pid, eps1, map[[2]int]bool{{1, 1}: true})
	pullAndSnapshot(t, s)

	// The episode list grows in the back (as Stremio's controller adds
	// episodes): the anchor decode + id-set diff must still work.
	eps2 := [][2]int{{1, 1}, {1, 2}, {2, 1}, {2, 2}}
	ids := idsFor(pid, eps2)
	setMetaFor(t, s, pid, eps2)
	s.lib[pid].State.Watched = encodeStremioBitfield(map[string]bool{ids[0]: true, ids[2]: true}, ids)
	s.lib[pid].State.LastWatched = "2026-08-10T12:00:00Z"
	second := pullAndSnapshot(t, s)

	t1 := mustT(t, "2026-07-29T17:22:01Z")
	t2 := mustT(t, "2026-08-10T12:00:00Z")
	if d := second[[2]int{1, 1}]; !d.Equal(t1) {
		t.Fatalf("grow: 1:1 re-stamped to %v, want %v", d, t1)
	}
	if d := second[[2]int{2, 1}]; !d.Equal(t2) {
		t.Fatalf("grow: new 2:1 date = %v, want %v", d, t2)
	}
	if len(second) != 2 {
		t.Fatalf("grow: episodes = %v, want only 1:1 and 2:1", second)
	}
}

func TestStremioBaselineZeroLastWatchedStampsNothing(t *testing.T) {
	pid := "tt7000005"
	eps := [][2]int{{1, 1}, {1, 2}}
	s := seedStremioSeriesStore(t, pid, eps, map[[2]int]bool{{1, 1}: true})
	s.lib[pid].State.LastWatched = ""
	items, err := s.Pull(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var epZero bool
	for _, it := range items {
		if it.Type == Episode && !it.WatchedAt.IsZero() {
			epZero = true
		}
	}
	if epZero {
		t.Fatal("episodes must carry no date when the series has no lastWatched")
	}
}

func (s *Stremio) baselineFor(pid string) (mask []string, ts string, ok bool) {
	mask, ts, ok, _ = s.Store.GetStremioBaseline(pid)
	return mask, ts, ok
}

func setMetaFor(t *testing.T, s *Stremio, pid string, eps [][2]int) {
	t.Helper()
	meta := CinMeta{ID: pid, Name: "Test Show"}
	for _, se := range eps {
		meta.Videos = append(meta.Videos, CinVideo{Season: se[0], Episode: se[1],
			Aired: "2026-01-01T00:00:00Z", Title: "Ep"})
	}
	if err := s.Store.SetMeta(itemMetaKey(Item{ProviderID: pid, Type: Series}), meta); err != nil {
		t.Fatal(err)
	}
}

func TestNextSeriesWatched(t *testing.T) {
	pid := "tt3333333"
	eps := [][2]int{{1, 1}, {1, 2}, {2, 3}}
	ids := idsFor(pid, eps)

	bf, changed := nextSeriesWatched("", ids, pid+":1:2", true)
	if !changed {
		t.Fatal("first mark must change")
	}
	got := stremioWatchedBitfield(bf, ids)
	if len(got) != 1 || !got[pid+":1:2"] {
		t.Fatalf("after mark decoded %+v, want {tt3333333:1:2}", got)
	}
	if _, changed := nextSeriesWatched(bf, ids, pid+":1:2", true); changed {
		t.Fatal("re-mark must be idempotent")
	}
	bf2, _ := nextSeriesWatched(bf, ids, pid+":2:3", true)
	if got2 := stremioWatchedBitfield(bf2, ids); len(got2) != 2 {
		t.Fatalf("after second mark decoded %+v, want 2", got2)
	}
	bf3, changed := nextSeriesWatched(bf2, ids, pid+":1:2", false)
	if !changed {
		t.Fatal("unmark must change")
	}
	got3 := stremioWatchedBitfield(bf3, ids)
	if len(got3) != 1 || !got3[pid+":2:3"] {
		t.Fatalf("after unmark decoded %+v, want {tt3333333:2:3}", got3)
	}
}
