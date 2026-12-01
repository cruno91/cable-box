package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store keeps channel revisions in PostgreSQL.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Revision is a stored resolution.
type Revision struct {
	ID       string `json:"id"`
	Key      string `json:"key"`
	Revision int    `json:"revision"`
	Number   int    `json:"number"`
	Name     string `json:"name"`
	Digest   string `json:"digest"`
	Members  int    `json:"members"`
}

var (
	// ErrUnresolved is returned when saving a resolution with errors.
	ErrUnresolved = errors.New("channel: resolution has errors")
	// ErrNumberTaken is returned when another channel's latest revision has
	// the same number.
	ErrNumberTaken = errors.New("channel: number is used by another channel")
)

// Save stores res as the channel's next revision. If the latest revision has
// the same digest, it is returned unchanged and created is false.
func (s *Store) Save(ctx context.Context, res *Resolution) (rev Revision, created bool, err error) {
	if len(res.Errors) > 0 {
		return Revision{}, false, fmt.Errorf("%w: %v", ErrUnresolved, res.Errors)
	}
	def, err := json.Marshal(res.Definition)
	if err != nil {
		return Revision{}, false, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		h := fnv.New64a()
		h.Write([]byte("cablebox.channels"))
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock($1)`, int64(h.Sum64())); err != nil {
			return err
		}
		var other string
		err := tx.QueryRow(ctx, `select c.key from channels c
			join lateral (select number from channel_revisions r where r.channel_id = c.id
				order by revision desc limit 1) r on true
			where c.key <> $1 and r.number = $2`, res.Key, res.Number).Scan(&other)
		if err == nil {
			return fmt.Errorf("%w: %d is %s", ErrNumberTaken, res.Number, other)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var chID string
		if err := tx.QueryRow(ctx, `insert into channels (key) values ($1)
			on conflict (key) do update set key = excluded.key returning id`, res.Key).Scan(&chID); err != nil {
			return err
		}
		latest, err := latest(ctx, tx, res.Key)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && latest.Digest == res.Digest {
			rev = latest
			return nil
		}
		rev = Revision{Key: res.Key, Revision: latest.Revision + 1, Number: res.Number, Name: res.Name, Digest: res.Digest}
		if err := tx.QueryRow(ctx, `insert into channel_revisions (channel_id, revision, number, name, definition, digest)
			values ($1, $2, $3, $4, $5, $6) returning id`,
			chID, rev.Revision, rev.Number, rev.Name, def, rev.Digest).Scan(&rev.ID); err != nil {
			return err
		}
		var rows [][]any
		for _, name := range sortedKeys(res.Pools) {
			for _, m := range res.Pools[name].Members {
				rows = append(rows, []any{rev.ID, name, m.ItemID, m.VersionID, m.PartID})
			}
		}
		rev.Members = len(rows)
		created = true
		_, err = tx.CopyFrom(ctx, pgx.Identifier{"channel_members"},
			[]string{"revision_id", "pool", "item_id", "version_id", "part_id"}, pgx.CopyFromRows(rows))
		return err
	})
	if err != nil {
		return Revision{}, false, fmt.Errorf("channel: save %s: %w", res.Key, err)
	}
	return rev, created, nil
}

// Latest returns a channel's latest revision.
func (s *Store) Latest(ctx context.Context, key string) (Revision, error) {
	rev, err := latest(ctx, s.pool, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return Revision{}, fmt.Errorf("channel: no revision of %q", key)
	}
	return rev, err
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func latest(ctx context.Context, q queryRower, key string) (Revision, error) {
	var r Revision
	err := q.QueryRow(ctx, `select r.id, c.key, r.revision, r.number, r.name, r.digest,
			(select count(*) from channel_members m where m.revision_id = r.id)
		from channel_revisions r join channels c on c.id = r.channel_id
		where c.key = $1 order by r.revision desc limit 1`, key).
		Scan(&r.ID, &r.Key, &r.Revision, &r.Number, &r.Name, &r.Digest, &r.Members)
	return r, err
}
