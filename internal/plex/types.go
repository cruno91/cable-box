package plex

import (
	"fmt"
	"strings"
	"time"
)

// Kind is a Plex metadata type. The values are PMS's numeric type IDs.
type Kind int

const (
	Movie   Kind = 1
	Show    Kind = 2
	Season  Kind = 3
	Episode Kind = 4
)

func (k Kind) String() string {
	switch k {
	case Movie:
		return "movie"
	case Show:
		return "show"
	case Season:
		return "season"
	case Episode:
		return "episode"
	}
	return fmt.Sprintf("kind(%d)", int(k))
}

func kindOf(s string) (Kind, bool) {
	switch s {
	case "movie":
		return Movie, true
	case "show":
		return Show, true
	case "season":
		return Season, true
	case "episode":
		return Episode, true
	}
	return 0, false
}

// Identity identifies a PMS instance.
type Identity struct {
	MachineIdentifier string
	Version           string
}

// Section is a Plex library.
type Section struct {
	Key       string
	Type      string // "movie", "show", "artist", "photo", ...
	Title     string
	UUID      string
	Agent     string
	Scanner   string
	ScannedAt time.Time
	Locations []Location
}

// Location is a library root folder as the Plex host sees it.
type Location struct {
	ID   int64
	Path string
}

// Item is one movie, show, season or episode.
//
// List responses (Items) truncate tag lists: PMS 1.43 returns at most two
// genres per item. For complete genres, list each genre's members with Genres
// and ItemsWithGenre. Items from Metadata or Details have Detail set and
// complete genres, but cost one request each, and some first-time detail
// requests take seconds. Episodes and seasons carry no genres of their own;
// inherit them from the show and record them as inherited.
type Item struct {
	RatingKey     string
	Kind          Kind
	GUID          string   // agent GUID, e.g. "plex://movie/..."; may be empty
	ExternalGUIDs []string // "imdb://...", "tmdb://...", "tvdb://..."; requires includeGuids
	Title         string
	TitleSort     string
	Summary       string
	ContentRating string
	Year          int
	AirDate       string // YYYY-MM-DD; empty when absent or malformed
	// Index is the season number (seasons) or episode number (episodes).
	// ParentIndex is the season number of an episode. Nil when absent; 0 is a
	// valid value (specials).
	Index                *int
	ParentIndex          *int
	ParentRatingKey      string
	GrandparentRatingKey string
	ParentTitle          string
	GrandparentTitle     string
	DurationMS           int64
	LeafCount            int // shows/seasons: episode count
	ChildCount           int // shows: season count
	AddedAt              time.Time
	UpdatedAt            time.Time
	Genres               []string
	Media                []Media
	Detail               bool
}

// Media is one version of an item.
type Media struct {
	ID              int64
	DurationMS      int64
	Bitrate         int // kbit/s
	Width, Height   int
	AspectRatio     float64
	AudioChannels   int
	AudioCodec      string
	VideoCodec      string
	VideoResolution string // "sd", "480", "720", "1080", "4k", ...
	Container       string
	VideoFrameRate  string
	VideoProfile    string
	Parts           []Part
}

// Part is one file of a version. File is the path as the Plex host sees it;
// map it with internal/pathmap before use.
type Part struct {
	ID         int64
	Key        string
	DurationMS int64
	File       string
	Size       int64
	Container  string
}

func validKey(s string) bool {
	if s == "" || len(s) > 20 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func toSection(d wireDirectory) (Section, error) {
	k := string(d.Key)
	if !validKey(k) {
		return Section{}, fmt.Errorf("%w: section key %.40q", ErrBadResponse, k)
	}
	s := Section{
		Key: k, Type: d.Type, Title: d.Title, UUID: d.UUID, Agent: d.Agent, Scanner: d.Scanner,
		ScannedAt: unix(d.ScannedAt),
	}
	for _, l := range d.Location {
		s.Locations = append(s.Locations, Location{ID: int64(l.ID), Path: l.Path})
	}
	return s, nil
}

func toItem(w wireMetadata, detail bool) (Item, error) {
	rk := string(w.RatingKey)
	if !validKey(rk) {
		return Item{}, fmt.Errorf("%w: ratingKey %.40q", ErrBadResponse, rk)
	}
	k, ok := kindOf(w.Type)
	if !ok {
		return Item{}, fmt.Errorf("%w: item %s has unsupported type %.20q", ErrBadResponse, rk, w.Type)
	}
	for _, p := range []flexString{w.ParentRatingKey, w.GrandparentRatingKey} {
		if p != "" && !validKey(string(p)) {
			return Item{}, fmt.Errorf("%w: item %s parent key %.40q", ErrBadResponse, rk, p)
		}
	}
	it := Item{
		RatingKey: rk, Kind: k, GUID: w.GUID,
		Title: w.Title, TitleSort: w.TitleSort, Summary: w.Summary, ContentRating: w.ContentRating,
		Year:    int(w.Year),
		AirDate: airDate(w.OriginallyAvailableAt),
		Index:   optInt(w.Index), ParentIndex: optInt(w.ParentIndex),
		ParentRatingKey: string(w.ParentRatingKey), GrandparentRatingKey: string(w.GrandparentRatingKey),
		ParentTitle: w.ParentTitle, GrandparentTitle: w.GrandparentTitle,
		DurationMS: int64(w.Duration),
		LeafCount:  int(w.LeafCount), ChildCount: int(w.ChildCount),
		AddedAt: unix(w.AddedAt), UpdatedAt: unix(w.UpdatedAt),
		Detail: detail,
	}
	seen := map[string]bool{}
	for _, g := range w.Genre {
		t := strings.TrimSpace(g.Tag)
		if t != "" && !seen[t] {
			seen[t] = true
			it.Genres = append(it.Genres, t)
		}
	}
	seen = map[string]bool{}
	for _, g := range w.Guids {
		scheme, rest, ok := strings.Cut(g.ID, "://")
		if ok && scheme != "" && rest != "" && !seen[g.ID] {
			seen[g.ID] = true
			it.ExternalGUIDs = append(it.ExternalGUIDs, g.ID)
		}
	}
	for _, m := range w.Media {
		mm := Media{
			ID: int64(m.ID), DurationMS: int64(m.Duration), Bitrate: int(m.Bitrate),
			Width: int(m.Width), Height: int(m.Height), AspectRatio: float64(m.AspectRatio),
			AudioChannels: int(m.AudioChannels), AudioCodec: m.AudioCodec, VideoCodec: m.VideoCodec,
			VideoResolution: string(m.VideoResolution), Container: m.Container,
			VideoFrameRate: m.VideoFrameRate, VideoProfile: m.VideoProfile,
		}
		for _, p := range m.Part {
			mm.Parts = append(mm.Parts, Part{
				ID: int64(p.ID), Key: p.Key, DurationMS: int64(p.Duration),
				File: p.File, Size: int64(p.Size), Container: p.Container,
			})
		}
		it.Media = append(it.Media, mm)
	}
	return it, nil
}

func optInt(f *flexInt) *int {
	if f == nil {
		return nil
	}
	v := int(*f)
	return &v
}

func unix(f flexInt) time.Time {
	if f <= 0 {
		return time.Time{}
	}
	return time.Unix(int64(f), 0).UTC()
}

func airDate(s string) string {
	if _, err := time.Parse(time.DateOnly, s); err != nil {
		return ""
	}
	return s
}
