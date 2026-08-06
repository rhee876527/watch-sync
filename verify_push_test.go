package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// TestVerifyMarkWatched drives the real Jellyfin and Stremio clients to
// health-check credentials and mark a single item (Pulp Fiction, tt0110912)
// watched on both targets. It deliberately does NOT touch the engine/ledger.
func TestVerifyMarkWatched(t *testing.T) {
	st, err := OpenStore(defaultDB())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	settings, err := st.AllSettings()
	if err != nil {
		t.Fatalf("settings: %v", err)
	}

	var jf *Jellyfin
	var sm *Stremio
	for _, c := range ClientsFromSettings(settings, st) {
		switch v := c.(type) {
		case *Jellyfin:
			jf = v
		case *Stremio:
			sm = v
		}
	}

	it := Item{ProviderID: "tt0110912", Type: Movie, Title: "Pulp Fiction", Watched: true}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	fmt.Println("== Pulp Fiction (tt0110912) mark-watched verification ==")

	if jf != nil {
		if err := jf.Health(ctx); err != nil {
			fmt.Printf("jellyfin health: FAIL (%v)\n", err)
		} else {
			fmt.Println("jellyfin health: OK (api_key valid)")
		}
		if hits, err := (&rawJFSearcher{j: jf}).search(ctx, "Pulp"); err != nil {
			fmt.Printf("jellyfin search err: %v\n", err)
		} else if len(hits) == 0 {
			fmt.Println("jellyfin: Pulp Fiction NOT present in live library (Movie/Series)")
		} else {
			for _, h := range hits {
				fmt.Printf("jellyfin hit: type=%s imdb=%s name=%s\n", h.typ, h.imdb, h.name)
			}
		}
		if err := jf.MarkWatched(ctx, it); err != nil {
			fmt.Printf("jellyfin mark-watched: FAIL (%v)\n", err)
		} else {
			fmt.Println("jellyfin mark-watched: OK")
		}
	} else {
		fmt.Println("jellyfin: not configured")
	}

	if sm != nil {
		if err := sm.Health(ctx); err != nil {
			fmt.Printf("stremio health: FAIL (%v)\n", err)
		} else {
			fmt.Println("stremio health: OK (auth_key valid)")
		}
		if err := sm.MarkWatched(ctx, it); err != nil {
			fmt.Printf("stremio mark-watched: FAIL (%v)\n", err)
		} else {
			fmt.Println("stremio mark-watched: OK")
		}
		// Read back the written item to confirm the watched flag persisted.
		_ = sm.load(ctx)
		if lib, ok := sm.lib[it.ProviderID]; ok {
			fmt.Printf("stremio readback: timesWatched=%d watched=%q lastWatched=%q\n",
				lib.State.TimesWatched, lib.State.Watched, lib.State.LastWatched)
		}
	} else {
		fmt.Println("stremio: not configured")
	}
}

type jfHit struct{ typ, imdb, name string }

type rawJFSearcher struct{ j *Jellyfin }

func (r *rawJFSearcher) search(ctx context.Context, term string) ([]jfHit, error) {
	if err := r.j.resolveUser(ctx); err != nil {
		return nil, err
	}
	var page struct {
		Items []struct {
			Type        string `json:"Type"`
			Name        string `json:"Name"`
			ProviderIds struct {
				Imdb string `json:"Imdb"`
			} `json:"ProviderIds"`
		} `json:"Items"`
	}
	q := url.Values{}
	q.Set("searchTerm", term)
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", "Movie,Series")
	q.Set("Fields", "ProviderIds")
	if _, err := r.j.do(ctx, http.MethodGet, "/Users/"+r.j.UserID+"/Items?"+q.Encode(), &page); err != nil {
		return nil, err
	}
	var out []jfHit
	for _, e := range page.Items {
		out = append(out, jfHit{name: e.Name, imdb: e.ProviderIds.Imdb, typ: e.Type})
	}
	return out, nil
}