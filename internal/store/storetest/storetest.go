// Package storetest provides throwaway, fully migrated Postgres databases for
// integration tests. An unreachable database is a test FAILURE, never a skip.
package storetest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orhis-agent-v2-backend/internal/store"
)

// DefaultURL mirrors .env.example; the Makefile applies the same fallback.
const DefaultURL = "postgres://orphis:orphis@localhost:5432/orphis?sslmode=disable"

// AdminURL is the owner DSN tests create databases with (DATABASE_URL or DefaultURL).
func AdminURL() string {
	if u := os.Getenv("DATABASE_URL"); u != "" {
		return u
	}
	return DefaultURL
}

// NewDB creates a fresh database, applies all migrations, and drops it when the
// test ends. It returns the owner DSN of the new database.
func NewDB(t testing.TB) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	admin, err := pgx.Connect(ctx, AdminURL())
	if err != nil {
		t.Fatalf("storetest: cannot reach Postgres at DATABASE_URL (run `make up`): %v", err)
	}
	defer admin.Close(ctx)

	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "orphis_t_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("storetest: create database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := pgx.Connect(ctx, AdminURL())
		if err != nil {
			t.Errorf("storetest: drop %s: %v", name, err)
			return
		}
		defer c.Close(ctx)
		if _, err := c.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("storetest: drop %s: %v", name, err)
		}
	})

	u, err := url.Parse(AdminURL())
	if err != nil {
		t.Fatalf("storetest: parse DATABASE_URL: %v", err)
	}
	u.Path = "/" + name
	dsn := u.String()
	if _, err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("storetest: migrate: %v", err)
	}
	return dsn
}
