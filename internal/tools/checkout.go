package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agentcfg"
)

// checkoutCollect is the §7.4 code-enforced config in tool form:
// the accepted payment methods, the qty cap, the required fields and the
// quoted total come from the conversation's pinned agent config — the LLM
// never decides commerce rules (§4 rule 5). The quote is computed
// SERVER-SIDE from the A3-6 price snapshot (a failed collect clears it) and
// persisted into conversations.state.quote, so totals the agent states come
// from a tool result.
//
// Request (§7.2): {name, phone, address, qty, payment_method}
// Response: {ok, errors[], quote?} — currency is the constant BDT.

// bdPhoneOK is §7.2's Bangladeshi mobile validation: 01[3-9] + 8 digits.
var bdPhoneOK = regexp.MustCompile(`^01[3-9]\d{8}$`).MatchString

// checkoutQuote is the §7.2 quote shape (additive v1.6): computed server-side
// and persisted as conversations.state.quote — T9 stores the latest one and a
// failed collect clears it.
type checkoutQuote struct {
	Currency            string  `json:"currency"`
	UnitPrice           float64 `json:"unit_price"`
	Qty                 int     `json:"qty"`
	Subtotal            float64 `json:"subtotal"`
	DeliveryCharge      float64 `json:"delivery_charge"`
	Total               float64 `json:"total"`
	PrepayAmount        float64 `json:"prepay_amount"`
	PaymentInstructions string  `json:"payment_instructions"`
}

type checkoutResult struct {
	OK     bool           `json:"ok"`
	Errors []string       `json:"errors"`
	Quote  *checkoutQuote `json:"quote,omitempty"`
}

// checkoutArgs is §7.2's checkout_collect request shape.
type checkoutArgs struct {
	Name          string `json:"name"`
	Phone         string `json:"phone"`
	Address       string `json:"address"`
	Qty           int    `json:"qty"`
	PaymentMethod string `json:"payment_method"`
}

func checkoutCollect(ctx context.Context, tx pgx.Tx, tenantID, convID uuid.UUID, args json.RawMessage) (string, error) {
	var a checkoutArgs
	if err := decodeArgs(ToolCheckoutCollect, args, &a); err != nil {
		return "", err
	}

	state, err := readState(ctx, tx, tenantID, convID)
	if err != nil {
		return "", err
	}
	version, _ := stateVersion(state)
	cfg, err := agentcfg.Load(ctx, tx, tenantID, version)
	if err != nil {
		return "", fmt.Errorf("tools: checkout_collect: load pinned config: %w", err)
	}

	// The validation errors, one per problem (§7.2: errors[] names each one).
	var errs []string
	if !bdPhoneOK(a.Phone) {
		errs = append(errs, "phone must be a Bangladeshi mobile number (01[3-9] + 8 digits, e.g. 01712345678)")
	}
	maxQty := cfg.Commerce.MaxQtyPerOrder
	if a.Qty < 1 || a.Qty > maxQty {
		errs = append(errs, fmt.Sprintf("qty must be between 1 and %d", maxQty))
	}
	method := -1
	for i, pm := range cfg.Commerce.PaymentMethods {
		if pm.Method == a.PaymentMethod {
			method = i
			break
		}
	}
	if method < 0 {
		errs = append(errs, fmt.Sprintf("payment method %q is not one this store accepts", a.PaymentMethod))
	}
	for _, rf := range cfg.Commerce.RequiredFields {
		if checkoutFieldEmpty(rf, a) {
			errs = append(errs, fmt.Sprintf("%s is required", rf))
		}
	}

	// The single-variant rule: the quote needs a variant, and §7.2's request
	// carries none — so exactly one price-snapshot variant must be pinned by
	// an earlier catalog_lookup (A3-6). Zero or several → the size question
	// must be answered first.
	snapshot := readSnapshot(state, "price_snapshot")
	unit := 0.0
	if len(snapshot) != 1 {
		errs = append(errs, "variant not selected — confirm size first")
	} else {
		for _, e := range snapshot {
			unit = saleUnit(e.Price, e.SalePrice)
		}
	}

	if len(errs) > 0 {
		// FAILED collect: the stored quote is cleared — a stale total must
		// never stay around as a guardrail source (§8 T9 / §7.4).
		if err := clearStateKey(ctx, tx, tenantID, convID, "quote"); err != nil {
			return "", err
		}
		return marshalCheckout(checkoutResult{OK: false, Errors: errs}), nil
	}

	// The quote, computed server-side (§7.2 v1.6):
	// unit from the snapshot, the flat delivery charge from the pinned
	// config, prepay per the chosen method's rule.
	delivery := round2(float64(cfg.Commerce.DeliveryCharge.Flat))
	subtotal := round2(float64(a.Qty) * unit)
	total := round2(subtotal + delivery)
	prepay := 0.0
	switch cfg.Commerce.PaymentMethods[method].Prepay {
	case "delivery_charge":
		prepay = delivery
	case "full":
		prepay = total
	default: // "none" (validated enum)
		prepay = 0
	}
	quote := checkoutQuote{
		Currency:            CurrencyBDT,
		UnitPrice:           unit,
		Qty:                 a.Qty,
		Subtotal:            subtotal,
		DeliveryCharge:      delivery,
		Total:               total,
		PrepayAmount:        prepay,
		PaymentInstructions: cfg.Commerce.PaymentMethods[method].Instructions,
	}

	if err := mergeStateKey(ctx, tx, tenantID, convID, "quote", quote); err != nil {
		return "", err
	}
	return marshalCheckout(checkoutResult{OK: true, Errors: []string{}, Quote: &quote}), nil
}

// marshalCheckout encodes the result; plain JSON types make this unreachable,
// but the error path is an error string, not a panic.
func marshalCheckout(res checkoutResult) string {
	b, err := json.Marshal(res)
	if err != nil {
		return `{"ok":false,"errors":["internal"]}`
	}
	return string(b)
}

// checkoutFieldEmpty reports whether a §7.4 required field arrived empty
// (required_fields is a subset of the contract's name/phone/address and, per
// §7.4 validation, must include phone and address).
func checkoutFieldEmpty(rf string, a checkoutArgs) bool {
	switch rf {
	case "name":
		return a.Name == ""
	case "phone":
		return a.Phone == ""
	case "address":
		return a.Address == ""
	default:
		return false
	}
}
