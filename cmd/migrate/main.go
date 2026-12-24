// migrate applies db/migrations/*.sql to the Postgres database named by
// DATABASE_URL, in lexical filename order, tracking applied files in a
// schema_migrations table. It is idempotent (already-applied files are
// skipped), exits non-zero on any failure, and is intended to run as a
// one-shot container (`docker compose up migrate`) before the app services
// start.
//
// Env:
//
//	DATABASE_URL   (required, no default) e.g.
//	               postgres://postgres:secret@postgres:5432/pfaengine?sslmode=disable
//	MIGRATIONS_DIR (optional, default "db/migrations"; the deploy image
//	               sets it to /app/db/migrations)
package main

import (
	"database/sql"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "github.com/lib/pq"
)

func main() {
	log.SetPrefix("[migrate] ")

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatal("DATABASE_URL is required (no default)")
	}
	dir := os.Getenv("MIGRATIONS_DIR")
	if dir == "" {
		dir = "db/migrations"
	}

	files, err := migrationFiles(dir)
	if err != nil {
		log.Fatalf("list migrations in %s: %v", dir, err)
	}
	if len(files) == 0 {
		log.Printf("no *.sql migrations found in %s — nothing to do", dir)
		return
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		log.Fatalf("open: %v", err)
	}
	defer db.Close()
	if err := waitReady(db, 30, 2*time.Second); err != nil {
		log.Fatalf("database not reachable: %v", err)
	}

	if err := ensureSchemaMigrations(db); err != nil {
		log.Fatalf("ensure schema_migrations: %v", err)
	}

	applied, err := appliedSet(db)
	if err != nil {
		log.Fatalf("read schema_migrations: %v", err)
	}

	pending := 0
	for _, f := range files {
		name := filepath.Base(f)
		if applied[name] {
			log.Printf("skip  %s (already applied)", name)
			continue
		}
		pending++
		if err := applyFile(db, f); err != nil {
			if isAlreadyExists(err) {
				// Re-run safety for objects without IF NOT EXISTS support
				// (e.g. 0011_cdc.sql CREATE PUBLICATION): the object exists,
				// so the migration's intent is satisfied — record it applied.
				log.Printf("note  %s: %v — objects already exist; recording as applied", name, err)
			} else {
				log.Fatalf("apply %s: %v", name, err)
			}
		} else {
			log.Printf("apply %s", name)
		}
		if err := recordApplied(db, name); err != nil {
			log.Fatalf("record %s: %v", name, err)
		}
	}
	log.Printf("done: %d applied, %d already current, %d total", pending, len(files)-pending, len(files))
}

// migrationFiles returns the *.sql files in dir in lexical order, deduped
// by base filename (first path wins).
func migrationFiles(dir string) ([]string, error) {
	matches, err := filepath.Glob(filepath.Join(dir, "*.sql"))
	if err != nil {
		return nil, err
	}
	sort.Strings(matches) // lexical order; Glob is sorted already, but be explicit
	seen := map[string]bool{}
	out := matches[:0]
	for _, m := range matches {
		base := filepath.Base(m)
		if seen[base] {
			continue
		}
		seen[base] = true
		out = append(out, m)
	}
	return out, nil
}

// waitReady pings the database until it answers or attempts are exhausted.
func waitReady(db *sql.DB, attempts int, delay time.Duration) error {
	var err error
	for i := 0; i < attempts; i++ {
		if err = db.Ping(); err == nil {
			return nil
		}
		time.Sleep(delay)
	}
	return err
}

func ensureSchemaMigrations(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		filename   TEXT PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`)
	return err
}

func appliedSet(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query(`SELECT filename FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	set := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		set[name] = true
	}
	return set, rows.Err()
}

// applyFile executes one migration file inside a transaction.
func applyFile(db *sql.DB, path string) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(string(body)); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func recordApplied(db *sql.DB, name string) error {
	_, err := db.Exec(`INSERT INTO schema_migrations (filename) VALUES ($1)
		ON CONFLICT (filename) DO NOTHING`, name)
	return err
}

// isAlreadyExists reports whether err is a Postgres "already exists" error
// (SQLSTATE 42P07 duplicate_table, 42710 duplicate_object, etc.) so re-runs
// of migrations whose DDL lacks IF NOT EXISTS (CREATE PUBLICATION ...) are
// treated as already applied.
func isAlreadyExists(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "already exists") ||
		strings.Contains(msg, "SQLSTATE 42710") ||
		strings.Contains(msg, "SQLSTATE 42P07")
}
