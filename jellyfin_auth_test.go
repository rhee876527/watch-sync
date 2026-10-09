package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// Jellyfin 12 rejects legacy auth (X-Emby-Token header, lowercase
// ?api_key=) with HTTP 401 — legacy authorization is disabled by default
// since 10.12. These pin the modern transports.
func TestJellyfinAuthHeader(t *testing.T) {
	j := &Jellyfin{URL: "http://jf.test", APIKey: "k", UserID: "u123"}
	rt := &recorderTransport{}
	j.client = &http.Client{Transport: rt}

	var out map[string]any
	if _, err := j.do(context.Background(), "GET", "/Users", &out); err != nil {
		t.Fatalf("do: %v", err)
	}
	req := rt.reqs[0]
	if got := req.Header.Get("Authorization"); got != `MediaBrowser Token="k"` {
		t.Fatalf("Authorization=%q want %q", got, `MediaBrowser Token="k"`)
	}
	if got := req.Header.Get("X-Emby-Token"); got != "" {
		t.Fatalf("legacy X-Emby-Token header still sent: %q", got)
	}

	rt.reqs = nil
	if err := j.postJSON(context.Background(), "/UserItems/x/UserData", []byte(`{}`)); err != nil {
		t.Fatalf("postJSON: %v", err)
	}
	req = rt.reqs[0]
	if got := req.Header.Get("Authorization"); got != `MediaBrowser Token="k"` {
		t.Fatalf("POST Authorization=%q want %q", got, `MediaBrowser Token="k"`)
	}
	if got := req.Header.Get("X-Emby-Token"); got != "" {
		t.Fatalf("legacy X-Emby-Token header still sent on POST: %q", got)
	}
}

func TestJellyfinPosterUsesApiKey(t *testing.T) {
	j := &Jellyfin{URL: "http://jf.test", APIKey: "k",
		idx: map[string]jfItem{}, watched: map[string]bool{}, shows: map[string]showInfo{}}
	var e jfEntry
	e.ID = "abc"
	e.Type = "Movie"
	e.Name = "M"
	e.ProviderIds.Imdb = "tt1234567"
	it, ok := j.entryToItem(context.Background(), e)
	if !ok {
		t.Fatal("entryToItem rejected movie with imdb id")
	}
	if !strings.Contains(it.PosterURL, "?ApiKey=") {
		t.Fatalf("poster URL missing ?ApiKey=: %q", it.PosterURL)
	}
	if strings.Contains(it.PosterURL, "?api_key=") {
		t.Fatalf("poster URL uses legacy ?api_key=: %q", it.PosterURL)
	}
}

func TestOpenStoreMigratesJellyfinPosterParam(t *testing.T) {
	db := t.TempDir() + "/test.db"
	st, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	legacy := "http://jf.test/Items/abc/Images/Primary?api_key=k&maxWidth=256"
	if err := st.UpsertLibrary("jellyfin", []Item{{
		ProviderID: "tt1234567", Type: Movie, Title: "M", PosterURL: legacy,
	}}); err != nil {
		t.Fatal(err)
	}
	st.replaceJellyfinPosters(map[string]string{"movie:tt1234567": legacy})
	st.Close()

	st2, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	row, ok, err := st2.GetLibrary("movie:tt1234567")
	if err != nil || !ok {
		t.Fatalf("GetLibrary: ok=%v err=%v", ok, err)
	}
	if strings.Contains(row.PosterURL, "?api_key=") || !strings.Contains(row.PosterURL, "?ApiKey=") {
		t.Fatalf("library poster not migrated: %q", row.PosterURL)
	}
	snap, _ := st2.JellyfinPosters()
	if got := snap["movie:tt1234567"]; strings.Contains(got, "?api_key=") || !strings.Contains(got, "?ApiKey=") {
		t.Fatalf("poster snapshot not migrated: %q", got)
	}
}
