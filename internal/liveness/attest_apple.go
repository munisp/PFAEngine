// attest_apple.go — Apple App Attest verification (fmt "apple-appattest").
//
// Attestation path (key enrollment): the client sends the CBOR attestation
// object. We verify:
//
//  1. fmt == "apple-appattest"; attStmt.x5c holds [credential cert,
//     intermediate...] — the chain is validated against the PINNED Apple
//     App Attestation root CA (embedded below; override only in tests via
//     APP_ATTEST_ROOT_CA_PEM). Certificate validity is checked at the
//     verifier clock ± skew.
//  2. The credential public key is ECDSA P-256; its SHA-256 (over the
//     uncompressed SEC 1 point, 0x04||X||Y) must equal the client-presented
//     keyId — this binds keyId to a chain-validated hardware key.
//  3. authenticatorData: rpIdHash == SHA256(APP_ATTEST_APP_ID,
//     "<teamID>.<bundleID>"), user-presence flag set, and the signature
//     counter strictly monotonic per keyId (replay rejection). Counters
//     persist via the snapshot framework (kind liveness.attest_counter) so
//     a restart cannot silently rewind them.
//  4. The receipt MUST be present and non-empty. HONEST LIMIT: its
//     contents are not decoded here — receipt risk-metric analysis remains
//     a documented gap (docs/LIVENESS-ATTESTATION.md).
//
// Assertion path (ongoing proof): the client sends {authenticatorData,
// signature} plus clientData. We verify rpIdHash, user-presence, counter
// monotonicity, that clientData IS the liveness challenge nonce (so
// SHA256(clientData) is the clientDataHash bound to this ceremony), and
// the ECDSA-P256 signature over authenticatorData || clientDataHash with
// the credential key registered at attestation.
//
// Raw attestation objects, certificates and assertions are verified in
// memory and discarded — only the coarse verdict and a truncated key
// reference are ever recorded.
package liveness

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/persist"
)

// appleAppAttestRootCAPEM is the pinned Apple App Attestation root CA.
// Source: Apple PKI — "Apple App Attestation Root CA"
// https://www.apple.com/certificateauthority/Apple_App_Attestation_Root_CA.pem
// (also linked from Apple's App Attest documentation). Validity
// 2020-03-18 .. 2045-03-15, ECDSA P-384. Pin verified at Wave 30; ops must
// re-verify the pin against Apple's certificate-authority page on any
// rotation notice.
const appleAppAttestRootCAPEM = `-----BEGIN CERTIFICATE-----
MIICITCCAaegAwIBAgIQC/O+DvHN0uD7jG5yH2IXmDAKBggqhkjOPQQDAzBSMSYw
JAYDVQQDDB1BcHBsZSBBcHAgQXR0ZXN0YXRpb24gUm9vdCBDQTETMBEGA1UECgwK
QXBwbGUgSW5jLjETMBEGA1UECAwKQ2FsaWZvcm5pYTAeFw0yMDAzMTgxODMyNTNa
Fw00NTAzMTUwMDAwMDBaMFIxJjAkBgNVBAMMHUFwcGxlIEFwcCBBdHRlc3RhdGlv
biBSb290IENBMRMwEQYDVQQKDApBcHBsZSBJbmMuMRMwEQYDVQQIDApDYWxpZm9y
bmlhMHYwEAYHKoZIzj0CAQYFK4EEACIDYgAERTHhmLW07ATaFQIEVwTtT4dyctdh
NbJhFs/Ii2FdCgAHGbpphY3+d8qjuDngIN3WVhQUBHAoMeQ/cLiP1sOUtgjqK9au
Yen1mMEvRq9Sk3Jm5X8U62H+xTD3FE9TgS41o0IwQDAPBgNVHRMBAf8EBTADAQH/
MB0GA1UdDgQWBBSskRBTM72+aEH/pwyp5frq5eWKoTAOBgNVHQ8BAf8EBAMCAQYw
CgYIKoZIzj0EAwMDaAAwZQIwQgFGnByvsiVbpTKwSga0kP0e8EeDS4+sQmTvb7vn
53O5+FRXgeLhpJ06ysC5PrOyAjEAp5U4xDgEgllF7En3VcE3iexZZtKeYnpqtijV
oyFraWVIyd/dganmrduC1bmTBGwD
-----END CERTIFICATE-----`

// Coarse App Attest failure reasons (AttestVerdict.Reason).
const (
	aaReasonMalformed      = "malformed_object"
	aaReasonBadFmt         = "bad_fmt"
	aaReasonChain          = "cert_chain_invalid"
	aaReasonKeyType        = "unsupported_key_type"
	aaReasonKeyIDMismatch  = "key_id_mismatch"
	aaReasonRPIDMismatch   = "rp_id_mismatch"
	aaReasonFlags          = "user_presence_missing"
	aaReasonCounterReplay  = "counter_replay"
	aaReasonReceiptMissing = "receipt_missing"
	aaReasonUnknownKey     = "unknown_key_id"
	aaReasonClientData     = "client_data_not_nonce_bound"
	aaReasonBadSignature   = "bad_signature"
)

// attestCounterKind is the persist snapshot kind for the counter registry.
const attestCounterKind = "liveness.attest_counter"

// attestSnapshotTenant is the cross-tenant snapshot scope (matches the
// member-svc boot loop's "_global" restore pass).
const attestSnapshotTenant = "_global"

// attestCounterState is the persisted per-key record: the last accepted
// counter plus the registered credential public key (uncompressed SEC 1
// point, hex) so assertion verification survives restarts. No PII.
type attestCounterState struct {
	Counter   uint64    `json:"counter"`
	KeyPoint  string    `json:"key_point,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// appleVerifier verifies Apple App Attest attestations and assertions.
type appleVerifier struct {
	cfg   AttestConfig
	roots *x509.CertPool
	now   func() time.Time

	mu       sync.Mutex
	counters map[string]uint64           // hex keyId -> last accepted counter
	keys     map[string]*ecdsa.PublicKey // hex keyId -> registered credential key
	sink     persist.Sink                // nil in pure in-memory mode
}

func newAppleVerifier(cfg AttestConfig, now func() time.Time) *appleVerifier {
	pem := cfg.AppleRootPEM
	if len(pem) == 0 {
		pem = []byte(appleAppAttestRootCAPEM)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		// Misconfiguration must never silently verify: an empty root pool
		// makes every chain validation fail closed.
		roots = nil
	}
	return &appleVerifier{
		cfg:      cfg,
		roots:    roots,
		now:      now,
		counters: map[string]uint64{},
		keys:     map[string]*ecdsa.PublicKey{},
	}
}

func (v *appleVerifier) attachSink(s persist.Sink) {
	v.mu.Lock()
	v.sink = s
	v.mu.Unlock()
}

// restore rehydrates counters (monotonic-max) and registered keys from
// boot snapshots; foreign kinds ignored.
func (v *appleVerifier) restore(snaps []persist.Snapshot) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, s := range persist.OfKind(snaps, attestCounterKind) {
		var st attestCounterState
		if err := json.Unmarshal(s.Payload, &st); err != nil {
			return err
		}
		if st.Counter > v.counters[s.EntityID] {
			v.counters[s.EntityID] = st.Counter
		}
		if st.KeyPoint != "" {
			if pub, err := parseP256Point(st.KeyPoint); err == nil {
				v.keys[s.EntityID] = pub
			}
		}
	}
	return nil
}

func (v *appleVerifier) fail(reason string, at time.Time) AttestVerdict {
	return AttestVerdict{Provider: AttestProviderAppAttest, Outcome: AttestOutcomeFailed, Reason: reason, At: at}
}

// verify dispatches: attestation object (enrollment) or assertion.
func (v *appleVerifier) verify(att Attestation, nonce string, at time.Time) AttestVerdict {
	switch {
	case att.Object != "":
		return v.verifyAttestation(att, at)
	case att.Assertion != "":
		return v.verifyAssertion(att, nonce, at)
	default:
		return v.fail(aaReasonMalformed, at)
	}
}

// decodeKeyID accepts the credential keyId as hex or base64 (clients vary).
func decodeKeyID(s string) ([]byte, error) {
	if s == "" {
		return nil, errors.New("liveness: key_id required")
	}
	if b, err := hex.DecodeString(s); err == nil && len(b) == sha256.Size {
		return b, nil
	}
	b, err := b64DecodeLoose(s)
	if err != nil || len(b) != sha256.Size {
		return nil, errors.New("liveness: key_id must be a 32-byte SHA-256 reference (hex or base64)")
	}
	return b, nil
}

// p256Point returns the uncompressed SEC 1 encoding (0x04 || X || Y) of a
// P-256 public key, each coordinate zero-padded to 32 bytes.
func p256Point(pub *ecdsa.PublicKey) []byte {
	out := make([]byte, 65)
	out[0] = 0x04
	x, y := pub.X.Bytes(), pub.Y.Bytes()
	copy(out[33-len(x):33], x)
	copy(out[65-len(y):65], y)
	return out
}

// parseP256Point decodes a hex uncompressed SEC 1 P-256 point.
func parseP256Point(hexPoint string) (*ecdsa.PublicKey, error) {
	b, err := hex.DecodeString(hexPoint)
	if err != nil || len(b) != 65 || b[0] != 0x04 {
		return nil, errors.New("liveness: bad P-256 point")
	}
	x, y := new(big.Int).SetBytes(b[1:33]), new(big.Int).SetBytes(b[33:65])
	if !elliptic.P256().IsOnCurve(x, y) {
		return nil, errors.New("liveness: point not on P-256")
	}
	return &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, nil
}

// authDataView parses the fixed prefix of authenticatorData:
// rpIdHash[32] || flags[1] || counter[4] (big-endian).
type authDataView struct {
	rpIDHash [32]byte
	flags    byte
	counter  uint32
}

func parseAuthData(b []byte) (authDataView, error) {
	var v authDataView
	if len(b) < 37 {
		return v, errors.New("liveness: authenticatorData too short")
	}
	copy(v.rpIDHash[:], b[:32])
	v.flags = b[32]
	v.counter = binary.BigEndian.Uint32(b[33:37])
	return v, nil
}

// checkAuthData enforces rpIdHash binding and the user-presence flag.
func (v *appleVerifier) checkAuthData(av authDataView) string {
	want := sha256.Sum256([]byte(v.cfg.AppleAppID))
	if subtle.ConstantTimeCompare(av.rpIDHash[:], want[:]) != 1 {
		return aaReasonRPIDMismatch
	}
	if av.flags&0x01 == 0 { // UP (user presence) required
		return aaReasonFlags
	}
	return ""
}

// bumpCounter enforces strict monotonicity of the signature counter for
// keyID and persists the new high-water mark. Returns false on replay.
func (v *appleVerifier) bumpCounter(keyID string, pub *ecdsa.PublicKey, counter uint32) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if counter <= uint32(v.counters[keyID]) {
		return false
	}
	v.counters[keyID] = uint64(counter)
	v.keys[keyID] = pub
	if v.sink != nil {
		persist.Save(v.sink, attestCounterKind, attestSnapshotTenant, keyID, attestCounterState{
			Counter:   uint64(counter),
			KeyPoint:  hex.EncodeToString(p256Point(pub)),
			UpdatedAt: v.now(),
		})
	}
	return true
}

// verifyAttestation validates the enrollment attestation object.
func (v *appleVerifier) verifyAttestation(att Attestation, at time.Time) AttestVerdict {
	objBytes, err := b64DecodeLoose(att.Object)
	if err != nil {
		return v.fail(aaReasonMalformed, at)
	}
	obj, err := cborDecode(objBytes)
	if err != nil {
		return v.fail(aaReasonMalformed, at)
	}
	objMap, err := cborMap(obj)
	if err != nil {
		return v.fail(aaReasonMalformed, at)
	}
	if fmtStr, _ := objMap["fmt"].(string); fmtStr != "apple-appattest" {
		return v.fail(aaReasonBadFmt, at)
	}
	attStmt, err := cborMap(objMap["attStmt"])
	if err != nil {
		return v.fail(aaReasonMalformed, at)
	}
	authDataRaw, err := cborBytes(objMap["authData"])
	if err != nil {
		return v.fail(aaReasonMalformed, at)
	}
	// x5c: [credential cert, intermediates...]
	x5cRaw, ok := attStmt["x5c"].([]any)
	if !ok || len(x5cRaw) < 1 {
		return v.fail(aaReasonMalformed, at)
	}
	certs := make([]*x509.Certificate, 0, len(x5cRaw))
	for _, raw := range x5cRaw {
		der, err := cborBytes(raw)
		if err != nil {
			return v.fail(aaReasonMalformed, at)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return v.fail(aaReasonMalformed, at)
		}
		certs = append(certs, cert)
	}
	// Receipt: presence required. Contents are NOT decoded — documented
	// honest limit (receipt risk metrics are not analysed here).
	receipt, err := cborBytes(attStmt["receipt"])
	if err != nil || len(receipt) == 0 {
		return v.fail(aaReasonReceiptMissing, at)
	}
	if v.roots == nil {
		return v.fail(aaReasonChain, at) // misconfigured root pin: fail closed
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	leaf := certs[0]
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         v.roots,
		Intermediates: inter,
		CurrentTime:   v.now(),
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		return v.fail(aaReasonChain, at)
	}
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return v.fail(aaReasonKeyType, at)
	}
	// keyId binding: SHA-256 over the uncompressed SEC 1 point.
	keyID := sha256.Sum256(p256Point(pub))
	presented, err := decodeKeyID(att.KeyID)
	if err != nil || subtle.ConstantTimeCompare(presented, keyID[:]) != 1 {
		return v.fail(aaReasonKeyIDMismatch, at)
	}
	av, err := parseAuthData(authDataRaw)
	if err != nil {
		return v.fail(aaReasonMalformed, at)
	}
	if reason := v.checkAuthData(av); reason != "" {
		return v.fail(reason, at)
	}
	if !v.bumpCounter(hex.EncodeToString(keyID[:]), pub, av.counter) {
		return v.fail(aaReasonCounterReplay, at)
	}
	return AttestVerdict{
		Provider: AttestProviderAppAttest,
		Outcome:  AttestOutcomePassed,
		KeyRef:   hex.EncodeToString(keyID[:])[:16],
		At:       at,
	}
}

// verifyAssertion validates an ongoing assertion against the registered
// credential key and the liveness nonce.
func (v *appleVerifier) verifyAssertion(att Attestation, nonce string, at time.Time) AttestVerdict {
	keyIDBytes, err := decodeKeyID(att.KeyID)
	if err != nil {
		return v.fail(aaReasonKeyIDMismatch, at)
	}
	keyID := hex.EncodeToString(keyIDBytes)
	assertionBytes, err := b64DecodeLoose(att.Assertion)
	if err != nil {
		return v.fail(aaReasonMalformed, at)
	}
	dec, err := cborDecode(assertionBytes)
	if err != nil {
		return v.fail(aaReasonMalformed, at)
	}
	assertMap, err := cborMap(dec)
	if err != nil {
		return v.fail(aaReasonMalformed, at)
	}
	authDataRaw, err := cborBytes(assertMap["authenticatorData"])
	if err != nil {
		return v.fail(aaReasonMalformed, at)
	}
	sig, err := cborBytes(assertMap["signature"])
	if err != nil || len(sig) == 0 {
		return v.fail(aaReasonMalformed, at)
	}
	v.mu.Lock()
	pub, ok := v.keys[keyID]
	v.mu.Unlock()
	if !ok {
		return v.fail(aaReasonUnknownKey, at)
	}
	av, err := parseAuthData(authDataRaw)
	if err != nil {
		return v.fail(aaReasonMalformed, at)
	}
	if reason := v.checkAuthData(av); reason != "" {
		return v.fail(reason, at)
	}
	// Challenge binding: clientData IS the liveness nonce; its SHA-256 is
	// the clientDataHash the device signed over.
	clientData, err := b64DecodeLoose(att.ClientData)
	if err != nil || subtle.ConstantTimeCompare(clientData, []byte(nonce)) != 1 {
		return v.fail(aaReasonClientData, at)
	}
	clientDataHash := sha256.Sum256(clientData)
	digest := sha256.Sum256(append(append([]byte(nil), authDataRaw...), clientDataHash[:]...))
	// Signature FIRST: a forged assertion with an inflated counter must not
	// be able to burn the counter and lock the genuine device out (DoS).
	if !ecdsa.VerifyASN1(pub, digest[:], sig) {
		return v.fail(aaReasonBadSignature, at)
	}
	if !v.bumpCounter(keyID, pub, av.counter) {
		return v.fail(aaReasonCounterReplay, at)
	}
	return AttestVerdict{
		Provider: AttestProviderAppAttest,
		Outcome:  AttestOutcomePassed,
		KeyRef:   keyID[:16],
		At:       at,
	}
}
