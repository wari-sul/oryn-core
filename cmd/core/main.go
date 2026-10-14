// Command core is the Orphis core binary: workers + agent runtime + orchestrator.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/wari-sul/orhis-agent-v2-backend/internal/store"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		if err := migrate(); err != nil {
			fmt.Fprintln(os.Stderr, "core migrate:", err)
			os.Exit(1)
		}
		return
	}
	fmt.Fprintln(os.Stderr, "core: not implemented — lands in T6")
	os.Exit(1)
}

// migrate applies pending migrations as the DSN owner (admin op, no app role).
func migrate() error {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return fmt.Errorf("DATABASE_URL is not set")
	}
	results, err := store.Migrate(context.Background(), url)
	if err != nil {
		return err
	}
	if len(results) == 0 {
		fmt.Println("core migrate: no pending migrations")
	}
	for _, r := range results {
		fmt.Printf("core migrate: applied %s (%s)\n", r.Source.Path, r.Duration)
	}
	return nil
}
