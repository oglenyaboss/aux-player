package vibeai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
)

type searchQuery struct {
	Artist string `json:"artist"`
	Title  string `json:"title"`
}

type cachedMetaResult struct {
	meta automix.TrackMeta
	hit  bool
}

type trackMetaLookup struct {
	dir        string
	entries    map[string]cachedMetaResult
	measure    bool
	lookupTime time.Duration
}

func newTrackMetaLookup(am AutoMixContext) *trackMetaLookup {
	if !am.Enabled || am.CacheDir == "" {
		return nil
	}
	return &trackMetaLookup{dir: am.CacheDir, entries: make(map[string]cachedMetaResult)}
}

func (l *trackMetaLookup) prefetch(ids []string) {
	if l == nil || len(ids) == 0 {
		return
	}
	unknown := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		if _, ok := l.entries[id]; ok {
			continue
		}
		seen[id] = true
		unknown = append(unknown, id)
	}
	if len(unknown) == 0 {
		return
	}
	var started time.Time
	if l.measure {
		started = time.Now()
	}
	results := automix.ReadCachedMetaBatch(l.dir, unknown)
	if l.measure {
		l.lookupTime += time.Since(started)
	}
	for i, id := range unknown {
		l.entries[id] = cachedMetaResult{meta: results[i].Meta, hit: results[i].OK}
	}
}

func (l *trackMetaLookup) get(id string) (automix.TrackMeta, bool) {
	if l == nil || id == "" {
		return automix.TrackMeta{}, false
	}
	if result, ok := l.entries[id]; ok {
		return result.meta, result.hit
	}
	l.prefetch([]string{id})
	result := l.entries[id]
	return result.meta, result.hit
}

func (l *trackMetaLookup) peek(id string) (automix.TrackMeta, bool) {
	if l == nil {
		return automix.TrackMeta{}, false
	}
	result, ok := l.entries[id]
	return result.meta, ok && result.hit
}

func (a *Agent) cachedTrackMeta(id string) (automix.TrackMeta, bool) {
	return a.metaLookup.peek(id)
}

func (a *Agent) withCachedTrackMeta(t Track) Track {
	if m, ok := a.cachedTrackMeta(t.ID); ok {
		t.BPM, t.Energy = m.BPM, m.Energy
	}
	return t
}

func trackHint(m automix.TrackMeta) string {
	var parts []string
	if m.BPM > 0 {
		parts = append(parts, "["+formatHintNumber(m.BPM)+" BPM]")
	}
	if m.Energy != 0 {
		parts = append(parts, "["+formatHintNumber(m.Energy)+" dBFS]")
	}
	if len(parts) == 0 {
		return ""
	}
	return " · " + strings.Join(parts, " · ")
}

func (a *Agent) searchTracks(ctx context.Context, qs []searchQuery) string {
	a.progress("search_tracks", fmt.Sprintf("%d queries", len(qs)))
	if len(qs) < 1 || len(qs) > 10 {
		return "error: 1–10 queries"
	}
	songs, errs := searchAll(ctx, a.Backend, qs)
	a.rememberFound(songs...)
	visible := make([]string, 0, len(qs)*5)
	for i := range qs {
		if errs[i] != nil {
			continue
		}
		hits := songs[i]
		if len(hits) > 5 {
			hits = hits[:5]
		}
		for _, s := range hits {
			visible = append(visible, s.ID)
		}
	}
	a.metaLookup.prefetch(visible)
	var b strings.Builder
	for i, q := range qs {
		if i > 0 {
			b.WriteString("\n")
		}
		if strings.TrimSpace(q.Title) != "" {
			fmt.Fprintf(&b, "%s — %s:\n", q.Artist, q.Title)
		} else {
			fmt.Fprintf(&b, "%s (top songs):\n", q.Artist)
		}
		switch {
		case errs[i] != nil:
			fmt.Fprintf(&b, "- error: %v\n", errs[i])
		case len(songs[i]) == 0:
			b.WriteString("- nothing found\n")
		default:
			hits := songs[i]
			if len(hits) > 5 {
				hits = hits[:5]
			}
			for _, s := range hits {
				hint := ""
				if meta, ok := a.cachedTrackMeta(s.ID); ok {
					hint = trackHint(meta)
				}
				fmt.Fprintf(&b, "- %s · %s — %s · %s · %s · %s%s\n", s.ID, s.Artist, s.Title, s.Album, s.Year, a.Session.marks(s), hint)
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func searchAll(ctx context.Context, b backend, qs []searchQuery) ([][]Song, []error) {
	songs := make([][]Song, len(qs))
	errs := make([]error, len(qs))
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for i, q := range qs {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			songs[i], errs[i] = b.searchTracks(ctx, q.Artist, q.Title)
		})
	}
	wg.Wait()
	return songs, errs
}

func (a *Agent) rememberFound(groups ...[]Song) {
	if a.found == nil {
		a.found = make(map[string]Song)
	}
	for _, g := range groups {
		for _, s := range g {
			a.found[s.ID] = s
		}
	}
}

type nearestReason struct {
	reason      string // unchanged text for the UI rejection card
	modelReason string // the same text plus cached hints for the model
}

// nearestReasons answers every not-found free-text track with the nearest
// catalog hits by that artist: up to 3 intersecting hits of the artist + title
// search, else up to 3 of the artist's top songs.
func (a *Agent) nearestReasons(ctx context.Context, tracks []trackArg, missing []int) []nearestReason {
	byTitle := make([]searchQuery, len(missing))
	for j, i := range missing {
		byTitle[j] = searchQuery{Artist: tracks[i].Artist, Title: tracks[i].Title}
	}
	titled, _ := searchAll(ctx, a.Backend, byTitle)
	hits := make([][]Song, len(missing))
	retry := make([]int, 0)
	for j := range missing {
		want := splitArtists(tracks[missing[j]].Artist)
		for _, s := range titled[j] {
			if artistsIntersect(want, songArtists(s)) {
				hits[j] = append(hits[j], s)
			}
		}
		if len(hits[j]) == 0 {
			retry = append(retry, j)
		}
	}
	tops := make([][]Song, 0, len(retry))
	if len(retry) > 0 {
		byArtist := make([]searchQuery, len(retry))
		for k, j := range retry {
			byArtist[k] = searchQuery{Artist: tracks[missing[j]].Artist}
		}
		tops, _ = searchAll(ctx, a.Backend, byArtist)
		for k, j := range retry {
			hits[j] = tops[k]
		}
	}
	a.rememberFound(titled...)
	a.rememberFound(tops...)
	visible := make([]string, 0, len(missing)*3)
	for j := range missing {
		if len(hits[j]) > 3 {
			hits[j] = hits[j][:3]
		}
		for _, s := range hits[j] {
			visible = append(visible, s.ID)
		}
	}
	a.metaLookup.prefetch(visible)
	out := make([]nearestReason, len(missing))
	for j := range missing {
		if len(hits[j]) == 0 {
			out[j] = nearestReason{reason: "not in Apple Music; nothing by this artist found"}
			out[j].modelReason = out[j].reason
			continue
		}
		parts := make([]string, 0, len(hits[j]))
		modelParts := make([]string, 0, len(hits[j]))
		for _, s := range hits[j] {
			row := fmt.Sprintf("%s · %s — %s (%s, %s)", s.ID, s.Artist, s.Title, s.Album, s.Year)
			parts = append(parts, row)
			hint := ""
			if meta, ok := a.cachedTrackMeta(s.ID); ok {
				hint = trackHint(meta)
			}
			modelParts = append(modelParts, row+hint)
		}
		out[j] = nearestReason{
			reason:      "not in Apple Music; nearest by this artist: " + strings.Join(parts, "; "),
			modelReason: "not in Apple Music; nearest by this artist: " + strings.Join(modelParts, "; "),
		}
	}
	return out
}

func (s *Session) marks(song Song) string {
	parts := make([]string, 0, 5)
	if s.lib.Has(song) {
		parts = append(parts, "library")
	}
	if s.favs.Has(song) {
		parts = append(parts, "favorite")
	}
	var rating string
	var plays int
	var last time.Time
	var outcomes []string
	if s.sig != nil {
		rating, plays, last, outcomes = s.sig.trackStats(song)
	}
	switch rating {
	case "more":
		parts = append(parts, "▲")
	case "less":
		parts = append(parts, "▼")
	}
	if s.given[songKey(song)] {
		parts = append(parts, "in this stream")
	}
	if plays > 0 {
		parts = append(parts, fmt.Sprintf("%d× (last %s)", plays, last.Format("2006-01-02")))
	}
	if len(outcomes) > 0 {
		parts = append(parts, "last: "+strings.Join(outcomes, ", "))
	}
	if len(parts) == 0 {
		return "new"
	}
	return strings.Join(parts, ", ")
}

type appleTopSongsResponse struct {
	Data []struct {
		Views struct {
			TopSongs struct {
				Data []struct {
					ID         string `json:"id"`
					Attributes struct {
						ArtistName  string `json:"artistName"`
						Name        string `json:"name"`
						AlbumName   string `json:"albumName"`
						ReleaseDate string `json:"releaseDate"`
						Artwork     struct {
							URL string `json:"url"`
						} `json:"artwork"`
						DurationInMillis int `json:"durationInMillis"`
					} `json:"attributes"`
				} `json:"data"`
			} `json:"top-songs"`
		} `json:"views"`
	} `json:"data"`
}

func parseTopSongs(body []byte) ([]Song, error) {
	var r appleTopSongsResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("apple: response is not JSON: %v", err)
	}
	if len(r.Data) == 0 {
		return nil, errors.New("apple: artist not found")
	}
	data := r.Data[0].Views.TopSongs.Data
	out := make([]Song, 0, len(data))
	for _, d := range data {
		year := "?"
		if len(d.Attributes.ReleaseDate) >= 4 {
			year = d.Attributes.ReleaseDate[:4]
		}
		out = append(out, Song{
			ID:         d.ID,
			Artist:     d.Attributes.ArtistName,
			Title:      d.Attributes.Name,
			Album:      d.Attributes.AlbumName,
			Year:       year,
			Released:   d.Attributes.ReleaseDate,
			ArtworkURL: d.Attributes.Artwork.URL,
			DurationMs: d.Attributes.DurationInMillis,
		})
	}
	return out, nil
}
