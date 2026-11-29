// Package dbtest gives each test its own migrated PostgreSQL database.
//
// Set CABLEBOX_TEST_DATABASE_URL to a URL for a server where that role can
// create databases (`make db-up` prints one). Without it, tests skip, except
// in CI (CI set), where they fail.
package dbtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cruno91/cablebox/internal/db"
)

const EnvURL = "CABLEBOX_TEST_DATABASE_URL"

// Admin returns the admin URL, skipping or failing the test when unset.
func Admin(t testing.TB) string {
	t.Helper()
	u := os.Getenv(EnvURL)
	if u == "" {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s is not set", EnvURL)
		}
		t.Skipf("%s is not set; run `make db-up`", EnvURL)
	}
	return u
}

// Empty creates an empty database dropped when the test ends and returns its
// URL.
func Empty(t testing.TB) string {
	t.Helper()
	admin := Admin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatalf("dbtest: connect: %v", err)
	}
	defer conn.Close(ctx)
	b := make([]byte, 8)
	rand.Read(b)
	name := "cablebox_test_" + hex.EncodeToString(b)
	if _, err := conn.Exec(ctx, "create database "+name); err != nil {
		t.Fatalf("dbtest: create database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := pgx.Connect(ctx, admin)
		if err != nil {
			t.Errorf("dbtest: drop: %v", err)
			return
		}
		defer c.Close(ctx)
		if _, err := c.Exec(ctx, "drop database if exists "+name+" with (force)"); err != nil {
			t.Errorf("dbtest: drop: %v", err)
		}
	})
	pu, err := url.Parse(admin)
	if err != nil {
		t.Fatalf("dbtest: %s is not a URL", EnvURL)
	}
	pu.Path = "/" + name
	return pu.String()
}

// Open returns a pool on a new database with all migrations applied.
func Open(t testing.TB) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := db.Open(ctx, Empty(t))
	if err != nil {
		t.Fatalf("dbtest: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("dbtest: %v", err)
	}
	return pool
}
