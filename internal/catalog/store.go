// Package catalog is the control plane's media catalog: Plex sources, their
// libraries, items, versions and parts, genres, path mappings and sync runs,
// stored in PostgreSQL (schema in internal/db/migrations).
//
// Identity is source + ratingKey. Sync never deletes: a complete run marks
// items it didn't see unavailable; incomplete or failed runs change
// availability of nothing.
package catalog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cruno91/cablebox/internal/pathmap"
)

var ErrNotFound = errors.New("catalog: not found")

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Source is a Plex Media Server.
type Source struct {
	ID                string
	MachineIdentifier string
	Name              string
	BaseURL           string
	TokenRef          string // where the token is kept, e.g. a file path; never the token
}

// Library is a Plex library section of a source.
type Library struct {
	ID         string
	SourceID   string
	PlexUUID   string
	SectionKey string
	Type       string // "movie" or "show"
	Title      string
	Locations  []string
	Enabled    bool // synced by SyncSource
	Present    bool // listed by Plex at the last RefreshLibraries
	// LastCompleteSyncID is empty until a sync run completes.
	LastCompleteSyncID string
}

// PutSource adds a source or updates the one with the same machine identifier.
func (s *Store) PutSource(ctx context.Context, src Source) (Source, error) {
	if src.MachineIdentifier == "" || src.Name == "" || src.BaseURL == "" || src.TokenRef == "" {
		return Source{}, errors.New("catalog: source needs machine identifier, name, base URL and token reference")
	}
	err := s.pool.QueryRow(ctx, `
		insert into plex_sources (machine_identifier, name, base_url, token_ref)
		values ($1, $2, $3, $4)
		on conflict (machine_identifier) do update
		set name = excluded.name, base_url = excluded.base_url, token_ref = excluded.token_ref, updated_at = now()
		returning id`, src.MachineIdentifier, src.Name, src.BaseURL, src.TokenRef).Scan(&src.ID)
	if err != nil {
		return Source{}, fmt.Errorf("catalog: put source: %w", err)
	}
	return src, nil
}

func (s *Store) Source(ctx context.Context, id string) (Source, error) {
	var src Source
	err := s.pool.QueryRow(ctx, `
		select id, machine_identifier, name, base_url, token_ref from plex_sources where id = $1`, id).
		Scan(&src.ID, &src.MachineIdentifier, &src.Name, &src.BaseURL, &src.TokenRef)
	if errors.Is(err, pgx.ErrNoRows) {
		return Source{}, fmt.Errorf("%w: source %s", ErrNotFound, id)
	}
	if err != nil {
		return Source{}, fmt.Errorf("catalog: source: %w", err)
	}
	return src, nil
}

const libraryCols = `id, source_id, plex_uuid, section_key, type, title, locations, enabled, present,
	coalesce(last_complete_sync_id::text, '')`

func scanLibrary(r pgx.CollectableRow) (Library, error) {
	var l Library
	err := r.Scan(&l.ID, &l.SourceID, &l.PlexUUID, &l.SectionKey, &l.Type, &l.Title, &l.Locations,
		&l.Enabled, &l.Present, &l.LastCompleteSyncID)
	return l, err
}

func (s *Store) Library(ctx context.Context, id string) (Library, error) {
	rows, _ := s.pool.Query(ctx, `select `+libraryCols+` from libraries where id = $1`, id)
	l, err := pgx.CollectExactlyOneRow(rows, scanLibrary)
	if errors.Is(err, pgx.ErrNoRows) {
		return Library{}, fmt.Errorf("%w: library %s", ErrNotFound, id)
	}
	if err != nil {
		return Library{}, fmt.Errorf("catalog: library: %w", err)
	}
	return l, nil
}

// Libraries lists a source's libraries by section key.
func (s *Store) Libraries(ctx context.Context, sourceID string) ([]Library, error) {
	rows, _ := s.pool.Query(ctx, `select `+libraryCols+` from libraries where source_id = $1
		order by length(section_key), section_key`, sourceID)
	ls, err := pgx.CollectRows(rows, scanLibrary)
	if err != nil {
		return nil, fmt.Errorf("catalog: libraries: %w", err)
	}
	return ls, nil
}

// SetLibraryEnabled includes or excludes a library from SyncSource.
func (s *Store) SetLibraryEnabled(ctx context.Context, id string, enabled bool) error {
	tag, err := s.pool.Exec(ctx, `update libraries set enabled = $2, updated_at = now() where id = $1`, id, enabled)
	if err != nil {
		return fmt.Errorf("catalog: enable library: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: library %s", ErrNotFound, id)
	}
	return nil
}

// PutPathMapping adds or updates the mapping for a source prefix. It fails,
// storing nothing, if the resulting set of mappings is invalid.
func (s *Store) PutPathMapping(ctx context.Context, m pathmap.Mapping) (pathmap.Mapping, error) {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			insert into path_mappings (source_id, style, source_prefix, target_root, enabled)
			values ($1, $2, $3, $4, $5)
			on conflict (source_id, style, source_prefix) do update
			set target_root = excluded.target_root, enabled = excluded.enabled, updated_at = now()
			returning id`, m.SourceID, string(m.Style), m.SourcePrefix, m.TargetRoot, m.Enabled).Scan(&m.ID); err != nil {
			return fmt.Errorf("catalog: put path mapping: %w", err)
		}
		_, err := mapper(ctx, tx)
		return err
	})
	if err != nil {
		return pathmap.Mapping{}, err
	}
	return m, nil
}

// Mapper builds a validated pathmap.Mapper from every stored mapping.
func (s *Store) Mapper(ctx context.Context) (*pathmap.Mapper, error) { return mapper(ctx, s.pool) }

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func mapper(ctx context.Context, q querier) (*pathmap.Mapper, error) {
	rows, _ := q.Query(ctx, `select id, source_id, style, source_prefix, target_root, enabled
		from path_mappings order by id`)
	ms, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pathmap.Mapping, error) {
		var m pathmap.Mapping
		var style string
		err := r.Scan(&m.ID, &m.SourceID, &style, &m.SourcePrefix, &m.TargetRoot, &m.Enabled)
		m.Style = pathmap.Style(style)
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("catalog: path mappings: %w", err)
	}
	return pathmap.New(ms)
}

// Item is a catalog media item.
type Item struct {
	ID            string
	SourceID      string
	LibraryID     string
	RatingKey     string
	Kind          string // movie, show, season, episode
	Title         string
	Year          int    // 0 when unknown
	AirDate       string // YYYY-MM-DD or empty
	SeasonNumber  *int
	EpisodeNumber *int
	DurationMS    int64
	ParentID      string // empty when unresolved
	ShowID        string // empty when unresolved
	Available     bool
}

// ItemByRatingKey looks up an item by its source-scoped Plex ratingKey.
func (s *Store) ItemByRatingKey(ctx context.Context, sourceID, ratingKey string) (Item, error) {
	var it Item
	var year *int32
	var air *time.Time
	var dur *int64
	err := s.pool.QueryRow(ctx, `
		select id, source_id, library_id, rating_key, kind, title, year, air_date, season_number, episode_number,
			duration_ms, coalesce(parent_id::text, ''), coalesce(show_id::text, ''), available
		from media_items where source_id = $1 and rating_key = $2`, sourceID, ratingKey).
		Scan(&it.ID, &it.SourceID, &it.LibraryID, &it.RatingKey, &it.Kind, &it.Title, &year, &air,
			&it.SeasonNumber, &it.EpisodeNumber, &dur, &it.ParentID, &it.ShowID, &it.Available)
	if errors.Is(err, pgx.ErrNoRows) {
		return Item{}, fmt.Errorf("%w: item %s/%s", ErrNotFound, sourceID, ratingKey)
	}
	if err != nil {
		return Item{}, fmt.Errorf("catalog: item: %w", err)
	}
	if year != nil {
		it.Year = int(*year)
	}
	if air != nil {
		it.AirDate = air.Format(time.DateOnly)
	}
	if dur != nil {
		it.DurationMS = *dur
	}
	return it, nil
}

// Genre is one of an item's genres. Inherited genres come from the show.
type Genre struct {
	Name      string
	Inherited bool
}

// Genres returns an item's direct and inherited genres, sorted by name.
func (s *Store) Genres(ctx context.Context, itemID string) ([]Genre, error) {
	rows, _ := s.pool.Query(ctx, `
		select g.name, ig.inherited from media_item_genres ig join genres g on g.id = ig.genre_id
		where ig.item_id = $1 order by lower(g.name), ig.inherited`, itemID)
	gs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Genre])
	if err != nil {
		return nil, fmt.Errorf("catalog: genres: %w", err)
	}
	return gs, nil
}

// Versions returns an item's versions with their parts in ordinal order,
// unavailable ones included.
func (s *Store) Versions(ctx context.Context, itemID string) ([]Version, error) {
	rows, _ := s.pool.Query(ctx, `
		select v.id, v.plex_media_id, v.container, v.video_codec, v.audio_codec,
			coalesce(v.width, 0), coalesce(v.height, 0), coalesce(v.bitrate_kbps, 0), v.available,
			p.id, p.ordinal, p.plex_part_id, p.file, coalesce(p.size_bytes, 0), coalesce(p.duration_ms, 0), p.available
		from media_versions v left join media_parts p on p.version_id = v.id
		where v.item_id = $1 order by v.plex_media_id, v.id, p.ordinal`, itemID)
	defer rows.Close()
	var out []Version
	for rows.Next() {
		var v Version
		var pid *string
		var p Part
		var ord *int32
		var ppid, size, dur *int64
		var file *string
		var pavail *bool
		if err := rows.Scan(&v.ID, &v.PlexMediaID, &v.Container, &v.VideoCodec, &v.AudioCodec,
			&v.Width, &v.Height, &v.BitrateKbps, &v.Available,
			&pid, &ord, &ppid, &file, &size, &dur, &pavail); err != nil {
			return nil, fmt.Errorf("catalog: versions: %w", err)
		}
		if n := len(out); n == 0 || out[n-1].ID != v.ID {
			out = append(out, v)
		}
		if pid != nil {
			p = Part{ID: *pid, Ordinal: int(*ord), PlexPartID: *ppid, File: *file, SizeBytes: *size,
				DurationMS: *dur, Available: *pavail}
			last := &out[len(out)-1]
			last.Parts = append(last.Parts, p)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: versions: %w", err)
	}
	return out, nil
}
