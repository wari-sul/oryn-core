package orphis_test

import (
	"os"
	"testing"
)

// TestRepoLayout guards the BUILD-PLAN §5 skeleton.
func TestRepoLayout(t *testing.T) {
	paths := []string{
		"cmd/gateway/main.go",
		"cmd/core/main.go",
		"cmd/sim/main.go",
		"internal/events",
		"internal/queue",
		"internal/store",
		"internal/orchestrator",
		"internal/agent",
		"internal/agent/providers",
		"internal/tools",
		"internal/gateway",
		"internal/sim",
		"internal/obs",
		"migrations",
		"fixtures",
		"docs",
		"docker-compose.yml",
		"Makefile",
		".env.example",
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing %s: %v", p, err)
		}
	}
}
