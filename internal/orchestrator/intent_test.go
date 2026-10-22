package orchestrator

import (
	"encoding/json"
	"testing"
)

// Unit tests for the T9 classifier and turn-event transducer (intent.go).
// No database: these decide NOTHING about commerce state — a mis-classified
// message either maps to no event or to an event the machine refuses, so the
// unit bar here is the mapping's own shape (BUILD-PLAN §8 T9).

func TestClassifyStatusAffirmDeny(t *testing.T) {
	cases := []struct {
		text                 string
		status, affirm, deny bool
	}{
		// Status (Flow B).
		{"amar order er khobor", true, false, false},
		{"amar order ta kothay?", true, false, false},
		{"where is my order", true, false, false},
		{"kothay", true, false, false},
		{"এই কোথায়", true, false, false},
		// Affirm.
		{"confirm koren", false, true, false},
		{"yes thik ache", false, true, false},
		{"order kore dao", false, true, false},
		{"hae kinbo", false, true, false},
		{"হ্যাঁ", false, true, false},
		// Deny.
		{"na", false, false, true},
		{"hobe na", false, false, true},
		{"cancel kore dao", false, false, true},
		{"nage hobe", false, false, true},
		// Neutral.
		{"panjabi ache ki jante chan?", false, false, false},
		{"আমার অর্ডার", false, false, false},
	}
	for _, c := range cases {
		got := Classify(c.text)
		if got.Status != c.status || got.Affirm != c.affirm || got.Deny != c.deny {
			t.Errorf("Classify(%q) = %+v, want status=%v affirm=%v deny=%v", c.text, got, c.status, c.affirm, c.deny)
		}
	}
}

func TestHandoverKeyword(t *testing.T) {
	keywords := []string{"manager", "human", "complaint"}
	cases := []struct {
		text  string
		match bool
	}{
		{"manager er sathe kotha bolbo", true},
		{"HUMAN please", true},
		{"this is a complaint na", true},
		{"ekta complaint diyechhilam", true},
		{"manag er sathe kotha bolbo", false}, // token boundary: not "manager"
		{"kinbo", false},
		{"", false},
	}
	for _, c := range cases {
		if got := HandoverKeyword(c.text, keywords); got != c.match {
			t.Errorf("HandoverKeyword(%q) = %v, want %v", c.text, got, c.match)
		}
	}
	// Blank keywords never match.
	if HandoverKeyword("human", []string{"", "  "}) {
		t.Error("blank keywords matched")
	}
}

func TestMatchVariant(t *testing.T) {
	list := catalogVariants{
		{ID: "v-m", SKU: "PJB-BLU-M", Attrs: json.RawMessage(`{"color":"blue","size":"M"}`)},
		{ID: "v-l", SKU: "PJB-BLU-L", Attrs: json.RawMessage(`{"color":"blue","size":"L"}`)},
	}
	// The SKU names exactly one variant.
	if id, ok := matchVariant("PJB-BLU-M take kinbo", list); !ok || id != "v-m" {
		t.Errorf("sku match = (%q, %v), want v-m", id, ok)
	}
	// Every attr token names exactly one variant.
	if id, ok := matchVariant("blue M ta ache?", list); !ok || id != "v-m" {
		t.Errorf("attr match = (%q, %v), want v-m", id, ok)
	}
	// Ambiguous: neither attr set is named fully → none.
	if _, ok := matchVariant("blue er dam koto", list); ok {
		t.Error("ambiguous attr-only message matched a variant")
	}
	// Empty list.
	if _, ok := matchVariant("PJB-BLU-M", nil); ok {
		t.Error("matched against an empty list")
	}
}

// call builds one parsed tool call for the resolver the way parseTurnCalls
// leaves it after the tool's JSON result.
func call(name, result string) turnCall {
	tc := turnCall{name: name}
	var m map[string]any
	if err := json.Unmarshal([]byte(result), &m); err == nil {
		if b, ok := m["found"].(bool); ok {
			tc.found = b
		}
		if q, ok := m["qty_available"].(float64); ok {
			tc.qty, tc.hasQty = int(q), true
		}
		if b, ok := m["ok"].(bool); ok {
			tc.ok, tc.hasOK = b, true
		}
	}
	return tc
}

func TestResolveTurnEventsPerState(t *testing.T) {
	// new: greeted FIRST, then the same turn's results keep resolving — a
	// provider turn that greets and answers advances honestly in one go.
	evs, cursor, hit := resolveTurnEvents(StateNew, nil, "ki khawy", nil)
	if len(evs) != 1 || evs[0] != EventGreeted || cursor != StateGreeting || hit != "" {
		t.Errorf("new, no calls = %v → %s, want [greeted]", evs, cursor)
	}
	evs, cursor, _ = resolveTurnEvents(StateNew, []turnCall{call("catalog_lookup", `{"found":true}`)}, "kono panjabi ache?", nil)
	if len(evs) != 2 || evs[0] != EventGreeted || evs[1] != EventProductFound || cursor != StateProductLookup {
		t.Errorf("new+lookup = %v → %s, want greeted+product_found", evs, cursor)
	}

	// greeting: found → product_found.
	evs, cursor, _ = resolveTurnEvents(StateGreeting, []turnCall{call("catalog_lookup", `{"found":true}`)}, "ki dam", nil)
	if len(evs) != 1 || evs[0] != EventProductFound || cursor != StateProductLookup {
		t.Errorf("greeting+found = %v → %s, want [product_found]", evs, cursor)
	}

	// greeting + a variant answer in the same message: product_found THEN
	// variant_selected (the catalog was resolved by an earlier turn).
	list := catalogVariants{{ID: "v-m", SKU: "PJB-BLU-M"}}
	evs, cursor, hit = resolveTurnEvents(StateGreeting, nil, "PJB-BLU-M kinbo", list)
	if len(evs) != 2 || evs[0] != EventProductFound || evs[1] != EventVariantSelected || cursor != StateVariantSelect || hit != "v-m" {
		t.Errorf("greeting+variant answer = %v → %s (hit %q), want found+selected", evs, cursor, hit)
	}

	// new + lookup + the message naming the SKU: the whole main-path hop.
	list0 := catalogVariants{{ID: "v-m", SKU: "PJB-BLU-M"}}
	evs, cursor, hit = resolveTurnEvents(StateNew, []turnCall{call("catalog_lookup", `{"found":true}`)}, "PJB-BLU-M kinbo", list0)
	if len(evs) != 3 || evs[0] != EventGreeted || evs[1] != EventProductFound || evs[2] != EventVariantSelected || cursor != StateVariantSelect || hit != "v-m" {
		t.Errorf("new full chain = %v → %s (hit %q), want greeted→found→selected", evs, cursor, hit)
	}

	// product_lookup: found → variant_selected.
	evs, cursor, _ = resolveTurnEvents(StateProductLookup, []turnCall{call("catalog_lookup", `{"found":true}`)}, "M ta", nil)
	if len(evs) != 1 || evs[0] != EventVariantSelected || cursor != StateVariantSelect {
		t.Errorf("product_lookup+found = %v → %s, want [variant_selected]", evs, cursor)
	}

	// product_lookup: found IN THIS SAME TURN + the message naming the SKU →
	// variant_selected right behind the product_found.
	evs, cursor, hit = resolveTurnEvents(StateGreeting, []turnCall{call("catalog_lookup", `{"found":true}`)}, "PJB-BLU-M kinbo", list)
	if len(evs) != 2 || evs[0] != EventProductFound || evs[1] != EventVariantSelected || cursor != StateVariantSelect || hit != "v-m" {
		t.Errorf("same-turn found+manual pick = %v → %s (hit %q)", evs, cursor, hit)
	}

	// variant_select + qty > 0 → in_stock; qty 0 → out_of_stock.
	evs, cursor, _ = resolveTurnEvents(StateVariantSelect, []turnCall{call("stock_check", `{"qty_available":20}`)}, "", nil)
	if len(evs) != 1 || evs[0] != EventInStock || cursor != StateAvailability {
		t.Errorf("variant_select+qty = %v → %s, want [in_stock]", evs, cursor)
	}
	evs, cursor, _ = resolveTurnEvents(StateVariantSelect, []turnCall{call("stock_check", `{"qty_available":0}`)}, "", nil)
	if len(evs) != 1 || evs[0] != EventOutOfStock || cursor != StateSoldOut {
		t.Errorf("variant_select+zero = %v → %s, want [out_of_stock]", evs, cursor)
	}

	// variant_select + checkout_collect(ok): the quote answers variant AND
	// stock in one turn.
	collect := `{"ok":true,"quote":{"total":1350}}`
	evs, cursor, _ = resolveTurnEvents(StateVariantSelect, []turnCall{call("checkout_collect", collect)}, "", nil)
	if len(evs) != 2 || evs[0] != EventInStock || evs[1] != EventCheckoutCollected || cursor != StateCheckoutCollect {
		t.Errorf("variant_select+collect = %v → %s, want in_stock+checkout_collected", evs, cursor)
	}

	// availability + checkout_collect(ok) → checkout_collected only.
	evs, cursor, _ = resolveTurnEvents(StateAvailability, []turnCall{call("checkout_collect", collect)}, "", nil)
	if len(evs) != 1 || evs[0] != EventCheckoutCollected || cursor != StateCheckoutCollect {
		t.Errorf("availability+collect = %v → %s, want [checkout_collected]", evs, cursor)
	}

	// A failed checkout_collect maps to nothing.
	evs, cursor, _ = resolveTurnEvents(StateAvailability, []turnCall{call("checkout_collect", `{"ok":false,"errors":["phone must be a Bangladeshi mobile number"]}`)}, "", nil)
	if len(evs) != 0 || cursor != StateAvailability {
		t.Errorf("failed collect = %v → %s, want no event", evs, cursor)
	}

	// Nothing at all → no events (the reply stands alone).
	evs, cursor, _ = resolveTurnEvents(StateProductLookup, nil, "ar ki ache", nil)
	if len(evs) != 0 || cursor != StateProductLookup {
		t.Errorf("no calls = %v → %s, want no event", evs, cursor)
	}
}

func TestCommitReady(t *testing.T) {
	if commitReady(map[string]any{}) {
		t.Error("empty state is commit-ready")
	}
	if commitReady(map[string]any{"quote": map[string]any{}}) {
		t.Error("no contact is commit-ready")
	}
	if commitReady(map[string]any{"quote": map[string]any{}, "contact": map[string]any{}, "price_snapshot": map[string]any{}}) {
		t.Error("an empty snapshot is commit-ready")
	}
	if !commitReady(map[string]any{
		"quote":          map[string]any{"total": 1350.0},
		"contact":        map[string]any{"phone": "017"},
		"price_snapshot": map[string]any{"a0000000-0000-4000-8000-000000000e01": map[string]any{"sale_price": 1290.0}},
	}) {
		t.Error("quote + contact + exactly one snapshot variant should be commit-ready")
	}
	if commitReady(map[string]any{
		"quote":   map[string]any{},
		"contact": map[string]any{},
		"price_snapshot": map[string]any{
			"a0000000-0000-4000-8000-000000000e01": map[string]any{},
			"a0000000-0000-4000-8000-000000000e02": map[string]any{},
		},
	}) {
		t.Error("two snapshot variants should stay ambiguous")
	}
}
