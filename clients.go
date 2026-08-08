package main

import (
	"context"
	"encoding/json"
	"errors"
)

// Service is the thin integration interface (PRD §4, §12). The engine holds
// no service-specific logic.
type Service interface {
	Name() string
	Configured() bool
	Pull(ctx context.Context) ([]Item, error)
	// Push writes are only reachable via the engine (monotonicity, session
	// guard, ledger bookkeeping all live there).
	MarkWatched(ctx context.Context, it Item) error
	WriteProgress(ctx context.Context, it Item) error
}

var ErrNotImplemented = errors.New("not implemented")

// ClientsFromSettings builds the configured service clients. Trakt gets the
// store so its import cursor (last_updated_at) can be cached (PRD §6.3).
func ClientsFromSettings(settings map[string]json.RawMessage, store *Store) []Service {
	var out []Service

	jf := &Jellyfin{}
	if v, ok := settings["jellyfin.url"]; ok && string(v) != "" {
		_ = unmarshal(v, &jf.URL)
	}
	if v, ok := settings["jellyfin.api_key"]; ok {
		_ = unmarshal(v, &jf.APIKey)
	}
	if v, ok := settings["jellyfin.user_id"]; ok {
		_ = unmarshal(v, &jf.UserID)
	}
	if jf.Configured() {
		out = append(out, jf)
	}

	stremio := &Stremio{Store: store}
	if v, ok := settings["stremio.auth_key"]; ok {
		_ = unmarshal(v, &stremio.AuthKey)
	}
	if stremio.Configured() {
		out = append(out, stremio)
	}

	trakt := &Trakt{Store: store}
	if v, ok := settings["trakt.client_id"]; ok {
		_ = unmarshal(v, &trakt.ClientID)
	}
	if v, ok := settings["trakt.access_token"]; ok {
		_ = unmarshal(v, &trakt.AccessToken)
	}
	if trakt.Configured() {
		out = append(out, trakt)
	}
	return out
}

func unmarshal(v json.RawMessage, dst any) error { return json.Unmarshal(v, dst) }
