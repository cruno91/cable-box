package catalog

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cruno91/cablebox/internal/plex"
)

var (
	// ErrSyncInProgress means another sync holds the library's lock.
	ErrSyncInProgress = errors.New("catalog: a sync of this library is already running")
	// ErrWrongServer means the Plex server's machine identifier isn't the
	// source's.
	ErrWrongServer = errors.New("catalog: Plex server is not this source")
)

// RunState is a sync run's outcome.
type RunState string

const (
	Running    RunState = "running"
	Complete   RunState = "complete"   // every scan complete; unseen items marked unavailable
	Incomplete RunState = "incomplete" // Plex changed or a scan couldn't be verified; retry
	Failed     RunState = "failed"
	Abandoned  RunState = "abandoned" // found running with no live owner
)

// Run is one sync of one library.
type Run struct {
	ID                     string
	LibraryID              string
	State                  RunState
	StartedAt, FinishedAt  time.Time
	PlexVersion            string
	ItemsSeen              int
	ItemsAdded             int
	ItemsRestored          int // seen again after being unavailable
	ItemsMarkedUnavailable int
	VersionsSeen           int
	PartsSeen              int
	Orphans                int // seasons and episodes whose show isn't in the catalog
	Error                  string
}

// Syncer copies Plex metadata into the catalog. It only reads from Plex and
// never touches media files.
type Syncer struct {
	Store *Store
	// Batch is how many items are written per transaction (default 200).
	Batch int
}

// RefreshLibraries records the source's movie and show libraries and marks
// ones Plex no longer lists as not present. New libraries start disabled.
func (sy *Syncer) RefreshLibraries(ctx context.Context, c *plex.Client, sourceID string) ([]Library, error) {
	src, err := sy.Store.Source(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	if _, err := checkIdentity(ctx, c, src); err != nil {
		return nil, err
	}
	secs, err := c.Sections(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := sy.Store.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	seen := []string{} // non-nil: a nil slice is sent as NULL
	for _, sec := range secs {
		if sec.Type != "movie" && sec.Type != "show" {
			continue
		}
		if sec.UUID == "" {
			return nil, fmt.Errorf("catalog: Plex section %s has no uuid", sec.Key)
		}
		locs := make([]string, 0, len(sec.Locations))
		for _, l := range sec.Locations {
			locs = append(locs, l.Path)
		}
		if _, err := tx.Exec(ctx, `
			insert into libraries (source_id, plex_uuid, section_key, type, title, locations)
			values ($1, $2, $3, $4, $5, $6)
			on conflict (source_id, plex_uuid) do update
			set section_key = excluded.section_key, type = excluded.type, title = excluded.title,
				locations = excluded.locations, present = true, updated_at = now()`,
			sourceID, sec.UUID, sec.Key, sec.Type, sec.Title, locs); err != nil {
			return nil, fmt.Errorf("catalog: refresh libraries: %w", err)
		}
		seen = append(seen, sec.UUID)
	}
	if _, err := tx.Exec(ctx, `update libraries set present = false, updated_at = now()
		where source_id = $1 and present and not (plex_uuid = any($2))`, sourceID, seen); err != nil {
		return nil, fmt.Errorf("catalog: refresh libraries: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("catalog: refresh libraries: %w", err)
	}
	return sy.Store.Libraries(ctx, sourceID)
}

// SyncSource syncs every enabled, present library of the source in turn and
// returns their runs. It stops at the first error that isn't recorded in a
// run.
func (sy *Syncer) SyncSource(ctx context.Context, c *plex.Client, sourceID string) ([]Run, error) {
	libs, err := sy.Store.Libraries(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	var runs []Run
	for _, l := range libs {
		if !l.Enabled || !l.Present {
			continue
		}
		r, err := sy.SyncLibrary(ctx, c, l.ID)
		if r.ID == "" {
			return runs, err
		}
		runs = append(runs, r)
	}
	return runs, nil
}

func checkIdentity(ctx context.Context, c *plex.Client, src Source) (plex.Identity, error) {
	id, err := c.Identity(ctx)
	if err != nil {
		return id, err
	}
	if id.MachineIdentifier != src.MachineIdentifier {
		return id, fmt.Errorf("%w (source %s)", ErrWrongServer, src.Name)
	}
	return id, nil
}

func lockKey(libraryID string) int64 {
	h := fnv.New64a()
	h.Write([]byte("cablebox.sync." + libraryID))
	return int64(h.Sum64())
}

// SyncLibrary runs a full sync of one library and records it as a run. The
// returned Run has an ID whenever the run was recorded; its State and Error
// say how it ended, and the error is also returned. An error with no run ID
// (lock held, unknown library, database down) recorded nothing.
//
// Movie libraries scan movies; show libraries scan shows, seasons and
// episodes, then link each to its parent and show. Genres come from Plex's
// per-genre listings, so they are complete, and replace the library's
// previous genres only when every listing completed. Only a run where every
// scan completed marks the library's unseen items unavailable.
func (sy *Syncer) SyncLibrary(ctx context.Context, c *plex.Client, libraryID string) (Run, error) {
	lib, err := sy.Store.Library(ctx, libraryID)
	if err != nil {
		return Run{}, err
	}
	src, err := sy.Store.Source(ctx, lib.SourceID)
	if err != nil {
		return Run{}, err
	}

	lock, err := sy.Store.pool.Acquire(ctx)
	if err != nil {
		return Run{}, fmt.Errorf("catalog: %w", err)
	}
	defer lock.Release()
	var got bool
	if err := lock.QueryRow(ctx, `select pg_try_advisory_lock($1)`, lockKey(lib.ID)).Scan(&got); err != nil {
		return Run{}, fmt.Errorf("catalog: sync lock: %w", err)
	}
	if !got {
		return Run{}, ErrSyncInProgress
	}
	defer lock.Exec(context.WithoutCancel(ctx), `select pg_advisory_unlock($1)`, lockKey(lib.ID))

	// Holding the lock, any run still marked running is dead.
	if _, err := sy.Store.pool.Exec(ctx, `update sync_runs set state = 'abandoned', finished_at = now()
		where library_id = $1 and state = 'running'`, lib.ID); err != nil {
		return Run{}, fmt.Errorf("catalog: %w", err)
	}
	run := Run{LibraryID: lib.ID, State: Running}
	if err := sy.Store.pool.QueryRow(ctx, `insert into sync_runs (library_id) values ($1) returning id, started_at`,
		lib.ID).Scan(&run.ID, &run.StartedAt); err != nil {
		return Run{}, fmt.Errorf("catalog: start run: %w", err)
	}

	err = sy.syncLibrary(ctx, c, src, lib, &run)
	switch {
	case err == nil:
		run.State = Complete
	case errors.Is(err, plex.ErrIncomplete):
		run.State = Incomplete
	default:
		run.State = Failed
	}
	if err != nil {
		run.Error = summarize(err)
	}
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if ferr := sy.finish(fctx, &run); ferr != nil {
		return run, errors.Join(err, ferr)
	}
	return run, err
}

func summarize(err error) string {
	s := err.Error()
	if len(s) > 2000 {
		s = s[:2000] + "…"
	}
	return strings.ToValidUTF8(s, "")
}

func (sy *Syncer) finish(ctx context.Context, r *Run) error {
	err := sy.Store.pool.QueryRow(ctx, `
		update sync_runs set state = $2, finished_at = now(), plex_version = $3, items_seen = $4, items_added = $5,
			items_restored = $6, items_marked_unavailable = $7, versions_seen = $8, parts_seen = $9, orphans = $10,
			error = $11
		where id = $1 returning finished_at`,
		r.ID, string(r.State), r.PlexVersion, r.ItemsSeen, r.ItemsAdded, r.ItemsRestored, r.ItemsMarkedUnavailable,
		r.VersionsSeen, r.PartsSeen, r.Orphans, r.Error).Scan(&r.FinishedAt)
	if err != nil {
		return fmt.Errorf("catalog: finish run: %w", err)
	}
	return nil
}

func kindsOf(libType string) []plex.Kind {
	if libType == "movie" {
		return []plex.Kind{plex.Movie}
	}
	return []plex.Kind{plex.Show, plex.Season, plex.Episode}
}

func (sy *Syncer) syncLibrary(ctx context.Context, c *plex.Client, src Source, lib Library, run *Run) error {
	id, err := checkIdentity(ctx, c, src)
	if err != nil {
		return err
	}
	run.PlexVersion = id.Version
	if !lib.Present {
		return fmt.Errorf("catalog: library %q is no longer listed by Plex", lib.Title)
	}

	batch := sy.Batch
	if batch <= 0 {
		batch = 200
	}
	var scanErr error
	for _, k := range kindsOf(lib.Type) {
		var buf []plex.Item
		_, err := c.Items(ctx, lib.SectionKey, k, func(it plex.Item) error {
			buf = append(buf, it)
			if len(buf) < batch {
				return nil
			}
			err := sy.writeItems(ctx, lib, run, buf)
			buf = buf[:0]
			return err
		})
		if werr := sy.writeItems(ctx, lib, run, buf); err == nil {
			err = werr
		}
		if err != nil {
			if !errors.Is(err, plex.ErrIncomplete) {
				return err
			}
			// Keep what was read, but nothing may be marked unavailable.
			scanErr = errors.Join(scanErr, err)
		}
	}
	if lib.Type == "show" {
		if err := sy.linkParents(ctx, lib, run); err != nil {
			return err
		}
	}
	if scanErr != nil {
		return scanErr
	}
	for _, k := range kindsOf(lib.Type)[:1] { // genres are on movies and shows only
		if err := sy.syncGenres(ctx, c, lib, k); err != nil {
			return err
		}
	}
	return sy.markUnseen(ctx, lib, run)
}

func optional[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

func optTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

const upsertItem = `
with prev as (select available from media_items where source_id = $1 and rating_key = $3)
insert into media_items (source_id, library_id, rating_key, kind, plex_guid, title, sort_title, year, air_date,
	summary, content_rating, season_number, episode_number, duration_ms, parent_rating_key, grandparent_rating_key,
	plex_added_at, plex_updated_at, first_seen_sync_id, last_seen_sync_id)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9::date, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $19)
on conflict (source_id, rating_key) do update set
	library_id = excluded.library_id, kind = excluded.kind, plex_guid = excluded.plex_guid, title = excluded.title,
	sort_title = excluded.sort_title, year = excluded.year, air_date = excluded.air_date, summary = excluded.summary,
	content_rating = excluded.content_rating, season_number = excluded.season_number,
	episode_number = excluded.episode_number, duration_ms = excluded.duration_ms,
	parent_rating_key = excluded.parent_rating_key, grandparent_rating_key = excluded.grandparent_rating_key,
	plex_added_at = excluded.plex_added_at, plex_updated_at = excluded.plex_updated_at,
	last_seen_sync_id = excluded.last_seen_sync_id, available = true, unavailable_since = null, updated_at = now()
returning id, xmax = 0, coalesce((select not available from prev), false)`

const upsertVersion = `
insert into media_versions (item_id, plex_media_id, container, video_codec, audio_codec, video_resolution, width,
	height, bitrate_kbps, audio_channels, duration_ms, last_seen_sync_id)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
on conflict (item_id, plex_media_id) do update set
	container = excluded.container, video_codec = excluded.video_codec, audio_codec = excluded.audio_codec,
	video_resolution = excluded.video_resolution, width = excluded.width, height = excluded.height,
	bitrate_kbps = excluded.bitrate_kbps, audio_channels = excluded.audio_channels,
	duration_ms = excluded.duration_ms, last_seen_sync_id = excluded.last_seen_sync_id,
	available = true, unavailable_since = null
returning id`

const upsertPart = `
insert into media_parts (version_id, ordinal, plex_part_id, file, size_bytes, duration_ms, container, last_seen_sync_id)
values ($1, $2, $3, $4, $5, $6, $7, $8)
on conflict (version_id, ordinal) do update set
	plex_part_id = excluded.plex_part_id, file = excluded.file, size_bytes = excluded.size_bytes,
	duration_ms = excluded.duration_ms, container = excluded.container,
	last_seen_sync_id = excluded.last_seen_sync_id, available = true, unavailable_since = null`

// writeItems upserts items with their versions, parts and GUIDs in one
// transaction. An item's version list is complete in every Plex response, so
// versions and parts it no longer lists are marked unavailable here.
func (sy *Syncer) writeItems(ctx context.Context, lib Library, run *Run, items []plex.Item) error {
	if len(items) == 0 {
		return nil
	}
	return pgx.BeginFunc(ctx, sy.Store.pool, func(tx pgx.Tx) error {
		ids := make([]string, len(items))
		b := &pgx.Batch{}
		for i, it := range items {
			var season, episode *int
			switch it.Kind {
			case plex.Season:
				season = it.Index
			case plex.Episode:
				season, episode = it.ParentIndex, it.Index
			}
			b.Queue(upsertItem, lib.SourceID, lib.ID, it.RatingKey, it.Kind.String(), it.GUID, it.Title, it.TitleSort,
				optional(it.Year), optional(it.AirDate), it.Summary, it.ContentRating, season, episode,
				optional(it.DurationMS), it.ParentRatingKey, it.GrandparentRatingKey, optTime(it.AddedAt),
				optTime(it.UpdatedAt), run.ID).
				QueryRow(func(r pgx.Row) error {
					var added, restored bool
					if err := r.Scan(&ids[i], &added, &restored); err != nil {
						return err
					}
					run.ItemsSeen++
					if added {
						run.ItemsAdded++
					}
					if restored {
						run.ItemsRestored++
					}
					return nil
				})
		}
		if err := tx.SendBatch(ctx, b).Close(); err != nil {
			return fmt.Errorf("catalog: write items: %w", err)
		}

		vids := make([][]string, len(items))
		b = &pgx.Batch{}
		for i, it := range items {
			vids[i] = make([]string, len(it.Media))
			mediaIDs := make([]int64, 0, len(it.Media))
			for j, m := range it.Media {
				mediaIDs = append(mediaIDs, m.ID)
				b.Queue(upsertVersion, ids[i], m.ID, m.Container, m.VideoCodec, m.AudioCodec, m.VideoResolution,
					optional(m.Width), optional(m.Height), optional(m.Bitrate), optional(m.AudioChannels),
					optional(m.DurationMS), run.ID).
					QueryRow(func(r pgx.Row) error { return r.Scan(&vids[i][j]) })
			}
			b.Queue(`update media_versions set available = false, unavailable_since = now()
				where item_id = $1 and available and not (plex_media_id = any($2))`, ids[i], mediaIDs)
			b.Queue(`delete from media_guids where item_id = $1`, ids[i])
			if len(it.ExternalGUIDs) > 0 {
				b.Queue(`insert into media_guids (item_id, guid) select $1, unnest($2::text[])`, ids[i], it.ExternalGUIDs)
			}
		}
		if err := tx.SendBatch(ctx, b).Close(); err != nil {
			return fmt.Errorf("catalog: write versions: %w", err)
		}

		b = &pgx.Batch{}
		for i, it := range items {
			for j, m := range it.Media {
				run.VersionsSeen++
				for ord, p := range m.Parts {
					run.PartsSeen++
					b.Queue(upsertPart, vids[i][j], ord, p.ID, p.File, optional(p.Size), optional(p.DurationMS),
						p.Container, run.ID)
				}
				b.Queue(`update media_parts set available = false, unavailable_since = now()
					where version_id = $1 and available and ordinal >= $2`, vids[i][j], len(m.Parts))
			}
		}
		if err := tx.SendBatch(ctx, b).Close(); err != nil {
			return fmt.Errorf("catalog: write parts: %w", err)
		}
		return nil
	})
}

// linkParents resolves parent and show links of the library's seasons and
// episodes from their Plex parent keys, and counts orphans seen in this run.
func (sy *Syncer) linkParents(ctx context.Context, lib Library, run *Run) error {
	if _, err := sy.Store.pool.Exec(ctx, `
		update media_items c set
			parent_id = (select p.id from media_items p
				where p.source_id = c.source_id and p.rating_key = c.parent_rating_key and c.parent_rating_key <> ''),
			show_id = (select s.id from media_items s
				where s.source_id = c.source_id and s.kind = 'show' and s.rating_key =
					case c.kind when 'season' then c.parent_rating_key else c.grandparent_rating_key end)
		where c.library_id = $1 and c.kind in ('season', 'episode')`, lib.ID); err != nil {
		return fmt.Errorf("catalog: link parents: %w", err)
	}
	err := sy.Store.pool.QueryRow(ctx, `select count(*) from media_items
		where library_id = $1 and last_seen_sync_id = $2 and kind in ('season', 'episode') and show_id is null`,
		lib.ID, run.ID).Scan(&run.Orphans)
	if err != nil {
		return fmt.Errorf("catalog: count orphans: %w", err)
	}
	return nil
}

// syncGenres lists every genre's members and, if every listing completes,
// replaces the direct genres of the library's items of kind k.
func (sy *Syncer) syncGenres(ctx context.Context, c *plex.Client, lib Library, k plex.Kind) error {
	tags, err := c.Genres(ctx, lib.SectionKey, k)
	if err != nil {
		return err
	}
	var keys, names []string
	for _, t := range tags {
		name := strings.Join(strings.Fields(t.Title), " ")
		_, err := c.ItemsWithGenre(ctx, lib.SectionKey, k, t.Key, func(it plex.Item) error {
			keys, names = append(keys, it.RatingKey), append(names, name)
			return nil
		})
		if err != nil {
			return err
		}
	}
	return pgx.BeginFunc(ctx, sy.Store.pool, func(tx pgx.Tx) error {
		uniq := slices.Compact(slices.SortedFunc(slices.Values(names), func(a, b string) int {
			return strings.Compare(strings.ToLower(a), strings.ToLower(b))
		}))
		if _, err := tx.Exec(ctx, `insert into genres (name) select unnest($1::text[])
			on conflict (lower(name)) do nothing`, uniq); err != nil {
			return fmt.Errorf("catalog: genres: %w", err)
		}
		if _, err := tx.Exec(ctx, `delete from media_genres mg using media_items i
			where mg.item_id = i.id and i.library_id = $1 and i.kind = $2`, lib.ID, k.String()); err != nil {
			return fmt.Errorf("catalog: genres: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			insert into media_genres (item_id, genre_id)
			select distinct i.id, g.id
			from unnest($3::text[], $4::text[]) as m(rating_key, name)
			join media_items i on i.source_id = $1 and i.rating_key = m.rating_key and i.library_id = $2
			join genres g on lower(g.name) = lower(m.name)`, lib.SourceID, lib.ID, keys, names); err != nil {
			return fmt.Errorf("catalog: genres: %w", err)
		}
		return nil
	})
}

// markUnseen marks the library's items this run didn't see unavailable and
// records the run as the library's last complete sync.
func (sy *Syncer) markUnseen(ctx context.Context, lib Library, run *Run) error {
	return pgx.BeginFunc(ctx, sy.Store.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `update media_items set available = false, unavailable_since = now(), updated_at = now()
			where library_id = $1 and available and last_seen_sync_id <> $2`, lib.ID, run.ID)
		if err != nil {
			return fmt.Errorf("catalog: mark unseen: %w", err)
		}
		run.ItemsMarkedUnavailable = int(tag.RowsAffected())
		if _, err := tx.Exec(ctx, `update libraries set last_complete_sync_id = $2, updated_at = now() where id = $1`,
			lib.ID, run.ID); err != nil {
			return fmt.Errorf("catalog: mark unseen: %w", err)
		}
		return nil
	})
}
