package store

// Wave 31 Track A: pool-tuning helper tests. No database needed — the
// config surface is pure env parsing plus database/sql setters (verified
// through sql.DBStats on an unconnected handle).

import (
	"database/sql"
	"testing"
	"time"
)

func TestPoolConfigDefaultsMatchOpen(t *testing.T) {
	cfg, err := PoolConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	want := DefaultPoolConfig()
	if cfg != want {
		t.Fatalf("defaults = %+v, want %+v", cfg, want)
	}
	// Behavior-neutral adoption contract: the defaults are exactly the
	// historical store.Open settings.
	if cfg.MaxOpenConns != 25 || cfg.MaxIdleConns != 5 || cfg.ConnMaxLifetime != 5*time.Minute {
		t.Fatalf("defaults drifted from store.Open: %+v", cfg)
	}
}

func TestPoolConfigEnvOverrides(t *testing.T) {
	t.Setenv("PFA_PG_POOL_MAX", "64")
	t.Setenv("PFA_PG_POOL_MIN", "16")
	t.Setenv("PFA_PG_MAX_CONN_LIFETIME", "10m")
	t.Setenv("PFA_PG_MAX_CONN_IDLE_TIME", "90") // bare integer = seconds
	cfg, err := PoolConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxOpenConns != 64 || cfg.MaxIdleConns != 16 {
		t.Fatalf("overrides = %+v", cfg)
	}
	if cfg.ConnMaxLifetime != 10*time.Minute || cfg.ConnMaxIdleTime != 90*time.Second {
		t.Fatalf("durations = %+v", cfg)
	}
}

func TestPoolConfigMinClampedToMax(t *testing.T) {
	t.Setenv("PFA_PG_POOL_MAX", "8")
	t.Setenv("PFA_PG_POOL_MIN", "32")
	cfg, err := PoolConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxIdleConns != 8 {
		t.Fatalf("idle clamp = %d, want 8", cfg.MaxIdleConns)
	}
}

func TestPoolConfigFailClosedOnInvalid(t *testing.T) {
	for _, env := range []map[string]string{
		{"PFA_PG_POOL_MAX": "not-a-number"},
		{"PFA_PG_POOL_MAX": "0"},
		{"PFA_PG_POOL_MIN": "-1"},
		{"PFA_PG_MAX_CONN_LIFETIME": "banana"},
		{"PFA_PG_MAX_CONN_IDLE_TIME": "-5"},
	} {
		for k, v := range env {
			t.Setenv(k, v)
		}
		if _, err := PoolConfigFromEnv(); err == nil {
			t.Fatalf("env %v: want fail-closed error", env)
		}
	}
}

func TestPoolApplyReflectedInStats(t *testing.T) {
	db, err := sql.Open("postgres", "postgres://unused:unused@localhost:1/unused?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := PoolConfig{MaxOpenConns: 42, MaxIdleConns: 7, ConnMaxLifetime: time.Minute, ConnMaxIdleTime: 30 * time.Second}
	cfg.Apply(db)
	if got := db.Stats().MaxOpenConnections; got != 42 {
		t.Fatalf("MaxOpenConnections = %d, want 42", got)
	}
}

func TestApplyPoolFromEnv(t *testing.T) {
	t.Setenv("PFA_PG_POOL_MAX", "33")
	db, err := sql.Open("postgres", "postgres://unused:unused@localhost:1/unused?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := ApplyPoolFromEnv(db); err != nil {
		t.Fatal(err)
	}
	if got := db.Stats().MaxOpenConnections; got != 33 {
		t.Fatalf("MaxOpenConnections = %d, want 33", got)
	}
}
