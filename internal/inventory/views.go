package inventory

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

// VariantView is one variant with its live stock for the product list.
type VariantView struct {
	ID        uuid.UUID
	ProductID uuid.UUID
	SKU       string
	Attrs     []byte
	Price     *float64
	SalePrice *float64
	Window    *SaleWindow
	Qty       int
}

// ProductView is one product with its variants embedded (§8 T16: the list
// returns products with their variants embedded — one product query plus one
// variant query, composed here, not N+1).
type ProductView struct {
	ID          uuid.UUID
	Title       string
	Description string
	Specs       []byte
	Variants    []VariantView
}

// ListCatalog returns every product of the tenant with its variants and live
// stock, in the caller's (scoped) tx. A tenant path that finds nothing yields
// an empty (non-nil) list — the 404 rule applies to single-row reads, not to
// the tenant itself (an unknown tenant is 404 via the probe in the config
// endpoints' style; here the list itself is the probe's shape).
func ListCatalog(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) ([]ProductView, error) {
	q := db.New(tx)
	products, err := q.ListProducts(ctx, tenant)
	if err != nil {
		return nil, err
	}
	withStock, err := q.ListVariantsWithStock(ctx, tenant)
	if err != nil {
		return nil, err
	}
	byProduct := map[uuid.UUID][]VariantView{}
	for _, v := range withStock {
		price, err := numToFloat(v.Price)
		if err != nil {
			return nil, err
		}
		sale, err := numToFloat(v.SalePrice)
		if err != nil {
			return nil, err
		}
		byProduct[v.ProductID] = append(byProduct[v.ProductID], VariantView{
			ID: v.ID, ProductID: v.ProductID, SKU: v.Sku, Attrs: v.Attrs,
			Price: price, SalePrice: sale, Window: rangeToWindow(v.SaleWindow),
			Qty: int(v.Qty),
		})
	}
	out := make([]ProductView, 0, len(products))
	for _, p := range products {
		desc := ""
		if p.Description.Valid {
			desc = p.Description.String
		}
		variants := byProduct[p.ID]
		if variants == nil {
			variants = []VariantView{}
		}
		out = append(out, ProductView{
			ID: p.ID, Title: p.Title, Description: desc, Specs: p.Specs,
			Variants: variants,
		})
	}
	return out, nil
}
