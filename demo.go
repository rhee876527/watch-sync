package main

import (
	"context"
	"encoding/json"
	"log"
	"time"
)

// demoService is a fake Service (clients.go) seeded with realistic data.
// The -dev flag registers these instead of the real clients so the whole
// sync loop (pull, reconcile, forward-only auto-push, push buttons, Trakt
// import, dashboard health) can be exercised without credentials or a
// running server. State persists in the store's settings table under _demo_*
// keys (skipped by the settings UI, serve.go), so a push shows up on the next
// pull. In -dev mode that store is an ephemeral in-memory database.
type demoService struct {
	name  string
	store *Store
	seed  []Item
}

func (d *demoService) Name() string                 { return d.name }
func (d *demoService) Configured() bool             { return true }
func (d *demoService) Health(context.Context) error { return nil }

func (d *demoService) stateKey() string { return "_demo_" + d.name }

func (d *demoService) load() ([]Item, bool, error) {
	if v, ok, err := d.store.GetSetting(d.stateKey()); err != nil {
		return nil, false, err
	} else if ok {
		var items []Item
		if err := json.Unmarshal(v, &items); err != nil {
			return nil, false, err
		}
		return items, true, nil
	}
	return d.seed, false, nil
}

func (d *demoService) save(items []Item) error {
	return d.store.SetSetting(d.stateKey(), items)
}

func (d *demoService) Pull(ctx context.Context) ([]Item, error) {
	items, existed, err := d.load()
	if err != nil {
		return nil, err
	}
	// Auto-migrate: fold any seed items added since the persisted demo state
	// was last written (e.g. new demo titles), so -dev always exercises the
	// full seed without a manual reset.
	if existed {
		if merged := mergeSeed(items, d.seed); merged != nil {
			items = merged
			if err := d.save(items); err != nil {
				return nil, err
			}
		}
	}
	if d.name == "jellyfin" && existed {
		// Simulate the user finishing something between syncs, so the
		// forward-only auto-push has real work to do on later runs. The
		// very first pull seeds a clean baseline (no drift).
		for i := range items {
			if items[i].Watched {
				continue
			}
			now := time.Now().UTC()
			items[i].Watched = true
			items[i].WatchedAt = now
			items[i].LastPlayedAt = now
			items[i].PositionMS = nil
			log.Printf("[demo] jellyfin: %q marked watched", items[i].Title)
			break
		}
	}
	d.withPosters(items)
	if err := d.save(items); err != nil {
		return nil, err
	}
	return items, nil
}

// withPosters backfills any missing poster URLs from the seed, so persisted
// demo state created before posters existed picks them up on the next pull.
func (d *demoService) withPosters(items []Item) {
	for i := range items {
		if items[i].PosterURL != "" {
			continue
		}
		for _, s := range d.seed {
			if sameDemoItem(items[i], s) && s.PosterURL != "" {
				items[i].PosterURL = s.PosterURL
				break
			}
		}
	}
}

func (d *demoService) MarkWatched(ctx context.Context, it Item) error {
	items, _, err := d.load()
	if err != nil {
		return err
	}
	idx := findDemoItem(items, it)
	it.Watched = true
	if it.WatchedAt.IsZero() {
		it.WatchedAt = time.Now().UTC()
		it.LastPlayedAt = it.WatchedAt
	}
	if idx >= 0 {
		items[idx] = it
	} else {
		items = append(items, it)
	}
	return d.save(items)
}

func (d *demoService) WriteProgress(ctx context.Context, it Item) error {
	items, _, err := d.load()
	if err != nil {
		return err
	}
	idx := findDemoItem(items, it)
	if idx >= 0 {
		items[idx].PositionMS = it.PositionMS
		items[idx].LastPlayedAt = it.LastPlayedAt
	} else {
		items = append(items, it)
	}
	return d.save(items)
}

func findDemoItem(items []Item, want Item) int {
	for i := range items {
		if sameDemoItem(items[i], want) {
			return i
		}
	}
	return -1
}

func sameDemoItem(a, b Item) bool {
	if a.ProviderID != b.ProviderID || a.Type != b.Type {
		return false
	}
	if a.Season == nil || b.Season == nil || a.Episode == nil || b.Episode == nil {
		return a.Season == nil && b.Season == nil && a.Episode == nil && b.Episode == nil
	}
	return *a.Season == *b.Season && *a.Episode == *b.Episode
}

// mergeSeed appends any seed items missing from the persisted demo state,
// returning the merged slice (or nil if nothing changed). It powers the -dev
// auto-migrate so newly added demo titles appear without a manual reset.
func mergeSeed(items, seed []Item) []Item {
	out := append([]Item(nil), items...)
	changed := false
	for _, s := range seed {
		if findDemoItem(out, s) < 0 {
			out = append(out, s)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return out
}

// demoTrakt supplies a bit of history so the Trakt import button works in
// demo mode. Like the real Trakt client it is read-only.
type demoTrakt struct{}

func (t *demoTrakt) Name() string                 { return "trakt" }
func (t *demoTrakt) Configured() bool             { return true }
func (t *demoTrakt) Health(context.Context) error { return nil }
func (t *demoTrakt) items() []Item {
	t0 := time.Date(2018, 3, 1, 12, 0, 0, 0, time.UTC)
	return []Item{
		{ProviderID: "tt0137523", Type: Movie, Title: "Fight Club", Watched: true, WatchedAt: t0, LastPlayedAt: t0, PosterURL: poster("tt0137523")},
		{ProviderID: "tt0110912", Type: Movie, Title: "Pulp Fiction", Watched: true, WatchedAt: t0, LastPlayedAt: t0, PosterURL: poster("tt0110912")},
	}
}
func (t *demoTrakt) Pull(ctx context.Context) ([]Item, error)  { return t.items(), nil }
func (t *demoTrakt) MarkWatched(context.Context, Item) error   { return ErrNotImplemented }
func (t *demoTrakt) WriteProgress(context.Context, Item) error { return ErrNotImplemented }

// demoItems returns every seeded demo item (Jellyfin + Stremio + Trakt),
// used to prime the metadata cache at startup in demo mode.
func demoItems() []Item {
	var out []Item
	out = append(out, seedJellyfin()...)
	out = append(out, seedStremio()...)
	out = append(out, (&demoTrakt{}).items()...)
	return out
}

// makeClientFunc builds the engine's Service lookup. With dev=true it returns
// the demo clients; otherwise it wires the real ones from settings.
func makeClientFunc(st *Store, dev bool) func(string) (Service, bool) {
	var demos map[string]Service
	if dev {
		demos = map[string]Service{
			"jellyfin": &demoService{name: "jellyfin", store: st, seed: seedJellyfin()},
			"stremio":  &demoService{name: "stremio", store: st, seed: seedStremio()},
			"trakt":    &demoTrakt{},
		}
	}
	return func(name string) (Service, bool) {
		if demos != nil {
			c, ok := demos[name]
			return c, ok
		}
		settings, err := st.AllSettings()
		if err != nil {
			return nil, false
		}
		for _, c := range ClientsFromSettings(settings, st) {
			if c.Name() == name {
				return c, true
			}
		}
		return nil, false
	}
}

func sp(n int) *int { return &n }

func pp(ms int64) *int64 { return &ms }

func seedJellyfin() []Item {
	w1 := time.Date(2026, 7, 10, 20, 15, 0, 0, time.UTC)
	w2 := time.Date(2026, 7, 11, 21, 0, 0, 0, time.UTC)
	return []Item{
		{ProviderID: "tt0111161", Type: Movie, Title: "The Shawshank Redemption", Watched: true, WatchedAt: w1, LastPlayedAt: w1, PosterURL: poster("tt0111161")},
		{ProviderID: "tt0068646", Type: Movie, Title: "The Godfather", PositionMS: pp(45 * 60 * 1000), PosterURL: poster("tt0068646")},
		{ProviderID: "tt0903747", Type: Episode, Title: "Breaking Bad", Season: sp(1), Episode: sp(1), Watched: true, WatchedAt: w2, LastPlayedAt: w2, PosterURL: poster("tt0903747")},
		{ProviderID: "tt0903747", Type: Episode, Title: "Breaking Bad", Season: sp(1), Episode: sp(2), PosterURL: poster("tt0903747")},
		{ProviderID: "tt0944947", Type: Episode, Title: "Game of Thrones", Season: sp(1), Episode: sp(1), PosterURL: poster("tt0944947")},
		{ProviderID: "tt0096697", Type: Episode, Title: "The Simpsons", Season: sp(38), Episode: sp(1), PosterURL: poster("tt0096697")},
	}
}

func seedStremio() []Item {
	w1 := time.Date(2026, 7, 8, 19, 0, 0, 0, time.UTC)
	w2 := time.Date(2026, 7, 9, 22, 0, 0, 0, time.UTC)
	return []Item{
		{ProviderID: "tt0111161", Type: Movie, Title: "The Shawshank Redemption", Watched: true, WatchedAt: w1, LastPlayedAt: w1, PosterURL: poster("tt0111161")},
		{ProviderID: "tt0068646", Type: Movie, Title: "The Godfather", PositionMS: pp(10 * 60 * 1000), PosterURL: poster("tt0068646")},
		{ProviderID: "tt0903747", Type: Episode, Title: "Breaking Bad", Season: sp(1), Episode: sp(1), PosterURL: poster("tt0903747")},
		{ProviderID: "tt0059578", Type: Movie, Title: "For a Few Dollars More", Watched: true, WatchedAt: w2, LastPlayedAt: w2, PosterURL: poster("tt0059578")},
		{ProviderID: "tt0096697", Type: Episode, Title: "The Simpsons", Season: sp(38), Episode: sp(2), PosterURL: poster("tt0096697")},
	}
}

// poster returns the standard Cinemeta poster URL (the same images.metahub.space
// scheme real Stremio library items carry). Loaded client-side by the browser.
func poster(imdbID string) string {
	return metahubPoster(imdbID)
}
