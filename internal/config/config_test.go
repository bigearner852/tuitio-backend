package config

import (
	"strings"
	"testing"
)

func TestParseAdminTokens(t *testing.T) {
	a, b := strings.Repeat("a", minAdminTokenLen), strings.Repeat("b", minAdminTokenLen)

	got, err := parseAdminTokens("alice:" + a + ", bob:" + b + ",")
	if err != nil {
		t.Fatalf("valid tokens: %v", err)
	}
	if len(got) != 2 || got["alice"] != a || got["bob"] != b {
		t.Errorf("parsed %v", got)
	}
	if got, err := parseAdminTokens(""); err != nil || len(got) != 0 {
		t.Errorf("empty = %v, %v; want no identities and no error", got, err)
	}

	for name, raw := range map[string]string{
		"no name":            a,
		"empty name":         ":" + a,
		"short token":        "alice:hunter2",
		"duplicate identity": "alice:" + a + ",alice:" + b,
		"shared token":       "alice:" + a + ",bob:" + a,
	} {
		_, err := parseAdminTokens(raw)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), a) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: error leaks the token: %v", name, err)
		}
	}
}

func setRequiredEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/tuitio?sslmode=disable")
	t.Setenv("SOROBAN_RPC_URL", "https://soroban-testnet.stellar.org")
	t.Setenv("REGISTRY_CONTRACT", "C1")
	t.Setenv("ESCROW_CONTRACT", "C2")
}

func TestAuthIsEnabledByDefault(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("AUTH_ENABLED", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.AuthEnabled {
		t.Error("AuthEnabled = false, want true when AUTH_ENABLED is unset")
	}
	if cfg.AuthMode() != "api-key only" {
		t.Errorf("AuthMode = %q, want %q", cfg.AuthMode(), "api-key only")
	}
}

func TestAuthCanBeDisabledExplicitly(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("AUTH_ENABLED", "false")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.AuthEnabled {
		t.Error("AuthEnabled = true, want false when AUTH_ENABLED=false")
	}
	if cfg.AuthMode() != "disabled" {
		t.Errorf("AuthMode = %q, want %q", cfg.AuthMode(), "disabled")
	}
}

func TestLoadIndexerEnabled(t *testing.T) {
	for key, value := range map[string]string{
		"DATABASE_URL":      "postgres://user:pass@localhost:5432/tuitio",
		"SOROBAN_RPC_URL":   "https://rpc.example",
		"REGISTRY_CONTRACT": "registry",
		"ESCROW_CONTRACT":   "escrow",
	} {
		t.Setenv(key, value)
	}

	tests := []struct {
		name    string
		value   string
		want    bool
		wantErr bool
	}{
		{name: "default enabled", want: true},
		{name: "disabled", value: "false", want: false},
		{name: "invalid value", value: "sometimes", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("INDEXER_ENABLED", tt.value)
			cfg, err := Load()
			if (err != nil) != tt.wantErr {
				t.Fatalf("Load() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && cfg.IndexerEnabled != tt.want {
				t.Errorf("IndexerEnabled = %v, want %v", cfg.IndexerEnabled, tt.want)
			}
		})
	}
}
