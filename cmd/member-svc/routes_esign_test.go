package main

// Wave 13 (Track A) e-sign route tests: full member self-service round
// trip (session -> OTP -> sign -> freeze evidence) with signing-context
// capture, staff gating for non-member subjects, the header-stripping
// contract (signer_ip is the edge-verified IP — see routes_esign.go), and
// the docupload+blobstore DocumentSource adapter (tamper fail-closed).
// Unique tenants keep the tests robust against shared-DB cross-track runs.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/blobstore"
	"github.com/munisp/pfaengine/internal/docupload"
	"github.com/munisp/pfaengine/internal/esign"
	"github.com/munisp/pfaengine/internal/httpsrv"
)

// esignRouteDeps builds the standard test deps and wires the esign engine
// with a mock OTP sender and a static document source (the adapter itself
// is covered by TestESignDocumentSourceAdapter).
func esignRouteDeps(t *testing.T) (*deps, *esign.MockOTPSender) {
	t.Helper()
	d := newTestDeps()
	d.esign = esign.New()
	d.esign.SetAudit(d.audit)
	snd := &esign.MockOTPSender{}
	d.esign.SetOTPSender(snd)
	content := []byte("RSA opening agreement v1 - I accept the terms")
	sum := sha256.Sum256(content)
	d.esign.SetDocumentSource(staticDocSource{
		content: content,
		sha:     hex.EncodeToString(sum[:]),
	})
	return d, snd
}

// staticDocSource serves one fixed document (engine-seam fake).
type staticDocSource struct {
	content []byte
	sha     string
}

func (s staticDocSource) Document(_ context.Context, _, id string) ([]byte, string, error) {
	if id != "doc-1" {
		return nil, "", esign.ErrDocumentNotFound
	}
	return s.content, s.sha, nil
}

// doESign performs a request with dev-mode identity headers plus the
// signing-context headers the gateway would write.
func doESign(t *testing.T, h http.Handler, method, path, tenant, actor, role, body string, hdrs map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(httpsrv.TenantHeader, tenant)
	if actor != "" {
		req.Header.Set("X-Actor", actor)
	}
	if role != "" {
		req.Header.Set("X-Actor-Role", role)
	}
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func esignTenant(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

type esignSessionBody struct {
	Session esign.Session `json:"session"`
}

func TestESignMemberRoundTrip(t *testing.T) {
	d, snd := esignRouteDeps(t)
	h := d.handler()
	tenant := esignTenant("esign-trip")

	// 1. Open a signing session as the member (OwnsRSA self-service:
	// dev-mode X-Actor is the RSA id itself).
	rr := doESign(t, h, http.MethodPost, "/api/v1/esign/sessions", tenant, "rsa-1", "",
		`{"subject_type":"member","subject_id":"rsa-1","document_id":"doc-1"}`, nil)
	if rr.Code != 201 {
		t.Fatalf("create status = %d (%s)", rr.Code, rr.Body.String())
	}
	var created esignSessionBody
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	s := created.Session
	if s.ID == "" || s.Status != esign.StatusPending || s.OTPRef == "" || s.OTPExpiresAt == nil {
		t.Fatalf("session = %+v", s)
	}
	// The OTP code hash is never serialized.
	if strings.Contains(rr.Body.String(), "otp_code_hash") {
		t.Fatal("otp_code_hash leaked into the session response")
	}
	code, ok := snd.OTPFor(s.ID)
	if !ok {
		t.Fatal("mock sender delivered no code")
	}

	// 2. Sign with the gateway-written signing-context headers. In
	// production the api-gateway strips client-supplied forwarding headers
	// and writes the EDGE-VERIFIED IP into X-Forwarded-For (see the
	// header-stripping note in routes_esign.go) — the recorded signer_ip
	// is therefore the first XFF hop, not RemoteAddr.
	signHdrs := map[string]string{
		"X-Forwarded-For": "197.210.55.9, 10.8.0.2",
		"X-Device-Id":     "dev-xyz-789",
		"User-Agent":      "PFAApp/3.0 (Android)",
	}
	rr = doESign(t, h, http.MethodPost, "/api/v1/esign/sessions/"+s.ID+"/sign", tenant, "rsa-1", "",
		`{"otp":"`+code+`"}`, signHdrs)
	if rr.Code != 200 {
		t.Fatalf("sign status = %d (%s)", rr.Code, rr.Body.String())
	}
	var signed struct {
		Session esign.Session `json:"session"`
		Freeze  esign.Freeze  `json:"freeze"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &signed); err != nil {
		t.Fatal(err)
	}
	if signed.Session.Status != esign.StatusSigned ||
		signed.Session.SignerIP != "197.210.55.9" ||
		signed.Session.SignerDeviceID != "dev-xyz-789" ||
		signed.Session.SignerUserAgent != "PFAApp/3.0 (Android)" ||
		signed.Session.SignedBy != "rsa-1" || signed.Session.SignedAt == nil {
		t.Fatalf("signed session = %+v", signed.Session)
	}
	if signed.Freeze.DocumentID != "doc-1" || signed.Freeze.FrozenHash == "" ||
		signed.Freeze.ESignSessionID != s.ID {
		t.Fatalf("freeze = %+v", signed.Freeze)
	}

	// 3. Session read-back (same member).
	rr = doESign(t, h, http.MethodGet, "/api/v1/esign/sessions/"+s.ID, tenant, "rsa-1", "", "", nil)
	if rr.Code != 200 {
		t.Fatalf("get status = %d (%s)", rr.Code, rr.Body.String())
	}

	// 4. Freeze evidence: frozen, chain intact, session summary attached.
	rr = doESign(t, h, http.MethodGet, "/api/v1/documents/doc-1/freeze-evidence", tenant, "rsa-1", "", "", nil)
	if rr.Code != 200 {
		t.Fatalf("evidence status = %d (%s)", rr.Code, rr.Body.String())
	}
	var ev struct {
		Evidence esign.Evidence `json:"evidence"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &ev); err != nil {
		t.Fatal(err)
	}
	if !ev.Evidence.Frozen || !ev.Evidence.ChainOK || ev.Evidence.Hash != signed.Freeze.FrozenHash ||
		ev.Evidence.Session == nil || ev.Evidence.Session.ID != s.ID {
		t.Fatalf("evidence = %+v", ev.Evidence)
	}

	// 5. The WORM audit chain carries the signing context (hashed After
	// payload — the durable copy the chain covers).
	var found bool
	for _, evt := range d.audit.Events() {
		if evt.Action != "esign.document_signed" || evt.EntityID != "doc-1" {
			continue
		}
		found = true
		var after map[string]any
		if err := json.Unmarshal(evt.After, &after); err != nil {
			t.Fatal(err)
		}
		if after["signer_ip"] != "197.210.55.9" || after["signer_device_id"] != "dev-xyz-789" ||
			after["otp_ref"] != s.OTPRef {
			t.Fatalf("audit signing context = %v", after)
		}
	}
	if !found {
		t.Fatal("no esign.document_signed audit record")
	}
	// 6. RemoteAddr fallback when no XFF is present (direct/dev deploys).
	// (The signed session is terminal, so probe the IP helper directly.)
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.RemoteAddr = "192.0.2.44:5150"
	if ip := esignClientIP(req); ip != "192.0.2.44" {
		t.Fatalf("RemoteAddr fallback ip = %s", ip)
	}
}

func TestESignWrongOTPFails(t *testing.T) {
	d, _ := esignRouteDeps(t)
	h := d.handler()
	tenant := esignTenant("esign-badotp")
	rr := doESign(t, h, http.MethodPost, "/api/v1/esign/sessions", tenant, "rsa-1", "",
		`{"subject_type":"member","subject_id":"rsa-1","document_id":"doc-1"}`, nil)
	if rr.Code != 201 {
		t.Fatalf("create = %d (%s)", rr.Code, rr.Body.String())
	}
	var created esignSessionBody
	_ = json.Unmarshal(rr.Body.Bytes(), &created)
	rr = doESign(t, h, http.MethodPost, "/api/v1/esign/sessions/"+created.Session.ID+"/sign",
		tenant, "rsa-1", "", `{"otp":"000000"}`, nil)
	if rr.Code != 422 {
		t.Fatalf("wrong otp status = %d (%s)", rr.Code, rr.Body.String())
	}
}

func TestESignAuthzBoundaries(t *testing.T) {
	d, _ := esignRouteDeps(t)
	h := d.handler()
	tenant := esignTenant("esign-authz")

	// A member cannot open a session over ANOTHER member's RSA.
	rr := doESign(t, h, http.MethodPost, "/api/v1/esign/sessions", tenant, "rsa-2", "",
		`{"subject_type":"member","subject_id":"rsa-1","document_id":"doc-1"}`, nil)
	if rr.Code != 403 {
		t.Fatalf("foreign member session = %d, want 403", rr.Code)
	}
	// benefit_claim subjects are staff-only.
	rr = doESign(t, h, http.MethodPost, "/api/v1/esign/sessions", tenant, "rsa-1", "",
		`{"subject_type":"benefit_claim","subject_id":"claim-9","document_id":"doc-1"}`, nil)
	if rr.Code != 403 {
		t.Fatalf("member benefit_claim session = %d, want 403", rr.Code)
	}
	// Staff can.
	rr = doESign(t, h, http.MethodPost, "/api/v1/esign/sessions", tenant, "officer-1", "STAFF",
		`{"subject_type":"benefit_claim","subject_id":"claim-9","document_id":"doc-1"}`, nil)
	if rr.Code != 201 {
		t.Fatalf("staff benefit_claim session = %d (%s)", rr.Code, rr.Body.String())
	}
	var created esignSessionBody
	_ = json.Unmarshal(rr.Body.Bytes(), &created)
	// ... but a member cannot read or sign the staff-owned session.
	rr = doESign(t, h, http.MethodGet, "/api/v1/esign/sessions/"+created.Session.ID, tenant, "rsa-1", "", "", nil)
	if rr.Code != 403 {
		t.Fatalf("member read of benefit_claim session = %d, want 403", rr.Code)
	}
	// Freeze evidence is forbidden to members who own neither the document
	// nor the signing session.
	rr = doESign(t, h, http.MethodGet, "/api/v1/documents/doc-1/freeze-evidence", tenant, "rsa-9", "", "", nil)
	if rr.Code != 403 {
		t.Fatalf("foreign member evidence = %d, want 403", rr.Code)
	}
	// Staff sees the (unfrozen) evidence.
	rr = doESign(t, h, http.MethodGet, "/api/v1/documents/doc-1/freeze-evidence", tenant, "officer-1", "STAFF", "", nil)
	if rr.Code != 200 {
		t.Fatalf("staff evidence = %d (%s)", rr.Code, rr.Body.String())
	}
}

func TestESignUnknownDocumentFailsClosed(t *testing.T) {
	d, _ := esignRouteDeps(t)
	h := d.handler()
	tenant := esignTenant("esign-nodoc")
	rr := doESign(t, h, http.MethodPost, "/api/v1/esign/sessions", tenant, "rsa-1", "",
		`{"subject_type":"member","subject_id":"rsa-1","document_id":"doc-nope"}`, nil)
	if rr.Code != 404 {
		t.Fatalf("unknown document = %d, want 404 (%s)", rr.Code, rr.Body.String())
	}
}

// TestESignDocumentSourceAdapter covers the docupload+blobstore adapter:
// bytes stream from the object ref and the upload-time SHA-256 is returned
// for the engine's tamper cross-check; a tampered blob fails closed.
func TestESignDocumentSourceAdapter(t *testing.T) {
	d := newTestDeps()
	bs, err := blobstore.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d.blob = bs
	src := esignDocumentSource{d: d}
	ctx := context.Background()
	tenant := esignTenant("esign-docsrc")
	content := []byte("%PDF-1.4 agreement bytes")
	sum := sha256.Sum256(content)
	shaHex := hex.EncodeToString(sum[:])
	key, err := blobstore.Key(tenant, "blb-test", "agreement.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if err := bs.Put(ctx, key, bytesReader(content), int64(len(content)), "application/pdf"); err != nil {
		t.Fatal(err)
	}
	doc, err := d.docupload.Submit(tenant, "rsa-1", docupload.DocIDCard,
		"agreement.pdf", "application/pdf", int64(len(content)), key, shaHex)
	if err != nil {
		t.Fatal(err)
	}
	got, gotSHA, err := src.Document(ctx, tenant, doc.ID)
	if err != nil {
		t.Fatalf("adapter fetch: %v", err)
	}
	if string(got) != string(content) || gotSHA != shaHex {
		t.Fatalf("adapter = %d bytes / %s", len(got), gotSHA)
	}
	if _, _, err := src.Document(ctx, tenant, "doc-nope"); !errors.Is(err, esign.ErrDocumentNotFound) {
		t.Fatalf("unknown doc = %v, want ErrDocumentNotFound", err)
	}
	// Tamper evidence: overwrite the blob with different bytes — the
	// engine's NewSession cross-check must fail closed.
	tampered := []byte("attacker-controlled bytes")
	if err := bs.Put(ctx, key, bytesReader(tampered), int64(len(tampered)), "application/pdf"); err != nil {
		t.Fatal(err)
	}
	e := esign.New()
	e.SetDocumentSource(src)
	if _, err := e.NewSession(ctx, esign.NewSessionInput{
		TenantID: tenant, SubjectType: esign.SubjectMember, SubjectID: "rsa-1",
		DocumentID: doc.ID, Actor: "rsa-1",
	}); !errors.Is(err, esign.ErrDocumentHashMismatch) {
		t.Fatalf("tampered blob = %v, want ErrDocumentHashMismatch", err)
	}
}

// bytesReader adapts content to io.Reader (helper for the blob Put calls).
func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

// TestESignAuditSigningContextRecordShape pins the additive audit.Record
// shape the engine emits (nil-safe SigningContext on the input record).
func TestESignAuditSigningContextRecordShape(t *testing.T) {
	r := audit.Record{
		TenantID: "t", Actor: "rsa-1", Action: "esign.document_signed",
		EntityType: "document", EntityID: "doc-1",
		SigningContext: &audit.SigningContext{
			IP: "197.210.55.9", DeviceID: "dev-xyz-789", UserAgent: "PFAApp/3.0",
			OTPRef: "ref-1", At: time.Now().UTC(),
		},
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"signing_context"`) ||
		!strings.Contains(string(b), `"ip":"197.210.55.9"`) {
		t.Fatalf("record json = %s", b)
	}
}

// --- Wave 19 Track A: OTP phone resolution via prefs (fail-closed) --------

// TestESignOTPDestinationFailClosed: with the prefs resolver wired (the
// production wiring), a member with no resolvable phone and no explicit
// phone gets a fail-closed 422 OTP_DESTINATION_UNKNOWN — no code is ever
// dispatched to a stale or wrong number.
func TestESignOTPDestinationFailClosed(t *testing.T) {
	d, snd := esignRouteDeps(t)
	d.esign.SetPhoneResolver(esignPhoneResolver{d: d})
	h := d.handler()
	tenant := esignTenant("esign-dest")

	rr := doESign(t, h, http.MethodPost, "/api/v1/esign/sessions", tenant, "rsa-1", "",
		`{"subject_type":"member","subject_id":"rsa-1","document_id":"doc-1"}`, nil)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("no-phone status = %d (%s), want 422", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "OTP_DESTINATION_UNKNOWN") {
		t.Fatalf("body = %s, want OTP_DESTINATION_UNKNOWN", rr.Body.String())
	}
	if len(snd.Delivered) != 0 {
		t.Fatalf("code dispatched despite fail-closed: %+v", snd.Delivered)
	}
}

// TestESignOTPDestinationPrefsAndExplicit: the prefs-linked phone is the
// fallback destination; an explicit request phone always wins.
func TestESignOTPDestinationPrefsAndExplicit(t *testing.T) {
	d, snd := esignRouteDeps(t)
	d.esign.SetPhoneResolver(esignPhoneResolver{d: d})
	h := d.handler()
	tenant := esignTenant("esign-dest")
	ctx := context.Background()

	// Link the member's phone in prefs (onboarding does this in prod).
	if err := d.prefs.LinkPhone(ctx, tenant, "+234 801 234 5678", "rsa-1"); err != nil {
		t.Fatal(err)
	}
	rr := doESign(t, h, http.MethodPost, "/api/v1/esign/sessions", tenant, "rsa-1", "",
		`{"subject_type":"member","subject_id":"rsa-1","document_id":"doc-1"}`, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("prefs fallback status = %d (%s)", rr.Code, rr.Body.String())
	}
	var created esignSessionBody
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Session.OTPDestSource != "prefs" {
		t.Fatalf("source = %q, want prefs", created.Session.OTPDestSource)
	}
	// The phone is never serialized (PII).
	if strings.Contains(rr.Body.String(), "2348012345678") {
		t.Fatal("phone leaked into the session response")
	}

	// Explicit phone wins over the prefs binding.
	rr = doESign(t, h, http.MethodPost, "/api/v1/esign/sessions", tenant, "rsa-1", "",
		`{"subject_type":"member","subject_id":"rsa-1","document_id":"doc-1","phone":"+2348099990000"}`, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("explicit status = %d (%s)", rr.Code, rr.Body.String())
	}
	created = esignSessionBody{}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Session.OTPDestSource != "explicit" {
		t.Fatalf("source = %q, want explicit", created.Session.OTPDestSource)
	}
	if len(snd.Delivered) != 2 {
		t.Fatalf("deliveries = %d, want 2", len(snd.Delivered))
	}
}
