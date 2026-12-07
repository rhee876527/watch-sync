package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Jellyfin resolves the acting user from the token, but a dashboard API key
// has none. Every user-data write must name the user explicitly.
func TestJellyfinWritesIncludeUserId(t *testing.T) {
	movies := func() map[string]jfItem {
		return map[string]jfItem{"movie:tt1": {id: "1:1", kind: Movie}}
	}

	t.Run("mark watched", func(t *testing.T) {
		j := &Jellyfin{URL: "http://jf.test", APIKey: "k", UserID: "u123",
			idx: movies(), watched: map[string]bool{}, playing: map[string]bool{}}
		rt := &recorderTransport{}
		j.client = &http.Client{Transport: rt}

		it := Item{ProviderID: "tt1", Type: Movie, Title: "A Movie", Watched: true}
		if err := j.MarkWatched(context.Background(), it); err != nil {
			t.Fatalf("MarkWatched: %v", err)
		}
		assertUserIdQuery(t, rt, "u123")
	})

	t.Run("unwatch", func(t *testing.T) {
		j := &Jellyfin{URL: "http://jf.test", APIKey: "k", UserID: "u123",
			idx: movies(), watched: map[string]bool{"1:1": true}, playing: map[string]bool{}}
		rt := &recorderTransport{}
		j.client = &http.Client{Transport: rt}

		it := Item{ProviderID: "tt1", Type: Movie, Title: "A Movie", Watched: false}
		if err := j.MarkWatched(context.Background(), it); err != nil {
			t.Fatalf("MarkWatched: %v", err)
		}
		assertUserIdQuery(t, rt, "u123")
	})

	t.Run("progress", func(t *testing.T) {
		j := &Jellyfin{URL: "http://jf.test", APIKey: "k", UserID: "u123",
			idx: movies(), watched: map[string]bool{}, playing: map[string]bool{}}
		rt := &recorderTransport{}
		j.client = &http.Client{Transport: rt}

		pos := int64(5000)
		it := Item{ProviderID: "tt1", Type: Movie, Title: "A Movie", PositionMS: &pos}
		if err := j.WriteProgress(context.Background(), it); err != nil {
			t.Fatalf("WriteProgress: %v", err)
		}
		assertUserIdQuery(t, rt, "u123")
	})
}

func assertUserIdQuery(t *testing.T, rt *recorderTransport, want string) {
	t.Helper()
	if len(rt.reqs) != 1 {
		t.Fatalf("want exactly 1 write request, got %d", len(rt.reqs))
	}
	req := rt.reqs[0]
	if got := req.URL.Query().Get("userId"); got != want {
		t.Fatalf("userId=%q want %q (url=%s)", got, want, req.URL.String())
	}
	if req.URL.Path != "/UserItems/1:1/UserData" {
		t.Fatalf("path=%q want /UserItems/1:1/UserData", req.URL.Path)
	}
}

type jellyfinScriptTransport struct {
	reqs []*http.Request
}

func (t *jellyfinScriptTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.reqs = append(t.reqs, req)
	body := `{}`
	if req.Method == http.MethodGet && req.URL.Path == "/Users" {
		body = `[{"Id":"resolved-user"}]`
	}
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

func TestJellyfinWriteResolvesUserBeforePosting(t *testing.T) {
	j := &Jellyfin{URL: "http://jf.test", APIKey: "k",
		idx:     map[string]jfItem{"movie:tt1": {id: "1:1", kind: Movie}},
		watched: map[string]bool{}, playing: map[string]bool{}}
	rt := &jellyfinScriptTransport{}
	j.client = &http.Client{Transport: rt}

	it := Item{ProviderID: "tt1", Type: Movie, Title: "A Movie", Watched: true}
	if err := j.MarkWatched(context.Background(), it); err != nil {
		t.Fatalf("MarkWatched: %v", err)
	}
	if len(rt.reqs) != 2 {
		t.Fatalf("want GET /Users then POST, got %d requests", len(rt.reqs))
	}
	if rt.reqs[0].Method != http.MethodGet || rt.reqs[0].URL.Path != "/Users" {
		t.Fatalf("first request = %s %s, want GET /Users", rt.reqs[0].Method, rt.reqs[0].URL.Path)
	}
	post := rt.reqs[1]
	if post.Method != http.MethodPost {
		t.Fatalf("second request method = %s, want POST", post.Method)
	}
	if got := post.URL.Query().Get("userId"); got != "resolved-user" {
		t.Fatalf("userId=%q want resolved-user", got)
	}
}

// End-to-end simulation of the original failure: the fake server rejects a
// user-data write without ?userId= exactly as Jellyfin does for a dashboard
// API key, and accepts the write once the user is resolved and named.
func TestJellyfinUserDataWriteAvoidsDashboardKey400(t *testing.T) {
	var posted bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/Users":
			_, _ = io.WriteString(w, `[{"Id":"u1"}]`)
		case r.Method == http.MethodPost && r.URL.Path == "/UserItems/1:1/UserData":
			posted = true
			if r.URL.Query().Get("userId") != "u1" {
				http.Error(w, "Error processing request.", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	j := &Jellyfin{URL: srv.URL, APIKey: "k",
		idx:     map[string]jfItem{"movie:tt1": {id: "1:1", kind: Movie}},
		watched: map[string]bool{}, playing: map[string]bool{}}
	it := Item{ProviderID: "tt1", Type: Movie, Title: "A Movie", Watched: true}
	if err := j.MarkWatched(context.Background(), it); err != nil {
		t.Fatalf("MarkWatched: %v", err)
	}
	if !posted {
		t.Fatal("no user-data POST reached the server")
	}
	if j.UserID != "u1" {
		t.Fatalf("resolved user=%q, want u1", j.UserID)
	}
}

type jellyfinErrorTransport struct{}

func (t *jellyfinErrorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: 400,
		Header:     http.Header{"Content-Type": []string{"application/problem+json"}},
		Body:       io.NopCloser(strings.NewReader(`{"errors":{"lastPlayedDate":["bad"]}}`)),
	}, nil
}

func TestJellyfinPostJSONReportsResponseBody(t *testing.T) {
	j := &Jellyfin{URL: "http://jf.test", APIKey: "k", UserID: "u123",
		client: &http.Client{Transport: &jellyfinErrorTransport{}}}

	err := j.postJSON(context.Background(), "/UserItems/x/UserData?userId=u123", []byte(`{}`))
	if err == nil {
		t.Fatal("postJSON: want error, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"HTTP 400", "application/problem+json", "lastPlayedDate"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q missing %q", msg, want)
		}
	}
}
