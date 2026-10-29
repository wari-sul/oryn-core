package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

// catalog_lookup — §7.2: request {query_type, sku?, text?}; response
// {found, product:{id,title,specs}, variants:[{id,sku,attrs,price,sale_price}]}.
//
// A text search matches up to 5 products; when more than one matches, the
// response carries the best match (title order) as product/variants plus an
// ADDITIVE products key (the ids and titles of all matches) so the agent can
// still name the alternatives. The response adds no other keys. NOT-found
// keeps only {found:false}.
//
// On a found product the price snapshot (A3-6) is merged into
// conversations.state as price_snapshot = {variant_id: {price, sale_price}}
// for every returned variant; order_commit reads its prices from exactly
// there — never from a request. The same moment also persists
// conversations.state.catalog_variants = [{id, sku, attrs}] (T9): the
// orchestrator's variant-answer heuristic matches the customer's message
// against these SKUs/attrs and narrows the snapshot when the customer picks
// one ("blue M") without a further SKU lookup.
func catalogLookup(ctx context.Context, tx pgx.Tx, tenantID, convID uuid.UUID, args json.RawMessage) (string, error) {
	var a struct {
		QueryType string `json:"query_type"`
		SKU       string `json:"sku"`
		Text      string `json:"text"`
	}
	if err := decodeArgs(ToolCatalogLookup, args, &a); err != nil {
		return "", err
	}

	q := db.New(tx)
	out := catalogResult{Variants: []catalogVariant{}}
	switch a.QueryType {
	case "sku":
		if a.SKU == "" {
			return "", fmt.Errorf(`tools: catalog_lookup: query_type "sku" needs a sku`)
		}
		row, err := q.GetVariantWithProductBySKU(ctx, db.GetVariantWithProductBySKUParams{TenantID: tenantID, Sku: a.SKU})
		if errors.Is(err, pgx.ErrNoRows) {
			return marshalCatalog(out), nil
		}
		if err != nil {
			return "", fmt.Errorf("tools: catalog_lookup: %w", err)
		}
		v, err := variantOut(row.VariantID, row.Sku, row.Attrs, row.Price, row.SalePrice)
		if err != nil {
			return "", err
		}
		out.Found = true
		out.Product = &catalogProduct{ID: row.ProductID.String(), Title: row.ProductTitle, Specs: json.RawMessage(row.ProductSpecs)}
		out.Variants = []catalogVariant{v}
	case "text":
		if a.Text == "" {
			return "", fmt.Errorf(`tools: catalog_lookup: query_type "text" needs text`)
		}
		products, err := q.FindProductsByTitle(ctx, db.FindProductsByTitleParams{TenantID: tenantID, SearchText: a.Text})
		if err != nil {
			return "", fmt.Errorf("tools: catalog_lookup: %w", err)
		}
		if len(products) == 0 {
			return marshalCatalog(out), nil
		}
		first := products[0]
		variants, err := q.ListVariantsByProduct(ctx, db.ListVariantsByProductParams{TenantID: tenantID, ProductID: first.ID})
		if err != nil {
			return "", fmt.Errorf("tools: catalog_lookup: %w", err)
		}
		out.Found = true
		out.Product = &catalogProduct{ID: first.ID.String(), Title: first.Title, Specs: json.RawMessage(first.Specs)}
		for _, v := range variants {
			vo, err := variantOut(v.VariantID, v.Sku, v.Attrs, v.Price, v.SalePrice)
			if err != nil {
				return "", err
			}
			out.Variants = append(out.Variants, vo)
		}
		if len(products) > 1 {
			matches := make([]catalogMatch, 0, len(products)-1)
			for _, p := range products[1:] { // the best match is product above
				matches = append(matches, catalogMatch{ID: p.ID.String(), Title: p.Title})
			}
			out.Products = matches
		}
	default:
		return "", fmt.Errorf(`tools: catalog_lookup: query_type %q is not "sku" or "text"`, a.QueryType)
	}

	if err := persistSnapshot(ctx, tx, tenantID, convID, out.Variants); err != nil {
		return "", err
	}
	return marshalCatalog(out), nil
}

// persistSnapshot merges the A3-6 price snapshot for the returned variants
// into conversations.state (merge, never replace — other state keys survive),
// and persists the matching catalog_variants list (id, sku, attrs) the
// orchestrator's variant heuristic matches against (T9).
func persistSnapshot(ctx context.Context, tx pgx.Tx, tenantID, convID uuid.UUID, variants []catalogVariant) error {
	if len(variants) == 0 {
		return nil
	}
	snap := snapshotType{}
	listed := make([]catalogVariantRef, 0, len(variants))
	for _, v := range variants {
		snap[v.ID] = priceEntry{Price: v.Price, SalePrice: v.SalePrice}
		listed = append(listed, catalogVariantRef{ID: v.ID, SKU: v.SKU, Attrs: json.RawMessage(v.Attrs)})
	}
	if err := mergeStateKey(ctx, tx, tenantID, convID, "price_snapshot", snap); err != nil {
		return err
	}
	return mergeStateKey(ctx, tx, tenantID, convID, "catalog_variants", listed)
}

// catalogVariantRef is one conversations.state.catalog_variants entry — the
// matching data (id, sku, attrs) the orchestrator's variant-answer heuristic
// reads; prices stay in the A3-6 snapshot (the only price source).
type catalogVariantRef struct {
	ID    string          `json:"id"`
	SKU   string          `json:"sku"`
	Attrs json.RawMessage `json:"attrs,omitempty"`
}

// catalog_product / catalogVariant are the §7.2 response shapes.
type catalogProduct struct {
	ID    string          `json:"id"`
	Title string          `json:"title"`
	Specs json.RawMessage `json:"specs"`
}

type catalogVariant struct {
	ID        string          `json:"id"`
	SKU       string          `json:"sku"`
	Attrs     json.RawMessage `json:"attrs"`
	Price     float64         `json:"price"`
	SalePrice *float64        `json:"sale_price,omitempty"`
}

// catalogMatch is the ADDITIVE products-entry shape for a multi-match text
// search (the best match itself stays in product/variants).
type catalogMatch struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type catalogResult struct {
	Found    bool             `json:"found"`
	Product  *catalogProduct  `json:"product,omitempty"`
	Variants []catalogVariant `json:"variants"`
	Products []catalogMatch   `json:"products,omitempty"`
}

// variantOut maps a variants row to the response shape (attrs and specs pass
// through as JSON documents; prices become numbers).
func variantOut(id uuid.UUID, sku string, attrs []byte, price, salePrice pgtype.Numeric) (catalogVariant, error) {
	p, err := numFloat(price)
	if err != nil {
		return catalogVariant{}, fmt.Errorf("tools: catalog_lookup: bad price: %w", err)
	}
	out := catalogVariant{ID: id.String(), SKU: sku, Attrs: json.RawMessage(attrs), Price: p}
	if salePrice.Valid {
		sp, err := numFloat(salePrice)
		if err != nil {
			return catalogVariant{}, fmt.Errorf("tools: catalog_lookup: bad sale price: %w", err)
		}
		out.SalePrice = &sp
	}
	return out, nil
}

func marshalCatalog(out catalogResult) string {
	b, err := json.Marshal(out)
	if err != nil {
		return `{"found":false,"variants":[]}` // unreachable with plain JSON types
	}
	return string(b)
}

// stock_check — §7.2: request {variant_id}; response {qty_available}. The
// live count from stock_levels; a missing row means 0.
func stockCheck(ctx context.Context, tx pgx.Tx, tenantID, _ uuid.UUID, args json.RawMessage) (string, error) {
	var a struct {
		VariantID string `json:"variant_id"`
	}
	if err := decodeArgs(ToolStockCheck, args, &a); err != nil {
		return "", err
	}
	vid, err := uuid.Parse(a.VariantID)
	if err != nil {
		return "", fmt.Errorf("tools: stock_check: variant_id %q is not a uuid", a.VariantID)
	}
	qty := int32(0)
	row, rowErr := db.New(tx).GetStockQty(ctx, db.GetStockQtyParams{TenantID: tenantID, VariantID: vid})
	switch {
	case errors.Is(rowErr, pgx.ErrNoRows):
		// No stock row: the variant is out of stock by definition.
	case rowErr != nil:
		return "", fmt.Errorf("tools: stock_check: %w", rowErr)
	default:
		qty = row
	}
	b, _ := json.Marshal(map[string]any{"qty_available": qty})
	return string(b), nil
}
