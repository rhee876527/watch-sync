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
	Store  *Store
	Client func(name string) (Service, bool)
}

// ErrNotInLibrary marks a push that "failed" only because the item is absent
// from the target library. It is treated as an optimistic success (synced,
// never retried) rather than a real failure.
var ErrNotInLibrary = errors.New("item not in library")

type RunResult struct {
	StartedAt  time.Time
	Duration   time.Duration
	Pulled     int
	Merged     int
	Pushed     int
	Skipped    int
	Failed     int
	Lines      []string
	PushedList []string
}

// Run pulls every configured source, merges into library_items, then runs the
// enabled forward-only auto-push (PRD §7).
func (e *Engine) Run(ctx context.Context, dryRun bool) *RunResult {
	res := &RunResult{StartedAt: time.Now()}
	defer func() { res.Duration = time.Since(res.StartedAt) }()

	settings, _ := e.Store.AllSettings()

	for _, name := range []string{"jellyfin", "stremio", "trakt"} {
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
		res.Merged += len(items)
		if err := e.Store.UpsertLibrary(name, items); err != nil {
			res.Lines = append(res.Lines, fmt.Sprintf("✗ %s merge: %v", name, err))
			continue
		}
		res.Lines = append(res.Lines, fmt.Sprintf("✓ %s: %d items pulled", name, len(items)))
	}
	if err := e.Store.PruneLibrary(res.StartedAt); err != nil {
		res.Lines = append(res.Lines, fmt.Sprintf("✗ prune: %v", err))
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
		e.pushTarget(ctx, c, "sync", dryRun, res)
	}
	return res
}

// pushTarget runs sync-push (or the manual push kinds) to one target.
// kind: sync | force_monotonic | mirror.
func (e *Engine) pushTarget(ctx context.Context, target Service, kind string, dryRun bool, res *RunResult) {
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

	for _, row := range items {
		it := row.Item
		key := it.SyncKey(name)
		prev, known := ledger[key]

		if kind == "sync" {
			// Forward-only: nothing changed since the recorded baseline → skip.
			cur := fingerprint(it)
			if known && !changed(cur, prev) {
				res.Skipped++
				res.Lines = append(res.Lines, fmt.Sprintf("⤳ %s %s: unchanged", name, it.Title))
				continue
			}
			// First sighting: record baseline without pushing (PRD §7).
			if !known {
				e.recordBaseline(it, key, name)
				res.Lines = append(res.Lines, fmt.Sprintf("⤳ %s %s: baseline recorded", name, it.Title))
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
