// Package storetest provides throwaway, fully migrated Postgres databases for
// integration tests. An unreachable database is a test FAILURE, never a skip.
//
// The DATABASE_URL user (the "admin") must be able to create databases and roles
// — the superuser in dev and CI. Each database is created under one of two owner
// models so the suite proves both:
//
//   - SuperuserOwner: owned by the admin itself (dev/CI default; bypasses RLS).
//   - NonSuperuserOwner: owned by a NOSUPERUSER NOBYPASSRLS login role that is a
//     member of orphis_app and orphis_system, both pre-created by the admin — the
//     production model, where FORCE RLS binds the owner too.
package storetest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pressly/goose/v3"

	"github.com/wari-sul/orhis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orhis-agent-v2-backend/migrations"
)

// DefaultURL mirrors .env.example; the Makefile applies the same fallback.
const DefaultURL = "postgres://orphis:orphis@localhost:5432/orphis?sslmode=disable"

// Owner selects who owns (and migrates) a test database.
type Owner string

const (
	SuperuserOwner    Owner = "superuser-owner"
	NonSuperuserOwner Owner = "nonsuperuser-owner"
)

// Owners lists every owner model; tests run once per model.
func Owners() []Owner { return []Owner{SuperuserOwner, NonSuperuserOwner} }

// Dev/test-only login role for the NonSuperuserOwner model.
const (
	testOwnerRole     = "orphis_test_owner"
	testOwnerPassword = "orphis_test_owner"
)

// DB is a migrated throwaway database.
type DB struct {
	Owner     Owner
	OwnerUser string // session user of OwnerURL
	OwnerURL  string // migrate, seed and app pools connect with this
	AdminURL  string // DATABASE_URL user on the same database (bypasses RLS)
}

// AdminURL is the DSN tests create databases with (DATABASE_URL or DefaultURL).
func AdminURL() string {
	if u := os.Getenv("DATABASE_URL"); u != "" {
		return u
	}
	return DefaultURL
}

// NewDB creates a fresh database owned per owner, applies all migrations as that
// owner, and drops the database when the test ends.
func NewDB(t testing.TB, owner Owner) DB {
	t.Helper()
	return newDB(t, owner, -1)
}

// NewDBAt is NewDB migrated only up to version, for testing a later migration
// against existing data.
func NewDBAt(t testing.TB, owner Owner, version int64) DB {
	t.Helper()
	return newDB(t, owner, version)
}

func newDB(t testing.TB, owner Owner, version int64) DB {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	admin, err := pgx.Connect(ctx, AdminURL())
	if err != nil {
		t.Fatalf("storetest: cannot reach Postgres at DATABASE_URL (run `make up`): %v", err)
	}
	defer admin.Close(ctx)

	base, err := url.Parse(AdminURL())
	if err != nil {
		t.Fatalf("storetest: parse DATABASE_URL: %v", err)
	}
	ownerUser := base.User.Username()
	createSQL := ""
	switch owner {
	case SuperuserOwner:
	case NonSuperuserOwner:
		provisionTestOwner(t, ctx, admin)
		ownerUser = testOwnerRole
		createSQL = " OWNER " + testOwnerRole
	default:
		t.Fatalf("storetest: unknown owner model %q", owner)
	}

	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "orphis_t_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name+createSQL); err != nil {
		t.Fatalf("storetest: create database (DATABASE_URL user needs CREATEDB): %v", err)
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

	adminDB := *base
	adminDB.Path = "/" + name
	ownerDB := adminDB
	if owner == NonSuperuserOwner {
		ownerDB.User = url.UserPassword(testOwnerRole, testOwnerPassword)
	}
	db := DB{Owner: owner, OwnerUser: ownerUser, OwnerURL: ownerDB.String(), AdminURL: adminDB.String()}
	if version < 0 {
		_, err = store.Migrate(ctx, db.OwnerURL)
	} else {
		err = MigrateTo(ctx, db.OwnerURL, version)
	}
	if err != nil {
		t.Fatalf("storetest: migrate as %s: %v", ownerUser, err)
	}
	return db
}

// provisionTestOwner plays the DBA of the production model: the app and definer
// roles, and a non-superuser owner that may SET ROLE to both. Roles are cluster-global and test
// packages run in parallel, so every step tolerates a concurrent creator.
func provisionTestOwner(t testing.TB, ctx context.Context, admin *pgx.Conn) {
	t.Helper()
	_, err := admin.Exec(ctx, `
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '`+testOwnerRole+`') THEN
        BEGIN
            CREATE ROLE `+testOwnerRole+` LOGIN PASSWORD '`+testOwnerPassword+`'
                NOSUPERUSER NOBYPASSRLS NOCREATEROLE CREATEDB;
        EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL;
        END;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'orphis_app') THEN
        BEGIN
            CREATE ROLE orphis_app NOLOGIN NOSUPERUSER NOBYPASSRLS;
        EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL;
        END;
    END IF;
    IF NOT pg_has_role('`+testOwnerRole+`', 'orphis_app', 'SET') THEN
        BEGIN
            GRANT orphis_app TO `+testOwnerRole+`;
        EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL;
        END;
    END IF;
    -- The SECURITY DEFINER owner (0003): BYPASSRLS can only be granted by a
    -- superuser, and the owner must be able to SET ROLE to it to hand it functions.
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'orphis_system') THEN
        BEGIN
            CREATE ROLE orphis_system NOLOGIN NOSUPERUSER BYPASSRLS;
        EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL;
        END;
    END IF;
    IF NOT pg_has_role('`+testOwnerRole+`', 'orphis_system', 'SET') THEN
        BEGIN
            GRANT orphis_system TO `+testOwnerRole+`;
        EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL;
        END;
    END IF;
END
$$`)
	if err != nil {
		t.Fatalf("storetest: provision non-superuser owner (DATABASE_URL user needs CREATEROLE): %v", err)
	}
}

// MigrateTo moves the schema of databaseURL up or down to version (0 = empty),
// as the owner. Test-only: production only ever runs store.Migrate.
func MigrateTo(ctx context.Context, databaseURL string, version int64) error {
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		return fmt.Errorf("goose provider: %w", err)
	}
	current, err := p.GetDBVersion(ctx)
	if err != nil {
		return err
	}
	switch {
	case version == current:
		return nil
	case version > current:
		_, err = p.UpTo(ctx, version)
	default:
		_, err = p.DownTo(ctx, version)
	}
	return err
}
