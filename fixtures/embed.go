// Package fixtures embeds dev/test fixtures so commands and tests work from any
// directory. Imported only by dev tools (cmd/sim) and tests — never by the
// deployed binaries.
package fixtures

import _ "embed"

// CatalogSeed is catalog_seed.json: 2 tenants with channel accounts, settings,
// products, variants and stock.
//
//go:embed catalog_seed.json
var CatalogSeed []byte
