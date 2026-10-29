package agentcfg

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

// ErrConflict is returned when Save's optimistic check fails: another save
// moved the active version before this one. The caller's transaction must roll
// back — Save may have inserted its history row before the check.
var ErrConflict = errors.New("agentcfg: config version conflict")

// Load reads config at version from tenant_config_versions, strict-decoding
// the stored document. version 0 means "the tenant's active version"
// (tenant_settings.version). tx must already be scoped with store.WithTenant.
func Load(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, version int) (Config, error) {
	q := db.New(tx)
	if version == 0 {
		active, err := q.GetActiveConfigVersion(ctx, tenantID)
		if errors.Is(err, pgx.ErrNoRows) {
			return Config{}, fmt.Errorf("agentcfg: tenant %s has no settings row (not seeded?): %w", tenantID, pgx.ErrNoRows)
		}
		if err != nil {
			return Config{}, fmt.Errorf("agentcfg: read active config version: %w", err)
		}
		if active < 1 {
			return Config{}, fmt.Errorf("agentcfg: tenant %s has no active config version", tenantID)
		}
		version = int(active)
	}
	row, err := q.GetConfigVersion(ctx, db.GetConfigVersionParams{TenantID: tenantID, Version: int32(version)})
	if errors.Is(err, pgx.ErrNoRows) {
		return Config{}, fmt.Errorf("agentcfg: config version %d for tenant %s not found: %w", version, tenantID, pgx.ErrNoRows)
	}
	if err != nil {
		return Config{}, fmt.Errorf("agentcfg: read config version %d: %w", version, err)
	}
	// Stored documents are written only by Save/seed/migration, so an invalid
	// one is a database-integrity problem, not a validation answer: fail loudly.
	cfg, errs, err := Decode(row.Config)
	if err != nil {
		return Config{}, fmt.Errorf("agentcfg: stored config version %d for tenant %s is unreadable: %w", version, tenantID, err)
	}
	if len(errs) > 0 {
		return Config{}, fmt.Errorf("agentcfg: stored config version %d for tenant %s is invalid: %w", version, tenantID, errs)
	}
	return cfg, nil
}

// Save validates cfg, writes tenant_config_versions row expectedVersion+1 and
// bumps tenant_settings to it, both in the caller's transaction (which must be
// scoped with store.WithTenant and rolled back on error — the insert happens
// before the optimistic update). Returns the new active version.
func Save(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, expectedVersion int, cfg Config, createdBy string) (int, error) {
	if expectedVersion < 0 {
		return 0, fmt.Errorf("agentcfg: negative expected version %d", expectedVersion)
	}
	doc, err := Encode(cfg)
	if err != nil {
		return 0, err
	}
	newVersion := expectedVersion + 1
	q := db.New(tx)
	// Fast conflict check first: the common stale save (another save already
	// landed version expectedVersion+1) otherwise fails on the history row's
	// (tenant, version) PK instead of the optimistic check.
	active, err := q.GetActiveConfigVersion(ctx, tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("agentcfg: tenant %s has no settings row (not seeded?): %w", tenantID, pgx.ErrNoRows)
	}
	if err != nil {
		return 0, fmt.Errorf("agentcfg: read active config version: %w", err)
	}
	if int(active) != expectedVersion {
		return 0, fmt.Errorf("%w: active version is %d, expected %d (tenant %s)", ErrConflict, active, expectedVersion, tenantID)
	}
	if err := q.InsertConfigVersion(ctx, db.InsertConfigVersionParams{
		TenantID: tenantID, Version: int32(newVersion), Config: doc, CreatedBy: createdBy,
	}); err != nil {
		return 0, fmt.Errorf("agentcfg: insert config version %d: %w", newVersion, err)
	}
	tag, err := q.UpdateTenantSettingsVersion(ctx, db.UpdateTenantSettingsVersionParams{
		Config: doc, Version: int32(newVersion), TenantID: tenantID, Version_2: int32(expectedVersion),
	})
	if err != nil {
		return 0, fmt.Errorf("agentcfg: update tenant settings: %w", err)
	}
	if tag == 0 {
		// A save that raced this one between the read and the update moved the
		// active version: nothing this save wrote may stand — the caller's
		// transaction must roll back.
		return 0, fmt.Errorf("%w: expected version %d is no longer the active one for tenant %s", ErrConflict, expectedVersion, tenantID)
	}
	return newVersion, nil
}
