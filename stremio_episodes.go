package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Stremio stores a watched show as a single library item whose state.watched
// is a bitmask marking which episodes are watched (stremio-core
// watched_bitfield) — there are no per-episode datastore records. Episode
// numbers only exist implicitly, as bit positions against the series' ordered
// episode list. These helpers recover those numbers the same way stremio-core
// and the app's reference implementation do: match the mask against the
// Cinemeta episode ordering cached for the show.

// stremioVideoID is the Stremio video id convention "{showId}:{season}:{episode}",
// the form the bitfield anchors use and Cinemeta episodes are addressed by.
func stremioVideoID(pid string, season, episode int) string {
	return pid + ":" + strconv.Itoa(season) + ":" + strconv.Itoa(episode)
}

// stremioOrderedVideos returns the show's episode ids in the ordering Stremio
// defines watched bitfields against: the Cinemeta "videos" catalog sorted by
// (season, episode, release date). The app's cached CinMeta strips the raw
// "id" field, so each id is synthesized as "{pid}:{season}:{episode}" — the
// same scheme Stremio's add-on SDK uses for video ids.
func stremioOrderedVideos(pid string, m CinMeta) []string {
	type row struct {
		id      string
		season  int
		episode int
		aired   string
	}
	rows := make([]row, 0, len(m.Videos))
	for _, v := range m.Videos {
		rows = append(rows, row{
			id:      stremioVideoID(pid, v.Season, v.Episode),
			season:  v.Season,
			episode: v.Episode,
			aired:   v.Aired,
		})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.season != b.season {
			return a.season < b.season
		}
		if a.episode != b.episode {
			return a.episode < b.episode
		}
		return a.aired < b.aired
	})
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.id
	}
	return ids
}

// stremioWatchedBitfield decodes a series watched mask into the set of watched
// episode ids. Format: "{anchor video id}:{length}:{zlib bits}" — the mask
// covers the whole ordered episode list and the anchor is the last-watched
// episode, whose position re-anchors the bit offsets. Returns nil when the
// mask is missing/malformed or cannot be mapped onto the given ordering.
func stremioWatchedBitfield(watched string, ids []string) map[string]bool {
	if watched == "" || len(ids) == 0 || strings.HasPrefix(watched, "undefined:") {
		return nil
	}
	parts := strings.Split(watched, ":")
	if len(parts) < 3 {
		return nil
	}
	anchorID := strings.Join(parts[:len(parts)-2], ":")
	length, err := strconv.Atoi(parts[len(parts)-2])
	if err != nil || length <= 0 {
		return nil
	}
	anchorIndex := -1
	for i, id := range ids {
		if id == anchorID {
			anchorIndex = i
			break
		}
	}
	if anchorIndex < 0 {
		return nil
	}
	bits, err := zlib_decodeBase64(parts[len(parts)-1])
	if err != nil {
		return nil
	}
	offset := (length - 1) - anchorIndex
	out := map[string]bool{}
	for index, id := range ids {
		prev := index + offset
		if prev < 0 || prev >= length {
			continue
		}
		if prev/8 < len(bits) && bits[prev/8]&(1<<uint(prev%8)) != 0 {
			out[id] = true
		}
	}
	return out
}

// encodeStremioBitfield is the inverse of stremioWatchedBitfield: a zlib'd
// little-endian bitmask over the whole ordered episode list, anchored at the
// last-watched episode (the format stremio-core writes back).
func encodeStremioBitfield(watched map[string]bool, ids []string) string {
	values := make([]byte, (len(ids)+7)/8)
	last := 0
	for i, id := range ids {
		if watched[id] {
			values[i/8] |= 1 << uint(i%8)
			last = i
		}
	}
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	_, _ = zw.Write(values)
	_ = zw.Close()
	packed := base64.StdEncoding.EncodeToString(buf.Bytes())
	return ids[last] + ":" + strconv.Itoa(last+1) + ":" + packed
}

// nextSeriesWatched returns the bitfield string for ids with target added
// (mark) or removed (unmark), plus whether anything changed. Pure — the caller
// persists the result.
func nextSeriesWatched(current string, ids []string, target string, mark bool) (string, bool) {
	watched := stremioWatchedBitfield(current, ids)
	if watched == nil {
		watched = map[string]bool{}
	}
	if mark {
		if watched[target] {
			return current, false
		}
		watched[target] = true
	} else {
		if !watched[target] {
			return current, false
		}
		delete(watched, target)
	}
	return encodeStremioBitfield(watched, ids), true
}

// afterSecond reports whether a is strictly later than b at the whole-second
// precision persisted in library timestamps (timeStr drops sub-second parts).
// Stremio's lastWatched carries milliseconds, so comparing raw instants would
// make an unchanged timestamp look newer on every sweep.
func afterSecond(a, b time.Time) bool {
	if a.IsZero() {
		return false
	}
	return a.UTC().Truncate(time.Second).After(b.UTC().Truncate(time.Second))
}

// seriesEpisodeIDs loads the show's ordered episode ids from the cached
// Cinemeta blob. nil when the metadata hasn't been cached yet.
func (s *Stremio) seriesEpisodeIDs(pid string) []string {
	if s.Store == nil {
		return nil
	}
	key := itemMetaKey(Item{ProviderID: pid, Type: Series})
	m, _, ok, err := s.Store.GetMeta(key)
	if err != nil || !ok {
		return nil
	}
	return stremioOrderedVideos(pid, m)
}

// seriesEpisodes derives per-episode Items for a watched Stremio series by
// decoding its watched bitmask against the cached Cinemeta episode ordering.
// It reads only the cache — the pull path stays network-free — so a series
// whose metadata has not been cached yet is skipped here and stays a plain
// series card until the cache warms (detail view/prewarm backfill it).
//
// Stremio stores a series as ONE library record: a watched bitmask and a
// single series-level lastWatched — no per-episode timestamps exist. Per-episode
// dates are therefore recovered forward-only by diffing consecutive sweeps
// against a persisted baseline (store.go, table stremio_baseline):
//
//   - The first sweep that sees a series hands off today's shared-state behavior:
//     every watched episode is stamped with that sweep's lastWatched.
//   - A watched episode that was NOT in the previous baseline is new — it gets
//     this sweep's lastWatched.
//   - An episode the baseline already knew keeps whatever stremio_played_at the
//     snapshot currently holds (re-emitted here so the upsert doesn't overwrite
//     it with the shared series stamp), unless Stremio's lastWatched advanced
//     and state.video_id identifies that same already-watched episode as the
//     replayed one — then it is re-stamped with the new lastWatched.
//
// The baseline (mask + timestamp + video id) is persisted on EVERY sweep, even
// when the set is unchanged — Stremio bumps lastWatched and video_id on plain
// replays without adding bits, so both must track the latest activity or the
// next new/replayed episode would be stamped with stale state. Only the most
// recent replay can be recovered when multiple episodes are replayed between
// sweeps. Attached dates are inherently approximate: Playback completion sets
// lastWatched to ~now; manual mark and whole-series mark set it to the newest
// video's RELEASE date; and a batch watched between two sweeps all inherit one
// timestamp.
func (s *Stremio) seriesEpisodes(it *stLibItem) []Item {
	if s.Store == nil || it.Type != "series" {
		return nil
	}
	if it.State.Watched == "" || strings.HasPrefix(it.State.Watched, "undefined:") {
		return nil
	}
	ids := s.seriesEpisodeIDs(it.ID)
	if len(ids) == 0 {
		return nil
	}
	watched := stremioWatchedBitfield(it.State.Watched, ids)
	if len(watched) == 0 {
		return nil
	}

	prev, hasBaseline, _ := s.Store.GetStremioBaselineState(it.ID)
	seen := map[string]bool{}
	for _, id := range prev.Mask {
		seen[id] = true
	}
	isNew := map[string]bool{}
	for _, id := range ids {
		if watched[id] && !seen[id] {
			isNew[id] = true
		}
	}
	var existing map[string]string
	if hasBaseline {
		existing, _ = s.Store.StremioEpisodeDates(it.ID)
	}

	curT := firstTime(it.State.LastWatched, it.State.Watched)
	// A replay leaves the watched bitmask unchanged but bumps lastWatched and
	// points state.video_id at the episode. Detect the advance at persisted
	// (whole-second) precision so fractional seconds in lastWatched do not look
	// like a new replay on every sweep.
	tsAdvanced, sameSecond := false, false
	if !curT.IsZero() {
		if !hasBaseline || prev.TS == "" {
			tsAdvanced = true
		} else if prevT, err := time.Parse(time.RFC3339, prev.TS); err != nil || afterSecond(curT, prevT) {
			tsAdvanced = true
		} else {
			sameSecond = !afterSecond(prevT, curT)
		}
	}
	replayID := ""
	if hasBaseline && !curT.IsZero() && it.State.VideoID != "" && watched[it.State.VideoID] {
		// A legacy baseline predating video_id tracking has no recorded
		// video_id; accept the current one when lastWatched is unchanged (e.g.
		// an older binary already consumed the replay) so the replay is not
		// lost on upgrade.
		if tsAdvanced || (prev.VideoID == "" && sameSecond) {
			replayID = it.State.VideoID
		}
	}

	// Ordered current watched set — the baseline mask for the next sweep.
	cur := make([]string, 0, len(watched))
	for _, id := range ids {
		if watched[id] {
			cur = append(cur, id)
		}
	}
	_ = s.Store.SetStremioBaselineState(it.ID, stremioBaselineState{
		Mask:    cur,
		TS:      timeStr(curT),
		VideoID: it.State.VideoID,
	})

	var out []Item
	for _, id := range ids {
		if !watched[id] {
			continue
		}
		parts := strings.Split(id, ":")
		if len(parts) != 3 {
			continue
		}
		season, err1 := strconv.Atoi(parts[1])
		ep, err2 := strconv.Atoi(parts[2])
		if err1 != nil || err2 != nil {
			continue
		}
		item := Item{
			ProviderID: it.ID,
			Type:       Episode,
			Season:     &season,
			Episode:    &ep,
			Title:      s.seriesName(it),
			PosterURL:  posterOrMetahub(it.Poster, it.ID),
			Watched:    true,
		}
		date := curT
		if !isNew[id] && hasBaseline {
			// Known to the baseline: carry its stored date so the upsert
			// re-emits it instead of overwriting it with the shared stamp.
			if stored, ok := existing[id]; ok {
				if t, err := time.Parse(time.RFC3339, stored); err == nil {
					date = t
				}
			}
		}
		// Replayed already-watched episode: Stremio's lastWatched advanced and
		// video_id names this episode. Move its date forward (never regress).
		if id == replayID && afterSecond(curT, date) {
			date = curT
		}
		if !date.IsZero() {
			item.LastPlayedAt = date
			item.WatchedAt = date
		}
		out = append(out, item)
	}
	return out
}

// markSeriesEpisode applies per-episode watch state for a series directly to
// the item's bitfield — the datastore keeps one library item per show, so a
// jellyfin episode mark is bitfield surgery: decode the existing mask, add or
// remove the episode's bit, re-encode, persist. Idempotent: an episode already
// in the mask is a no-op (no re-stamp, no re-put). Writes never invent dates —
// the timestamp comes from the source (it.LastPlayedAt).
func (s *Stremio) markSeriesEpisode(ctx context.Context, lib *stLibItem, it Item) error {
	ids := s.seriesEpisodeIDs(it.ProviderID)
	if len(ids) == 0 {
		return nil
	}
	target := stremioVideoID(it.ProviderID, *it.Season, *it.Episode)
	next, changed := nextSeriesWatched(lib.State.Watched, ids, target, it.Watched)
	if !changed {
		return nil
	}
	lib.State.Watched = next
	if len(stremioWatchedBitfield(next, ids)) == 0 {
		lib.State.TimesWatched = 0
	}
	if it.Watched && !it.LastPlayedAt.IsZero() {
		lib.State.LastWatched = it.LastPlayedAt.UTC().Format(time.RFC3339)
	}
	if it.PositionMS != nil && it.Watched {
		lib.State.TimeOffset = 0
	}
	return s.put(ctx, lib)
}
