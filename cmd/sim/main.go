// Command sim is the Orphis sim binary: simulator driver.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/fixtures"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "seed" {
		if err := seed(); err != nil {
			fmt.Fprintln(os.Stderr, "sim seed:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "ack-smoke" {
		if err := ackSmoke(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "sim ack-smoke:", err)
			var ie *interruptedError
			if errors.As(err, &ie) {
				os.Exit(interruptedExitCode(ie.signal)) // 130/143, not 1
			}
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "demo-check" {
		if err := demoCheck(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "sim demo-check:", err)
			os.Exit(1)
		}
		return
	}
	fmt.Fprintln(os.Stderr, "sim: commands: seed, ack-smoke, demo-check (the simulator itself lands in T11)")
	os.Exit(1)
}

// seed loads the catalog fixture as the DSN owner (admin op: tenant bootstrap).
func seed() error {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return fmt.Errorf("DATABASE_URL is not set")
	}
	f, err := store.ParseFixture(fixtures.CatalogSeed)
	if err != nil {
		return err
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	if err := store.Seed(ctx, conn, f); err != nil {
		return err
	}
	fmt.Printf("sim seed: %d tenants from embedded fixtures/catalog_seed.json (idempotent)\n", len(f.Tenants))
	return nil
}
