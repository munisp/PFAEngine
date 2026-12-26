// Package esign implements digital agreement execution (Wave 13 Track A)
// for the R1 PenCom digitalisation circular (PenCom/INSP/CIR/Surv/2026/927):
// a document submitted through the docupload portal is EXECUTED by its
// subject via an OTP-gated signing session, and the executed document is
// frozen with a cryptographic hash into a per-tenant hash-chained freeze
// ledger, with the full signing context (IP address, timestamp, device id,
// OTP reference) mirrored into the WORM audit chain.
//
// Flow:
//
//	NewSession — fetches the document bytes through the DocumentSource
//	  seam, computes the agreement_hash (SHA-256 over the bytes,
//	  cross-checked against the upload-time SHA-256 docupload recorded;
//	  divergence fails closed — a tampered blob can never be executed),
//	  and issues a one-time code through the OTPSender seam. With no
//	  sender wired the engine fails CLOSED: the session is created but
//	  stays PENDING with an explicit status_reason and can never be
//	  signed.
//	Sign — verifies the OTP (constant-time hash comparison, TTL-bound),
//	  captures the signer identity + edge-verified IP + device id + user
//	  agent + timestamp, computes the executed hash
//	  SHA-256(agreement_hash | signer | timestamp), and appends a
//	  document_freeze chain row (per-tenant advisory-lock serialization,
//	  same fork analysis as internal/store/audit_repo.go). A WORM audit
//	  record carries the full signing context.
//	Verify — recomputes the freeze evidence for a document: frozen flag,
//	  executed hash, per-tenant chain integrity, and the session summary.
//	ExpireStale — the expiry sweep: PENDING sessions past their OTP TTL
//	  flip to EXPIRED (terminal).
//
// Durability (NFR-10): the engine keeps its fast in-memory projection and
// writes through to a Repo on every mutation (best-effort — failures are
// reported to persist.OnError, never fatal to the hot path, mirroring the
// audit store's degraded mode); Restore rehydrates per tenant at boot with
// DB-wins semantics. See db/migrations/0026_esign.sql.
package esign

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/persist"
)

// SubjectType enumerates the signable subjects (digital onboarding AND
// benefits processing per the circular, plus member self-service).
type SubjectType string

const (
	SubjectMember       SubjectType = "member"
	SubjectBenefitClaim SubjectType = "benefit_claim"
	SubjectOnboarding   SubjectType = "onboarding"
)

// Status is the signing-session lifecycle. PENDING is the only live state;
// SIGNED/EXPIRED/CANCELLED are terminal and never reopen.
type Status string

const (
	StatusPending   Status = "PENDING"
	StatusSigned    Status = "SIGNED"
	StatusExpired   Status = "EXPIRED"
	StatusCancelled Status = "CANCELLED"
)

// Domain errors (routes map them onto HTTP statuses).
var (
	ErrNotFound             = errors.New("esign: session not found")
	ErrDocumentFrozen       = errors.New("esign: document already executed and frozen")
	ErrSessionNotPending    = errors.New("esign: session is not awaiting signature")
	ErrOTPInvalid           = errors.New("esign: invalid one-time code")
	ErrOTPExpired           = errors.New("esign: one-time code expired")
	ErrOTPNotIssued         = errors.New("esign: session has no issued OTP (sender unconfigured)")
	ErrNoDocumentSource     = errors.New("esign: document source not configured")
	ErrDocumentNotFound     = errors.New("esign: document not found")
	ErrDocumentHashMismatch = errors.New("esign: document bytes diverge from the upload-time SHA-256 (tamper evidence)")
	// ErrOTPDestinationUnknown is the Wave 19 fail-closed outcome when a
	// session has no resolvable OTP destination phone: no explicit phone
	// was supplied and the wired PhoneResolver (member prefs/contact
	// record) has no current number for the subject. No code is ever
	// dispatched — never to a stale or wrong number.
	ErrOTPDestinationUnknown = errors.New("esign: no resolvable OTP destination phone (fail-closed)")
)

// ReasonOTPSenderUnconfigured is the explicit fail-closed reason recorded
// on a PENDING session when no OTPSender seam is wired.
const ReasonOTPSenderUnconfigured = "otp sender not configured — signing unavailable (fail-closed)"

// OTPTTL is the one-time-code validity window.
const OTPTTL = 10 * time.Minute

// Session is one OTP-gated agreement-execution session.
type Session struct {
	TenantID      string      `json:"tenant_id"`
	ID            string      `json:"id"`
	SubjectType   SubjectType `json:"subject_type"`
	SubjectID     string      `json:"subject_id"`
	DocumentID    string      `json:"document_id"`
	AgreementHash string      `json:"agreement_hash"`
	Status        Status      `json:"status"`
	StatusReason  string      `json:"status_reason,omitempty"`
	OTPRef        string      `json:"otp_ref,omitempty"`
	OTPCodeHash   string      `json:"-"` // SHA-256 of the code; never serialized to clients
	OTPExpiresAt  *time.Time  `json:"otp_expires_at,omitempty"`
	// Destination is the resolved OTP phone (explicit input or the prefs
	// resolution). Never serialized (PII): the WORM audit records only the
	// resolution SOURCE, never the number.
	Destination   string `json:"-"`
	OTPDestSource string `json:"otp_dest_source,omitempty"` // explicit | prefs | legacy-subject

	SignedBy        string     `json:"signed_by,omitempty"`
	SignedAt        *time.Time `json:"signed_at,omitempty"`
	SignerIP        string     `json:"signer_ip,omitempty"`
	SignerDeviceID  string     `json:"signer_device_id,omitempty"`
	SignerUserAgent string     `json:"signer_user_agent,omitempty"`
	// RequireLiveness (Wave 20) marks a high-assurance ceremony: signing
	// additionally demands a valid liveness pairing ticket bound to this
	// session (action_type "esign", action_ref = session id). Enforced by
	// the member-svc sign route against internal/liveness.Pairing;
	// persisted (db/migrations/0040_esign_require_liveness.sql) so a
	// restart can never silently downgrade the requirement.
	RequireLiveness bool      `json:"require_liveness,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// Freeze is one row of the executed-document freeze ledger. Rows form a
// per-tenant hash chain: H(n) = sha256(H(n-1) | freeze row). The row hash
// is derived (FreezeHash) and therefore not stored — PrevHash links rows.
type Freeze struct {
	TenantID       string    `json:"tenant_id"`
	DocumentID     string    `json:"document_id"`
	FrozenHash     string    `json:"frozen_hash"`
	FreezeReason   string    `json:"freeze_reason"`
	ESignSessionID string    `json:"esign_session_id,omitempty"`
	FrozenBy       string    `json:"frozen_by"`
	FrozenAt       time.Time `json:"frozen_at"`
	PrevHash       string    `json:"prev_hash"`
	Seq            uint64    `json:"seq"`
}

// FreezeHash derives the chain-link hash H(n) of a freeze row whose Seq is
// set: sha256 over the previous tip and the canonical row fields. frozen_at
// is truncated to timestamptz microsecond precision at write time so a row
// loaded back from the durable store re-verifies byte-for-byte (same
// fidelity rule as audit.ComputeHash).
func FreezeHash(prev string, f *Freeze) string {
	h := sha256.New()
	h.Write([]byte(prev))
	h.Write([]byte(fmt.Sprintf("%d|%s|%s|%s|%s|%s|%s|%s",
		f.Seq, f.TenantID, f.DocumentID, f.FrozenHash, f.FreezeReason,
		f.ESignSessionID, f.FrozenBy, f.FrozenAt.UTC().Format(time.RFC3339Nano))))
	return hex.EncodeToString(h.Sum(nil))
}

// ExecutedHash computes the executed-document hash the circular requires:
// SHA-256(agreement_hash | signer | timestamp). It binds the executed
// agreement bytes to the verified signer identity and the execution time.
func ExecutedHash(agreementHash, signer string, at time.Time) string {
	h := sha256.New()
	h.Write([]byte(agreementHash))
	h.Write([]byte("|"))
	h.Write([]byte(signer))
	h.Write([]byte("|"))
	h.Write([]byte(at.UTC().Format(time.RFC3339Nano)))
	return hex.EncodeToString(h.Sum(nil))
}

// DocumentSource is the seam that returns the agreement bytes for hashing.
// The upload-time SHA-256 (hex, "" when unknown) is returned alongside so
// the engine can fail closed on divergence (tamper evidence). The member-svc
// adapter resolves the docupload metadata + blobstore object; tests use
// fakes.
type DocumentSource interface {
	Document(ctx context.Context, tenantID, documentID string) (content []byte, sha256Hex string, err error)
}

// OTPSender delivers the one-time signing code (INT-07 channel seam).
// Implementations: MockOTPSender (dev), NotifyOTPSender (production, over
// the templated notify service). The engine fails CLOSED when no sender is
// wired.
type OTPSender interface {
	SendOTP(ctx context.Context, tenantID string, s Session, code string) (ref string, err error)
}

// PhoneResolver is the Wave 19 seam that resolves a session subject
// (member id) to their CURRENT phone number from the member prefs /
// contact record (internal/prefs PersistentStore in member-svc). The
// engine consults it only when the request carries no explicit phone,
// and fails CLOSED (ErrOTPDestinationUnknown) when the resolver has no
// number — a code is never dispatched to a stale or wrong destination.
type PhoneResolver interface {
	PhoneFor(ctx context.Context, tenantID, subjectID string) (phone string, ok bool)
}

// Recorder is the WORM audit sink (*audit.Store satisfies it).
type Recorder interface {
	Append(audit.Record) audit.Event
}

// SessionSummary is the condensed session view embedded in freeze evidence.
type SessionSummary struct {
	ID          string      `json:"id"`
	SubjectType SubjectType `json:"subject_type"`
	SubjectID   string      `json:"subject_id"`
	Status      Status      `json:"status"`
	SignedBy    string      `json:"signed_by,omitempty"`
	SignedAt    *time.Time  `json:"signed_at,omitempty"`
}

// Evidence is the Verify output: freeze status, the executed hash, chain
// integrity and the signing-session summary for one document.
type Evidence struct {
	DocumentID string          `json:"document_id"`
	Frozen     bool            `json:"frozen"`
	Hash       string          `json:"hash,omitempty"`
	ChainOK    bool            `json:"chain_ok"`
	Freeze     *Freeze         `json:"freeze,omitempty"`
	Session    *SessionSummary `json:"session,omitempty"`
}

// Engine manages signing sessions and the freeze ledger.
type Engine struct {
	mu       sync.Mutex
	sessions map[string]*Session           // keyed by session id
	seq      int                           // session id counter
	freezes  map[string]map[string]*Freeze // tenant -> document_id -> freeze
	tips     map[string]string             // tenant -> chain tip hash
	nextSeq  map[string]uint64             // tenant -> highest seq projected (in-memory mode)
	restored map[string]bool               // tenant fast-forwarded from Repo
	docs     DocumentSource
	otp      OTPSender
	phones   PhoneResolver
	rec      Recorder
	repo     Repo
	now      func() time.Time // test seam; defaults to time.Now
}

// New returns an in-memory engine; attach the seams with
// SetDocumentSource/SetOTPSender/SetAudit and AttachRepo for durability.
func New() *Engine {
	return &Engine{
		sessions: map[string]*Session{},
		freezes:  map[string]map[string]*Freeze{},
		tips:     map[string]string{},
		nextSeq:  map[string]uint64{},
		restored: map[string]bool{},
		now:      time.Now,
	}
}

// SetDocumentSource wires the agreement-bytes seam (nil-safe no-op).
func (e *Engine) SetDocumentSource(s DocumentSource) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.docs = s
}

// SetOTPSender wires the OTP delivery seam. Nil restores the fail-closed
// default (sessions are created PENDING with an explicit reason).
func (e *Engine) SetOTPSender(s OTPSender) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.otp = s
}

// SetPhoneResolver wires the Wave 19 OTP-destination resolution seam
// (member prefs/contact record). Nil restores the legacy behaviour:
// without a resolver and without an explicit phone the sender falls back
// to the subject id (dev/unwired seam only — production wiring always
// attaches the prefs resolver, and a resolver MISS is fail-closed).
func (e *Engine) SetPhoneResolver(r PhoneResolver) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.phones = r
}

// SetAudit wires the WORM audit recorder (nil-safe no-op).
func (e *Engine) SetAudit(r Recorder) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rec = r
}

// NewSessionInput is the NewSession request.
type NewSessionInput struct {
	TenantID    string
	SubjectType SubjectType
	SubjectID   string
	DocumentID  string
	Actor       string // verified identity that opened the session
	// Phone is the explicit OTP destination (E.164-ish). When empty the
	// engine resolves the destination via the wired PhoneResolver (member
	// prefs/contact record) and fails CLOSED when none is resolvable.
	Phone string
	// RequireLiveness (Wave 20) marks the ceremony high-assurance: signing
	// requires a liveness pairing ticket bound to the session (enforced in
	// the member-svc route; persisted with the session).
	RequireLiveness bool
}

// NewSession opens an OTP-gated signing session: the agreement hash is
// derived from the document bytes (fail-closed on tamper evidence) and the
// one-time code is dispatched through the OTPSender seam. Without a sender
// the session is still created — PENDING with an explicit reason — so the
// caller sees a truthful, inspectable state instead of a silent success.
func (e *Engine) NewSession(ctx context.Context, in NewSessionInput) (Session, error) {
	if in.TenantID == "" || in.SubjectID == "" || in.DocumentID == "" {
		return Session{}, errors.New("esign: tenant, subject_id and document_id are required")
	}
	switch in.SubjectType {
	case SubjectMember, SubjectBenefitClaim, SubjectOnboarding:
	default:
		return Session{}, fmt.Errorf("esign: unsupported subject_type %q", in.SubjectType)
	}
	e.mu.Lock()
	docs := e.docs
	e.mu.Unlock()
	if docs == nil {
		return Session{}, ErrNoDocumentSource
	}
	content, uploadSHA, err := docs.Document(ctx, in.TenantID, in.DocumentID)
	if err != nil {
		if errors.Is(err, ErrDocumentNotFound) {
			return Session{}, err
		}
		return Session{}, fmt.Errorf("esign: document fetch: %w", err)
	}
	sum := sha256.Sum256(content)
	agreementHash := hex.EncodeToString(sum[:])
	if uploadSHA != "" && !strings.EqualFold(uploadSHA, agreementHash) {
		return Session{}, ErrDocumentHashMismatch
	}

	now := e.now().UTC().Truncate(time.Microsecond)
	e.mu.Lock()
	e.ensureRestoredLocked(in.TenantID)
	e.seq++
	s := &Session{
		TenantID:        in.TenantID,
		ID:              fmt.Sprintf("esn-%06d", e.seq),
		SubjectType:     in.SubjectType,
		SubjectID:       in.SubjectID,
		DocumentID:      in.DocumentID,
		AgreementHash:   agreementHash,
		Status:          StatusPending,
		RequireLiveness: in.RequireLiveness,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	e.sessions[s.ID] = s
	out := *s
	otp := e.otp
	phones := e.phones
	e.mu.Unlock()

	// Fail-closed OTP issuance: no sender means the session stays PENDING
	// with an explicit reason and can never be signed.
	if otp == nil {
		e.mu.Lock()
		s.StatusReason = ReasonOTPSenderUnconfigured
		s.UpdatedAt = e.now().UTC().Truncate(time.Microsecond)
		out = *s
		e.mu.Unlock()
		e.appendAudit(audit.Record{
			TenantID: in.TenantID, Actor: in.Actor, Action: "esign.session_created",
			EntityType: "esign_session", EntityID: s.ID,
			After: map[string]any{
				"subject_type": string(s.SubjectType), "subject_id": s.SubjectID,
				"document_id": s.DocumentID, "agreement_hash": s.AgreementHash,
				"status": string(s.Status), "status_reason": s.StatusReason,
				"require_liveness": s.RequireLiveness,
			},
		})
		e.saveSession(out)
		return out, nil
	}
	// Wave 19: resolve the OTP destination phone. An explicit request
	// phone always wins; otherwise the wired PhoneResolver (member
	// prefs/contact record) supplies the subject's CURRENT number. A
	// resolver wired with no resolvable number is FAIL-CLOSED: no session
	// is created, the outcome is audited, and no code is ever dispatched
	// to a stale or wrong number. (No resolver wired = legacy dev seam:
	// the sender falls back to the subject id, unchanged.)
	dest := strings.TrimSpace(in.Phone)
	source := "legacy-subject"
	switch {
	case dest != "":
		source = "explicit"
	case phones != nil:
		if p, ok := phones.PhoneFor(ctx, in.TenantID, in.SubjectID); ok && strings.TrimSpace(p) != "" {
			dest, source = strings.TrimSpace(p), "prefs"
		} else {
			e.mu.Lock()
			delete(e.sessions, out.ID)
			e.mu.Unlock()
			// Audit the fail-closed outcome WITHOUT the phone (none was
			// resolved) — the source of truth is the audit chain.
			e.appendAudit(audit.Record{
				TenantID: in.TenantID, Actor: in.Actor, Action: "esign.otp_destination_unknown",
				EntityType: "esign_session", EntityID: out.ID,
				After: map[string]any{
					"subject_type": string(in.SubjectType), "subject_id": in.SubjectID,
					"document_id": in.DocumentID, "reason": "no resolvable OTP destination phone (fail-closed)",
				},
			})
			return Session{}, ErrOTPDestinationUnknown
		}
	}
	out.Destination = dest
	out.OTPDestSource = source

	code, err := generateOTP()
	if err != nil {
		return Session{}, fmt.Errorf("esign: otp generate: %w", err)
	}
	ref, err := otp.SendOTP(ctx, in.TenantID, out, code)
	if err != nil {
		// Dispatch failure is fail-closed: no session is created (the
		// caller cannot receive a code) and the failure is audited.
		e.mu.Lock()
		delete(e.sessions, out.ID)
		e.mu.Unlock()
		e.appendAudit(audit.Record{
			TenantID: in.TenantID, Actor: in.Actor, Action: "esign.otp_dispatch_failed",
			EntityType: "esign_session", EntityID: out.ID,
			After: map[string]any{"document_id": out.DocumentID, "error": err.Error()},
		})
		return Session{}, fmt.Errorf("esign: otp dispatch: %w", err)
	}
	expires := now.Add(OTPTTL)
	codeHash := sha256.Sum256([]byte(code))
	e.mu.Lock()
	s.OTPRef = ref
	s.OTPCodeHash = hex.EncodeToString(codeHash[:])
	s.OTPExpiresAt = &expires
	s.Destination = dest
	s.OTPDestSource = source
	s.UpdatedAt = e.now().UTC().Truncate(time.Microsecond)
	out = *s
	e.mu.Unlock()
	e.appendAudit(audit.Record{
		TenantID: in.TenantID, Actor: in.Actor, Action: "esign.session_created",
		EntityType: "esign_session", EntityID: s.ID,
		After: map[string]any{
			"subject_type": string(s.SubjectType), "subject_id": s.SubjectID,
			"document_id": s.DocumentID, "agreement_hash": s.AgreementHash,
			"status": string(s.Status), "require_liveness": s.RequireLiveness,
		},
	})
	e.appendAudit(audit.Record{
		TenantID: in.TenantID, Actor: in.Actor, Action: "esign.otp_issued",
		EntityType: "esign_session", EntityID: s.ID,
		// The code itself is never logged — ref + expiry + the resolution
		// SOURCE only (never the phone number — PII).
		After: map[string]any{"otp_ref": ref, "otp_expires_at": expires, "otp_dest_source": source},
	})
	e.saveSession(out)
	return out, nil
}

// SignInput is the Sign request: the one-time code plus the verified
// signing context captured at the edge (see routes_esign.go for the
// header-stripping note).
type SignInput struct {
	TenantID  string
	SessionID string
	OTP       string
	Signer    string // verified signer identity (claims actor)
	IP        string // edge-verified client IP
	DeviceID  string // X-Device-Id header
	UserAgent string
}

// Sign executes the agreement: OTP verification, signing-context capture,
// executed-hash computation, freeze-ledger append and the WORM audit
// record with the FULL signing context.
func (e *Engine) Sign(ctx context.Context, in SignInput) (Session, Freeze, error) {
	if in.Signer == "" {
		return Session{}, Freeze{}, errors.New("esign: verified signer identity required")
	}
	e.mu.Lock()
	e.ensureRestoredLocked(in.TenantID)
	s, ok := e.sessions[in.SessionID]
	if !ok || s.TenantID != in.TenantID {
		e.mu.Unlock()
		return Session{}, Freeze{}, ErrNotFound
	}
	if s.Status != StatusPending {
		e.mu.Unlock()
		return Session{}, Freeze{}, fmt.Errorf("%w (status %s)", ErrSessionNotPending, s.Status)
	}
	if s.OTPCodeHash == "" || s.OTPExpiresAt == nil {
		e.mu.Unlock()
		return Session{}, Freeze{}, ErrOTPNotIssued
	}
	now := e.now().UTC().Truncate(time.Microsecond)
	if now.After(*s.OTPExpiresAt) {
		s.Status = StatusExpired
		s.StatusReason = "one-time code expired"
		s.UpdatedAt = now
		out := *s
		e.mu.Unlock()
		e.saveSession(out)
		return Session{}, Freeze{}, ErrOTPExpired
	}
	codeHash := sha256.Sum256([]byte(in.OTP))
	stored, _ := hex.DecodeString(s.OTPCodeHash)
	if subtle.ConstantTimeCompare(codeHash[:], stored) != 1 {
		fail := audit.Record{
			TenantID: in.TenantID, Actor: in.Signer, Action: "esign.sign_failed",
			EntityType: "esign_session", EntityID: s.ID,
			SigningContext: &audit.SigningContext{
				IP: in.IP, DeviceID: in.DeviceID, UserAgent: in.UserAgent,
				OTPRef: s.OTPRef, At: now,
			},
			After: map[string]any{"reason": "invalid one-time code"},
		}
		e.mu.Unlock()
		e.appendAudit(fail)
		return Session{}, Freeze{}, ErrOTPInvalid
	}
	signingCtx := &audit.SigningContext{
		IP: in.IP, DeviceID: in.DeviceID, UserAgent: in.UserAgent,
		OTPRef: s.OTPRef, At: now,
	}
	// Execute: the frozen hash binds agreement bytes + signer + timestamp.
	frozenHash := ExecutedHash(s.AgreementHash, in.Signer, now)
	fr := Freeze{
		TenantID:       in.TenantID,
		DocumentID:     s.DocumentID,
		FrozenHash:     frozenHash,
		FreezeReason:   "AGREEMENT_EXECUTED",
		ESignSessionID: s.ID,
		FrozenBy:       in.Signer,
		FrozenAt:       now,
	}
	repo := e.repo
	if repo != nil {
		stored, err := repo.Freeze(ctx, fr)
		if err != nil {
			e.mu.Unlock()
			if errors.Is(err, ErrDocumentFrozen) {
				// Domain conflict (the document is already frozen), not an
				// infrastructure failure — fail closed to the caller.
				return Session{}, Freeze{}, err
			}
			// Degraded mode (mirrors the audit store): report and fall
			// through to the in-memory chain; boot Restore reconciles.
			persist.OnError(fmt.Errorf("esign: freeze write-through: %w", err))
			e.mu.Lock()
		} else {
			e.appendFreezeLocked(stored)
			fr = stored
		}
	}
	if fr.Seq == 0 { // in-memory chain (no repo, or degraded fallback)
		if _, frozen := e.freezes[in.TenantID][s.DocumentID]; frozen {
			e.mu.Unlock()
			return Session{}, Freeze{}, ErrDocumentFrozen
		}
		fr.Seq = e.nextSeq[in.TenantID] + 1
		fr.PrevHash = e.tips[in.TenantID]
		e.appendFreezeLocked(fr)
	}
	s.Status = StatusSigned
	s.StatusReason = ""
	s.SignedBy = in.Signer
	s.SignedAt = &now
	s.SignerIP = in.IP
	s.SignerDeviceID = in.DeviceID
	s.SignerUserAgent = in.UserAgent
	s.UpdatedAt = now
	out := *s
	e.mu.Unlock()

	e.appendAudit(audit.Record{
		TenantID: in.TenantID, Actor: in.Signer, Action: "esign.document_signed",
		EntityType: "document", EntityID: s.DocumentID,
		SigningContext: signingCtx,
		// The full signing context is mirrored into After so the durable
		// chain hash covers it (ComputeHash canonicalizes After).
		After: map[string]any{
			"esign_session_id":  s.ID,
			"agreement_hash":    s.AgreementHash,
			"frozen_hash":       fr.FrozenHash,
			"freeze_seq":        fr.Seq,
			"freeze_prev_hash":  fr.PrevHash,
			"signed_by":         in.Signer,
			"signed_at":         now,
			"signer_ip":         in.IP,
			"signer_device_id":  in.DeviceID,
			"signer_user_agent": in.UserAgent,
			"otp_ref":           s.OTPRef,
		},
	})
	e.saveSession(out)
	return out, fr, nil
}

// appendFreezeLocked projects a freeze row into memory, advancing the
// tenant tip. Callers hold e.mu.
func (e *Engine) appendFreezeLocked(f Freeze) {
	if e.freezes[f.TenantID] == nil {
		e.freezes[f.TenantID] = map[string]*Freeze{}
	}
	fc := f
	e.freezes[f.TenantID][f.DocumentID] = &fc
	if f.Seq >= e.nextSeq[f.TenantID] {
		e.nextSeq[f.TenantID] = f.Seq
		e.tips[f.TenantID] = FreezeHash(f.PrevHash, &f)
	}
}

// Get returns one session by id (tenant-scoped).
func (e *Engine) Get(tenantID, id string) (Session, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ensureRestoredLocked(tenantID)
	s, ok := e.sessions[id]
	if !ok || s.TenantID != tenantID {
		return Session{}, false
	}
	return *s, true
}

// BySubject returns a subject's session history in stable id order.
func (e *Engine) BySubject(tenantID string, st SubjectType, subjectID string) []Session {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ensureRestoredLocked(tenantID)
	var out []Session
	for _, s := range e.sessions {
		if s.TenantID == tenantID && s.SubjectType == st && s.SubjectID == subjectID {
			out = append(out, *s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Verify recomputes the freeze evidence for a document: whether it is
// frozen, the executed hash, the integrity of the tenant freeze chain the
// row links into, and the signing-session summary. chain_ok=false is
// tamper evidence (the nightly audit-verify analogue for the freeze
// ledger).
func (e *Engine) Verify(tenantID, documentID string) Evidence {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ensureRestoredLocked(tenantID)
	ev := Evidence{DocumentID: documentID, ChainOK: e.verifyChainLocked(tenantID)}
	f, ok := e.freezes[tenantID][documentID]
	if !ok {
		return ev
	}
	fc := *f
	ev.Frozen = true
	ev.Hash = f.FrozenHash
	ev.Freeze = &fc
	if f.ESignSessionID != "" {
		if s, ok := e.sessions[f.ESignSessionID]; ok {
			ev.Session = &SessionSummary{
				ID: s.ID, SubjectType: s.SubjectType, SubjectID: s.SubjectID,
				Status: s.Status, SignedBy: s.SignedBy, SignedAt: s.SignedAt,
			}
		}
	}
	return ev
}

// verifyChainLocked recomputes the tenant freeze chain in seq order and
// reports whether every prev_hash link matches the derived hash of the
// previous row. Callers hold e.mu.
func (e *Engine) verifyChainLocked(tenantID string) bool {
	rows := make([]Freeze, 0, len(e.freezes[tenantID]))
	for _, f := range e.freezes[tenantID] {
		rows = append(rows, *f)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
	prev := ""
	for i := range rows {
		if rows[i].PrevHash != prev {
			return false
		}
		prev = FreezeHash(prev, &rows[i])
	}
	return true
}

// ExpireStale is the expiry sweep: PENDING sessions whose OTP window has
// closed flip to EXPIRED (terminal). It returns the expired sessions (the
// scheduler job mirrors them into the audit chain like the group-life
// sweep).
func (e *Engine) ExpireStale(tenantID string, now time.Time) []Session {
	e.mu.Lock()
	e.ensureRestoredLocked(tenantID)
	var expired []Session
	now = now.UTC()
	for _, s := range e.sessions {
		if s.TenantID != tenantID || s.Status != StatusPending || s.OTPExpiresAt == nil {
			continue
		}
		if !now.After(*s.OTPExpiresAt) {
			continue
		}
		s.Status = StatusExpired
		s.StatusReason = "one-time code expired"
		s.UpdatedAt = now.Truncate(time.Microsecond)
		expired = append(expired, *s)
	}
	e.mu.Unlock()
	sort.Slice(expired, func(i, j int) bool { return expired[i].ID < expired[j].ID })
	for _, s := range expired {
		e.appendAudit(audit.Record{
			TenantID: tenantID, Actor: "esign-sweep", Action: "esign.session_expired",
			EntityType: "esign_session", EntityID: s.ID,
			After: map[string]any{"document_id": s.DocumentID, "otp_ref": s.OTPRef},
		})
		e.saveSession(s)
	}
	return expired
}

// generateOTP returns a 6-digit one-time code from crypto/rand.
func generateOTP() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	n := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	return fmt.Sprintf("%06d", n%1000000), nil
}

// appendAudit records a WORM audit event on the attached recorder
// (nil-safe — the engine is fully functional without one).
func (e *Engine) appendAudit(r audit.Record) {
	e.mu.Lock()
	rec := e.rec
	e.mu.Unlock()
	if rec != nil {
		rec.Append(r)
	}
}

// saveSession is the best-effort write-through; a nil repo is a no-op.
func (e *Engine) saveSession(s Session) {
	e.mu.Lock()
	repo := e.repo
	e.mu.Unlock()
	if repo == nil {
		return
	}
	if err := repo.SaveSession(context.Background(), s); err != nil {
		persist.OnError(fmt.Errorf("esign: session write-through %s: %w", s.ID, err))
	}
}

// parseSessionSeq extracts the numeric suffix of an esn-NNNNNN id.
func parseSessionSeq(id string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(id, "esn-"))
	return n
}
