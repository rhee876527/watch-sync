package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

// recorderTransport captures outbound requests so tests can assert that
// MarkWatched no-ops (no PUT/POST) when the target already has the state.
type recorderTransport struct {
	reqs []*http.Request
}

func (r *recorderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.reqs = append(r.reqs, req)
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader([]byte(`{"result":{}}`))),
	}, nil
}

func recorderStremio(s *Stremio) *recorderTransport {
	rt := &recorderTransport{}
	s.client = &http.Client{Transport: rt}
	return rt
}

func TestStremioMarkWatched_AlreadyWatched_Noop(t *testing.T) {
	s := &Stremio{lib: map[string]*stLibItem{
		"tt1234567": {ID: "tt1234567", Name: "A Movie", Type: "movie",
			State: stState{FlaggedWatched: true, LastWatched: "2026-01-01T12:00:00Z"}},
	}}
	rt := recorderStremio(s)
	it := Item{ProviderID: "tt1234567", Type: Movie, Title: "A Movie", Watched: true,
		LastPlayedAt: mustT(t, "2026-01-01T12:00:00Z")}

	if err := s.MarkWatched(context.Background(), it); err != nil {
		t.Fatalf("MarkWatched: %v", err)
	}
	if len(rt.reqs) != 0 {
		t.Fatalf("already-watched item should be a no-op, got %d PUTs", len(rt.reqs))
	}
}

func TestStremioMarkWatched_NewWatch_CarriesRealDate(t *testing.T) {
	s := &Stremio{lib: map[string]*stLibItem{
		"tt1234567": {ID: "tt1234567", Name: "A Movie", Type: "movie", State: stState{}},
	}}
	rt := recorderStremio(s)
	it := Item{ProviderID: "tt1234567", Type: Movie, Title: "A Movie", Watched: true,
		LastPlayedAt: mustT(t, "2026-02-01T09:30:00Z")}

	if err := s.MarkWatched(context.Background(), it); err != nil {
		t.Fatalf("MarkWatched: %v", err)
	}
	if len(rt.reqs) != 1 {
		t.Fatalf("want exactly 1 PUT, got %d", len(rt.reqs))
	}
	lib := s.lib["tt1234567"]
	if lib.State.LastWatched != "2026-02-01T09:30:00Z" {
		t.Fatalf("lastWatched=%q want the real origin date", lib.State.LastWatched)
	}
	if lib.State.Watched != "2026-02-01T09:30:00Z" {
		t.Fatalf("movie watched=%q want the real origin date", lib.State.Watched)
	}
	if lib.State.TimesWatched != 1 {
		t.Fatalf("timesWatched=%d want 1", lib.State.TimesWatched)
	}
}

// TestStremioMarkWatched_NoDateDoesNotCreate verifies a new watch with no
// reported date still never writes its own lastWatched/state.watched time: it
// only bumps timesWatched (never casting "when").
func TestStremioMarkWatched_NoDateDoesNotCreate(t *testing.T) {
	s := &Stremio{lib: map[string]*stLibItem{
		"tt1234567": {ID: "tt1234567", Name: "A Movie", Type: "movie", State: stState{}},
	}}
	recorderStremio(s)
	it := Item{ProviderID: "tt1234567", Type: Movie, Title: "A Movie", Watched: true}

	if err := s.MarkWatched(context.Background(), it); err != nil {
		t.Fatalf("MarkWatched: %v", err)
	}
	lib := s.lib["tt1234567"]
	if lib.State.Watched != "" {
		t.Fatalf("movie watched wrote its own time: %q, want empty", lib.State.Watched)
	}
	if lib.State.LastWatched != "" {
		t.Fatalf("lastWatched wrote its own time: %q, want empty", lib.State.LastWatched)
	}
	if lib.State.TimesWatched != 1 {
		t.Fatalf("timesWatched=%d want 1", lib.State.TimesWatched)
	}
}

func TestJellyfinMarkWatched_AlreadyPlayed_Noop(t *testing.T) {
	j := &Jellyfin{URL: "http://jf.test", APIKey: "k", UserID: "u123",
		idx: map[string]jfItem{
			"movie:tt1234567": {id: "1:1", kind: Movie},
		},
		watched: map[string]bool{"1:1": true},
	}
	rt := &recorderTransport{}
	j.client = &http.Client{Transport: rt}
	it := Item{ProviderID: "tt1234567", Type: Movie, Watched: true}

	if err := j.MarkWatched(context.Background(), it); err != nil {
		t.Fatalf("MarkWatched: %v", err)
	}
	if len(rt.reqs) != 0 {
		t.Fatalf("already-played item should be a no-op, got %d POSTs", len(rt.reqs))
	}
}

func TestJellyfinMarkWatched_CarriesRealDate(t *testing.T) {
	j := &Jellyfin{URL: "http://jf.test", APIKey: "k", UserID: "u123",
		idx: map[string]jfItem{
			"movie:tt0131": {id: "1:1", kind: Movie},
		},
		watched: map[string]bool{},
	}
	rt := &recorderTransport{}
	j.client = &http.Client{Transport: rt}
	it := Item{ProviderID: "tt0131", Type: Movie, Watched: true,
		LastPlayedAt: mustT(t, "2026-02-01T09:30:00Z")}

	if err := j.MarkWatched(context.Background(), it); err != nil {
		t.Fatalf("MarkWatched: %v", err)
	}
	if len(rt.reqs) != 1 {
		t.Fatalf("want exactly 1 POST, got %d", len(rt.reqs))
	}
	req := rt.reqs[0]
	if req.URL.Path != "/UserItems/1:1/UserData" {
		t.Fatalf("path=%q want /UserItems/1:1/UserData", req.URL.Path)
	}
	var body map[string]any
	raw, _ := io.ReadAll(req.Body)
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["Played"] != true {
		t.Fatalf("Played=%v want true", body["Played"])
	}
	if body["LastPlayedDate"] != "2026-02-01T09:30:00Z" {
		t.Fatalf("LastPlayedDate=%v want origin date", body["LastPlayedDate"])
	}
}