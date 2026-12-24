package persist

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func testCipher(t *testing.T) *Cipher {
	t.Helper()
	c, err := NewCipher(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	c := testCipher(t)
	pt := []byte(`{"member_id":"m1","name":"Adaeze Okafor","phone":"+2348012345678"}`)
	enc, err := c.Encrypt("t1", "m1", pt)
	if err != nil {
		t.Fatal(err)
	}
	if !IsEncrypted(enc) {
		t.Fatalf("encrypted payload not detected: %s", enc)
	}
	if !json.Valid(enc) {
		t.Fatal("envelope must be valid JSON (jsonb column)")
	}
	if bytes.Contains(enc, []byte("Adaeze")) {
		t.Fatal("PII leaked into ciphertext envelope")
	}
	// Random nonce: two encryptions of the same payload differ.
	enc2, _ := c.Encrypt("t1", "m1", pt)
	if bytes.Equal(enc, enc2) {
		t.Fatal("nonce reuse: identical ciphertexts for identical plaintext")
	}
	got, err := DecryptIfNeeded(c, "t1", "m1", enc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, pt) {
		t.Fatalf("round trip mismatch: %s", got)
	}
}

func TestDecryptLegacyPlaintext(t *testing.T) {
	c := testCipher(t)
	legacy := []byte(`{"kind":"docslib.form","title":"Legacy"}`)
	if IsEncrypted(legacy) {
		t.Fatal("plaintext misdetected as encrypted")
	}
	got, err := DecryptIfNeeded(c, "t1", "x", legacy)
	if err != nil || !bytes.Equal(got, legacy) {
		t.Fatalf("legacy passthrough: %v %s", err, got)
	}
	// Plaintext passthrough also without a cipher (dev mode).
	got, err = DecryptIfNeeded(nil, "t1", "x", legacy)
	if err != nil || !bytes.Equal(got, legacy) {
		t.Fatalf("nil cipher legacy passthrough: %v %s", err, got)
	}
	// Nil cipher encrypt is the dev passthrough.
	enc, err := (*Cipher)(nil).Encrypt("t1", "x", legacy)
	if err != nil || !bytes.Equal(enc, legacy) {
		t.Fatalf("nil cipher encrypt: %v %s", err, enc)
	}
}

func TestDecryptWrongKeyFails(t *testing.T) {
	c1 := testCipher(t)
	c2, err := NewCipher(bytes.Repeat([]byte{0x99}, 32))
	if err != nil {
		t.Fatal(err)
	}
	enc, _ := c1.Encrypt("t1", "m1", []byte(`{"secret":true}`))
	if _, err := DecryptIfNeeded(c2, "t1", "m1", enc); err == nil {
		t.Fatal("wrong key must error, not return garbage")
	}
	// AAD binding: right key, wrong coordinates must also fail.
	if _, err := DecryptIfNeeded(c1, "t2", "m1", enc); err == nil {
		t.Fatal("transplanted tenant must fail authentication")
	}
	if _, err := DecryptIfNeeded(c1, "t1", "m2", enc); err == nil {
		t.Fatal("transplanted entity must fail authentication")
	}
	// Encrypted payload but no key configured.
	if _, err := DecryptIfNeeded(nil, "t1", "m1", enc); err != ErrKeyRequired {
		t.Fatalf("expected ErrKeyRequired, got %v", err)
	}
}

func TestParseKeyFormats(t *testing.T) {
	raw := bytes.Repeat([]byte{0x07}, 32)
	for name, s := range map[string]string{
		"hex":        hex.EncodeToString(raw),
		"base64":     base64.StdEncoding.EncodeToString(raw),
		"base64-raw": base64.RawStdEncoding.EncodeToString(raw),
	} {
		got, err := ParseKey(s)
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("%s key parse: %v", name, err)
		}
	}
	if _, err := ParseKey("tooshort"); err == nil {
		t.Fatal("short key must be rejected")
	}
	if _, err := ParseKey(strings.Repeat("zz", 32)); err == nil {
		t.Fatal("garbage key must be rejected")
	}
}

func TestCipherFromEnv(t *testing.T) {
	c, err := CipherFromEnv()
	if err != nil || c != nil {
		t.Fatalf("unset env must be (nil, nil), got %v %v", c, err)
	}
	t.Setenv(KeyEnv, hex.EncodeToString(bytes.Repeat([]byte{0x07}, 32)))
	c, err = CipherFromEnv()
	if err != nil || c == nil {
		t.Fatalf("valid env key: %v", err)
	}
	t.Setenv(KeyEnv, "not-a-key")
	if _, err := CipherFromEnv(); err == nil {
		t.Fatal("malformed env key must fail closed")
	}
}
