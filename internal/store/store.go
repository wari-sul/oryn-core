package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver for Migrate
	"github.com/pressly/goose/v3"

	"github.com/wari-sul/orhis-agent-v2-backend/migrations"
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

// WithTenant scopes tx to tenantID for RLS. The setting is transaction-local,
// so it ends with the transaction and never leaks to the next pool user.
func WithTenant(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) error {
	if tenantID == uuid.Nil {
		return errors.New("store: WithTenant: nil tenant id")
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
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		return nil, fmt.Errorf("goose provider: %w", err)
	}
	return p.Up(ctx)
}
