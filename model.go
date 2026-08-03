package main

import "time"

type MediaType string

const (
	Movie   MediaType = "movie"
	Series  MediaType = "series"
	Episode MediaType = "episode"
)

// Item is the common media model (PRD §5). ProviderID is the IMDb id —
// the show id for episodes/series.
type Item struct {
	ProviderID   string
	Type         MediaType
	Season       *int
	Episode      *int
	Title        string
	Watched      bool
	WatchedAt    time.Time
	PositionMS   *int64
	DurationMS   *int64
	LastPlayedAt time.Time
	PosterURL    string
}

func (i Item) Key() string {
	if i.Season != nil && i.Episode != nil {
		return string(i.Type) + ":" + i.ProviderID + ":" + itoa(*i.Season) + ":" + itoa(*i.Episode)
	}
	return string(i.Type) + ":" + i.ProviderID
}

// SyncKey mirrors Item.Key but namespaces by push target (schema.md).
func (i Item) SyncKey(target string) string {
	if i.Season != nil && i.Episode != nil {
		return target + ":" + i.Key()
	}
	return target + ":" + i.Key()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
