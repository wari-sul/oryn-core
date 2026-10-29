package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agentcfg"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

// Fixture is the seed format of fixtures/catalog_seed.json.
type Fixture struct {
	Tenants []FixtureTenant `json:"tenants"`
}

type FixtureTenant struct {
	ID              uuid.UUID        `json:"id"`
	Name            string           `json:"name"`
	Settings        json.RawMessage  `json:"settings"`
	ChannelAccounts []FixtureChannel `json:"channel_accounts"`
	Products        []FixtureProduct `json:"products"`
}

type FixtureChannel struct {
	ID         uuid.UUID `json:"id"`
	Channel    string    `json:"channel"`
	ExternalID string    `json:"external_id"`
	SecretRef  string    `json:"secret_ref"`
}

type FixtureProduct struct {
	ID          uuid.UUID        `json:"id"`
	Title       string           `json:"title"`
	Description string           `json:"description"`
	Specs       json.RawMessage  `json:"specs"`
	Variants    []FixtureVariant `json:"variants"`
}

type FixtureVariant struct {
	ID        uuid.UUID       `json:"id"`
	SKU       string          `json:"sku"`
	Attrs     json.RawMessage `json:"attrs"`
	Price     string          `json:"price"`
	SalePrice string          `json:"sale_price,omitempty"`
	Stock     int32           `json:"stock"`
}

// ParseFixture decodes a seed fixture (e.g. fixtures.CatalogSeed).
func ParseFixture(b []byte) (Fixture, error) {
	var f Fixture
	if err := json.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("parse fixture: %w", err)
	}
	return f, nil
}

// Seed bootstraps the fixture's tenants and catalogs. It runs on an owner
// connection (admin op: the app role cannot create tenants), one transaction
// per tenant with the tenant scope set (owner role kept) so it also works under
// forced RLS for a non-superuser owner. Fixed ids + ON CONFLICT DO NOTHING make it idempotent;
// the opening stock movement is written only when the stock row is new.
func Seed(ctx context.Context, conn *pgx.Conn, f Fixture) error {
	for _, t := range f.Tenants {
		if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			return seedTenant(ctx, tx, t)
		}); err != nil {
			return fmt.Errorf("seed tenant %s: %w", t.Name, err)
		}
	}
	return nil
}

// seedConfigVersion is the version the seed writes (tenant_settings.version
// defaults to 1; §7.4 — the seed ships one default config per tenant).
const seedConfigVersion = 1

func seedTenant(ctx context.Context, tx pgx.Tx, t FixtureTenant) error {
	if err := scopeTenant(ctx, tx, t.ID); err != nil {
		return err
	}
	q := db.New(tx)
	if err := q.SeedTenant(ctx, db.SeedTenantParams{ID: t.ID, Name: t.Name}); err != nil {
		return err
	}
	// The seed writes the v1 agent config (§7.4): strict-decode the fixture's
	// document (a hand-edited fixture must not reach the database invalid) and
	// store the normalized form in tenant_settings plus the matching
	// tenant_config_versions history row — both idempotent.
	cfg := agentcfg.DefaultConfig()
	if raw := jsonOrEmpty(t.Settings); len(raw) > 2 {
		var errs agentcfg.ValidationErrors
		var err error
		cfg, errs, err = agentcfg.Decode(raw)
		if err != nil {
			return fmt.Errorf("seed tenant %s settings: %w", t.Name, err)
		}
		if len(errs) > 0 {
			return fmt.Errorf("seed tenant %s settings: %w", t.Name, errs)
		}
	}
	doc, err := agentcfg.Encode(cfg)
	if err != nil {
		return err
	}
	if err := q.SeedTenantSettings(ctx, db.SeedTenantSettingsParams{TenantID: t.ID, Config: doc}); err != nil {
		return err
	}
	if err := q.SeedConfigVersion(ctx, db.SeedConfigVersionParams{
		TenantID: t.ID, Version: seedConfigVersion, Config: doc, CreatedBy: "seed",
	}); err != nil {
		return err
	}
	for _, c := range t.ChannelAccounts {
		if err := q.SeedChannelAccount(ctx, db.SeedChannelAccountParams{
			ID: c.ID, TenantID: t.ID, Channel: c.Channel, ExternalID: c.ExternalID, SecretRef: c.SecretRef,
		}); err != nil {
			return err
		}
	}
	for _, p := range t.Products {
		if err := q.SeedProduct(ctx, db.SeedProductParams{
			ID: p.ID, TenantID: t.ID, Title: p.Title,
			Description: pgtype.Text{String: p.Description, Valid: p.Description != ""},
			Specs:       jsonOrEmpty(p.Specs),
		}); err != nil {
			return err
		}
		for _, v := range p.Variants {
			if err := seedVariant(ctx, q, t.ID, p.ID, v); err != nil {
				return fmt.Errorf("variant %s: %w", v.SKU, err)
			}
		}
	}
	return nil
}

func seedVariant(ctx context.Context, q *db.Queries, tenantID, productID uuid.UUID, v FixtureVariant) error {
	var price, salePrice pgtype.Numeric
	if err := price.Scan(v.Price); err != nil {
		return fmt.Errorf("price: %w", err)
	}
	if v.SalePrice != "" {
		if err := salePrice.Scan(v.SalePrice); err != nil {
			return fmt.Errorf("sale_price: %w", err)
		}
	}
	if err := q.SeedVariant(ctx, db.SeedVariantParams{
		ID: v.ID, TenantID: tenantID, ProductID: productID, Sku: v.SKU,
		Attrs: jsonOrEmpty(v.Attrs), Price: price, SalePrice: salePrice,
	}); err != nil {
		return err
	}
	inserted, err := q.SeedStockLevel(ctx, db.SeedStockLevelParams{VariantID: v.ID, TenantID: tenantID, Qty: v.Stock})
	if err != nil || inserted == 0 {
		return err
	}
	return q.InsertStockMovement(ctx, db.InsertStockMovementParams{
		TenantID: tenantID, VariantID: v.ID, Delta: v.Stock, Reason: "seed",
	})
}

func jsonOrEmpty(m json.RawMessage) []byte {
	if len(m) == 0 {
		return []byte("{}")
	}
	return m
}
