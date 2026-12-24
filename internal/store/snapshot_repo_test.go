package store

// Snapshot payload encryption (PII at rest): AES-256-GCM envelope writes,
// transparent reads, legacy plaintext passthrough, wrong-key failure.
// Live-DB coverage is gated on TEST_DATABASE_URL with db/migrations
// applied (0009_snapshots.sql).

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/persist"
)

func testKey(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func TestSnapshotEncryptionRoundTrip(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := NewSnapshotRepo(db)
	cipher, err := persist.NewCipher(testKey(0x42))
	if err != nil {
		t.Fatal(err)
	}
	repo.SetCipher(cipher)

	tenant := "snap-enc-" + time.Now().Format("20060102150405.000000000")
	pii := []byte(`{"name":"Adaeze Okafor","phone":"+2348012345678","dob":"1980-04-12"}`)
	if err := repo.SaveSnapshot("ekyc.session", tenant, "m1", pii); err != nil {
		t.Fatal(err)
	}

	// The durable row must be an encrypted envelope — no PII at rest.
	var raw string
	if err := db.sql.QueryRowContext(ctx,
		`SELECT payload::text FROM state_snapshot WHERE kind=$1 AND tenant_id=$2 AND entity_id=$3`,
		"ekyc.session", tenant, "m1").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !persist.IsEncrypted(json.RawMessage(raw)) {
		t.Fatalf("row is not an encrypted envelope: %s", raw)
	}
	if strings.Contains(raw, "Adaeze") || strings.Contains(raw, "234801") {
		t.Fatal("PII present in durable payload")
	}

	// Transparent read decrypts back to the original payload.
	snaps, err := repo.LoadSnapshots(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 1 || !bytes.Equal(snaps[0].Payload, pii) {
		t.Fatalf("decrypted round trip mismatch: %+v", snaps)
	}

	// Legacy plaintext row reads through unchanged.
	if err := repo.SaveSnapshot("docslib.form", tenant, "f1", []byte(`{"title":"legacy"}`)); err != nil {
		t.Fatal(err)
	}
	repo.SetCipher(nil) // dev mode: plaintext passthrough write
	legacy := []byte(`{"title":"legacy-plain"}`)
	if err := repo.SaveSnapshot("docslib.form", tenant, "f2", legacy); err != nil {
		t.Fatal(err)
	}
	repo.SetCipher(cipher) // reads decrypt encrypted rows, pass f2 through
	snaps, err = repo.LoadSnapshots(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string][]byte{}
	for _, s := range snaps {
		byID[s.EntityID] = s.Payload
	}
	// jsonb normalizes whitespace; compare documents, not bytes.
	var gotDoc, wantDoc any
	if err := json.Unmarshal(byID["f2"], &gotDoc); err != nil {
		t.Fatalf("legacy payload not valid JSON: %v", err)
	}
	if err := json.Unmarshal(legacy, &wantDoc); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotDoc, wantDoc) {
		t.Fatalf("legacy plaintext passthrough: %s", byID["f2"])
	}

	// Wrong key fails with an error — never garbage.
	wrong, _ := persist.NewCipher(testKey(0x99))
	repo.SetCipher(wrong)
	if _, err := repo.LoadSnapshots(ctx, tenant); err == nil {
		t.Fatal("wrong key must fail, not return garbage")
	}

	// No key at all: encrypted rows are unreadable (fail closed).
	repo.SetCipher(nil)
	if _, err := repo.LoadSnapshots(ctx, tenant); err == nil {
		t.Fatal("encrypted rows without a key must fail closed")
	}
}

// Nil-receiver and nil-DB safety conventions hold with the cipher layer.
func TestSnapshotRepoNilSafe(t *testing.T) {
	var repo *SnapshotRepo
	if err := repo.SaveSnapshot("k", "t", "e", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteSnapshot("k", "t", "e"); err != nil {
		t.Fatal(err)
	}
	repo.SetCipher(nil)
}
