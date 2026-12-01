package catalog

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"
)

const itemColumns = `i.id, i.source_id, i.library_id, i.rating_key, i.kind, i.plex_guid, i.title, i.year, i.air_date,
	i.season_number, i.episode_number, i.duration_ms, coalesce(i.parent_id::text, ''), coalesce(i.show_id::text, ''),
	i.available`

func scanItem(r pgx.Row) (Item, error) {
	var it Item
	var year *int32
	var air *time.Time
	var dur *int64
	err := r.Scan(&it.ID, &it.SourceID, &it.LibraryID, &it.RatingKey, &it.Kind, &it.GUID, &it.Title, &year, &air,
		&it.SeasonNumber, &it.EpisodeNumber, &dur, &it.ParentID, &it.ShowID, &it.Available)
	if year != nil {
		it.Year = int(*year)
	}
	if air != nil {
		it.AirDate = air.Format(time.DateOnly)
	}
	if dur != nil {
		it.DurationMS = *dur
	}
	return it, err
}

func collectItems(rows pgx.Rows, what string) ([]Item, error) {
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Item, error) { return scanItem(r) })
	if err != nil {
		return nil, fmt.Errorf("catalog: %s: %w", what, err)
	}
	return items, nil
}

// ItemsByGUID returns items whose Plex GUID or external GUID (imdb://,
// tmdb://, tvdb://) equals guid, unavailable ones included, by ID.
func (s *Store) ItemsByGUID(ctx context.Context, guid string) ([]Item, error) {
	rows, _ := s.pool.Query(ctx, `select `+itemColumns+` from media_items i
		where i.plex_guid = $1 or i.id in (select item_id from media_guids where guid = $1)
		order by i.id`, guid)
	return collectItems(rows, "items by guid")
}

// Season returns a show's season by number.
func (s *Store) Season(ctx context.Context, showID string, number int) (Item, error) {
	rows, _ := s.pool.Query(ctx, `select `+itemColumns+` from media_items i
		where i.kind = 'season' and i.parent_id = $1 and i.season_number = $2 order by i.id`, showID, number)
	items, err := collectItems(rows, "season")
	if err != nil {
		return Item{}, err
	}
	if len(items) == 0 {
		return Item{}, fmt.Errorf("%w: season %d of %s", ErrNotFound, number, showID)
	}
	return items[0], nil
}

// TitleQuery is a show or movie title search.
type TitleQuery struct {
	Title string
	Kind  string // "show", "movie" or "" for both
	Year  int    // 0 for any
}

// TitleMatch is a search hit.
type TitleMatch struct {
	Item
	Library  string
	Episodes int // available episodes, for shows
}

// TitleResult holds exact matches, or suggestions when there are none.
type TitleResult struct {
	Matches     []TitleMatch
	Suggestions []TitleMatch
}

// TitleIndex is a snapshot of available show and movie titles for search.
type TitleIndex struct {
	items []TitleMatch
	norm  []string
}

// Titles loads the title index.
func (s *Store) Titles(ctx context.Context) (*TitleIndex, error) {
	rows, _ := s.pool.Query(ctx, `select `+itemColumns+`, l.title, coalesce(e.n, 0)
		from media_items i join libraries l on l.id = i.library_id
		left join (select show_id, count(*) n from media_items where kind = 'episode' and available
			group by show_id) e on e.show_id = i.id
		where i.kind in ('show', 'movie') and i.available order by i.id`)
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (TitleMatch, error) {
		var m TitleMatch
		var year *int32
		var air *time.Time
		var dur *int64
		err := r.Scan(&m.ID, &m.SourceID, &m.LibraryID, &m.RatingKey, &m.Kind, &m.GUID, &m.Title, &year, &air,
			&m.SeasonNumber, &m.EpisodeNumber, &dur, &m.ParentID, &m.ShowID, &m.Available, &m.Library, &m.Episodes)
		if year != nil {
			m.Year = int(*year)
		}
		if dur != nil {
			m.DurationMS = *dur
		}
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("catalog: titles: %w", err)
	}
	ix := &TitleIndex{items: all, norm: make([]string, len(all))}
	for i, m := range all {
		ix.norm[i] = NormalizeTitle(m.Title)
	}
	return ix, nil
}

// SearchTitles loads the title index and searches it.
func (s *Store) SearchTitles(ctx context.Context, q TitleQuery) (TitleResult, error) {
	ix, err := s.Titles(ctx)
	if err != nil {
		return TitleResult{}, err
	}
	return ix.Search(q)
}

// Search finds shows and movies whose normalized title (NormalizeTitle)
// equals the query's. With a year, only that year matches; same-title items
// from other years become suggestions. Without a match, titles that contain
// the query or that the query contains are suggested (at most 5). Results
// depend only on the index: sorted by kind, year, title, ID.
func (ix *TitleIndex) Search(q TitleQuery) (TitleResult, error) {
	want := NormalizeTitle(q.Title)
	if want == "" {
		return TitleResult{}, fmt.Errorf("catalog: empty title")
	}
	var res TitleResult
	var near []TitleMatch
	for i, m := range ix.items {
		if q.Kind != "" && m.Kind != q.Kind {
			continue
		}
		n := ix.norm[i]
		switch {
		case n == want && (q.Year == 0 || m.Year == q.Year):
			res.Matches = append(res.Matches, m)
		case n == want:
			res.Suggestions = append(res.Suggestions, m)
		case strings.Contains(n, want) || strings.Contains(want, n) && len(n) >= 4:
			near = append(near, m)
		}
	}
	order := func(a, b TitleMatch) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Year, b.Year), cmp.Compare(a.Title, b.Title),
			cmp.Compare(a.ID, b.ID))
	}
	slices.SortFunc(res.Matches, order)
	if len(res.Matches) > 0 {
		res.Suggestions = nil
		return res, nil
	}
	slices.SortFunc(res.Suggestions, order)
	slices.SortFunc(near, order)
	res.Suggestions = append(res.Suggestions, near...)
	if len(res.Suggestions) > 5 {
		res.Suggestions = res.Suggestions[:5]
	}
	return res, nil
}

var (
	parenthetical = regexp.MustCompile(`\([^)]*\)`)
	nonAlnum      = regexp.MustCompile(`[^a-z0-9]+`)
)

// NormalizeTitle folds a title for matching: lowercase, accents removed, "&"
// read as "and", parenthesized parts and apostrophes dropped, other
// punctuation as spaces, and a leading "the" removed.
func NormalizeTitle(s string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(s) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	t := parenthetical.ReplaceAllString(b.String(), " ")
	t = strings.NewReplacer("&", " and ", "'", "", "’", "").Replace(t)
	t = strings.TrimSpace(nonAlnum.ReplaceAllString(t, " "))
	return strings.TrimPrefix(t, "the ")
}

// Playable is an available episode or movie.
type Playable struct {
	ID         string
	SourceID   string
	Kind       string // episode or movie
	Title      string
	ShowID     string // empty for movies and orphans
	ShowTitle  string
	Season     *int
	Episode    *int
	Year       int // item year, 0 when unknown
	ShowYear   int // the show's year, 0 when unknown
	AirDate    string
	DurationMS int64
}

// AiredYear is the air date's year, else the item's year, else 0.
func (p Playable) AiredYear() int {
	if len(p.AirDate) >= 4 {
		var y int
		fmt.Sscanf(p.AirDate[:4], "%d", &y)
		return y
	}
	return p.Year
}

// ProductionYear is the show's year for episodes, else the item's year.
func (p Playable) ProductionYear() int {
	if p.Kind == "episode" && p.ShowYear > 0 {
		return p.ShowYear
	}
	return p.Year
}

// PlayableFilter selects available episodes and movies: those under any of
// Under (the items themselves, children or episodes of shows), or, without
// Under, those with any of Genres (direct or inherited, case-insensitive) and
// a production year within Years. Zero filter fields match everything.
type PlayableFilter struct {
	Under  []string
	Genres []string
	Years  [2]int // inclusive; 0 is open
}

// Playables lists available episodes and movies matching f, by ID.
func (s *Store) Playables(ctx context.Context, f PlayableFilter) ([]Playable, error) {
	q := `select i.id, i.source_id, i.kind, i.title, coalesce(i.show_id::text, ''), coalesce(sh.title, ''),
			i.season_number, i.episode_number, coalesce(i.year, 0), coalesce(sh.year, 0), i.air_date,
			coalesce(i.duration_ms, 0)
		from media_items i left join media_items sh on sh.id = i.show_id
		where i.available and i.kind in ('episode', 'movie')`
	var args []any
	if f.Under != nil {
		args = append(args, f.Under)
		q += ` and (i.id = any($1::uuid[]) or i.parent_id = any($1::uuid[]) or i.show_id = any($1::uuid[]))`
	} else {
		if len(f.Genres) > 0 {
			gs := make([]string, len(f.Genres))
			for i, g := range f.Genres {
				gs[i] = strings.ToLower(g)
			}
			args = append(args, gs)
			q += fmt.Sprintf(` and exists (select 1 from media_item_genres ig join genres g on g.id = ig.genre_id
				where ig.item_id = i.id and lower(g.name) = any($%d))`, len(args))
		}
		if f.Years[0] > 0 {
			args = append(args, f.Years[0])
			q += fmt.Sprintf(` and coalesce(sh.year, i.year) >= $%d`, len(args))
		}
		if f.Years[1] > 0 {
			args = append(args, f.Years[1])
			q += fmt.Sprintf(` and coalesce(sh.year, i.year) <= $%d`, len(args))
		}
	}
	rows, _ := s.pool.Query(ctx, q+` order by i.id`, args...)
	ps, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Playable, error) {
		var p Playable
		var air *time.Time
		err := r.Scan(&p.ID, &p.SourceID, &p.Kind, &p.Title, &p.ShowID, &p.ShowTitle, &p.Season, &p.Episode,
			&p.Year, &p.ShowYear, &air, &p.DurationMS)
		if air != nil {
			p.AirDate = air.Format(time.DateOnly)
		}
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("catalog: playables: %w", err)
	}
	return ps, nil
}

// VersionsByItem returns the versions of each item, as Versions does.
func (s *Store) VersionsByItem(ctx context.Context, itemIDs []string) (map[string][]Version, error) {
	rows, _ := s.pool.Query(ctx, `
		select v.item_id, v.id, v.plex_media_id, v.container, v.video_codec, v.audio_codec,
			coalesce(v.width, 0), coalesce(v.height, 0), coalesce(v.bitrate_kbps, 0), v.available,
			p.id, p.ordinal, p.plex_part_id, p.file, coalesce(p.size_bytes, 0), coalesce(p.duration_ms, 0), p.available
		from media_versions v left join media_parts p on p.version_id = v.id
		where v.item_id = any($1::uuid[]) order by v.item_id, v.plex_media_id, v.id, p.ordinal`, itemIDs)
	defer rows.Close()
	out := map[string][]Version{}
	for rows.Next() {
		var item string
		var v Version
		var pid, file *string
		var ord *int32
		var ppid, size, dur *int64
		var pavail *bool
		if err := rows.Scan(&item, &v.ID, &v.PlexMediaID, &v.Container, &v.VideoCodec, &v.AudioCodec,
			&v.Width, &v.Height, &v.BitrateKbps, &v.Available,
			&pid, &ord, &ppid, &file, &size, &dur, &pavail); err != nil {
			return nil, fmt.Errorf("catalog: versions: %w", err)
		}
		vs := out[item]
		if n := len(vs); n == 0 || vs[n-1].ID != v.ID {
			vs = append(vs, v)
		}
		if pid != nil {
			last := &vs[len(vs)-1]
			last.Parts = append(last.Parts, Part{ID: *pid, Ordinal: int(*ord), PlexPartID: *ppid, File: *file,
				SizeBytes: *size, DurationMS: *dur, Available: *pavail})
		}
		out[item] = vs
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: versions: %w", err)
	}
	return out, nil
}
