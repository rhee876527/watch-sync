package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
)

// Engine contains no service-specific logic (PRD §4): it pulls, merges,
// reconciles, and pushes against the thin Service interface.
type Engine struct {
	Store *Store

	// Services builds the service lookup bound to a specific Store. It is
	// always called with the store the current run operates on, so a dry run
	// automatically gets clients bound to its isolated clone. There is no
	// separately bound live client list to leak through.
	Services func(*Store) func(name string) (Service, bool)
}

func (e *Engine) Client(name string) (Service, bool) {
	if e.Services == nil {
		return nil, false
	}
	return e.Services(e.Store)(name)
}

// ErrNotInLibrary marks a push that "failed" only because the item is absent
// from the target library. It is treated as an optimistic success (synced,
// never retried) rather than a real failure.
var ErrNotInLibrary = errors.New("item not in library")

// Backoff for re-attempting ledger rows that carry a LastError (transient
// push failures). A row whose fingerprint hasn't moved since the failure is
// normally skipped as "unchanged"; retryDue re-arms it once the wait below
// has elapsed so auto-sync self-clears instead of fossilizing the error.
const (
	// retryBase is the wait after the first consecutive failure; it doubles
	// per consecutive failure (failRow increments Retries).
	retryBase = time.Hour
	// retryMax caps the wait between re-attempts.
	retryMax = 24 * time.Hour
	// retryCap bounds consecutive failures: past this many, the row is probed
	// at most once per retryMax (kept displayed, never spamming runs).
	retryCap = 10
)

type RunResult struct {
	StartedAt  time.Time
	Duration   time.Duration
	DryRun     bool
	Pulled     int
	Merged     int
	Pushed     int
	Skipped    int
	Failed     int
	Lines      []string
	PushedList []string
}

// Run pulls every configured source, merges into library_items, then runs the
// enabled auto-push (PRD §7). Fresh data wins: a pull that flips an item the
// source previously recorded as watched to unwatched is a real signal that is
// recorded and mirrored to the other subscribed sources — the app never
// creates watch state, it only relays it.
//
// Run is the automatic path: rows carrying a LastError keep their exponential
// retry backoff. Use RunNow for an explicit user-triggered sync.
func (e *Engine) Run(ctx context.Context, dryRun bool) *RunResult {
	return e.run(ctx, dryRun, false)
}

// RunNow is the explicit user-triggered sync path ("Sync now", CLI sync). It
// ignores the retry backoff for rows carrying a LastError so a manual sync
// resolves stale failures immediately. Healthy unchanged rows are still
// skipped, and a re-failure records the new error and restarts the backoff.
func (e *Engine) RunNow(ctx context.Context, dryRun bool) *RunResult {
	return e.run(ctx, dryRun, true)
}

func (e *Engine) run(ctx context.Context, dryRun, retryFailed bool) *RunResult {
	if !dryRun {
		return e.runBody(ctx, false, retryFailed)
	}
	// A dry run executes against an isolated clone so pulls, baselines, guards,
	// and stale-error clearing are all previewed without touching live state.
	clone, cleanup, err := e.Store.CloneForDryRun()
	if err != nil {
		res := &RunResult{StartedAt: time.Now(), DryRun: true}
		res.Lines = append(res.Lines, fmt.Sprintf("✗ dry-run clone: %v", err))
		res.Duration = time.Since(res.StartedAt)
		return res
	}
	defer cleanup()
	de := &Engine{Store: clone, Services: e.Services}
	return de.runBody(ctx, true, retryFailed)
}

func (e *Engine) runBody(ctx context.Context, dryRun, retryFailed bool) *RunResult {
	res := &RunResult{StartedAt: time.Now(), DryRun: dryRun}
	defer func() { res.Duration = time.Since(res.StartedAt) }()

	settings, _ := e.Store.AllSettings()

	// Unwatch flips detected per source during the pull phase (checked against
	// the source's own stored column before merging, so the previous state is
	// still visible). Keyed by source → item_key.
	flips := map[string]map[string]bool{}
	for _, name := range []string{"jellyfin", "stremio"} {
		c, ok := e.Client(name)
		if !ok {
			continue
		}
		items, err := c.Pull(ctx)
		if err != nil {
			res.Lines = append(res.Lines, fmt.Sprintf("✗ %s pull: %v", name, err))
			continue
		}
		res.Pulled += len(items)
		f, err := e.Store.UnwatchKeys(name, items)
		if err != nil {
			res.Lines = append(res.Lines, fmt.Sprintf("✗ %s flip scan: %v", name, err))
		} else if len(f) > 0 {
			flips[name] = f
		}
		res.Merged += len(items)
		if err := e.Store.UpsertLibrary(name, items); err != nil {
			res.Lines = append(res.Lines, fmt.Sprintf("✗ %s merge: %v", name, err))
			continue
		}
		if name == "jellyfin" {
			// Snapshot the fresh poster URLs on the shared store so serve-time
			// rebase can drop items deleted since the previous pull.
			e.Store.SetJellyfinPosters(items)
		}
		res.Lines = append(res.Lines, fmt.Sprintf("✓ %s: %d items pulled", name, len(items)))
	}
	for _, name := range []string{"jellyfin", "stremio"} {
		var push bool
		if v, ok := settings[name+".push"]; ok && string(v) != "" {
			_ = unmarshal(v, &push)
		} else {
			push = true // default on (frontend.md)
		}
		c, ok := e.Client(name)
		if !ok || !push {
			continue
		}
		e.pushTargetMode(ctx, c, "sync", dryRun, res, flips[oppositeSource(name)], retryFailed)
	}
	return res
}

// oppositeSource maps a push target to the source whose fresh pull this target
// should mirror. Jellyfin and Stremio are the only push targets (schema.md).
func oppositeSource(name string) string {
	if name == "jellyfin" {
		return "stremio"
	}
	if name == "stremio" {
		return "jellyfin"
	}
	return ""
}

// pushTarget runs sync-push (or the manual push kinds) to one target using the
// automatic retry policy. Manual push kinds already bypass the sync skip logic;
// see pushTargetMode for the explicit-sync retry flag.
func (e *Engine) pushTarget(ctx context.Context, target Service, kind string, dryRun bool, res *RunResult, unwatchKeys map[string]bool) {
	e.pushTargetMode(ctx, target, kind, dryRun, res, unwatchKeys, false)
}

// pushTargetMode runs sync-push (or the manual push kinds) to one target.
// kind: sync | force_monotonic | mirror. unwatchKeys is the set of item keys
// (from the opposite source's fresh pull) that flipped watched→unwatched this
// run and must be mirrored to this target. retryFailed forces rows carrying a
// LastError to be re-attempted even while their backoff is active.
func (e *Engine) pushTargetMode(ctx context.Context, target Service, kind string, dryRun bool, res *RunResult, unwatchKeys map[string]bool, retryFailed bool) {
	name := target.Name()
	ledger, err := e.Store.SyncedKeys(name)
	if err != nil {
		res.Lines = append(res.Lines, fmt.Sprintf("✗ %s ledger: %v", name, err))
		return
	}
	items, err := e.Store.ListLibrary("", "", "")
	if err != nil {
		res.Lines = append(res.Lines, fmt.Sprintf("✗ %s library: %v", name, err))
		return
	}

	// mirrorUnwatch pushes a fresh-data unwatch to this target and records it.
	// The unwatch is state the source reported (watched→unwatched); the target's
	// own flag is irrelevant — fresh data wins and we relay it.
	mirrorUnwatch := func(it Item, key string, prev SyncedRow) {
		if dryRun {
			res.PushedList = append(res.PushedList, fmt.Sprintf("would mirror unwatch %q", it.Title))
			res.Lines = append(res.Lines, fmt.Sprintf("· %s %s: would push (unwatch)", name, it.Title))
			return
		}
		if err := e.writeUnwatch(ctx, target, it); err != nil {
			if errors.Is(err, ErrNotInLibrary) {
				res.Skipped++
				r := okRow(key, name, it, "sync", prev)
				r.LastResolution = "absent"
				_ = e.Store.UpsertSynced(r)
				return
			}
			res.Failed++
			_ = e.Store.UpsertSynced(failRow(key, name, it, prev, err))
			res.Lines = append(res.Lines, fmt.Sprintf("✗ %s %s: %v", name, it.Title, err))
			return
		}
		res.Pushed++
		_ = e.Store.UpsertSynced(unwatchRow(key, name, it))
		res.PushedList = append(res.PushedList, fmt.Sprintf("pushed %q (unwatch)", it.Title))
		res.Lines = append(res.Lines, fmt.Sprintf("✓ %s %s: pushed (unwatch)", name, it.Title))
	}

	for _, row := range items {
		it := row.Item
		key := it.SyncKey(name)
		prev, known := ledger[key]

		if kind == "sync" {
			cur := fingerprint(it)
			// First sighting: record baseline without pushing (PRD §7).
			if !known {
				e.recordBaseline(it, key, name)
				res.Lines = append(res.Lines, fmt.Sprintf("⤳ %s %s: baseline recorded", name, it.Title))
				continue
			}
			// Fresh-data unwatch: the app is a pass-through. If the opposite
			// source's fresh pull flipped this item watched→unwatched, mirror
			// that unwatch here — regardless of what this target reports.
			if unwatchKeys[it.Key()] {
				mirrorUnwatch(it, key, prev)
				continue
			}
			// Fully unwatched with no progress: there is nothing to write — a
			// pushed unwatch was already handled above, and any lingering
			// played_at date must not re-trigger a no-op "push" on later runs.
			if !it.Watched && !wantsPositionWrite(it) {
				res.Skipped++
				if guardNeeded(prev, cur, known) {
					_ = e.Store.UpsertSynced(guardRow(key, name, it, prev))
				}
				res.Lines = append(res.Lines, fmt.Sprintf("⤳ %s %s: unchanged", name, it.Title))
				continue
			}
			// A row whose last push failed but whose target already reports the
			// desired watched state needs no write: clear the stale error now,
			// even if the retry backoff has not expired. This is safe because
			// the guard would otherwise record the same target resolution.
			if prev.LastError != "" && targetWatched(row, name) && !wantsPositionWrite(it) {
				res.Skipped++
				_ = e.Store.UpsertSynced(guardRow(key, name, it, prev))
				res.Lines = append(res.Lines, fmt.Sprintf("⤳ %s %s: unchanged (stale error cleared)", name, it.Title))
				continue
			}
			// Forward-only (no stack change): if nothing changed since the
			// baseline fingerprint → skip (fix-watch-date-loop.md §4). The one
			// exception is a row carrying a push error: the automatic path
			// re-arms it once the backoff expires, while an explicit sync
			// (retryFailed) re-attempts it immediately so a success clears it
			// (or a fresh failure refreshes it).
			retry := retryDue(prev) || (retryFailed && prev.LastError != "")
			if known && !changed(cur, prev) && !retry {
				res.Skipped++
				res.Lines = append(res.Lines, fmt.Sprintf("⤳ %s %s: unchanged", name, it.Title))
				continue
			}
			// Sync-guard: if the target already reports the watched state we
			// would write, a push would only re-stamp the timestamp — and
			// lastWatched must never come from this app (fix-watch-date-loop.md
			// §4). Skip the write and record the current fingerprint as the
			// new baseline so the loop stays broken run-over-run.
			if targetWatched(row, name) && !wantsPositionWrite(it) {
				res.Skipped++
				if guardNeeded(prev, cur, known) {
					_ = e.Store.UpsertSynced(guardRow(key, name, it, prev))
				}
				res.Lines = append(res.Lines, fmt.Sprintf("⤳ %s %s: unchanged", name, it.Title))
				continue
			}
		}

		if dryRun {
			res.PushedList = append(res.PushedList, fmt.Sprintf("would %s %q", verb(kind), it.Title))
			res.Lines = append(res.Lines, fmt.Sprintf("· %s %s: would push (%s)", name, it.Title, kind))
			continue
		}

		// Session guard for progress writes is a client concern for now.
		if err := e.write(ctx, target, it); err != nil {
			if errors.Is(err, ErrNotInLibrary) {
				// Optimistic: item absent from the target library — mark
				// synced, never retry, count as skipped, stay silent.
				res.Skipped++
				r := okRow(key, name, it, kind, prev)
				r.LastResolution = "absent"
				_ = e.Store.UpsertSynced(r)
				continue
			}
			res.Failed++
			_ = e.Store.UpsertSynced(failRow(key, name, it, prev, err))
			res.Lines = append(res.Lines, fmt.Sprintf("✗ %s %s: %v", name, it.Title, err))
			continue
		}
		res.Pushed++
		_ = e.Store.UpsertSynced(okRow(key, name, it, kind, prev))
		res.PushedList = append(res.PushedList, fmt.Sprintf("pushed %q", it.Title))
		res.Lines = append(res.Lines, fmt.Sprintf("✓ %s %s: pushed (%s)", name, it.Title, kind))
	}
}

func (e *Engine) write(ctx context.Context, target Service, it Item) error {
	if it.Watched {
		if err := target.MarkWatched(ctx, it); err != nil {
			return err
		}
	}
	if it.PositionMS != nil && *it.PositionMS > 0 {
		if err := target.WriteProgress(ctx, it); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) recordBaseline(it Item, key, target string) {
	if err := e.Store.UpsertSynced(SyncedRow{
		SyncKey:        key,
		Target:         target,
		ProviderID:     it.ProviderID,
		MediaType:      string(it.Type),
		Season:         it.Season,
		Episode:        it.Episode,
		PushKind:       "sync",
		SrcWatched:     fpWatched(it),
		SrcPlayedAt:    fpPlayed(it),
		SrcPositionMs:  fpPos(it),
		LastResolution: "none",
	}); err != nil {
		log.Printf("record baseline %s: %v", it.Key(), err)
	}
}

func okRow(key, target string, it Item, kind string, prev SyncedRow) SyncedRow {
	return SyncedRow{
		SyncKey:        key,
		Target:         target,
		ProviderID:     it.ProviderID,
		MediaType:      string(it.Type),
		Season:         it.Season,
		Episode:        it.Episode,
		PushKind:       kind,
		LastPushAt:     now(),
		SrcWatched:     fpWatched(it),
		SrcPlayedAt:    fpPlayed(it),
		SrcPositionMs:  fpPos(it),
		LastResolution: "source",
		ResolvedAt:     now(),
		Retries:        0,
	}
}

func failRow(key, target string, it Item, prev SyncedRow, err error) SyncedRow {
	r := okRow(key, target, it, prev.PushKind, prev)
	r.Retries = prev.Retries + 1
	r.LastError = err.Error()
	r.LastResolution = prev.LastResolution
	return r
}

// targetWatched reports whether the target's own library already marks the
// item as watched (the sync-guard's precondition for skipping a write).
func targetWatched(row LibraryRow, name string) bool {
	switch name {
	case "jellyfin":
		return row.JellyfinWatched
	case "stremio":
		return row.StremioWatched
	}
	return false
}

// wantsPositionWrite reports whether the item carries progress that warrants
// a WriteProgress call even when the watched flag already matches.
func wantsPositionWrite(it Item) bool {
	return it.PositionMS != nil && *it.PositionMS > 0
}

// guardRow records a sync-guard skip as the new baseline: forward-only, no
// push performed, resolution "target" (the target already had the state).
func guardRow(key, target string, it Item, prev SyncedRow) SyncedRow {
	r := okRow(key, target, it, "sync", prev)
	r.LastResolution = "target"
	r.LastPushAt = ""
	return r
}

// guardNeeded reports whether the skip path should re-record the ledger row.
// A skip only needs a write when the fingerprint moved since the last baseline
// (or no baseline exists yet), the previous resolution wasn't already
// "target", or the row still carries a stale error that must be cleared — a
// pure no-op re-stamp would only burn an UPDATE per row per run.
func guardNeeded(prev, cur SyncedRow, known bool) bool {
	return prev.LastError != "" || !known || changed(cur, prev) || prev.LastResolution != "target"
}

// writeUnwatch mirrors a fresh-data unwatch: it clears the watched flag on the
// target exactly like a watch push inverts it. Timestamps are never invented
// here — clearing watched simply clears; no date is set (fix-watch-date-loop.md).
func (e *Engine) writeUnwatch(ctx context.Context, target Service, it Item) error {
	uw := it
	uw.Watched = false
	uw.WatchedAt = time.Time{}
	uw.LastPlayedAt = time.Time{}
	uw.PositionMS = nil
	return target.MarkWatched(ctx, uw)
}

// unwatchRow records a pushed unwatch as the target's new baseline so the
// next run sees no change and skips (resolution "source": the state came from
// a fresh source pull and is recorded, never retried).
func unwatchRow(key, target string, it Item) SyncedRow {
	zerov, zeroPos := 0, int64(0)
	return SyncedRow{
		SyncKey:        key,
		Target:         target,
		ProviderID:     it.ProviderID,
		MediaType:      string(it.Type),
		Season:         it.Season,
		Episode:        it.Episode,
		PushKind:       "sync",
		LastPushAt:     now(),
		SrcWatched:     &zerov,
		SrcPositionMs:  &zeroPos,
		LastResolution: "source",
		ResolvedAt:     now(),
		Retries:        0,
	}
}

// fingerprint of the library state, compared against the ledger baseline.
func fingerprint(it Item) SyncedRow {
	return SyncedRow{
		SrcWatched:    fpWatched(it),
		SrcPlayedAt:   fpPlayed(it),
		SrcPositionMs: fpPos(it),
	}
}

func fpWatched(it Item) *int {
	v := 0
	if it.Watched {
		v = 1
	}
	return &v
}

func fpPlayed(it Item) string {
	if it.LastPlayedAt.IsZero() {
		if !it.WatchedAt.IsZero() {
			return timeStr(it.WatchedAt)
		}
		return ""
	}
	return timeStr(it.LastPlayedAt)
}

func fpPos(it Item) *int64 { return it.PositionMS }

func changed(cur, prev SyncedRow) bool {
	if cur.SrcWatched != nil && prev.SrcWatched != nil && *cur.SrcWatched != *prev.SrcWatched {
		return true
	}
	if cur.SrcPlayedAt != prev.SrcPlayedAt {
		return true
	}
	if cur.SrcPositionMs != nil && prev.SrcPositionMs != nil && *cur.SrcPositionMs != *prev.SrcPositionMs {
		return true
	}
	return false
}

// retryDue reports whether a ledger row that carries a push error should be
// re-attempted now. Healthy rows (no LastError) are never due — the caller
// keeps its existing skip behavior for them. For errored rows, UpdatedAt is
// the last failure time (only failRow writes rows with LastError set; every
// other ledger write clears it), so the wait grows exponentially with the
// consecutive-failure count and parks at retryMax past retryCap.
func retryDue(prev SyncedRow) bool {
	if prev.LastError == "" {
		return false
	}
	wait := retryMax
	if prev.Retries < retryCap {
		wait = retryBase << prev.Retries
		if wait <= 0 || wait > retryMax {
			wait = retryMax
		}
	}
	lastFail, err := time.Parse(time.RFC3339, prev.UpdatedAt)
	if err != nil {
		return true // fail-open: one attempt, then failRow stamps a good time
	}
	return time.Since(lastFail) >= wait
}

func verb(kind string) string {
	switch kind {
	case "mirror":
		return "mirror"
	case "force_monotonic":
		return "force"
	default:
		return "sync"
	}
}

func (e *Engine) log(res *RunResult) {
	for _, l := range res.Lines {
		log.Println(l)
	}
}
