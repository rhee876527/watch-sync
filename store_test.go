package main

import "testing"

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
