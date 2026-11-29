-- Catalog: Plex sources, libraries, items, versions, parts, genres, path
-- mappings and sync runs. Rows are never deleted by sync; unseen rows are
-- marked unavailable.

create table plex_sources (
    id                 uuid primary key default gen_random_uuid(),
    machine_identifier text not null unique,
    name               text not null,
    base_url           text not null,
    token_ref          text not null, -- where the token is kept (e.g. a file path); never the token
    created_at         timestamptz not null default now(),
    updated_at         timestamptz not null default now()
);

create table libraries (
    id                    uuid primary key default gen_random_uuid(),
    source_id             uuid not null references plex_sources (id),
    plex_uuid             text not null,
    section_key           text not null,
    type                  text not null check (type in ('movie', 'show')),
    title                 text not null,
    locations             text[] not null default '{}',
    enabled               boolean not null default false,
    present               boolean not null default true, -- listed by Plex at the last refresh
    last_complete_sync_id uuid,
    created_at            timestamptz not null default now(),
    updated_at            timestamptz not null default now(),
    unique (source_id, plex_uuid)
);

create table sync_runs (
    id                       uuid primary key default gen_random_uuid(),
    library_id               uuid not null references libraries (id),
    state                    text not null default 'running'
        check (state in ('running', 'complete', 'incomplete', 'failed', 'abandoned')),
    started_at               timestamptz not null default now(),
    finished_at              timestamptz,
    plex_version             text not null default '',
    items_seen               integer not null default 0,
    items_added              integer not null default 0,
    items_restored           integer not null default 0,
    items_marked_unavailable integer not null default 0,
    versions_seen            integer not null default 0,
    parts_seen               integer not null default 0,
    orphans                  integer not null default 0,
    error                    text not null default '',
    check ((state = 'running') = (finished_at is null))
);

create index sync_runs_library_started on sync_runs (library_id, started_at desc);

alter table libraries
    add foreign key (last_complete_sync_id) references sync_runs (id);

create table media_items (
    id                     uuid primary key default gen_random_uuid(),
    source_id              uuid not null references plex_sources (id),
    library_id             uuid not null references libraries (id),
    rating_key             text not null,
    kind                   text not null check (kind in ('movie', 'show', 'season', 'episode')),
    plex_guid              text not null default '',
    title                  text not null,
    sort_title             text not null default '',
    year                   integer,
    air_date               date,
    summary                text not null default '',
    content_rating         text not null default '',
    season_number          integer, -- seasons: index; episodes: parentIndex
    episode_number         integer, -- episodes: index
    duration_ms            bigint,
    parent_rating_key      text not null default '',
    grandparent_rating_key text not null default '',
    parent_id              uuid references media_items (id), -- season → show, episode → season
    show_id                uuid references media_items (id), -- season, episode → show
    plex_added_at          timestamptz,
    plex_updated_at        timestamptz,
    available              boolean not null default true,
    unavailable_since      timestamptz,
    first_seen_sync_id     uuid not null references sync_runs (id),
    last_seen_sync_id      uuid not null references sync_runs (id),
    created_at             timestamptz not null default now(),
    updated_at             timestamptz not null default now(),
    unique (source_id, rating_key),
    check (available = (unavailable_since is null))
);

create index media_items_library_kind on media_items (library_id, kind);
create index media_items_parent on media_items (parent_id);
create index media_items_show on media_items (show_id);

-- External IDs (imdb://, tmdb://, tvdb://). Hints for reconciling items whose
-- ratingKey changed; not unique, since GUIDs can be shared.
create table media_guids (
    item_id uuid not null references media_items (id),
    guid    text not null,
    primary key (item_id, guid)
);

create index media_guids_guid on media_guids (guid);

create table genres (
    id   uuid primary key default gen_random_uuid(),
    name text not null
);

create unique index genres_name on genres (lower(name));

-- Genres Plex assigns to the item itself.
create table media_genres (
    item_id  uuid not null references media_items (id),
    genre_id uuid not null references genres (id),
    primary key (item_id, genre_id)
);

create index media_genres_genre on media_genres (genre_id);

-- Direct genres plus, for seasons and episodes, the show's genres.
create view media_item_genres as
select mg.item_id, mg.genre_id, false as inherited
from media_genres mg
union all
select i.id, mg.genre_id, true
from media_items i
join media_genres mg on mg.item_id = i.show_id
where i.kind in ('season', 'episode');

create table media_versions (
    id                uuid primary key default gen_random_uuid(),
    item_id           uuid not null references media_items (id),
    plex_media_id     bigint not null,
    container         text not null default '',
    video_codec       text not null default '',
    audio_codec       text not null default '',
    video_resolution  text not null default '',
    width             integer,
    height            integer,
    bitrate_kbps      integer,
    audio_channels    integer,
    duration_ms       bigint,
    available         boolean not null default true,
    unavailable_since timestamptz,
    last_seen_sync_id uuid not null references sync_runs (id),
    unique (item_id, plex_media_id),
    check (available = (unavailable_since is null))
);

create table media_parts (
    id                uuid primary key default gen_random_uuid(),
    version_id        uuid not null references media_versions (id),
    ordinal           integer not null check (ordinal >= 0),
    plex_part_id      bigint not null,
    file              text not null, -- as the Plex host sees it; map with path_mappings
    size_bytes        bigint,
    duration_ms       bigint,
    container         text not null default '',
    available         boolean not null default true,
    unavailable_since timestamptz,
    last_seen_sync_id uuid not null references sync_runs (id),
    unique (version_id, ordinal),
    check (available = (unavailable_since is null))
);

create table path_mappings (
    id            uuid primary key default gen_random_uuid(),
    source_id     uuid not null references plex_sources (id),
    style         text not null check (style in ('posix', 'windows')),
    source_prefix text not null,
    target_root   text not null,
    enabled       boolean not null default true,
    created_at    timestamptz not null default now(),
    updated_at    timestamptz not null default now(),
    unique (source_id, style, source_prefix)
);
