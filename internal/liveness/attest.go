// attest.go — Wave 30 (Track C): device-attestation verification seam for
// the challenge-response liveness engine. It closes the documented
// "client-side capture integrity" gap (docs/LIVENESS.md honest caveats): a
// fully compromised client can lie about action results, so the verify path
// can now demand (or merely record) cryptographic proof that the response
// came from a genuine app on real hardware:
//
//   - Google Play Integrity (attest_play.go): the signed verdict JWT is
//     verified RS256 against Google's public keys
//     (https://www.googleapis.com/oauth2/v3/certs) with the same JWKS
//     discipline as internal/keycloak (TTL cache, kid refresh,
//     single-flight, negative cache — internal/keycloak's client is
//     package-private, so a minimal local equivalent lives here).
//     exp/iat/aud (package name), nonce binding to the liveness challenge
//     nonce, appRecognitionVerdict == PLAY_RECOGNIZED and deviceIntegrity
//     MEETS_DEVICE_INTEGRITY are enforced; accountDetails licensing is
//     optional (PLAY_INTEGRITY_REQUIRE_LICENSED).
//   - Apple App Attest (attest_apple.go): the attestation object
//     (CBOR fmt="apple-appattest", parsed with the stdlib-only subset in
//     attest_cbor.go — no new external deps) is validated against the
//     pinned Apple App Attestation root CA, the counter is enforced
//     monotonic per keyId (in-memory + write-through snapshot persistence
//     for restart safety), and assertions are verified as ECDSA-P256 over
//     authenticatorData || SHA256(clientData) with clientData bound to the
//     liveness nonce.
//
// Policy (ATTEST_MODE):
//
//	off     — default; the seam is inert, zero behaviour change.
//	report  — attestation is verified when presented and the coarse verdict
//	          is recorded on the challenge/audit; a FAILED verdict adds the
//	          attestation_failed risk flag (weight 40) on the enclosing
//	          eKYC session. Never blocks the flow.
//	require — fail-closed on the challenge verify path for action-paired
//	          (high-assurance) challenges: 403 ATTESTATION_REQUIRED when the
//	          attestation is absent, 403 ATTESTATION_FAILED when it does not
//	          verify, 503 ATTESTATION_UNCONFIGURED when the provider keys/
//	          endpoints are not configured. Unpaired challenges keep report
//	          semantics unless ATTEST_REQUIRE_ALL=true.
//
// Only COARSE verdict metadata (provider, outcome, reason, key reference)
// is ever recorded — raw tokens, attestation objects and assertion bytes
// are verified in memory and discarded, never stored, persisted or logged.
package liveness

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/persist"
)

// AttestMode is the attestation enforcement policy (ATTEST_MODE).
type AttestMode int

const (
	// AttestOff disables the seam entirely (default — zero behaviour change).
	AttestOff AttestMode = iota
	// AttestReport verifies-and-records without blocking; failures surface
	// as the attestation_failed eKYC risk flag (weight 40).
	AttestReport
	// AttestRequire fails closed on action-paired challenge verification.
	AttestRequire
)

// Coarse attestation outcomes recorded on the challenge/audit.
const (
	AttestOutcomePassed       = "passed"
	AttestOutcomeFailed       = "failed"
	AttestOutcomeAbsent       = "absent"       // client presented none
	AttestOutcomeUnconfigured = "unconfigured" // provider keys/endpoints unset
)

// Provider identifiers accepted in Attestation.Provider.
const (
	AttestProviderPlayIntegrity = "play_integrity"
	AttestProviderAppAttest     = "app_attest"
)

// Fail-closed attestation errors. Handlers map them:
//
//	ErrAttestationRequired     -> 403 ATTESTATION_REQUIRED
//	ErrAttestationFailed       -> 403 ATTESTATION_FAILED
//	ErrAttestationUnconfigured -> 503 ATTESTATION_UNCONFIGURED
var (
	ErrAttestationRequired     = errors.New("liveness: device attestation is required for this action")
	ErrAttestationFailed       = errors.New("liveness: device attestation verification failed")
	ErrAttestationUnconfigured = errors.New("liveness: device attestation not configured (provider keys/endpoints unset)")
)

// Attestation is the client-supplied device proof on the challenge verify
// path. Exactly one provider's fields are populated:
//
//	play_integrity: Token = the Play Integrity verdict JWT.
//	app_attest:     KeyID (hex or base64 SHA-256 of the credential public
//	                key) plus Object (base64 attestation object, enrollment)
//	                and/or Assertion + ClientData (base64) for the ongoing
//	                proof. ClientData MUST be exactly the challenge nonce —
//	                its SHA-256 is the clientDataHash in the signature.
//
// The struct is request-scoped: it is verified and discarded, never
// stored or logged.
type Attestation struct {
	Provider   string `json:"provider"`
	Token      string `json:"token,omitempty"`
	KeyID      string `json:"key_id,omitempty"`
	Object     string `json:"object,omitempty"`
	Assertion  string `json:"assertion,omitempty"`
	ClientData string `json:"client_data,omitempty"`
}

// AttestVerdict is the COARSE outcome of attestation verification. It is
// the only attestation-derived data allowed on the challenge record, the
// eKYC session risk flags and the audit chain — never raw tokens, DER
// certificates or assertion bytes.
type AttestVerdict struct {
	Provider string    `json:"provider"`          // play_integrity | app_attest | none
	Outcome  string    `json:"outcome"`           // passed | failed | absent | unconfigured
	Reason   string    `json:"reason,omitempty"`  // coarse machine code (see below)
	KeyRef   string    `json:"key_ref,omitempty"` // app_attest: hex keyId (truncated)
	At       time.Time `json:"at,omitempty"`
}

// AttestConfig configures the verification seam. Built by
// AttestConfigFromEnv; tests construct it directly.
type AttestConfig struct {
	Mode AttestMode
	// Skew bounds acceptable clock error on exp/iat and certificate
	// validity (ATTEST_STRICT_CLOCK_SKEW seconds, default 60).
	Skew time.Duration
	// RequireAll extends require-mode enforcement to UNPAIRED challenges
	// (ATTEST_REQUIRE_ALL). Default false: require applies to action-paired
	// challenges (the at/above-pairing-threshold class) only.
	RequireAll bool

	// PlayPackage is the expected Android package name (aud +
	// requestDetails.requestPackageName) — PLAY_INTEGRITY_PACKAGE.
	PlayPackage string
	// PlayJWKSURL is Google's JWKS endpoint — PLAY_INTEGRITY_JWKS_URL,
	// default DefaultPlayJWKSURL. Tests point it at an httptest server.
	PlayJWKSURL string
	// PlayRequireLicensed also demands accountDetails.appLicensingVerdict
	// == "LICENSED" when the claim is present (PLAY_INTEGRITY_REQUIRE_
	// LICENSED, default false — licensing is optional per policy).
	PlayRequireLicensed bool

	// AppleAppID is "<teamID>.<bundleID>" (APP_ATTEST_APP_ID); the
	// authenticator rpIdHash must equal SHA256(AppleAppID).
	AppleAppID string
	// AppleRootPEM overrides the pinned Apple App Attestation root CA
	// (APP_ATTEST_ROOT_CA_PEM). Empty uses the embedded pin. Tests inject a
	// generated test CA — production must NEVER override.
	AppleRootPEM []byte
}

// DefaultPlayJWKSURL is Google's public signing-key endpoint.
const DefaultPlayJWKSURL = "https://www.googleapis.com/oauth2/v3/certs"

// DefaultAttestClockSkew is the default acceptable clock error.
const DefaultAttestClockSkew = 60 * time.Second

// AttestModeFromEnv parses ATTEST_MODE (off|report|require); unset or
// unrecognised values yield AttestOff (fail-safe: a typo can never
// silently weaken a configured "require" — it disables the whole seam,
// which surfaces as unconfigured 503s only if something depends on it;
// ops alerting should watch startup logs).
func AttestModeFromEnv() AttestMode {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ATTEST_MODE"))) {
	case "report":
		return AttestReport
	case "require":
		return AttestRequire
	default:
		return AttestOff
	}
}

// AttestSkewFromEnv parses ATTEST_STRICT_CLOCK_SKEW (seconds).
func AttestSkewFromEnv() time.Duration {
	if v := strings.TrimSpace(os.Getenv("ATTEST_STRICT_CLOCK_SKEW")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			return time.Duration(n) * time.Second
		}
	}
	return DefaultAttestClockSkew
}

// AttestConfigFromEnv builds the seam configuration from the environment.
func AttestConfigFromEnv() AttestConfig {
	cfg := AttestConfig{
		Mode:         AttestModeFromEnv(),
		Skew:         AttestSkewFromEnv(),
		RequireAll:   strings.EqualFold(strings.TrimSpace(os.Getenv("ATTEST_REQUIRE_ALL")), "true"),
		PlayPackage:  strings.TrimSpace(os.Getenv("PLAY_INTEGRITY_PACKAGE")),
		PlayJWKSURL:  strings.TrimSpace(os.Getenv("PLAY_INTEGRITY_JWKS_URL")),
		AppleAppID:   strings.TrimSpace(os.Getenv("APP_ATTEST_APP_ID")),
		AppleRootPEM: []byte(strings.TrimSpace(os.Getenv("APP_ATTEST_ROOT_CA_PEM"))),
	}
	cfg.PlayRequireLicensed = strings.EqualFold(strings.TrimSpace(os.Getenv("PLAY_INTEGRITY_REQUIRE_LICENSED")), "true")
	return cfg
}

// Verifier verifies device attestations for one engine. Safe for
// concurrent use. Construct with NewAttestVerifier.
type Verifier struct {
	cfg   AttestConfig
	play  *playVerifier  // nil unless PlayPackage is set
	apple *appleVerifier // nil unless AppleAppID is set
	now   func() time.Time
}

// NewAttestVerifier builds a Verifier from cfg. Provider verifiers are
// only constructed when their identifying config is present
// (PLAY_INTEGRITY_PACKAGE / APP_ATTEST_APP_ID); an AttestConfig with
// neither yields a verifier whose every verdict is "unconfigured" — which
// ATTEST_MODE=require turns into fail-closed 503s.
func NewAttestVerifier(cfg AttestConfig) *Verifier {
	if cfg.Skew < 0 {
		cfg.Skew = DefaultAttestClockSkew
	}
	v := &Verifier{cfg: cfg, now: func() time.Time { return time.Now().UTC() }}
	if cfg.PlayPackage != "" {
		v.play = newPlayVerifier(cfg, v.now)
	}
	if cfg.AppleAppID != "" {
		v.apple = newAppleVerifier(cfg, v.now)
	}
	return v
}

// SetClock overrides the verifier clock (tests).
func (v *Verifier) SetClock(f func() time.Time) {
	v.now = f
	if v.play != nil {
		v.play.now = f
	}
	if v.apple != nil {
		v.apple.now = f
	}
}

// Mode reports the configured policy mode.
func (v *Verifier) Mode() AttestMode { return v.cfg.Mode }

// Configured reports whether at least one provider verifier is wired.
func (v *Verifier) Configured() bool { return v.play != nil || v.apple != nil }

// RequiresFor reports whether require-mode enforcement applies to this
// challenge: action-paired challenges always; unpaired only under
// ATTEST_REQUIRE_ALL.
func (v *Verifier) RequiresFor(c Challenge) bool {
	if v == nil || v.cfg.Mode != AttestRequire {
		return false
	}
	return c.BindingHash != "" || v.cfg.RequireAll
}

// Verify checks one presented attestation against the expected challenge
// nonce and returns the COARSE verdict (never raw material). A nil
// receiver or a missing provider configuration yields an "unconfigured"
// verdict — the caller maps it per policy mode.
func (v *Verifier) Verify(ctx context.Context, att Attestation, nonce string) AttestVerdict {
	at := v.now()
	if v == nil || !v.Configured() {
		return AttestVerdict{Provider: att.Provider, Outcome: AttestOutcomeUnconfigured, Reason: "no_provider_configured", At: at}
	}
	switch strings.ToLower(strings.TrimSpace(att.Provider)) {
	case AttestProviderPlayIntegrity:
		if v.play == nil {
			return AttestVerdict{Provider: att.Provider, Outcome: AttestOutcomeUnconfigured, Reason: "play_integrity_unconfigured", At: at}
		}
		return v.play.verify(ctx, att.Token, nonce, at)
	case AttestProviderAppAttest:
		if v.apple == nil {
			return AttestVerdict{Provider: att.Provider, Outcome: AttestOutcomeUnconfigured, Reason: "app_attest_unconfigured", At: at}
		}
		return v.apple.verify(att, nonce, at)
	default:
		return AttestVerdict{Provider: att.Provider, Outcome: AttestOutcomeFailed, Reason: "unknown_provider", At: at}
	}
}

// AttachSink wires write-through snapshot persistence of the App Attest
// counter registry (persist framework, kind liveness.attest_counter).
// Nil-safe: a no-op when no Apple verifier is configured.
func (v *Verifier) AttachSink(s persist.Sink) {
	if v != nil && v.apple != nil {
		v.apple.attachSink(s)
	}
}

// Restore rehydrates the App Attest counter registry from boot snapshots;
// foreign kinds are ignored. Counters restore monotonic-max so a stale
// duplicate snapshot can never rewind a counter.
func (v *Verifier) Restore(snaps []persist.Snapshot) error {
	if v == nil || v.apple == nil {
		return nil
	}
	return v.apple.restore(snaps)
}

// ---------------------------------------------------------------------------
// Engine integration
// ---------------------------------------------------------------------------

// SetAttestation wires the device-attestation verifier (Wave 30 Track C).
// A nil verifier (or AttestOff) leaves the engine byte-for-byte compatible
// with the pre-attestation behaviour.
func (e *Engine) SetAttestation(v *Verifier) { e.mu.Lock(); e.attest = v; e.mu.Unlock() }

// AttachAttestationSink wires snapshot persistence of the App Attest
// counter registry through to the configured verifier (nil-safe).
func (e *Engine) AttachAttestationSink(s persist.Sink) {
	e.mu.Lock()
	v := e.attest
	e.mu.Unlock()
	if v != nil {
		v.AttachSink(s)
	}
}

// RestoreAttestation rehydrates attestation state (App Attest counters)
// from boot snapshots; foreign kinds ignored. Nil-safe.
func (e *Engine) RestoreAttestation(snaps []persist.Snapshot) error {
	e.mu.Lock()
	v := e.attest
	e.mu.Unlock()
	if v == nil {
		return nil
	}
	return v.Restore(snaps)
}

// recordAttestation attaches the coarse verdict to the live challenge
// record (audit/snapshot surface). Raw attestation material never reaches
// the record.
func (e *Engine) recordAttestation(challengeID string, av AttestVerdict) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c, ok := e.byID[challengeID]; ok {
		cp := av
		c.Attestation = &cp
	}
}

// checkAttestation runs the attestation policy for an already-verified
// challenge. It returns the coarse verdict (also recorded on the live
// challenge) and, when require-mode enforcement applies to this challenge,
// the fail-closed error. The challenge stays consumed on failure —
// consistent with incomplete-response semantics (no partial-probe retry).
func (e *Engine) checkAttestation(ctx context.Context, c Challenge, att *Attestation) (AttestVerdict, error) {
	e.mu.Lock()
	v := e.attest
	e.mu.Unlock()
	if v == nil || v.Mode() == AttestOff {
		return AttestVerdict{}, nil
	}
	var av AttestVerdict
	switch {
	case att == nil || strings.TrimSpace(att.Provider) == "":
		av = AttestVerdict{Provider: "none", Outcome: AttestOutcomeAbsent, At: v.now()}
		e.recordAttestation(c.ID, av)
		if v.RequiresFor(c) {
			return av, ErrAttestationRequired
		}
		return av, nil
	default:
		av = v.Verify(ctx, *att, c.Nonce)
		e.recordAttestation(c.ID, av)
		if !v.RequiresFor(c) {
			return av, nil
		}
		switch av.Outcome {
		case AttestOutcomePassed:
			return av, nil
		case AttestOutcomeUnconfigured:
			return av, ErrAttestationUnconfigured
		default:
			return av, ErrAttestationFailed
		}
	}
}

// RespondDetailedAttested is RespondDetailed plus device attestation
// (Wave 30 Track C). att may be nil; behaviour is then exactly
// RespondDetailed unless the policy mode requires attestation for this
// challenge, in which case it fails closed with ErrAttestationRequired.
func (e *Engine) RespondDetailedAttested(ctx context.Context, challengeID, nonce string, results []ActionResult, att *Attestation) (Verdict, Challenge, error) {
	c, err := e.Verify(challengeID, nonce)
	if err != nil {
		return Verdict{}, Challenge{}, err
	}
	av, aerr := e.checkAttestation(ctx, c, att)
	if av.Outcome != "" {
		c.Attestation = &av
	}
	if aerr != nil {
		return Verdict{ChallengeID: c.ID, SessionID: c.SessionID, Actions: c.Actions}, c, aerr
	}
	return e.scoreVerified(c, results)
}

// scoreVerified factors out the scoring half of RespondDetailed so the
// attested variant shares exactly the same verdict rule.
func (e *Engine) scoreVerified(c Challenge, results []ActionResult) (Verdict, Challenge, error) {
	got := map[Action]ActionResult{}
	for _, r := range results {
		got[r.Action] = r
	}
	allPassed := true
	sum := 0.0
	for _, a := range c.Actions {
		r, ok := got[a]
		if !ok {
			return Verdict{ChallengeID: c.ID, SessionID: c.SessionID, Actions: c.Actions}, c, ErrIncompleteResponse
		}
		allPassed = allPassed && r.Passed
		sum += r.Score
	}
	mean := sum / float64(len(c.Actions))
	e.mu.Lock()
	threshold := e.threshold
	e.mu.Unlock()
	return Verdict{
		ChallengeID: c.ID,
		SessionID:   c.SessionID,
		Actions:     c.Actions,
		Score:       mean,
		Passed:      allPassed && mean >= threshold,
	}, c, nil
}

// ---------------------------------------------------------------------------
// Small shared helpers
// ---------------------------------------------------------------------------

// b64DecodeLoose accepts standard/URL base64, padded or raw (clients vary).
func b64DecodeLoose(s string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("liveness: invalid base64")
}

// verifyRS256 verifies an RS256 JWT (header.payload.signature) against key.
func verifyRS256(key *rsa.PublicKey, headerAndPayload string, sig []byte) error {
	digest := sha256.Sum256([]byte(headerAndPayload))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig); err != nil {
		return fmt.Errorf("liveness: RS256 verification failed: %w", err)
	}
	return nil
}

// decodeJWTSegment base64url-decodes and JSON-unmarshals one JWT segment.
func decodeJWTSegment(seg string, out any) error {
	raw, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}
