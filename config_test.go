package main

import "testing"

func TestConfigDefaultsOutputReserve(t *testing.T) {
	cfg := &Config{Models: []ModelConfig{{ID: "m", Kind: "chat"}}}
	applyConfigDefaults(cfg)
	if cfg.Billing.DefaultOutputReserveTokens != defaultOutputReserveTokens {
		t.Fatalf("reserve = %d, want %d", cfg.Billing.DefaultOutputReserveTokens, defaultOutputReserveTokens)
	}

	cfg.Billing.DefaultOutputReserveTokens = 7
	applyConfigDefaults(cfg)
	if cfg.Billing.DefaultOutputReserveTokens != 7 {
		t.Fatalf("operator value overwritten: %d", cfg.Billing.DefaultOutputReserveTokens)
	}
}
