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

// TestMatchVariantSpecificitySKUAndDigits pins issue #64: a match is
// dropped only when another candidate strictly subsumes its evidence
// (attr token superset, contained SKU span, or cross-evidence subset);
// the SKU path matches whole token runs (not a raw substring); and Bangla
// digits are normalised to ASCII on both sides. Every case that cannot
// be decided uniquely must stay ambiguous (no match → LLM turn).
func TestMatchVariantSpecificitySKUAndDigits(t *testing.T) {
	blueList := catalogVariants{
		{ID: "v-m", SKU: "PJB-BLU-M", Attrs: json.RawMessage(`{"color":"blue","size":"M"}`)},
		{ID: "v-l", SKU: "PJB-BLU-L", Attrs: json.RawMessage(`{"color":"blue","size":"L"}`)},
	}
	// "white" is a subset of "off-white" at token level, so off-white's
	// tokens are a superset of white's for the same size.
	offWhiteList := catalogVariants{
		{ID: "v-white", SKU: "TEE-WHT-XL", Attrs: json.RawMessage(`{"color":"white","size":"XL"}`)},
		{ID: "v-off", SKU: "TEE-OFF-XL", Attrs: json.RawMessage(`{"color":"off-white","size":"XL"}`)},
	}
	offWhiteReversed := catalogVariants{offWhiteList[1], offWhiteList[0]}
	tieList := catalogVariants{
		{ID: "v-a", SKU: "A-1", Attrs: json.RawMessage(`{"color":"blue","size":"M"}`)},
		{ID: "v-b", SKU: "B-1", Attrs: json.RawMessage(`{"color":"cotton","size":"M"}`)},
	}
	sbList := catalogVariants{
		{ID: "v-sb1", SKU: "SB-1"},
		{ID: "v-sb12", SKU: "SB-12"},
	}
	shortLongSKUList := catalogVariants{
		{ID: "v-blu", SKU: "BLU-M"},
		{ID: "v-pjb", SKU: "PJB-BLU-M"},
	}
	digitList := catalogVariants{
		{ID: "v42", SKU: "SZ-42", Attrs: json.RawMessage(`{"size":"42","color":"লাল"}`)},
		{ID: "v43", SKU: "SZ-43", Attrs: json.RawMessage(`{"size":"43","color":"লাল"}`)},
	}
	digitAttrList := catalogVariants{
		{ID: "v42", SKU: "SZ-42", Attrs: json.RawMessage(`{"size":"৪২","color":"লাল"}`)},
	}
	// Attrs-named SKU: "WHITE-XL" tokenises to the run [white xl], which
	// occurs inside "off-white XL" — the off-white attr match must still
	// subsume white's SKU and attr evidence.
	collisionList := catalogVariants{
		{ID: "v-white", SKU: "WHITE-XL", Attrs: json.RawMessage(`{"color":"white","size":"XL"}`)},
		{ID: "v-off", SKU: "OFFWHT-XL", Attrs: json.RawMessage(`{"color":"off-white","size":"XL"}`)},
	}
	disjointSKUList := catalogVariants{
		{ID: "v-pjb", SKU: "PJB-BLU-M"},
		{ID: "v-sz", SKU: "SZ-42"},
	}
	disjointAttrList := catalogVariants{
		{ID: "v-off", Attrs: json.RawMessage(`{"color":"off-white","size":"XL"}`)},
		{ID: "v-blu", Attrs: json.RawMessage(`{"color":"blue","size":"M"}`)},
	}
	// Duplicate attr token across keys counts once: {blue} is a strict
	// subset of {blue,m} and drops; with {blue,m} both ways it ties.
	dupSubsetList := catalogVariants{
		{ID: "v-dup", SKU: "DUP-1", Attrs: json.RawMessage(`{"color":"blue","tag":"blue"}`)},
		{ID: "v-bm", SKU: "BM-1", Attrs: json.RawMessage(`{"color":"blue","size":"M"}`)},
	}
	dupTieList := catalogVariants{
		{ID: "v-dup", SKU: "DUP-1", Attrs: json.RawMessage(`{"color":"blue","tag":"blue","size":"M"}`)},
		{ID: "v-bm", SKU: "BM-1", Attrs: json.RawMessage(`{"color":"blue","size":"M"}`)},
	}
	dashSKUList := catalogVariants{
		{ID: "v-dash", SKU: "---", Attrs: json.RawMessage(`{"color":"blue"}`)},
		{ID: "v-red", SKU: "RED-1", Attrs: json.RawMessage(`{"color":"red"}`)},
	}
	// An incidental {size:"M"} attr match inside a named SKU's tokens
	// drops in favour of the named variant.
	subsetOfSKUList := catalogVariants{
		{ID: "v-m", SKU: "PJB-BLU-M", Attrs: json.RawMessage(`{"color":"blue","size":"M"}`)},
		{ID: "v-size", SKU: "SZ-M", Attrs: json.RawMessage(`{"size":"M"}`)},
	}
	overlapSKUList := catalogVariants{
		{ID: "v-ab", SKU: "A-B"},
		{ID: "v-bc", SKU: "B-C"},
	}
	oneDigitSKUList := catalogVariants{
		{ID: "v-1", SKU: "1"},
		{ID: "v-xl1", SKU: "XL-1"},
	}
	cases := []struct {
		name string
		text string
		list catalogVariants
		want string
		ok   bool
	}{
		// Specificity: both variants fully match "off-white xl"; the one
		// needing more tokens (off-white) is the most specific.
		{"off-white picks off-white", "off-white XL kinbo", offWhiteList, "v-off", true},
		{"off-white picks off-white (reversed list)", "off-white XL kinbo", offWhiteReversed, "v-off", true},
		{"spaced off white picks off-white", "off white xl", offWhiteList, "v-off", true},
		// Without "off", only white fully matches.
		{"white picks white", "white XL kinbo", offWhiteList, "v-white", true},
		// Equal-specificity full matches stay ambiguous.
		{"equal specificity stays ambiguous", "blue M cotton", tieList, "", false},
		// SKU path: whole tokens, so SB-1 does not match inside SB-12.
		{"longer SKU wins over its prefix", "SB-12 kinbo", sbList, "v-sb12", true},
		{"short SKU alone does not match inside longer SKU", "SB-12 kinbo", sbList[:1], "", false},
		{"SKU glued before does not match", "XPJB-BLU-M kinbo", blueList, "", false},
		{"SKU glued after does not match", "PJB-BLU-MX kinbo", blueList, "", false},
		{"spaced SKU token run matches", "pjb blu m kinbo", blueList, "v-m", true},
		{"two SKUs named stay ambiguous", "PJB-BLU-M PJB-BLU-L", blueList, "", false},
		// A short SKU that is a token run inside a longer named SKU loses
		// to the longer (more specific) SKU.
		{"long SKU wins over contained short SKU", "PJB-BLU-M kinbo", shortLongSKUList, "v-pjb", true},
		// Every occurrence must be contained: a separately typed short
		// SKU beside the long one (either order) stays ambiguous.
		{"short SKU named before long SKU stays ambiguous", "BLU-M ar PJB-BLU-M duitai ache?", shortLongSKUList, "", false},
		{"short SKU named after long SKU stays ambiguous", "PJB-BLU-M ar BLU-M duitai ache?", shortLongSKUList, "", false},
		{"long SKU named twice still wins", "PJB-BLU-M ar PJB-BLU-M", shortLongSKUList, "v-pjb", true},
		{"single-token SKU named after longer SKU stays ambiguous", "XL-1 ar 1 duitai ache?", oneDigitSKUList, "", false},
		// One variant named by SKU, another by full attrs: neither
		// subsumes the other, so it stays ambiguous (as on main).
		{"SKU of one variant vs attrs of another stays ambiguous", "PJB-BLU-M blue L", blueList, "", false},
		// The same variant matching by SKU and by attrs is one candidate.
		{"same variant by SKU and attrs", "blue M PJB-BLU-M", blueList, "v-m", true},
		// Attrs-named SKU: WHITE-XL's run sits inside the off-white attr
		// tokens, so off-white subsumes white's SKU + attr evidence.
		{"attrs-named SKU loses to subsuming attrs", "off-white XL kinbo", collisionList, "v-off", true},
		// But a separately typed WHITE-XL is not entirely consumed by one
		// off/white/xl attr match (white and xl instances remain), so
		// white's SKU evidence survives and it stays ambiguous.
		{"separately typed SKU survives subsuming attrs", "WHITE-XL ar off-white XL", collisionList, "", false},
		// Disjoint matches subsume nothing, however long they are.
		{"disjoint SKUs stay ambiguous", "PJB-BLU-M ar SZ-42 er dam koto?", disjointSKUList, "", false},
		{"disjoint attrs stay ambiguous", "off-white XL ar blue M duitai ache?", disjointAttrList, "", false},
		{"overlapping SKU spans stay ambiguous", "a b c", overlapSKUList, "", false},
		// Duplicate attr tokens across keys count once (distinct tokens):
		// {blue} strictly inside {blue,m} drops; {blue,m} vs {blue,m} ties.
		{"duplicate attr token subset drops", "blue M", dupSubsetList, "v-bm", true},
		{"duplicate attr token ties fairly", "blue M", dupTieList, "", false},
		// A punctuation-only SKU has no tokens: it never matches by SKU,
		// and its attrs still match cleanly.
		{"punctuation-only SKU falls back to attrs", "blue ---", dashSKUList, "v-dash", true},
		{"punctuation-only SKU alone does not match", "--- kinbo", dashSKUList, "", false},
		// An attr match contained in a named SKU's tokens drops.
		{"attr subset of named SKU drops", "PJB-BLU-M kinbo", subsetOfSKUList, "v-m", true},
		// Issue #82 item 1: a separately typed attr token beside (or
		// before) the named SKU lies outside every SKU span, so the
		// incidental attr variant survives and it stays ambiguous; the
		// named SKU repeated has every occurrence inside a span.
		{"separately typed attr beside named SKU stays ambiguous", "PJB-BLU-M ar M duitai ache?", subsetOfSKUList, "", false},
		{"separately typed attr before named SKU stays ambiguous", "M ar PJB-BLU-M duitai ache?", subsetOfSKUList, "", false},
		{"named SKU repeated still subsumes incidental attr", "PJB-BLU-M ar PJB-BLU-M", subsetOfSKUList, "v-m", true},
		// Issue #82 item 2: attr-under-attr uses the same consumed
		// check as SKU-under-attrs, so a separately typed subset attr
		// match survives a superset attr match. Bag-of-words counts
		// cannot attribute spare instances, so even a repeated
		// subsuming mention stays ambiguous (fail-safe boundary).
		{"separately typed attrs beside subsuming attrs stay ambiguous", "white XL ar off-white XL duitai ache?", offWhiteList, "", false},
		{"subsuming attrs named twice stay ambiguous (bag-of-words)", "off-white XL ar off-white XL", offWhiteList, "", false},
		// Bangla digits normalise to ASCII on either side.
		{"bangla digits in message", "৪২ লাল", digitList, "v42", true},
		{"bangla digits in attrs", "42 লাল", digitAttrList, "v42", true},
		{"bangla digits in named SKU", "SZ-৪২ kinbo", digitList, "v42", true},
		// Issue #64 bullet 4: romanised "lal" is not the Bangla-script
		// token "লাল" — transliteration is not digit normalisation, so
		// this stays unmatched and fails safe to an LLM turn.
		{"romanised colour does not match bangla script colour", "42 lal", digitList, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id, ok := matchVariant(c.text, c.list)
			if ok != c.ok || id != c.want {
				t.Errorf("matchVariant(%q) = (%q, %v), want (%q, %v)", c.text, id, ok, c.want, c.ok)
			}
		})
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
