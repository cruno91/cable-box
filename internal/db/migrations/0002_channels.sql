-- Channel definitions and their resolved revisions.

create table channels (
    id         uuid primary key default gen_random_uuid(),
    key        text not null unique,
    created_at timestamptz not null default now()
);

-- A resolved definition (refs pinned) and its digest. Never updated or
-- deleted; an edit is a new revision.
create table channel_revisions (
    id         uuid primary key default gen_random_uuid(),
    channel_id uuid not null references channels (id),
    revision   integer not null check (revision > 0),
    number     integer not null check (number between 1 and 999),
    name       text not null,
    definition jsonb not null,
    digest     text not null,
    created_at timestamptz not null default now(),
    unique (channel_id, revision)
);

-- Pool members of a revision with the chosen version and part.
create table channel_members (
    revision_id uuid not null references channel_revisions (id),
    pool        text not null,
    item_id     uuid not null references media_items (id),
    version_id  uuid not null references media_versions (id),
    part_id     uuid not null references media_parts (id),
    primary key (revision_id, pool, item_id)
);

create index channel_members_item on channel_members (item_id);

create function reject_change() returns trigger language plpgsql as $$
begin
    raise exception '% is append-only', tg_table_name;
end $$;

create trigger channel_revisions_append_only before update or delete on channel_revisions
    for each row execute function reject_change();
create trigger channel_members_append_only before update or delete on channel_members
    for each row execute function reject_change();
