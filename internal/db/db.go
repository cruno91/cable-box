// Package db opens the control-plane PostgreSQL database and applies its
// schema migrations.
//
// Migrations are the embedded migrations/NNNN_name.sql files, applied in
// version order in one transaction under an advisory lock. An applied
// migration must never be edited: Migrate fails if an applied file's checksum
// differs, or if the database has a version this binary doesn't know.
package db

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var embedded embed.FS

// EnvURL is the environment variable holding the database URL. Take the URL
// from the environment, not flags, so a password never shows in a process
// list.
const EnvURL = "CABLEBOX_DATABASE_URL"

// migrateLockKey is the pg_advisory_xact_lock key serializing Migrate.
const migrateLockKey int64 = 0x6361626c65626f78 // "cablebox"

// Open connects to url and checks the connection.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, errors.New("db: invalid database URL") // the parse error can echo the URL
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("db: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("db: %w", err)
	}
	return pool, nil
}

// Migration is one schema migration file.
type Migration struct {
	Version  int
	Name     string
	SQL      string
	Checksum string // hex SHA-256 of SQL
}

var fileRE = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.sql$`)

// Migrations returns the embedded migrations in version order.
func Migrations() ([]Migration, error) { return load(embedded, "migrations") }

func load(fsys fs.FS, dir string) ([]Migration, error) {
	ents, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	var out []Migration
	for _, e := range ents {
		m := fileRE.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("db: migration file %q is not NNNN_name.sql", e.Name())
		}
		b, err := fs.ReadFile(fsys, path.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		v, _ := strconv.Atoi(m[1])
		sum := sha256.Sum256(b)
		out = append(out, Migration{Version: v, Name: m[2], SQL: string(b), Checksum: hex.EncodeToString(sum[:])})
	}
	slices.SortFunc(out, func(a, b Migration) int { return a.Version - b.Version })
	for i, m := range out {
		if m.Version != i+1 {
			return nil, fmt.Errorf("db: migration versions must run 1..n without gaps; found %04d at position %d", m.Version, i+1)
		}
	}
	return out, nil
}

// Migrate applies the embedded migrations that the database doesn't have yet
// and returns how many it applied.
func Migrate(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	ms, err := Migrations()
	if err != nil {
		return 0, err
	}
	return apply(ctx, pool, ms)
}

func apply(ctx context.Context, pool *pgxpool.Pool, ms []Migration) (int, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("db: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock($1)`, migrateLockKey); err != nil {
		return 0, fmt.Errorf("db: migrate lock: %w", err)
	}
	if _, err := tx.Exec(ctx, `create table if not exists schema_migrations (
		version    integer primary key,
		name       text not null,
		checksum   text not null,
		applied_at timestamptz not null default now())`); err != nil {
		return 0, fmt.Errorf("db: %w", err)
	}
	rows, err := tx.Query(ctx, `select version, name, checksum from schema_migrations order by version`)
	if err != nil {
		return 0, fmt.Errorf("db: %w", err)
	}
	type applied struct {
		version        int
		name, checksum string
	}
	have, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (applied, error) {
		var a applied
		return a, r.Scan(&a.version, &a.name, &a.checksum)
	})
	if err != nil {
		return 0, fmt.Errorf("db: %w", err)
	}
	for i, a := range have {
		if a.version != i+1 {
			return 0, fmt.Errorf("db: schema_migrations is not contiguous at version %04d", a.version)
		}
		if a.version > len(ms) {
			return 0, fmt.Errorf("db: database has migration %04d_%s, newer than this binary (latest %04d)", a.version, a.name, len(ms))
		}
		if m := ms[a.version-1]; m.Checksum != a.checksum {
			return 0, fmt.Errorf("db: applied migration %04d_%s has changed since it was applied", a.version, m.Name)
		}
	}
	n := 0
	for _, m := range ms[len(have):] {
		if _, err := tx.Exec(ctx, m.SQL); err != nil {
			return 0, fmt.Errorf("db: migration %04d_%s: %w", m.Version, m.Name, err)
		}
		if _, err := tx.Exec(ctx, `insert into schema_migrations (version, name, checksum) values ($1, $2, $3)`,
			m.Version, m.Name, m.Checksum); err != nil {
			return 0, fmt.Errorf("db: %w", err)
		}
		n++
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("db: %w", err)
	}
	return n, nil
}
