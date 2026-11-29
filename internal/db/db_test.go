package db_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cruno91/cablebox/internal/db"
	"github.com/cruno91/cablebox/internal/db/dbtest"
)

func emptyPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := db.Open(ctx, dbtest.Empty(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestLoad(t *testing.T) {
	ms, err := db.Migrations()
	if err != nil || len(ms) == 0 {
		t.Fatalf("embedded migrations: %d, %v", len(ms), err)
	}
	for _, tc := range []struct {
		name  string
		files fstest.MapFS
		want  string
	}{
		{"gap", fstest.MapFS{"m/0001_a.sql": {}, "m/0003_c.sql": {}}, "without gaps"},
		{"not first", fstest.MapFS{"m/0002_b.sql": {}}, "without gaps"},
		{"bad name", fstest.MapFS{"m/0001_A.sql": {}}, "NNNN_name.sql"},
		{"stray file", fstest.MapFS{"m/0001_a.sql": {}, "m/README": {}}, "NNNN_name.sql"},
	} {
		if _, err := db.Load(tc.files, "m"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestMigrate(t *testing.T) {
	ctx := context.Background()
	pool := emptyPool(t)
	ms, err := db.Migrations()
	if err != nil {
		t.Fatal(err)
	}
	n, err := db.Migrate(ctx, pool)
	if err != nil || n != len(ms) {
		t.Fatalf("first Migrate = %d, %v; want %d", n, err, len(ms))
	}
	if n, err := db.Migrate(ctx, pool); err != nil || n != 0 {
		t.Fatalf("second Migrate = %d, %v; want 0", n, err)
	}
	var tables int
	if err := pool.QueryRow(ctx, `select count(*) from information_schema.tables where table_name = 'media_items'`).Scan(&tables); err != nil || tables != 1 {
		t.Fatalf("media_items: %d, %v", tables, err)
	}

	edited := append([]db.Migration(nil), ms...)
	edited[0].Checksum = "0"
	if _, err := db.Apply(ctx, pool, edited); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Errorf("edited migration: err = %v", err)
	}
	if _, err := db.Apply(ctx, pool, nil); err == nil || !strings.Contains(err.Error(), "newer than this binary") {
		t.Errorf("older binary: err = %v", err)
	}
}

func TestMigrateFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	pool := emptyPool(t)
	ms := []db.Migration{
		{Version: 1, Name: "ok", SQL: "create table a (x int)", Checksum: "1"},
		{Version: 2, Name: "bad", SQL: "create table b (x nosuchtype)", Checksum: "2"},
	}
	if _, err := db.Apply(ctx, pool, ms); err == nil || !strings.Contains(err.Error(), "0002_bad") {
		t.Fatalf("err = %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `select count(*) from information_schema.tables where table_name in ('a', 'schema_migrations')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("tables left after failed migrate: %d, %v", n, err)
	}
}

func TestMigrateConcurrent(t *testing.T) {
	ctx := context.Background()
	pool := emptyPool(t)
	var wg sync.WaitGroup
	total := make([]int, 4)
	errs := make([]error, 4)
	for i := range 4 {
		wg.Go(func() { total[i], errs[i] = db.Migrate(ctx, pool) })
	}
	wg.Wait()
	sum := 0
	for i := range 4 {
		if errs[i] != nil {
			t.Fatalf("Migrate %d: %v", i, errs[i])
		}
		sum += total[i]
	}
	if ms, _ := db.Migrations(); sum != len(ms) {
		t.Fatalf("migrations applied across concurrent runs = %d, want %d", sum, len(ms))
	}
}

func TestOpenHidesURL(t *testing.T) {
	_, err := db.Open(context.Background(), "postgres://u:hunter2@[bad")
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v", err)
	}
}
