package config

import "testing"

func TestLoadDefaults(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.HoldTTL.Seconds() != 600 || c.Port != "8080" || len(c.CORSOrigins) != 2 {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestLoadOverridesAndErrors(t *testing.T) {
	t.Setenv("HOLD_TTL_SECONDS", "30")
	t.Setenv("PSP_FAIL_RATE", "0.25")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.HoldTTL.Seconds() != 30 || c.PSPFailRate != 0.25 {
		t.Fatalf("overrides not applied: %+v", c)
	}
	t.Setenv("PSP_FAIL_RATE", "2")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for PSP_FAIL_RATE=2")
	}
	t.Setenv("PSP_FAIL_RATE", "0")
	t.Setenv("PG_MAX_CONNS", "abc")
	if _, err := Load(); err == nil {
		t.Fatal("expected parse error")
	}
}
