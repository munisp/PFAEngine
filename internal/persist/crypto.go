package persist

// Snapshot payload encryption at rest (PII: snapshots carry member PII —
// names, phones, DOBs, KYC artefacts — so the state_snapshot table must
// not sit in cleartext in backups, replicas or the lakehouse extract).
//
// Construction: CipherFromEnv reads SNAPSHOT_ENC_KEY (32 bytes, hex or
// base64 encoded). When the env var is unset the cipher is nil and
// snapshots stay plaintext — the dev/test default; production must set
// the key. Reads are backward-compatible: legacy plaintext rows pass
// through untouched and are re-encrypted on their next write-through;
// encrypted rows are detected by an envelope marker and decrypted.
//
// Wire format (stored in the jsonb payload column):
//
//	{"__pfa_enc__": "aes256gcm.v1", "data": "<base64(nonce || ciphertext)>"}
//
// The 12-byte nonce is prepended to the ciphertext inside "data" (random
// per write). The AEAD additional-authenticated-data binds the payload
// to its (tenant_id, entity_id) coordinates, so a ciphertext cannot be
// transplanted to another tenant or entity without failing authentication.
// A wrong key fails GCM authentication — an error, never garbage.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// encMarker is the jsonb envelope key marking an encrypted payload.
const encMarker = "__pfa_enc__"

// encVersion identifies the algorithm; a future rotation bumps it.
const encVersion = "aes256gcm.v1"

// KeyEnv is the environment variable carrying the snapshot encryption key.
const KeyEnv = "SNAPSHOT_ENC_KEY"

// envelope is the on-disk wire format for encrypted payloads.
type envelope struct {
	Marker string `json:"__pfa_enc__"`
	Data   string `json:"data"` // base64(nonce || ciphertext)
}

// ErrKeyRequired is returned when an encrypted snapshot is read without
// a configured cipher (SNAPSHOT_ENC_KEY unset).
var ErrKeyRequired = errors.New("persist: encrypted snapshot but " + KeyEnv + " is not configured")

// Cipher encrypts/decrypts snapshot payloads with AES-256-GCM.
type Cipher struct{ gcm cipher.AEAD }

// NewCipher builds a Cipher from a raw 32-byte key.
func NewCipher(key []byte) (*Cipher, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("persist: snapshot key must be 32 bytes, got %d", len(key))
	}
	gcm, err := cipher.NewGCM(mustAES(key))
	if err != nil {
		return nil, err
	}
	return &Cipher{gcm: gcm}, nil
}

func mustAES(key []byte) cipher.Block {
	b, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // unreachable: key length validated by NewCipher
	}
	return b
}

// ParseKey decodes a SNAPSHOT_ENC_KEY value: 64 hex characters or base64
// (standard/URL, padded or raw) decoding to exactly 32 bytes.
func ParseKey(s string) ([]byte, error) {
	if b, err := hex.DecodeString(s); err == nil && len(b) == 32 {
		return b, nil
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	return nil, fmt.Errorf("persist: %s must be 32 bytes as 64-char hex or base64", KeyEnv)
}

// CipherFromEnv builds the cipher from SNAPSHOT_ENC_KEY. It returns
// (nil, nil) when the variable is unset — plaintext passthrough for
// dev/test — and an error when the variable is set but malformed
// (fail-closed: a typo'd key must not silently weaken encryption).
func CipherFromEnv() (*Cipher, error) {
	v := os.Getenv(KeyEnv)
	if v == "" {
		return nil, nil
	}
	key, err := ParseKey(v)
	if err != nil {
		return nil, err
	}
	return NewCipher(key)
}

// aad binds the ciphertext to the snapshot coordinates.
func aad(tenantID, entityID string) []byte {
	return []byte(tenantID + "|" + entityID)
}

// Encrypt seals plaintext and returns the jsonb envelope document. A nil
// cipher passes plaintext through unchanged (dev mode).
func (c *Cipher) Encrypt(tenantID, entityID string, plaintext []byte) ([]byte, error) {
	if c == nil {
		return plaintext, nil
	}
	nonce := make([]byte, c.gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	sealed := c.gcm.Seal(nonce, nonce, plaintext, aad(tenantID, entityID))
	return json.Marshal(envelope{Marker: encVersion,
		Data: base64.StdEncoding.EncodeToString(sealed)})
}

// Decrypt opens an envelope document. A wrong key fails GCM
// authentication (error, never garbage).
func (c *Cipher) Decrypt(tenantID, entityID string, payload []byte) ([]byte, error) {
	if c == nil {
		return nil, ErrKeyRequired
	}
	var env envelope
	if err := json.Unmarshal(payload, &env); err != nil {
		return nil, fmt.Errorf("persist: malformed encrypted envelope: %w", err)
	}
	if env.Marker != encVersion {
		return nil, fmt.Errorf("persist: unsupported snapshot encryption %q", env.Marker)
	}
	raw, err := base64.StdEncoding.DecodeString(env.Data)
	if err != nil {
		return nil, fmt.Errorf("persist: malformed encrypted data: %w", err)
	}
	if len(raw) < c.gcm.NonceSize() {
		return nil, errors.New("persist: encrypted payload shorter than nonce")
	}
	pt, err := c.gcm.Open(nil, raw[:c.gcm.NonceSize()], raw[c.gcm.NonceSize():], aad(tenantID, entityID))
	if err != nil {
		return nil, fmt.Errorf("persist: snapshot decryption failed (wrong key or tampered payload): %w", err)
	}
	return pt, nil
}

// IsEncrypted reports whether payload carries the encrypted-envelope
// marker. Legacy plaintext snapshots (raw JSON documents) return false
// and are read as-is.
func IsEncrypted(payload []byte) bool {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(payload, &probe); err != nil {
		return false
	}
	m, ok := probe[encMarker]
	return ok && string(m) == `"`+encVersion+`"`
}

// DecryptIfNeeded decrypts encrypted payloads and passes legacy plaintext
// through unchanged — backward-compatible reads across the plaintext →
// encrypted migration window.
func DecryptIfNeeded(c *Cipher, tenantID, entityID string, payload []byte) ([]byte, error) {
	if !IsEncrypted(payload) {
		return payload, nil
	}
	return c.Decrypt(tenantID, entityID, payload)
}
