package esign

// Wave 13 (Track A) engine unit tests: OTP verification, freeze hash
// chain, dual-sign conflict on one document, expiry sweep, the fail-closed
// no-sender path and the DB-wins restore — all in-memory (fake repo).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/persist"
)

// fakeDocSource serves fixed document bytes + upload-time SHA-256.
type fakeDocSource struct {
	docs map[string][]byte
	sha  map[string]string
}

func (f fakeDocSource) Document(_ context.Context, _ string, id string) ([]byte, string, error) {
	b, ok := f.docs[id]
	if !ok {
		return nil, "", ErrDocumentNotFound
	}
	return b, f.sha[id], nil
}

// captureSender records the codes it "delivered" per session.
type captureSender struct {
	mu    sync.Mutex
	codes map[string]string
	fail  bool
}

func (c *captureSender) SendOTP(_ context.Context, _ string, s Session, code string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail {
		return "", errors.New("gateway down")
	}
	if c.codes == nil {
		c.codes = map[string]string{}
	}
	c.codes[s.ID] = code
	return "ref-" + s.ID, nil
}

func (c *captureSender) code(t *testing.T, sessionID string) string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	code, ok := c.codes[sessionID]
	if !ok {
		t.Fatalf("no OTP delivered for session %s", sessionID)
	}
	return code
}

// fakeRepo is the in-memory esign.Repo double.
type fakeRepo struct {
	mu        sync.Mutex
	sessions  map[string]Session
	freezes   map[string][]Freeze // tenant -> chain (seq order)
	seq       uint64
	freezeErr error
	saveErr   error
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{sessions: map[string]Session{}, freezes: map[string][]Freeze{}}
}

func (f *fakeRepo) SaveSession(_ context.Context, s Session) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saveErr != nil {
		return f.saveErr
	}
	f.sessions[s.TenantID+"|"+s.ID] = s
	return nil
}

func (f *fakeRepo) LoadSessions(_ context.Context, tenantID string) ([]Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Session
	for _, s := range f.sessions {
		if s.TenantID == tenantID {
			out = append(out, s)
		}
	}
	return out, nil
}

func (f *fakeRepo) Freeze(_ context.Context, fr Freeze) (Freeze, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.freezeErr != nil {
		return fr, f.freezeErr
	}
	for _, row := range f.freezes[fr.TenantID] {
		if row.DocumentID == fr.DocumentID {
			return fr, fmt.Errorf("%w: %s", ErrDocumentFrozen, fr.DocumentID)
		}
	}
	f.seq++
	fr.Seq = f.seq
	if chain := f.freezes[fr.TenantID]; len(chain) > 0 {
		tip := chain[len(chain)-1]
		fr.PrevHash = FreezeHash(tip.PrevHash, &tip)
	} else {
		fr.PrevHash = ""
	}
	f.freezes[fr.TenantID] = append(f.freezes[fr.TenantID], fr)
	return fr, nil
}

func (f *fakeRepo) LoadFreezes(_ context.Context, tenantID string) ([]Freeze, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Freeze{}, f.freezes[tenantID]...), nil
}

func sha256HexOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// newTestEngine wires an engine with fixed clock, doc bytes and a capturing
// OTP sender.
func newTestEngine() (*Engine, *captureSender, *audit.Store, time.Time) {
	fixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	e := New()
	e.now = func() time.Time { return fixed }
	content := []byte("RSA opening agreement v1 — I accept the terms")
	e.SetDocumentSource(fakeDocSource{
		docs: map[string][]byte{"doc-1": content, "doc-2": append([]byte("benefit claim "), 'x')},
		sha:  map[string]string{"doc-1": sha256HexOf(content)},
	})
	snd := &captureSender{}
	e.SetOTPSender(snd)
	aud := audit.NewStore()
	e.SetAudit(aud)
	return e, snd, aud, fixed
}

func newSession(t *testing.T, e *Engine, docID string) Session {
	t.Helper()
	s, err := e.NewSession(context.Background(), NewSessionInput{
		TenantID: "t1", SubjectType: SubjectMember, SubjectID: "rsa-1",
		DocumentID: docID, Actor: "rsa-1",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return s
}

func signIn(code string) SignInput {
	return SignInput{
		TenantID: "t1", OTP: code, Signer: "rsa-1",
		IP: "197.210.10.5", DeviceID: "dev-abc-123", UserAgent: "PFAApp/2.1",
	}
}

func TestNewSessionIssuesOTPAndHashesDocument(t *testing.T) {
	e, snd, aud, fixed := newTestEngine()
	content := []byte("RSA opening agreement v1 — I accept the terms")
	s := newSession(t, e, "doc-1")
	if s.Status != StatusPending || s.StatusReason != "" {
		t.Fatalf("status = %s (%q), want PENDING", s.Status, s.StatusReason)
	}
	if s.AgreementHash != sha256HexOf(content) {
		t.Fatalf("agreement hash = %s, want sha256 of the document bytes", s.AgreementHash)
	}
	if s.OTPRef != "ref-"+s.ID || s.OTPExpiresAt == nil {
		t.Fatalf("otp fields = %+v", s)
	}
	if want := fixed.Add(OTPTTL); !s.OTPExpiresAt.Equal(want) {
		t.Fatalf("otp expiry = %s, want %s", s.OTPExpiresAt, want)
	}
	if code := snd.code(t, s.ID); len(code) != 6 {
		t.Fatalf("otp code %q not 6 digits", code)
	}
	// OTP logs: session_created + otp_issued (never the code).
	var actions []string
	for _, ev := range aud.Events() {
		actions = append(actions, ev.Action)
	}
	want := []string{"esign.session_created", "esign.otp_issued"}
	if fmt.Sprint(actions) != fmt.Sprint(want) {
		t.Fatalf("audit actions = %v, want %v", actions, want)
	}
}

func TestNewSessionFailClosedWithoutSender(t *testing.T) {
	e, _, _, _ := newTestEngine()
	e.SetOTPSender(nil) // unwired seam: fail closed
	s := newSession(t, e, "doc-1")
	if s.Status != StatusPending || s.StatusReason != ReasonOTPSenderUnconfigured {
		t.Fatalf("status = %s (%q), want PENDING + fail-closed reason", s.Status, s.StatusReason)
	}
	if s.OTPRef != "" || s.OTPExpiresAt != nil {
		t.Fatalf("otp fields set without a sender: %+v", s)
	}
	in := signIn("123456")
	in.SessionID = s.ID
	if _, _, err := e.Sign(context.Background(), in); !errors.Is(err, ErrOTPNotIssued) {
		t.Fatalf("sign without issued OTP = %v, want ErrOTPNotIssued", err)
	}
	// ... and the session is still inspectable afterwards (not silently
	// dropped).
	got, ok := e.Get("t1", s.ID)
	if !ok || got.Status != StatusPending {
		t.Fatalf("Get = %+v, %v", got, ok)
	}
}

func TestNewSessionFailClosedOnTamperedDocument(t *testing.T) {
	e, _, _, _ := newTestEngine()
	// doc-2 carries no upload-time SHA; give it a wrong one.
	e.SetDocumentSource(fakeDocSource{
		docs: map[string][]byte{"doc-x": []byte("bytes")},
		sha:  map[string]string{"doc-x": sha256HexOf([]byte("other bytes"))},
	})
	if _, err := e.NewSession(context.Background(), NewSessionInput{
		TenantID: "t1", SubjectType: SubjectMember, SubjectID: "rsa-1",
		DocumentID: "doc-x", Actor: "rsa-1",
	}); !errors.Is(err, ErrDocumentHashMismatch) {
		t.Fatalf("tampered document = %v, want ErrDocumentHashMismatch", err)
	}
}

func TestSignExecutesAndFreezes(t *testing.T) {
	e, snd, aud, fixed := newTestEngine()
	s := newSession(t, e, "doc-1")
	signed, fr, err := e.Sign(context.Background(), func() SignInput {
		in := signIn(snd.code(t, s.ID))
		in.SessionID = s.ID
		return in
	}())
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if signed.Status != StatusSigned || signed.SignedBy != "rsa-1" {
		t.Fatalf("signed session = %+v", signed)
	}
	if signed.SignerIP != "197.210.10.5" || signed.SignerDeviceID != "dev-abc-123" ||
		signed.SignerUserAgent != "PFAApp/2.1" || signed.SignedAt == nil {
		t.Fatalf("signing context not captured: %+v", signed)
	}
	// Executed hash: SHA-256(agreement_hash | signer | timestamp).
	if want := ExecutedHash(s.AgreementHash, "rsa-1", fixed); fr.FrozenHash != want {
		t.Fatalf("frozen hash = %s, want %s", fr.FrozenHash, want)
	}
	if fr.Seq != 1 || fr.PrevHash != "" || fr.ESignSessionID != s.ID {
		t.Fatalf("freeze = %+v", fr)
	}
	// Evidence: frozen, chain intact, session summary attached.
	ev := e.Verify("t1", "doc-1")
	if !ev.Frozen || !ev.ChainOK || ev.Hash != fr.FrozenHash {
		t.Fatalf("evidence = %+v", ev)
	}
	if ev.Session == nil || ev.Session.ID != s.ID || ev.Session.SignedBy != "rsa-1" {
		t.Fatalf("evidence session = %+v", ev.Session)
	}
	// The WORM audit record carries the FULL signing context: the typed
	// audit.Record.SigningContext slot is set by the engine and the same
	// context is mirrored into the hashed After payload (the durable,
	// chain-covered copy — Record.SigningContext is the producer-side
	// canonical shape).
	var found bool
	for _, evt := range aud.Events() {
		if evt.Action != "esign.document_signed" {
			continue
		}
		found = true
		var after map[string]any
		if err := json.Unmarshal(evt.After, &after); err != nil {
			t.Fatalf("audit after payload: %v", err)
		}
		if after["signer_ip"] != "197.210.10.5" ||
			after["signer_device_id"] != "dev-abc-123" ||
			after["signer_user_agent"] != "PFAApp/2.1" ||
			after["otp_ref"] != s.OTPRef ||
			after["frozen_hash"] != fr.FrozenHash {
			t.Fatalf("signing context in audit payload = %v", after)
		}
	}
	if !found {
		t.Fatal("no esign.document_signed audit record")
	}
	// Re-signing a signed session is a terminal-state conflict.
	if _, _, err := e.Sign(context.Background(), SignInput{
		TenantID: "t1", SessionID: s.ID, OTP: snd.code(t, s.ID), Signer: "rsa-1",
	}); !errors.Is(err, ErrSessionNotPending) {
		t.Fatalf("re-sign = %v, want ErrSessionNotPending", err)
	}
}

func TestSignRejectsWrongOTPWithAuditLog(t *testing.T) {
	e, _, aud, _ := newTestEngine()
	s := newSession(t, e, "doc-1")
	in := signIn("000000-wrong")
	in.SessionID = s.ID
	if _, _, err := e.Sign(context.Background(), in); !errors.Is(err, ErrOTPInvalid) {
		t.Fatalf("wrong otp = %v, want ErrOTPInvalid", err)
	}
	// The failed attempt is itself an OTP-log audit record carrying the
	// signing context (the circular's audit-trail clause).
	var found bool
	for _, evt := range aud.Events() {
		if evt.Action == "esign.sign_failed" {
			found = true
		}
	}
	if !found {
		t.Fatal("no esign.sign_failed audit record")
	}
	got, _ := e.Get("t1", s.ID)
	if got.Status != StatusPending {
		t.Fatalf("failed attempt must not consume the session: %s", got.Status)
	}
}

func TestSignRejectsExpiredOTP(t *testing.T) {
	e, snd, _, fixed := newTestEngine()
	s := newSession(t, e, "doc-1")
	e.now = func() time.Time { return fixed.Add(OTPTTL + time.Minute) }
	in := signIn(snd.code(t, s.ID))
	in.SessionID = s.ID
	if _, _, err := e.Sign(context.Background(), in); !errors.Is(err, ErrOTPExpired) {
		t.Fatalf("expired otp = %v, want ErrOTPExpired", err)
	}
	got, _ := e.Get("t1", s.ID)
	if got.Status != StatusExpired {
		t.Fatalf("status = %s, want EXPIRED", got.Status)
	}
}

func TestDualSignSameDocumentConflictsAndChainStaysIntact(t *testing.T) {
	e, snd, _, _ := newTestEngine()
	s1 := newSession(t, e, "doc-1")
	s2 := newSession(t, e, "doc-1") // second session over the SAME document
	in1 := signIn(snd.code(t, s1.ID))
	in1.SessionID = s1.ID
	if _, _, err := e.Sign(context.Background(), in1); err != nil {
		t.Fatalf("first sign: %v", err)
	}
	in2 := signIn(snd.code(t, s2.ID))
	in2.SessionID = s2.ID
	// The document is already executed and frozen — fail closed.
	if _, _, err := e.Sign(context.Background(), in2); !errors.Is(err, ErrDocumentFrozen) {
		t.Fatalf("second sign of the same document = %v, want ErrDocumentFrozen", err)
	}
	ev := e.Verify("t1", "doc-1")
	if !ev.Frozen || !ev.ChainOK || ev.Freeze == nil || ev.Freeze.Seq != 1 {
		t.Fatalf("evidence after dual sign = %+v", ev)
	}
}

func TestFreezeChainSpansDocuments(t *testing.T) {
	e, snd, _, _ := newTestEngine()
	s1 := newSession(t, e, "doc-1")
	in1 := signIn(snd.code(t, s1.ID))
	in1.SessionID = s1.ID
	_, fr1, err := e.Sign(context.Background(), in1)
	if err != nil {
		t.Fatalf("sign doc-1: %v", err)
	}
	s2 := newSession(t, e, "doc-2")
	in2 := signIn(snd.code(t, s2.ID))
	in2.SessionID = s2.ID
	_, fr2, err := e.Sign(context.Background(), in2)
	if err != nil {
		t.Fatalf("sign doc-2: %v", err)
	}
	// Chain: fr2.prev_hash = derived hash of fr1; both verify.
	if want := FreezeHash(fr1.PrevHash, &fr1); fr2.PrevHash != want {
		t.Fatalf("fr2.prev_hash = %s, want tip %s", fr2.PrevHash, want)
	}
	if !e.Verify("t1", "doc-1").ChainOK || !e.Verify("t1", "doc-2").ChainOK {
		t.Fatal("chain verification failed on an intact chain")
	}
	// Tamper evidence: mutating a frozen row's fields breaks the chain at
	// the NEXT link.
	e.mu.Lock()
	e.freezes["t1"]["doc-1"].FrozenBy = "mallory"
	e.mu.Unlock()
	if e.Verify("t1", "doc-2").ChainOK {
		t.Fatal("chain verification passed on a tampered chain")
	}
}

func TestExpireStaleSweep(t *testing.T) {
	e, snd, _, fixed := newTestEngine()
	s1 := newSession(t, e, "doc-1") // will expire (never signed)
	s2 := newSession(t, e, "doc-2") // signed before the sweep
	in := signIn(snd.code(t, s2.ID))
	in.SessionID = s2.ID
	if _, _, err := e.Sign(context.Background(), in); err != nil {
		t.Fatalf("sign: %v", err)
	}
	expired := e.ExpireStale("t1", fixed.Add(OTPTTL+time.Minute))
	if len(expired) != 1 || expired[0].ID != s1.ID || expired[0].Status != StatusExpired {
		t.Fatalf("expired = %+v", expired)
	}
	got, _ := e.Get("t1", s2.ID)
	if got.Status != StatusSigned {
		t.Fatalf("sweep touched a SIGNED session: %s", got.Status)
	}
	in2 := signIn(snd.code(t, s1.ID))
	in2.SessionID = s1.ID
	if _, _, err := e.Sign(context.Background(), in2); !errors.Is(err, ErrSessionNotPending) {
		t.Fatalf("sign after sweep = %v, want ErrSessionNotPending", err)
	}
}

func TestRestoreDBWins(t *testing.T) {
	repo := newFakeRepo()
	fixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	// Seed the durable store: one SIGNED session + its freeze row.
	durable := Session{
		TenantID: "t1", ID: "esn-000009", SubjectType: SubjectMember,
		SubjectID: "rsa-1", DocumentID: "doc-9",
		AgreementHash: sha256HexOf([]byte("durable")), Status: StatusSigned,
		SignedBy: "rsa-1", CreatedAt: fixed, UpdatedAt: fixed,
	}
	if err := repo.SaveSession(context.Background(), durable); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Freeze(context.Background(), Freeze{
		TenantID: "t1", DocumentID: "doc-9",
		FrozenHash:   ExecutedHash(durable.AgreementHash, "rsa-1", fixed),
		FreezeReason: "AGREEMENT_EXECUTED", ESignSessionID: durable.ID,
		FrozenBy: "rsa-1", FrozenAt: fixed,
	}); err != nil {
		t.Fatal(err)
	}
	e, _, _, _ := newTestEngine()
	// Stale in-memory state for the same tenant must be REPLACED.
	e.sessions["esn-000001"] = &Session{TenantID: "t1", ID: "esn-000001", Status: StatusPending}
	e.AttachRepo(repo)
	if err := e.Restore(context.Background(), "t1"); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if _, ok := e.Get("t1", "esn-000001"); ok {
		t.Fatal("stale in-memory session survived a DB-wins restore")
	}
	got, ok := e.Get("t1", "esn-000009")
	if !ok || got.Status != StatusSigned {
		t.Fatalf("restored session = %+v, %v", got, ok)
	}
	ev := e.Verify("t1", "doc-9")
	if !ev.Frozen || !ev.ChainOK {
		t.Fatalf("restored evidence = %+v", ev)
	}
	// ID sequence advanced past restored ids (no collision on new sessions).
	s := newSession(t, e, "doc-1")
	if s.ID != "esn-000010" {
		t.Fatalf("new session id = %s, want esn-000010", s.ID)
	}
}

func TestWriteThroughFailureNeverFatal(t *testing.T) {
	repo := newFakeRepo()
	repo.saveErr = errors.New("db down")
	var mu sync.Mutex
	var errs []error
	orig := persist.OnError
	persist.OnError = func(err error) { mu.Lock(); errs = append(errs, err); mu.Unlock() }
	defer func() { persist.OnError = orig }()

	e, snd, _, _ := newTestEngine()
	e.AttachRepo(repo)
	s := newSession(t, e, "doc-1") // SaveSession fails underneath
	if s.Status != StatusPending {
		t.Fatalf("session not created under a failing repo: %+v", s)
	}
	in := signIn(snd.code(t, s.ID))
	in.SessionID = s.ID
	if _, fr, err := e.Sign(context.Background(), in); err != nil {
		t.Fatalf("Sign fatal under a failing SaveSession: %v", err)
	} else if fr.DocumentID != "doc-1" {
		t.Fatalf("freeze = %+v", fr)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(errs) == 0 {
		t.Fatal("write-through failures were silent — persist.OnError never fired")
	}
}

func TestFreezeDegradesToInMemoryChainOnInfraFailure(t *testing.T) {
	repo := newFakeRepo()
	repo.freezeErr = errors.New("connection reset")
	orig := persist.OnError
	var mu sync.Mutex
	var errs []error
	persist.OnError = func(err error) { mu.Lock(); errs = append(errs, err); mu.Unlock() }
	defer func() { persist.OnError = orig }()

	e, snd, _, _ := newTestEngine()
	e.AttachRepo(repo)
	s := newSession(t, e, "doc-1")
	in := signIn(snd.code(t, s.ID))
	in.SessionID = s.ID
	signed, fr, err := e.Sign(context.Background(), in)
	if err != nil {
		t.Fatalf("Sign fatal under a failing freeze write-through: %v", err)
	}
	if signed.Status != StatusSigned || fr.Seq != 1 {
		t.Fatalf("degraded sign = %+v / %+v", signed, fr)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(errs) == 0 {
		t.Fatal("freeze write-through failure was not reported via persist.OnError")
	}
}

// --- Wave 19: OTP destination phone resolution (explicit > prefs, fail-closed) ---

// otpIssuedSource extracts the resolution source from the esign.otp_issued
// audit record and reports whether a raw phone leaked into it.
func otpIssuedSource(t *testing.T, aud *audit.Store) (source string, phoneLeaked bool) {
	t.Helper()
	for _, ev := range aud.Events() {
		if ev.Action != "esign.otp_issued" {
			continue
		}
		var after map[string]any
		if err := json.Unmarshal(ev.After, &after); err != nil {
			t.Fatalf("otp_issued after payload: %v", err)
		}
		src, _ := after["otp_dest_source"].(string)
		_, leaked := after["phone"]
		_, leaked2 := after["destination"]
		return src, leaked || leaked2
	}
	t.Fatal("no esign.otp_issued audit record")
	return "", false
}

// stubResolver is the test PhoneResolver (member prefs/contact record).
type stubResolver struct {
	phones map[string]string // tenant|subject -> phone
}

func (r stubResolver) PhoneFor(_ context.Context, tenantID, subjectID string) (string, bool) {
	phone, ok := r.phones[tenantID+"|"+subjectID]
	return phone, ok
}

func TestNewSessionExplicitPhoneWins(t *testing.T) {
	e, snd, aud, _ := newTestEngine()
	e.SetPhoneResolver(stubResolver{phones: map[string]string{"t1|rsa-1": "2348000000001"}})
	s, err := e.NewSession(context.Background(), NewSessionInput{
		TenantID: "t1", SubjectType: SubjectMember, SubjectID: "rsa-1",
		DocumentID: "doc-1", Actor: "rsa-1", Phone: "+234 809 999 0000",
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Destination != "+234 809 999 0000" || s.OTPDestSource != "explicit" {
		t.Fatalf("destination = %q source = %q, want explicit phone", s.Destination, s.OTPDestSource)
	}
	// The OTP was issued and the resolution source is audited (never the
	// phone itself).
	src, leaked := otpIssuedSource(t, aud)
	if src != "explicit" {
		t.Fatalf("audited source = %q, want explicit", src)
	}
	if leaked {
		t.Fatal("phone leaked into the audit record")
	}
	_ = snd.code(t, s.ID)
}

func TestNewSessionPrefsFallback(t *testing.T) {
	e, snd, aud, _ := newTestEngine()
	e.SetPhoneResolver(stubResolver{phones: map[string]string{"t1|rsa-1": "2348012345678"}})
	s, err := e.NewSession(context.Background(), NewSessionInput{
		TenantID: "t1", SubjectType: SubjectMember, SubjectID: "rsa-1",
		DocumentID: "doc-1", Actor: "rsa-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Destination != "2348012345678" || s.OTPDestSource != "prefs" {
		t.Fatalf("destination = %q source = %q, want prefs-resolved phone", s.Destination, s.OTPDestSource)
	}
	src, leaked := otpIssuedSource(t, aud)
	if src != "prefs" {
		t.Fatalf("audited source = %q, want prefs", src)
	}
	if leaked {
		t.Fatal("phone leaked into the audit record")
	}
	_ = snd.code(t, s.ID)
}

func TestNewSessionOTPDestinationUnknownFailClosed(t *testing.T) {
	e, snd, aud, _ := newTestEngine()
	e.SetPhoneResolver(stubResolver{phones: map[string]string{}}) // nothing resolvable
	_, err := e.NewSession(context.Background(), NewSessionInput{
		TenantID: "t1", SubjectType: SubjectMember, SubjectID: "rsa-1",
		DocumentID: "doc-1", Actor: "rsa-1",
	})
	if !errors.Is(err, ErrOTPDestinationUnknown) {
		t.Fatalf("err = %v, want ErrOTPDestinationUnknown", err)
	}
	// No code was dispatched to anyone.
	snd.mu.Lock()
	deliveries := len(snd.codes)
	snd.mu.Unlock()
	if deliveries != 0 {
		t.Fatalf("code dispatched despite fail-closed: %d deliveries", deliveries)
	}
	// The fail-closed outcome is audited.
	found := false
	for _, ev := range aud.Events() {
		if ev.Action == "esign.otp_destination_unknown" {
			found = true
		}
	}
	if !found {
		t.Fatal("no esign.otp_destination_unknown audit record")
	}
}

func TestNewSessionLegacySubjectDestination(t *testing.T) {
	// No resolver wired and no explicit phone: the legacy dev seam is
	// unchanged — the session issues and the source records the legacy
	// subject-id destination.
	e, _, _, _ := newTestEngine()
	s, err := e.NewSession(context.Background(), NewSessionInput{
		TenantID: "t1", SubjectType: SubjectMember, SubjectID: "rsa-1",
		DocumentID: "doc-1", Actor: "rsa-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Destination != "" || s.OTPDestSource != "legacy-subject" {
		t.Fatalf("destination = %q source = %q, want legacy-subject", s.Destination, s.OTPDestSource)
	}
}
