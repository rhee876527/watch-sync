package main

import (
	"path/filepath"
	"testing"
)

func TestUpsertKeepsTitleWhenIncomingEmpty(t *testing.T) {
	st, err := OpenStore(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s, e := 5, 1
	if err := st.UpsertLibrary("jellyfin", []Item{{
		ProviderID: "tt11761176", Type: Episode, Season: &s, Episode: &e,
		Title: "Power Book III: Raising Kanan", Watched: true,
	}}); err != nil {
		t.Fatal(err)
	}
	// Stremio datastore items can arrive with an empty name (poster present,
	// title missing). That must never clobber a title another source knows.
	if err := st.UpsertLibrary("stremio", []Item{{
		ProviderID: "tt11761176", Type: Episode, Season: &s, Episode: &e,
		Title: "", Watched: true,
	}}); err != nil {
		t.Fatal(err)
	}
	var title string
	if err := st.db.QueryRow(`SELECT title FROM library_items WHERE item_key='episode:tt11761176:5:1'`).Scan(&title); err != nil {
		t.Fatal(err)
	}
	if title != "Power Book III: Raising Kanan" {
		t.Errorf("title was wiped by empty incoming title: got %q", title)
	}
}

func TestUpsertOverwritesTitleWithNonEmptyIncoming(t *testing.T) {
	st, err := OpenStore(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s, e := 5, 1
	if err := st.UpsertLibrary("jellyfin", []Item{{
		ProviderID: "tt11761176", Type: Episode, Season: &s, Episode: &e,
		Title: "Old Title", Watched: true,
	}}); err != nil {
		t.Fatal(err)
	}
	// A source carrying a real title must still be able to update it.
	if err := st.UpsertLibrary("jellyfin", []Item{{
		ProviderID: "tt11761176", Type: Episode, Season: &s, Episode: &e,
		Title: "New Title", Watched: true,
	}}); err != nil {
		t.Fatal(err)
	}
	var title string
	if err := st.db.QueryRow(`SELECT title FROM library_items WHERE item_key='episode:tt11761176:5:1'`).Scan(&title); err != nil {
		t.Fatal(err)
	}
	if title != "New Title" {
		t.Errorf("non-empty incoming title did not apply: got %q", title)
	}
}

func TestOpenStoreBackfillsMissingPosters(t *testing.T) {
	db := filepath.Join(t.TempDir(), "test.db")
	st, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	// A row whose source carried no artwork (the pre-backfill shape: Stremio
	// and Trakt rows without a poster) stays empty in the snapshot.
	s, e := 1, 1
	if err := st.UpsertLibrary("stremio", []Item{{
		ProviderID: "tt0111161", Type: Movie, Title: "The Shawshank Redemption", Watched: true,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertLibrary("jellyfin", []Item{{
		ProviderID: "tt0903747", Type: Episode, Season: &s, Episode: &e, Watched: true,
	}}); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// A reopened process backfills the deterministic metahub poster for every
	// empty row, leaving rows that already carry artwork untouched.
	st2, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	row, ok, err := st2.GetLibrary("movie:tt0111161")
	if err != nil || !ok {
		t.Fatalf("GetLibrary movie: ok=%v err=%v", ok, err)
	}
	if want := metahubPoster("tt0111161"); row.PosterURL != want {
		t.Fatalf("backfilled poster = %q, want %q", row.PosterURL, want)
	}
	var raw string
	if err := st2.db.QueryRow(`SELECT poster_url FROM library_items WHERE item_key='episode:tt0903747:1:1'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if want := metahubPoster("tt0903747"); raw != want {
		t.Fatalf("episode backfilled poster = %q, want %q", raw, want)
	}
	// A row carrying real artwork must not be clobbered by the backfill.
	if err := st2.UpsertLibrary("jellyfin", []Item{{
		ProviderID: "tt0111161", Type: Movie, Watched: false, PosterURL: "http://jf.test/p.jpg",
	}}); err != nil {
		t.Fatal(err)
	}
	st2.Close()
	st3, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st3.Close()
	row, ok, err = st3.GetLibrary("movie:tt0111161")
	if err != nil || !ok {
		t.Fatalf("GetLibrary movie: ok=%v err=%v", ok, err)
	}
	if row.PosterURL != "http://jf.test/p.jpg" {
		t.Fatalf("backfill clobbered real poster %q", row.PosterURL)
	}
}
