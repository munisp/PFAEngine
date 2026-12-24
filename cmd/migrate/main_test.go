package main

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeSQL(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationFiles_LexicalOrderAndDedup(t *testing.T) {
	dir := t.TempDir()
	// Unsorted creation order; Glob sorts, but verify lexical ordering holds
	// for zero-padded numeric prefixes.
	for _, name := range []string{"0003_c.sql", "0001_a.sql", "0002_b.sql", "0010_j.sql"} {
		writeSQL(t, dir, name, "SELECT 1;")
	}
	// Non-SQL files must be ignored.
	writeSQL(t, dir, "README.md", "nope")
	writeSQL(t, dir, "0004_d.sql.bak", "SELECT 1;")

	files, err := migrationFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"0001_a.sql", "0002_b.sql", "0003_c.sql", "0010_j.sql"}
	if len(files) != len(want) {
		t.Fatalf("got %d files %v, want %v", len(files), files, want)
	}
	for i := range want {
		if filepath.Base(files[i]) != want[i] {
			t.Fatalf("order mismatch at %d: got %v, want %v", i, files, want)
		}
	}
}

func TestIsAlreadyExists(t *testing.T) {
	if isAlreadyExists(nil) {
		t.Fatal("nil error must not match")
	}
	if !isAlreadyExists(errors.New(`pq: relation "member" already exists`)) {
		t.Fatal("duplicate relation message should match")
	}
	if !isAlreadyExists(errors.New(`pq: publication "pfaengine_pub" already exists (SQLSTATE 42710)`)) {
		t.Fatal("duplicate publication message should match")
	}
	if isAlreadyExists(errors.New("pq: syntax error at or near \"SELEC\"")) {
		t.Fatal("unrelated error must not match")
	}
}

// TestMigrate_AgainstRealPostgres is an integration test gated by
// TEST_DATABASE_URL, e.g.:
//
//	TEST_DATABASE_URL=postgres://postgres@localhost:55432/postgres?sslmode=disable \
//	  go test ./cmd/migrate/ -run TestMigrate_AgainstRealPostgres -v
func TestMigrate_AgainstRealPostgres(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL unset — skipping live Postgres test")
	}

	dir := t.TempDir()
	writeSQL(t, dir, "0001_create.sql", `CREATE TABLE migrate_it (id serial PRIMARY KEY, note text);`)
	writeSQL(t, dir, "0002_seed.sql", `INSERT INTO migrate_it (note) VALUES ('hello');`)
	// 0003 deliberately lacks IF NOT EXISTS to exercise the re-run path
	// (mirrors 0011_cdc.sql CREATE PUBLICATION).
	writeSQL(t, dir, "0003_rerun.sql", `CREATE TABLE migrate_it_rerun (id int PRIMARY KEY);`)

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := waitReady(db, 10, 500*time.Millisecond); err != nil {
		t.Fatalf("database not reachable: %v", err)
	}
	// Clean slate.
	for _, q := range []string{
		`DROP TABLE IF EXISTS migrate_it, migrate_it_rerun, schema_migrations`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	files, err := migrationFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureSchemaMigrations(db); err != nil {
		t.Fatal(err)
	}

	// Pass 1: apply all three.
	applied, err := appliedSet(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		name := filepath.Base(f)
		if applied[name] {
			t.Fatalf("%s unexpectedly marked applied before run", name)
		}
		if err := applyFile(db, f); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
		if err := recordApplied(db, name); err != nil {
			t.Fatal(err)
		}
	}

	// Verify effects.
	var note string
	if err := db.QueryRow(`SELECT note FROM migrate_it`).Scan(&note); err != nil || note != "hello" {
		t.Fatalf("seed row: note=%q err=%v", note, err)
	}

	// Pass 2 (idempotency): all files are skipped; re-executing 0003 raw
	// must hit the already-exists path and be tolerated.
	applied, err = appliedSet(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if !applied[filepath.Base(f)] {
			t.Fatalf("%s not recorded as applied", filepath.Base(f))
		}
	}
	err = applyFile(db, filepath.Join(dir, "0003_rerun.sql"))
	if err == nil {
		t.Fatal("expected re-apply of 0003 to fail with already-exists")
	}
	if !isAlreadyExists(err) {
		t.Fatalf("expected already-exists classification, got %v", err)
	}

	// Cleanup so re-runs against a shared database stay deterministic.
	if _, err := db.Exec(`DROP TABLE migrate_it, migrate_it_rerun, schema_migrations`); err != nil {
		t.Fatal(err)
	}
}
