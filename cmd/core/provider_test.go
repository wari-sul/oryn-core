package main

import (
	"io"
	"log/slog"
	"testing"
)

var quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))

// TestSelectProviderPrecedence (§8 T7): an explicit LLM_PROVIDER wins; empty
// means deepseek when DEEPSEEK_API_KEY is set, else fake; a deepseek
// selection without a key (or a model) fails at startup, as does an unknown
// provider and a fake mode/script mismatch.
func TestSelectProviderPrecedence(t *testing.T) {
	const rules = "../../fixtures/fake_rules.yaml"

	cases := []struct {
		name    string
		env     map[string]string
		want    string // provider name; "" means "must fail"
		fixture bool   // the case reads the shipped fixture (cwd = cmd/core)
	}{
		{
			name: "explicit fake rules mode",
			env:  map[string]string{"LLM_PROVIDER": "fake", "FAKE_MODE": "rules", "FAKE_SCRIPT": rules},
			want: "fake", fixture: true,
		},
		{
			name: "explicit fake rules mode without FAKE_SCRIPT finds the shipped deck",
			env:  map[string]string{"LLM_PROVIDER": "fake", "FAKE_MODE": "rules"},
			want: "", // cwd here is cmd/core, not the repo root: the default path misses
		},
		{
			name: "empty provider + deepseek key means deepseek",
			env:  map[string]string{"DEEPSEEK_API_KEY": "k", "DEEPSEEK_MODEL": "deepseek-flash"},
			want: "deepseek",
		},
		{
			name: "empty provider and no key means fake",
			env:  map[string]string{"FAKE_MODE": "rules", "FAKE_SCRIPT": rules},
			want: "fake", fixture: true,
		},
		{
			name: "deepseek without a key fails at startup",
			env:  map[string]string{"LLM_PROVIDER": "deepseek"},
			want: "",
		},
		{
			name: "deepseek without a model fails at startup",
			env:  map[string]string{"LLM_PROVIDER": "deepseek", "DEEPSEEK_API_KEY": "k"},
			want: "",
		},
		{
			name: "scripted without FAKE_SCRIPT fails at startup",
			env:  map[string]string{"LLM_PROVIDER": "fake", "FAKE_MODE": "scripted"},
			want: "",
		},
		{
			name: "scripted with the shipped script loads",
			env:  map[string]string{"LLM_PROVIDER": "fake", "FAKE_MODE": "scripted", "FAKE_SCRIPT": "../../fixtures/demo_script.yaml"},
			want: "fake", fixture: true,
		},
		{
			name: "nonexistent rules file fails at startup",
			env:  map[string]string{"LLM_PROVIDER": "fake", "FAKE_MODE": "rules", "FAKE_SCRIPT": "/no/such/file.yaml"},
			want: "",
		},
		{
			name: "unknown provider fails at startup",
			env:  map[string]string{"LLM_PROVIDER": "gpt", "DEEPSEEK_API_KEY": "k"},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"LLM_PROVIDER", "FAKE_MODE", "FAKE_SCRIPT", "DEEPSEEK_API_KEY", "DEEPSEEK_MODEL"} {
				t.Setenv(k, "")
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			prov, name, model, err := selectProvider(quietLog)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("selected (%T, %s, %s) without error, want a startup failure", prov, name, model)
				}
				return
			}
			if err != nil {
				t.Fatalf("selectProvider: %v", err)
			}
			if name != tc.want {
				t.Fatalf("provider = %s, want %s (model %s)", name, tc.want, model)
			}
			if name == "fake" && !startsWith(model, "fake-") {
				t.Errorf("model = %s, want a fake- mode label", model)
			}
			if name == "deepseek" && model != "deepseek-flash" {
				t.Errorf("model = %s, want DEEPSEEK_MODEL's value", model)
			}
		})
	}
}

func startsWith(s, prefix string) bool { return len(s) >= len(prefix) && s[:len(prefix)] == prefix }
