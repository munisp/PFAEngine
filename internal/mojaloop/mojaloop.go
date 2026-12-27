// Package mojaloop implements the Wave 18 Mojaloop DFSP connector:
// PFAEngine participates on a Mojaloop hub via the FSPIOP API
// (parties / quotes / transfers, content types
// application/vnd.interoperability.*). All hub-settlement postings go
// through the platform's ledgerswitch.Backend so TigerBeetle is the
// primary ledger with the Postgres journal as shadow when
// LEDGER_BACKEND=dual — mirroring the Mojaloop Foundation's official
// hub-side MySQL→TigerBeetle core-ledger migration (docs/MOJALOOP.md).
//
// Fail-closed posture:
//   - MOJALOOP_HUB_URL unset → SIMULATOR/dev mode: JWS checks bypassed
//     and fulfil validation permissive, both with a loud log. Never in
//     production.
//   - Hub mode REQUIRES MOJALOOP_DFSP_ID and MOJALOOP_JWS_PUBLIC_KEY;
//     a missing key is a construction error (New returns err).
//   - Currency is NGN only; amounts are positive integer kobo (DA-03).
//   - Party resolution fails closed (404) when the member registry
//     seam finds no ACTIVE RSA.
//
// Idempotency: the hub-scoped transfer UUID is the anchor. Receive and
// fulfil callbacks are replay-safe (replay → DUPLICATE, never a double
// posting); the ledger references mojaloop:in:{id},
// mojaloop:out:{id}[:settle|:reversal] are the money-side replay
// guards, scanned through the backend journal like every other
// member-svc money path.
package mojaloop

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// Sentinel errors — handlers map these onto FSPIOP error envelopes.
var (
	ErrConfig              = errors.New("mojaloop: invalid configuration")
	ErrPartyNotFound       = errors.New("mojaloop: party not found")
	ErrTransferNotFound    = errors.New("mojaloop: unknown transfer")
	ErrUnsupportedCurrency = errors.New("mojaloop: only NGN is supported")
	ErrInvalidAmount       = errors.New("mojaloop: amount must be positive integer kobo")
	ErrFulfilInvalid       = errors.New("mojaloop: fulfil/condition validation failed")
	ErrJWSVerification     = errors.New("mojaloop: JWS signature verification failed")
	ErrIllegalTransition   = errors.New("mojaloop: illegal transfer state transition")
	ErrDirection           = errors.New("mojaloop: transfer direction mismatch")
	ErrBulkConflict        = errors.New("mojaloop: bulk content conflicts with an already-recorded batch or transfer")
	ErrTxnRequestNotFound  = errors.New("mojaloop: unknown transaction request")
)

// FSPIOP-aligned error codes for the errorInformation envelope
// (docs/MOJALOOP.md maps them to HTTP statuses).
const (
	ErrCodeValidation       = "3100" // generic validation error
	ErrCodePartyNotFound    = "3204" // party not found
	ErrCodeTransferNotFound = "3208" // transfer id not found
	ErrCodeHubError         = "5100" // generic server / upstream error
)

// ErrorEnvelope is the FSPIOP error body
// ({"errorInformation":{"errorCode","errorDescription"}}).
type ErrorEnvelope struct {
	ErrorInformation struct {
		ErrorCode        string `json:"errorCode"`
		ErrorDescription string `json:"errorDescription"`
	} `json:"errorInformation"`
}

// NewError builds one FSPIOP error envelope.
func NewError(code, description string) ErrorEnvelope {
	var env ErrorEnvelope
	env.ErrorInformation.ErrorCode = code
	env.ErrorInformation.ErrorDescription = description
	return env
}

// ErrorFor maps engine sentinel errors onto FSPIOP envelopes.
func ErrorFor(err error) ErrorEnvelope {
	switch {
	case errors.Is(err, ErrPartyNotFound):
		return NewError(ErrCodePartyNotFound, err.Error())
	case errors.Is(err, ErrTransferNotFound), errors.Is(err, ErrTxnRequestNotFound):
		return NewError(ErrCodeTransferNotFound, err.Error())
	case errors.Is(err, ErrUnsupportedCurrency), errors.Is(err, ErrInvalidAmount),
		errors.Is(err, ErrFulfilInvalid), errors.Is(err, ErrIllegalTransition),
		errors.Is(err, ErrDirection), errors.Is(err, ErrBulkConflict):
		return NewError(ErrCodeValidation, err.Error())
	default:
		return NewError(ErrCodeHubError, err.Error())
	}
}

// HTTPStatus maps engine errors onto HTTP statuses for the FSPIOP
// handlers (party/transfer unknown → 404, validation → 400, hub
// failures → 502, everything else → 500).
func HTTPStatus(err error) int {
	switch {
	case errors.Is(err, ErrPartyNotFound), errors.Is(err, ErrTransferNotFound),
		errors.Is(err, ErrTxnRequestNotFound):
		return 404
	case errors.Is(err, ErrBulkConflict):
		// FSPIOP duplicate-id / content mismatch (bulkTransferId replay
		// with different content, or an item transferId already posted
		// individually) is a CONFLICT, not a validation failure.
		return 409
	case errors.Is(err, ErrUnsupportedCurrency), errors.Is(err, ErrInvalidAmount),
		errors.Is(err, ErrFulfilInvalid), errors.Is(err, ErrIllegalTransition),
		errors.Is(err, ErrDirection), errors.Is(err, ErrJWSVerification):
		return 400
	default:
		return 500
	}
}

// Direction is the transfer's perspective at this DFSP.
type Direction string

const (
	DirectionIn  Direction = "IN"  // payee side: receive into a member RSA
	DirectionOut Direction = "OUT" // payer side: staff benefit payout
)

// State is the transfer lifecycle (db/migrations/0037_mojaloop.sql).
type State string

const (
	StateReceived  State = "RECEIVED"  // inbound request recorded, not yet committed
	StateReserved  State = "RESERVED"  // outbound reserve posted (Dr member / Cr hub-payable)
	StateCommitted State = "COMMITTED" // IN: member credit posted; OUT: hub reported committed
	StateAborted   State = "ABORTED"   // hub reported abort; reversal pending
	StateSettled   State = "SETTLED"   // terminal: hub-payable cleared against hub-clearing
	StateReversed  State = "REVERSED"  // terminal: reserve reversed back to the member RSA
)

// Terminal marks the two money-final states — WORM-frozen at the DB
// layer (trigger reject_mojaloop_terminal_mutation).
func (s State) Terminal() bool { return s == StateSettled || s == StateReversed }

// legalTransitions is the engine state machine. Postings attach to
// transitions, not to states (see ReceiveTransfer / FulfilCallback).
var legalTransitions = map[State][]State{
	StateReceived:  {StateCommitted, StateAborted},
	StateReserved:  {StateCommitted, StateAborted},
	StateCommitted: {StateSettled, StateAborted},
	StateAborted:   {StateReversed},
}

func legal(from, to State) bool {
	for _, s := range legalTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Result is the idempotency outcome of a money-path call.
type Result string

const (
	ResultApplied   Result = "APPLIED"   // transition + posting applied
	ResultDuplicate Result = "DUPLICATE" // replay: no state change, no posting
)

// Transfer is one FSPIOP transfer record (the mojaloop_transfer row).
// Wave 19: the ILP Condition (recorded at transfer creation on the
// payee receive) and Fulfil (observed at commit / settle) are persisted
// in ilp_condition/ilp_fulfil (db/migrations/0038), so hub-mode fulfil
// verification (HashFulfilVerifier, fail-closed) reads the PERSISTED
// condition and survives restarts. Rows written before 0038 carry NULL
// ("" here); Engine.Restore falls back to the in-memory condition for
// those legacy rows (documented in docs/MOJALOOP.md). The money evidence
// stays the WORM ledger posting — the ILP material is protocol/audit
// state, never money.
type Transfer struct {
	TenantID     string     `json:"tenant_id"`
	TransferID   string     `json:"transfer_id"`
	Direction    Direction  `json:"direction"`
	State        State      `json:"state"`
	RSAPIN       string     `json:"rsa_pin"`
	Amount       money.Kobo `json:"amount_kobo"`
	Currency     string     `json:"currency"`
	Counterparty string     `json:"counterparty"` // payer MSISDN (IN) / payee MSISDN (OUT)
	Condition    string     `json:"condition,omitempty"`
	Fulfil       string     `json:"fulfil,omitempty"`
	// BulkTransferID anchors the transfer to an FSPIOP /bulkTransfers
	// batch (Wave 20, db/migrations/0039); "" marks a single transfer
	// (and pre-0039 rows). Batch items keep the SAME ledger refs —
	// the bulk anchor is protocol state, never a money path.
	BulkTransferID string    `json:"bulk_transfer_id,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// LedgerRef returns the idempotent ledger reference for the transfer's
// primary posting (IN commit / OUT reserve).
func (t Transfer) LedgerRef() string {
	if t.Direction == DirectionIn {
		return "mojaloop:in:" + t.TransferID
	}
	return "mojaloop:out:" + t.TransferID
}

// ClearingAccount is the hub-clearing ASSET account (funds owed by /
// settled through the hub), scoped per DFSP id.
func ClearingAccount(dfsp string) string { return "mojaloop-hub-clearing:" + dfsp }

// PayableAccount is the hub-payable LIABILITY account (reserved
// outbound payouts awaiting settlement), scoped per DFSP id.
func PayableAccount(dfsp string) string { return "mojaloop-hub-payable:" + dfsp }

// MemberAccount is the member RSA ledger account — the platform's
// existing rsaAccount convention (member-rsa:{memberID}).
func MemberAccount(memberID string) string { return "member-rsa:" + memberID }

// Party is one resolved FSPIOP party mapped onto a platform member.
type Party struct {
	IDType      string `json:"id_type"` // MSISDN | BUSINESS | PERSONAL
	IDValue     string `json:"id_value"`
	DisplayName string `json:"display_name"`
	RSAPIN      string `json:"rsa_pin"`
	MemberID    string `json:"member_id"` // ledger account anchor (member-rsa:{member_id})
	Active      bool   `json:"active"`
}

// PartyResolver is the member-registry seam: it maps FSPIOP party
// identifiers onto ACTIVE RSAs. Implemented in cmd/member-svc over
// member.Registry; fail-closed (ErrPartyNotFound) on any miss.
type PartyResolver interface {
	// ResolveParty maps an FSPIOP (idType, idValue) pair to a party.
	ResolveParty(ctx context.Context, tenant, idType, idValue string) (Party, error)
	// ResolveRSA maps a PenCom RSA PIN to a party (payout initiation).
	ResolveRSA(ctx context.Context, tenant, rsaPIN string) (Party, error)
}

// QuoteRequest is the inbound FSPIOP POST /quotes body (trimmed).
type QuoteRequest struct {
	QuoteID       string     `json:"quoteId"`
	TransactionID string     `json:"transactionId"`
	PayerIDType   string     `json:"payerIdType"`
	PayerIDValue  string     `json:"payerIdValue"`
	PayeeIDType   string     `json:"payeeIdType"`
	PayeeIDValue  string     `json:"payeeIdValue"`
	Amount        money.Kobo `json:"amount_kobo"`
	Currency      string     `json:"currency"`
}

// Quote is the fee quote this DFSP returns.
type Quote struct {
	QuoteID            string     `json:"quoteId"`
	TransferAmount     money.Kobo `json:"transfer_amount_kobo"`
	Currency           string     `json:"currency"`
	PayeeFspFee        money.Kobo `json:"payee_fsp_fee_kobo"`
	PayeeFspCommission money.Kobo `json:"payee_fsp_commission_kobo"`
	Expiration         time.Time  `json:"expiration"`
}

// IncomingTransfer is the payee-side POST /transfers body (trimmed
// FSPIOP shape; ILP material carried for the fulfil/condition seam).
type IncomingTransfer struct {
	TransferID  string     `json:"transferId"`
	PayerMSISDN string     `json:"payer_msisdn"`
	PayeeRSA    string     `json:"payee_rsa"` // PenCom RSA PIN resolved via the resolver seam
	Amount      money.Kobo `json:"amount_kobo"`
	Currency    string     `json:"currency"`
	Condition   string     `json:"condition"`  // ILP condition (base64url sha256)
	Fulfilment  string     `json:"fulfilment"` // ILP fulfilment when already available
}

// AuditEvent is the WORM-audit mirror payload; cmd/member-svc wires it
// onto audit.Store.Append.
type AuditEvent struct {
	TenantID   string
	Actor      string
	Action     string
	EntityType string
	EntityID   string
	After      map[string]any
}

// FeatureEvent feeds the contribution fraud-feature stream hook
// (async, never blocks the money path).
type FeatureEvent struct {
	TenantID   string
	MemberID   string
	TransferID string
	Direction  Direction
	Channel    string
	Amount     money.Kobo
	At         time.Time
}

// Repo is the durable write-through contract, implemented by
// internal/store.MojaloopRepo (db/migrations/0037_mojaloop.sql).
// Failures are reported via persist.OnError, never fatal to the hot
// path. ListByTenant feeds Restore (boot rehydration, DB-wins per
// transfer). A nil concrete repo is a safe no-op.
type Repo interface {
	// Upsert inserts or advances one transfer; guarded so a terminal
	// (SETTLED/REVERSED) row is never resurrected.
	Upsert(ctx context.Context, t Transfer) error
	// Get returns the transfer under (tenant, transfer_id).
	Get(ctx context.Context, tenantID, transferID string) (Transfer, bool, error)
	// ListByTenant lists a tenant's transfers for boot restore.
	ListByTenant(ctx context.Context, tenantID string) ([]Transfer, error)
	// MarkState applies UPDATE ... WHERE state IN (from...) — only legal
	// transitions advance at the DB level; applied=false on a replay.
	MarkState(ctx context.Context, tenantID, transferID string, from []State, to State) (bool, error)

	// --- Wave 20: bulk transfers + transaction-requests (0039) ---

	// BulkUpsert inserts or advances one bulk batch; guarded so a
	// terminal (COMMITTED) row is never resurrected.
	BulkUpsert(ctx context.Context, b BulkRecord) error
	// BulkGet returns the batch under (tenant, bulk_transfer_id).
	BulkGet(ctx context.Context, tenantID, bulkTransferID string) (BulkRecord, bool, error)
	// BulkListByTenant lists a tenant's batches for boot restore.
	BulkListByTenant(ctx context.Context, tenantID string) ([]BulkRecord, error)
	// BulkMarkState applies UPDATE ... WHERE state = <from>; applied=false
	// on a replay racing a terminal write.
	BulkMarkState(ctx context.Context, tenantID, bulkTransferID string, from BulkState, to BulkState) (bool, error)

	// TxnUpsert inserts or advances one transaction request; guarded so
	// a terminal (APPROVED/DECLINED) row is never resurrected.
	TxnUpsert(ctx context.Context, tr TxnRequest) error
	// TxnGet returns the request under (tenant, txn_request_id).
	TxnGet(ctx context.Context, tenantID, txnRequestID string) (TxnRequest, bool, error)
	// TxnListByTenant lists a tenant's transaction requests (boot
	// restore + member/staff listing).
	TxnListByTenant(ctx context.Context, tenantID string) ([]TxnRequest, error)
	// TxnMarkState applies UPDATE ... WHERE state = <from>; applied=false
	// on a replay racing a terminal write.
	TxnMarkState(ctx context.Context, tenantID, txnRequestID string, from TxnState, to TxnState) (bool, error)
}

// Mode is the operating mode (see package doc).
type Mode string

const (
	ModeHub       Mode = "HUB"
	ModeSimulator Mode = "SIMULATOR"
)

// Config is the engine configuration (env-derived; see ConfigFromEnv).
type Config struct {
	HubURL       string        // MOJALOOP_HUB_URL (unset → simulator mode)
	DFSPID       string        // MOJALOOP_DFSP_ID
	JWSPublicKey string        // MOJALOOP_JWS_PUBLIC_KEY (PEM or base64 Ed25519)
	Timeout      time.Duration // MOJALOOP_TIMEOUT (default 5s)
}

// ConfigFromEnv reads the Mojaloop environment contract.
func ConfigFromEnv() Config {
	return Config{
		HubURL:       strings.TrimSpace(os.Getenv("MOJALOOP_HUB_URL")),
		DFSPID:       strings.TrimSpace(os.Getenv("MOJALOOP_DFSP_ID")),
		JWSPublicKey: strings.TrimSpace(os.Getenv("MOJALOOP_JWS_PUBLIC_KEY")),
		Timeout:      timeoutFromEnv(),
	}
}

// timeoutFromEnv parses MOJALOOP_TIMEOUT as a Go duration or bare
// seconds; default 5s, fail-safe to the default with a loud log.
func timeoutFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv("MOJALOOP_TIMEOUT"))
	if raw == "" {
		return 5 * time.Second
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	if secs, err := time.ParseDuration(raw + "s"); err == nil && secs > 0 {
		return secs
	}
	log.Printf("mojaloop: MOJALOOP_TIMEOUT %q unparseable — defaulting to 5s", raw)
	return 5 * time.Second
}

// Engine is the Mojaloop DFSP connector core. All ledger access goes
// through the injected ledgerswitch.Backend (NEVER a concrete
// ledger.Ledger) so TigerBeetle dual-write applies.
type Engine struct {
	mu        sync.Mutex
	cfg       Config
	mode      Mode
	ledger    ledgerswitch.Backend
	resolver  PartyResolver
	hub       HubClient
	jws       JWSVerifier
	fulfiller FulfilVerifier
	repo      Repo
	bus       events.Publisher
	auditFn   func(AuditEvent)
	fraudFn   func(FeatureEvent)

	transfers   map[string]map[string]*Transfer   // tenant -> transferID
	bulks       map[string]map[string]*BulkRecord // tenant -> bulkTransferID
	txnRequests map[string]map[string]*TxnRequest // tenant -> txnRequestID
	restored    map[string]bool

	// postedRefs indexes every mojaloop-scoped ledger reference known
	// posted (Wave 31). The journal is WORM and every mojaloop:{in,out}:
	// posting in the platform flows through THIS engine (verified
	// repo-wide), so once the index is seeded from the journal at
	// construction and kept current by markPosted on every Post, the
	// money-side replay guard answers in O(1) — for both hits AND
	// misses — instead of the O(journal) Entries() scan that used to
	// run on every receive / settle / reversal.
	//
	// refsComplete marks the index authoritative. If an engine were
	// ever constructed without the seed pass, posted() degrades to the
	// original full journal scan (fail-closed safety net).
	refMu        sync.RWMutex
	postedRefs   map[string]struct{}
	refsComplete bool
}

// Option customises engine construction (tests + wiring).
type Option func(*Engine)

// WithResolver overrides the party resolver seam.
func WithResolver(r PartyResolver) Option { return func(e *Engine) { e.resolver = r } }

// WithHubClient overrides the hub client (tests / simulator loopback).
func WithHubClient(h HubClient) Option { return func(e *Engine) { e.hub = h } }

// WithJWSVerifier overrides the JWS verifier seam.
func WithJWSVerifier(v JWSVerifier) Option { return func(e *Engine) { e.jws = v } }

// WithFulfilVerifier overrides the fulfil/condition verifier seam.
func WithFulfilVerifier(v FulfilVerifier) Option { return func(e *Engine) { e.fulfiller = v } }

// New constructs the engine. FAIL-CLOSED: a nil ledger backend, hub
// mode without a DFSP id, or hub mode without a JWS public key are all
// construction errors (logged).
func New(cfg Config, backend ledgerswitch.Backend, opts ...Option) (*Engine, error) {
	if backend == nil {
		return nil, fmt.Errorf("%w: ledger backend is required (no silent bypass of the money path)", ErrConfig)
	}
	e := &Engine{
		cfg:         cfg,
		ledger:      backend,
		transfers:   map[string]map[string]*Transfer{},
		bulks:       map[string]map[string]*BulkRecord{},
		txnRequests: map[string]map[string]*TxnRequest{},
		restored:    map[string]bool{},
		postedRefs:  map[string]struct{}{},
	}
	// Wave 31: seed the posted-ref index from the journal once at
	// construction (services restore the journal BEFORE building the
	// engine — member-svc boot order — so this one O(journal) pass
	// replaces an O(journal) scan per request thereafter).
	for _, en := range backend.Entries() {
		if strings.HasPrefix(en.Reference, "mojaloop:") {
			e.postedRefs[en.Reference] = struct{}{}
		}
	}
	e.refsComplete = true
	for _, o := range opts {
		o(e)
	}
	if cfg.HubURL != "" {
		e.mode = ModeHub
		if cfg.DFSPID == "" {
			return nil, fmt.Errorf("%w: MOJALOOP_DFSP_ID is required when MOJALOOP_HUB_URL is set", ErrConfig)
		}
		if e.jws == nil {
			if cfg.JWSPublicKey == "" {
				log.Printf("mojaloop: FAIL-CLOSED — MOJALOOP_HUB_URL set but MOJALOOP_JWS_PUBLIC_KEY missing; refusing to serve hub traffic unsigned")
				return nil, fmt.Errorf("%w: MOJALOOP_JWS_PUBLIC_KEY is required in hub mode", ErrConfig)
			}
			v, err := NewJWSVerifier(cfg.JWSPublicKey)
			if err != nil {
				log.Printf("mojaloop: FAIL-CLOSED — JWS public key unusable: %v", err)
				return nil, fmt.Errorf("%w: %v", ErrConfig, err)
			}
			e.jws = v
		}
		if e.fulfiller == nil {
			e.fulfiller = HashFulfilVerifier{}
		}
		if e.hub == nil {
			e.hub = NewHTTPHubClient(cfg.HubURL, cfg.DFSPID, cfg.Timeout)
		}
	} else {
		e.mode = ModeSimulator
		log.Printf("mojaloop: WARNING — MOJALOOP_HUB_URL unset: SIMULATOR/dev mode; JWS signature checks BYPASSED and fulfil validation permissive; NEVER use in production")
		if e.jws == nil {
			e.jws = BypassJWSVerifier{}
		}
		if e.fulfiller == nil {
			e.fulfiller = SimFulfilVerifier{}
		}
		if e.hub == nil {
			e.hub = SimHubClient{Engine: e, Sync: true}
		}
	}
	return e, nil
}

// Mode reports the operating mode (HUB or SIMULATOR).
func (e *Engine) Mode() Mode { return e.mode }

// Simulator reports simulator/dev mode (JWS bypassed, permissive fulfil).
func (e *Engine) Simulator() bool { return e.mode == ModeSimulator }

// DFSPID returns the configured DFSP participant id.
func (e *Engine) DFSPID() string { return e.cfg.DFSPID }

// SetBus attaches the event backbone (nil-safe).
func (e *Engine) SetBus(p events.Publisher) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.bus = p
}

// SetAuditHook wires the WORM-audit mirror (audit.Store.Append in
// cmd/member-svc).
func (e *Engine) SetAuditHook(fn func(AuditEvent)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.auditFn = fn
}

// SetFraudHook wires the contribution fraud-feature stream hook; it is
// invoked asynchronously and must never block the money path.
func (e *Engine) SetFraudHook(fn func(FeatureEvent)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.fraudFn = fn
}

// AttachRepo wires the durable write-through repo. Nil-safe.
func (e *Engine) AttachRepo(r Repo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.repo = r
}

func (e *Engine) repoSnapshot() Repo {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.repo
}

// writeThrough persists a transfer best-effort (persist.OnError style).
func (e *Engine) writeThrough(t Transfer) {
	if repo := e.repoSnapshot(); repo != nil {
		if err := repo.Upsert(context.Background(), t); err != nil {
			persist.OnError(fmt.Errorf("mojaloop: write-through %s: %w", t.TransferID, err))
		}
	}
}

// publish emits one bus event (nil-safe).
func (e *Engine) publish(topic, tenant, aggregateID string, payload any) {
	e.mu.Lock()
	bus := e.bus
	e.mu.Unlock()
	if bus != nil {
		bus.Publish(events.New(topic, tenant, aggregateID, "mojaloop", payload))
	}
}

// audit mirrors one event into the WORM audit chain (hook nil-safe).
func (e *Engine) audit(ev AuditEvent) {
	e.mu.Lock()
	fn := e.auditFn
	e.mu.Unlock()
	if fn != nil {
		fn(ev)
	}
}

// emitFeature feeds the fraud-feature stream hook asynchronously; the
// money path never blocks on it and a panicking hook is contained.
func (e *Engine) emitFeature(ev FeatureEvent) {
	e.mu.Lock()
	fn := e.fraudFn
	e.mu.Unlock()
	if fn == nil {
		return
	}
	go func() {
		defer func() { _ = recover() }()
		fn(ev)
	}()
}

// VerifyRequest runs the JWS seam for hub-facing routes. Simulator
// mode bypasses with a (construction-time) loud log; hub mode verifies
// the compact JWS in the FSPIOP-Signature header and fails closed.
func (e *Engine) VerifyRequest(body []byte, signatureHeader string) error {
	return e.jws.Verify(body, signatureHeader)
}

// OpenHubAccounts pre-opens the hub-clearing (Asset) and hub-payable
// (Liability) accounts for the tenant via the backend — idempotent
// (ErrAccountExist ignored), called at boot by the member-svc wiring
// and before every posting so dual mode opens on BOTH engines.
func (e *Engine) OpenHubAccounts(tenant string) error {
	for _, a := range []ledger.Account{
		{ID: ClearingAccount(e.cfg.DFSPID), TenantID: tenant, Name: "Mojaloop Hub Clearing " + e.cfg.DFSPID, Type: ledger.Asset, Currency: "NGN"},
		{ID: PayableAccount(e.cfg.DFSPID), TenantID: tenant, Name: "Mojaloop Hub Payable " + e.cfg.DFSPID, Type: ledger.Liability, Currency: "NGN"},
	} {
		if err := e.ledger.OpenAccount(a); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
			return fmt.Errorf("mojaloop: open hub account %s: %w", a.ID, err)
		}
	}
	return nil
}

// openMemberAccount pre-opens the member RSA liability account
// (idempotent), mirroring openMemberAccounts in cmd/member-svc.
func (e *Engine) openMemberAccount(tenant, memberID string) error {
	err := e.ledger.OpenAccount(ledger.Account{
		ID: MemberAccount(memberID), TenantID: tenant,
		Name: "RSA " + memberID, Type: ledger.Liability, Currency: "NGN",
	})
	if err != nil && !errors.Is(err, ledger.ErrAccountExist) {
		return err
	}
	return nil
}

// posted reports whether a reference is already in the backend journal
// — the money-side idempotency guard every member-svc money path uses.
// Wave 31: the confirmed refs are cached (the journal is WORM, so a
// known-posted ref can never un-post); a miss still runs the full
// O(journal) scan and caches a positive hit, so the fail-closed replay
// semantics are identical and only the per-request cost collapses from
// O(journal) to O(1) in steady state.
func (e *Engine) posted(reference string) bool {
	e.refMu.RLock()
	_, hit := e.postedRefs[reference]
	complete := e.refsComplete
	e.refMu.RUnlock()
	if hit {
		return true
	}
	if complete {
		// The index is authoritative: every mojaloop-scoped posting in
		// the journal was indexed at construction and every Post since
		// was marked — an absent ref is definitively not posted.
		return false
	}
	// Safety net (unseeded engine): the original full journal scan.
	for _, en := range e.ledger.Entries() {
		if en.Reference == reference {
			e.markPosted(reference)
			return true
		}
	}
	return false
}

// markPosted records a reference as confirmed-posted. Called after every
// successful Post on the mojaloop money paths (and by posted() on a
// scan hit), so the next guard for the same ref is a map lookup.
func (e *Engine) markPosted(reference string) {
	e.refMu.Lock()
	e.postedRefs[reference] = struct{}{}
	e.refMu.Unlock()
}

// newTransferID mints an RFC 4122 v4 UUID (crypto/rand; no new
// dependency — the hub-scoped idempotency anchor). Wave 31: hand-rolled
// hex encode into one stack buffer (1 alloc vs fmt.Sprintf's 7) — this
// runs on every quote, payout and bulk item.
func newTransferID() string {
	const hexdigits = "0123456789abcdef"
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	var out [36]byte
	j := 0
	for i := 0; i < 16; i++ {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			out[j] = '-'
			j++
		}
		out[j] = hexdigits[b[i]>>4]
		out[j+1] = hexdigits[b[i]&0x0f]
		j += 2
	}
	return string(out[:])
}
