package main

import (
	"context"
	"testing"
)

func TestDemoAutoMigrate(t *testing.T) {
	st := mustOpen(t)
	defer st.Close()
	seed := seedJellyfin()

	// Simulate a persisted demo state created before The Simpsons was added.
	old := []Item{
		{ProviderID: "tt0111161", Type: Movie, Title: "The Shawshank Redemption", Watched: true},
		{ProviderID: "tt0903747", Type: Episode, Title: "Breaking Bad", Season: sp(1), Episode: sp(1), Watched: true},
	}
	if err := st.SetSetting("_demo_jellyfin", old); err != nil {
		t.Fatal(err)
	}

	d := &demoService{name: "jellyfin", store: st, seed: seed}
	items, err := d.Pull(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// Every seed item must now be present (auto-migrated in).
	for _, s := range seed {
		if findDemoItem(items, s) < 0 {
			t.Errorf("seed item missing after auto-migrate: %+v", s)
		}
	}

	// The migrated state must have been persisted, not just returned.
	persisted, ok, err := st.GetSetting("_demo_jellyfin")
	if err != nil || !ok {
		t.Fatalf("state not persisted: ok=%v err=%v", ok, err)
	}
	var got []Item
	if err := unmarshal(persisted, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(seed) {
		t.Errorf("persisted len = %d, want %d", len(got), len(seed))
	}

	// A second pull must be a no-op (no duplicate Simpsons appended).
	items2, err := d.Pull(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items2) != len(seed) {
		t.Errorf("second pull len = %d, want %d (idempotent)", len(items2), len(seed))
	}
	for _, s := range seed {
		if n := countDemoItem(items2, s); n != 1 {
			t.Errorf("seed item appears %d times after second pull, want 1: %+v", n, s)
		}
	}
}

func countDemoItem(items []Item, want Item) int {
	n := 0
	for _, it := range items {
		if sameDemoItem(it, want) {
			n++
		}
	}
	return n
}
