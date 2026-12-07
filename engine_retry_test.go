package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

// retrySvc is a push target that counts writes and can be told to fail.
type retrySvc struct {
	name              string
	marks, progresses int
	err               error
}

func (s *retrySvc) Name() string     { return s.name }
func (s *retrySvc) Configured() bool { return true }
func (s *retrySvc) Pull(ctx context.Context) ([]Item, error) {
	return nil, nil
}
func (s *retrySvc) MarkWatched(ctx context.Context, it Item) error {
	s.marks++
	return s.err
}
func (s *retrySvc) WriteProgress(ctx context.Context, it Item) error {
	s.progresses++
	return s.err
}

const retryTestProvider = "tt9999999"

func retryTestKeyFor(target string) string {
	return target + ":movie:" + retryTestProvider
}

// seedErroredRow stores a watched movie in the library and a matching ledger
// row carrying LastError, then backdates the ledger write to age ago so the
// caller controls whether the retry backoff has expired. The target receives
// the stale row so target-watched guard tests can select "jellyfin" (whose
// library column is populated by the seed) or "stremio" (not watched).
func seedErroredRow(t *testing.T, eng *Engine, target string, age time.Duration) {
	t.Helper()
	key := retryTestKeyFor(target)
	ts := mustT(t, "2026-01-01T12:00:00Z")
	if err := eng.Store.UpsertLibrary("jellyfin", []Item{{
		ProviderID: retryTestProvider, Type: Movie, Title: "Retry Movie",
		Watched: true, WatchedAt: ts, LastPlayedAt: ts,
	}}); err != nil {
		t.Fatal(err)
	}
	one := 1
	if err := eng.Store.UpsertSynced(SyncedRow{
		SyncKey: key, Target: target,
		ProviderID: retryTestProvider, MediaType: string(Movie), PushKind: "sync",
		SrcWatched: &one, SrcPlayedAt: "2026-01-01T12:00:00Z",
		LastResolution: "source", Retries: 0, LastError: "boom",
	}); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Add(-age).Format(time.RFC3339)
	if _, err := eng.Store.db.Exec(
		`UPDATE synced_items SET updated_at = ? WHERE sync_key = ?`, stamp, key); err != nil {
		t.Fatal(err)
	}
}

func ledgerError(t *testing.T, eng *Engine, target string) (SyncedRow, bool) {
	t.Helper()
	ledger, err := eng.Store.SyncedKeys(target)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := ledger[retryTestKeyFor(target)]
	return r, ok
}

// A due errored row with an unchanged fingerprint must be re-attempted, and a
// successful write clears the error.
func TestRetryDueErrorClearedOnSuccess(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng := &Engine{Store: st}
	seedErroredRow(t, eng, "stremio", 48*time.Hour) // retries=0 → 1h wait, long expired

	svc := &retrySvc{name: "stremio"}
	res := &RunResult{StartedAt: time.Now()}
	eng.pushTarget(context.Background(), svc, "sync", false, res, nil)

	if svc.marks != 1 {
		t.Fatalf("marks=%d, want 1 (due error must be re-attempted)", svc.marks)
	}
	if res.Pushed != 1 || res.Failed != 0 {
		t.Fatalf("pushed=%d failed=%d, want 1/0", res.Pushed, res.Failed)
	}
	row, ok := ledgerError(t, eng, "stremio")
	if !ok {
		t.Fatal("ledger row missing after push")
	}
	if row.LastError != "" {
		t.Fatalf("LastError=%q, want cleared after success", row.LastError)
	}
	if row.Retries != 0 {
		t.Fatalf("retries=%d, want reset to 0", row.Retries)
	}
}

// An errored row whose backoff has not expired keeps today's behavior: skip,
// no write, error and retry count untouched.
func TestRetryNotDueSkipsUnchanged(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng := &Engine{Store: st}
	seedErroredRow(t, eng, "stremio", time.Minute) // retries=0 → 1h wait, not expired

	svc := &retrySvc{name: "stremio"}
	res := &RunResult{StartedAt: time.Now()}
	eng.pushTarget(context.Background(), svc, "sync", false, res, nil)

	if svc.marks != 0 || svc.progresses != 0 {
		t.Fatalf("marks=%d progresses=%d, want no write before backoff expires",
			svc.marks, svc.progresses)
	}
	if res.Skipped != 1 {
		t.Fatalf("skipped=%d, want 1", res.Skipped)
	}
	row, ok := ledgerError(t, eng, "stremio")
	if !ok {
		t.Fatal("ledger row missing after push")
	}
	if row.LastError != "boom" || row.Retries != 0 {
		t.Fatalf("error=%q retries=%d, want untouched boom/0", row.LastError, row.Retries)
	}
}

// Manual mode ("Sync now"/CLI sync) re-attempts a failed row immediately even
// while its automatic backoff is still active.
func TestManualRetryIgnoresBackoff(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng := &Engine{Store: st}
	seedErroredRow(t, eng, "stremio", time.Minute)

	svc := &retrySvc{name: "stremio"}
	res := &RunResult{StartedAt: time.Now()}
	eng.pushTargetMode(context.Background(), svc, "sync", false, res, nil, true)

	if svc.marks != 1 {
		t.Fatalf("marks=%d, want 1 (manual sync must retry before backoff)", svc.marks)
	}
	if res.Pushed != 1 || res.Failed != 0 {
		t.Fatalf("pushed=%d failed=%d, want 1/0", res.Pushed, res.Failed)
	}
	row, ok := ledgerError(t, eng, "stremio")
	if !ok {
		t.Fatal("ledger row missing after push")
	}
	if row.LastError != "" || row.Retries != 0 {
		t.Fatalf("error=%q retries=%d, want cleared/0", row.LastError, row.Retries)
	}
}

// A manual retry that fails again refreshes the error and bumps retries.
func TestManualRetryFailureRefreshesError(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng := &Engine{Store: st}
	seedErroredRow(t, eng, "stremio", time.Minute)

	svc := &retrySvc{name: "stremio", err: errors.New("kaput")}
	res := &RunResult{StartedAt: time.Now()}
	eng.pushTargetMode(context.Background(), svc, "sync", false, res, nil, true)

	if res.Failed != 1 {
		t.Fatalf("failed=%d, want 1", res.Failed)
	}
	row, ok := ledgerError(t, eng, "stremio")
	if !ok {
		t.Fatal("ledger row missing after push")
	}
	if row.LastError != "kaput" || row.Retries != 1 {
		t.Fatalf("error=%q retries=%d, want kaput/1", row.LastError, row.Retries)
	}
}

// A stale error clears without a write when the target already reports the
// watched state, even if the automatic backoff has not expired.
func TestStaleErrorClearedWhenTargetMatches(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng := &Engine{Store: st}
	seedErroredRow(t, eng, "jellyfin", time.Minute)

	svc := &retrySvc{name: "jellyfin"}
	res := &RunResult{StartedAt: time.Now()}
	eng.pushTarget(context.Background(), svc, "sync", false, res, nil)

	if svc.marks != 0 || svc.progresses != 0 {
		t.Fatalf("marks=%d progresses=%d, want no write", svc.marks, svc.progresses)
	}
	if res.Skipped != 1 {
		t.Fatalf("skipped=%d, want 1", res.Skipped)
	}
	row, ok := ledgerError(t, eng, "jellyfin")
	if !ok {
		t.Fatal("ledger row missing after guard")
	}
	if row.LastError != "" || row.Retries != 0 {
		t.Fatalf("error=%q retries=%d, want cleared/0", row.LastError, row.Retries)
	}
	if row.LastResolution != "target" {
		t.Fatalf("resolution=%q, want target", row.LastResolution)
	}
}

// Manual mode must not re-push healthy, unchanged rows.
func TestManualRetrySkipsHealthyUnchanged(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng := &Engine{Store: st}
	seedErroredRow(t, eng, "stremio", time.Minute)
	if _, err := eng.Store.db.Exec(
		`UPDATE synced_items SET last_error = '' WHERE sync_key = ?`, retryTestKeyFor("stremio")); err != nil {
		t.Fatal(err)
	}

	svc := &retrySvc{name: "stremio"}
	res := &RunResult{StartedAt: time.Now()}
	eng.pushTargetMode(context.Background(), svc, "sync", false, res, nil, true)

	if svc.marks != 0 || svc.progresses != 0 {
		t.Fatalf("marks=%d progresses=%d, want no write", svc.marks, svc.progresses)
	}
	if res.Skipped != 1 {
		t.Fatalf("skipped=%d, want 1", res.Skipped)
	}
}

// RunNow is the explicit path and must pass retryFailed through to pushTarget.
func TestRunNowRetriesErroredRowBeforeBackoff(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc := &retrySvc{name: "stremio"}
	eng := testClients(st, func(name string) (Service, bool) {
		if name == "stremio" {
			return svc, true
		}
		return nil, false
	})
	seedErroredRow(t, eng, "stremio", time.Minute)

	res := eng.RunNow(context.Background(), false)
	if res.Failed != 0 || svc.marks != 1 {
		t.Fatalf("failed=%d marks=%d, want 0/1", res.Failed, svc.marks)
	}
}

// A dry run must not clear a stale ledger error or attempt a write, even
// through the explicit RunNow path.
func TestDryRunDoesNotClearStaleError(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc := &retrySvc{name: "stremio"}
	eng := testClients(st, func(name string) (Service, bool) {
		if name == "stremio" {
			return svc, true
		}
		return nil, false
	})
	seedErroredRow(t, eng, "stremio", time.Minute)

	eng.RunNow(context.Background(), true)

	if svc.marks != 0 || svc.progresses != 0 {
		t.Fatalf("marks=%d progresses=%d, want no write during dry run", svc.marks, svc.progresses)
	}
	row, ok := ledgerError(t, eng, "stremio")
	if !ok {
		t.Fatal("ledger row missing after dry run")
	}
	if row.LastError != "boom" || row.Retries != 0 {
		t.Fatalf("error=%q retries=%d, want untouched boom/0", row.LastError, row.Retries)
	}
}

// A due errored row that fails again refreshes the error and bumps retries.
func TestRetryDueErrorRefreshesOnFailure(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng := &Engine{Store: st}
	seedErroredRow(t, eng, "stremio", 48*time.Hour)

	svc := &retrySvc{name: "stremio", err: errors.New("kaput")}
	res := &RunResult{StartedAt: time.Now()}
	eng.pushTarget(context.Background(), svc, "sync", false, res, nil)

	if res.Failed != 1 {
		t.Fatalf("failed=%d, want 1", res.Failed)
	}
	row, ok := ledgerError(t, eng, "stremio")
	if !ok {
		t.Fatal("ledger row missing after push")
	}
	if row.LastError != "kaput" {
		t.Fatalf("error=%q, want refreshed kaput", row.LastError)
	}
	if row.Retries != 1 {
		t.Fatalf("retries=%d, want 1", row.Retries)
	}
}

func TestRetryDueBackoff(t *testing.T) {
	ago := func(d time.Duration) string {
		return time.Now().UTC().Add(-d).Format(time.RFC3339)
	}
	cases := []struct {
		name    string
		row     SyncedRow
		wantDue bool
	}{
		{"healthy never due", SyncedRow{UpdatedAt: ago(99 * 24 * time.Hour)}, false},
		{"fresh failure not due", SyncedRow{LastError: "x", Retries: 0, UpdatedAt: ago(time.Minute)}, false},
		{"retries=0 expired", SyncedRow{LastError: "x", Retries: 0, UpdatedAt: ago(61 * time.Minute)}, true},
		{"retries=1 waits 2h", SyncedRow{LastError: "x", Retries: 1, UpdatedAt: ago(90 * time.Minute)}, false},
		{"retries=1 expired", SyncedRow{LastError: "x", Retries: 1, UpdatedAt: ago(121 * time.Minute)}, true},
		{"high retries capped at 24h", SyncedRow{LastError: "x", Retries: 9, UpdatedAt: ago(23 * time.Hour)}, false},
		{"cap expired", SyncedRow{LastError: "x", Retries: 9, UpdatedAt: ago(25 * time.Hour)}, true},
		{"past cap probes daily", SyncedRow{LastError: "x", Retries: 42, UpdatedAt: ago(23 * time.Hour)}, false},
		{"past cap expired", SyncedRow{LastError: "x", Retries: 42, UpdatedAt: ago(25 * time.Hour)}, true},
		{"unparseable timestamp fails open", SyncedRow{LastError: "x", Retries: 3, UpdatedAt: "n/a"}, true},
	}
	for _, tc := range cases {
		if got := retryDue(tc.row); got != tc.wantDue {
			t.Errorf("%s: retryDue=%v, want %v", tc.name, got, tc.wantDue)
		}
	}
}
