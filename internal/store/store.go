package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver for Migrate
	"github.com/pressly/goose/v3"

	"github.com/wari-sul/orphis-agent-v2-backend/migrations"
)

// AppRole is the NOLOGIN, NOBYPASSRLS role all app queries run as (migration 0001).
const AppRole = "orphis_app"

// NewPool opens the app connection pool. Every connection switches to AppRole
// before use, so RLS applies even when the DSN user is a superuser or the table
// owner: a query that forgets WithTenant sees 0 rows instead of every tenant.
//
// This is a fence, not a vault: a session authenticated as superuser can always
// RESET ROLE. Production should connect as a non-superuser login role.
func NewPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE "+AppRole)
		return err
	}
	return pgxpool.NewWithConfig(ctx, cfg)
}

// WithTenant scopes an app transaction to tenantID for RLS and re-asserts
// AppRole for the same transaction, in one round trip. Both settings are
// transaction-local, so they end with the transaction and never leak to the
// next pool user. The role re-assertion is a second layer on top of NewPool's
// connect-time SET ROLE: it keeps the transaction fenced even if the session
// role was reset (DISCARD ALL, RESET ROLE).
func WithTenant(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) error {
	return withTenant(ctx, tx, tenantID, 0)
}

// WithTenantLockTimeout is WithTenant plus a transaction-local lock_timeout, in
// the same single round trip.
func WithTenantLockTimeout(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, lockTimeout time.Duration) error {
	if lockTimeout <= 0 {
		return errors.New("store: WithTenantLockTimeout: lock timeout must be positive")
	}
	return withTenant(ctx, tx, tenantID, lockTimeout)
}

// withTenant is the one tenant-scoping recipe: app.tenant_id and role (and
// lock_timeout when > 0), transaction-local, one round trip.
func withTenant(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, lockTimeout time.Duration) error {
	if tenantID == uuid.Nil {
		return errors.New("store: WithTenant: nil tenant id")
	}
	if lockTimeout <= 0 {
		_, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true), set_config('role', $2, true)",
			tenantID.String(), AppRole)
		return err
	}
	// Round up: a sub-millisecond value must not become "0ms", which disables it.
	ms := (lockTimeout + time.Millisecond - 1) / time.Millisecond
	_, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true), set_config('role', $2, true), set_config('lock_timeout', $3, true)",
		tenantID.String(), AppRole, fmt.Sprintf("%dms", ms))
	return err
}

// scopeTenant sets only the transaction-local tenant, keeping the session's
// role — for admin ops (Seed) that must keep owner rights under forced RLS.
func scopeTenant(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) error {
	if tenantID == uuid.Nil {
		return errors.New("store: nil tenant id")
	}
	_, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID.String())
	return err
}

// Migrate applies all pending migrations. It connects as the DSN user (the
// owner), without the AppRole switch — an admin operation. Safe to re-run.
func Migrate(ctx context.Context, databaseURL string) ([]*goose.MigrationResult, error) {
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	p, err := MigrationProvider(db)
	if err != nil {
		return nil, err
	}
	return p.Up(ctx)
}

// MigrationProvider is the one goose configuration for this schema, shared by
// Migrate and the test harness.
func MigrationProvider(db *sql.DB) (*goose.Provider, error) {
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		return nil, fmt.Errorf("goose provider: %w", err)
	}
	return p, nil
}
