package store

// Wave 31 Track A: centralized connection-pool tuning for the shared
// database/sql handle. Previously store.Open hard-coded 25/5/5m for
// every service; under hot-path load (ledger write-through, TB soak
// dual-writes) those one-size-fits-all numbers are the first knob ops
// needs without a rebuild. The defaults below are EXACTLY the historical
// Open settings, so applying PoolConfigFromEnv with no variables set is
// behavior-neutral.
//
// The repository layer uses database/sql + lib/pq (not pgx), so the
// tuning surface is the stdlib pool: max open conns, max idle conns,
// connection max lifetime, connection max idle time. A future pgx
// migration should map these same env names onto pgxpool.Config.
//
// Env (all optional; invalid values are a HARD error, fail-closed like
// TB_ADDRESSES — never silently half-configured):
//
//	PFA_PG_POOL_MAX           max open connections      (default 25)
//	PFA_PG_POOL_MIN           max idle connections      (default 5, clamped ≤ max)
//	PFA_PG_MAX_CONN_LIFETIME  e.g. "5m" or "300" (sec)  (default 5m)
//	PFA_PG_MAX_CONN_IDLE_TIME e.g. "1m" or "60"  (sec)  (default 0 = unlimited)
//
// Adoption: store.Open calls ApplyPoolFromEnv immediately after sql.Open
// (lead wiring, Wave 31). Services that own their own sql.DB handle can
// do the same.

import (
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"time"
)

// PoolConfig is the stdlib database/sql pool shape.
type PoolConfig struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

// DefaultPoolConfig mirrors the historical store.Open settings
// (25 open / 5 idle / 5m lifetime, no idle timeout).
func DefaultPoolConfig() PoolConfig {
	return PoolConfig{
		MaxOpenConns:    25,
		MaxIdleConns:    5,
		ConnMaxLifetime: 5 * time.Minute,
		ConnMaxIdleTime: 0,
	}
}

// PoolConfigFromEnv reads PoolConfig from the environment, starting from
// DefaultPoolConfig. Any set-but-unparseable value is an error
// (fail-closed); PFA_PG_POOL_MIN above PFA_PG_POOL_MAX is clamped down
// (database/sql would silently treat idle>open as open anyway).
func PoolConfigFromEnv() (PoolConfig, error) {
	cfg := DefaultPoolConfig()
	var err error
	if cfg.MaxOpenConns, err = envInt("PFA_PG_POOL_MAX", cfg.MaxOpenConns); err != nil {
		return PoolConfig{}, err
	}
	if cfg.MaxIdleConns, err = envInt("PFA_PG_POOL_MIN", cfg.MaxIdleConns); err != nil {
		return PoolConfig{}, err
	}
	if cfg.ConnMaxLifetime, err = envDuration("PFA_PG_MAX_CONN_LIFETIME", cfg.ConnMaxLifetime); err != nil {
		return PoolConfig{}, err
	}
	if cfg.ConnMaxIdleTime, err = envDuration("PFA_PG_MAX_CONN_IDLE_TIME", cfg.ConnMaxIdleTime); err != nil {
		return PoolConfig{}, err
	}
	if cfg.MaxOpenConns < 1 {
		return PoolConfig{}, fmt.Errorf("store: PFA_PG_POOL_MAX must be ≥ 1, got %d", cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns < 0 {
		return PoolConfig{}, fmt.Errorf("store: PFA_PG_POOL_MIN must be ≥ 0, got %d", cfg.MaxIdleConns)
	}
	if cfg.MaxIdleConns > cfg.MaxOpenConns {
		cfg.MaxIdleConns = cfg.MaxOpenConns
	}
	return cfg, nil
}

// Apply sets the pool bounds on db.
func (c PoolConfig) Apply(db *sql.DB) {
	db.SetMaxOpenConns(c.MaxOpenConns)
	db.SetMaxIdleConns(c.MaxIdleConns)
	db.SetConnMaxLifetime(c.ConnMaxLifetime)
	db.SetConnMaxIdleTime(c.ConnMaxIdleTime)
}

// ApplyPoolFromEnv is the one-call adoption seam: tune db from the
// environment (fail-closed on invalid values).
func ApplyPoolFromEnv(db *sql.DB) error {
	cfg, err := PoolConfigFromEnv()
	if err != nil {
		return err
	}
	cfg.Apply(db)
	return nil
}

// envInt parses a positive-or-zero integer override; unset keeps def.
func envInt(key string, def int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("store: %s %q: %w", key, v, err)
	}
	return n, nil
}

// envDuration parses a duration override: Go duration syntax ("5m",
// "90s") or a bare integer meaning seconds; unset keeps def.
func envDuration(key string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	if d, err := time.ParseDuration(v); err == nil {
		return d, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("store: %s %q: want duration (\"5m\") or seconds", key, v)
	}
	if n < 0 {
		return 0, fmt.Errorf("store: %s must be ≥ 0, got %d", key, n)
	}
	return time.Duration(n) * time.Second, nil
}
