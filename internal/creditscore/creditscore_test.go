package creditscore

// Wave 33 Track 5 — pension-score credit passport engine tests.
// Hermetic: a stub ledgerswitch.Backend feeds canned contribution
// journals; no DB, no network. Cross-language parity with the Python
// reference (ml/pension_score.py) is pinned by the five golden vectors
// below — the SAME events/features/score/band are asserted in
// ml/pension_score_test.go. Regenerate both on ANY scorecard change via
// pension_score.parity_vectors().

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/money"
)

var testAsOf = time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC) // == pension_score.AS_OF

// stubBackend is the minimal ledgerswitch.Backend the engine reads.
type stubBackend struct{ entries []ledger.Entry }

func (s stubBackend) OpenAccount(ledger.Account) error { return nil }
func (s stubBackend) Post(string, string, string, []ledger.Posting) (ledger.Entry, error) {
	return ledger.Entry{}, errors.New("stub: read-only")
}
func (s stubBackend) Balance(string) money.Kobo           { return 0 }
func (s stubBackend) Entries() []ledger.Entry             { return s.entries }
func (s stubBackend) TrialBalance() map[string]money.Kobo { return nil }
func (s stubBackend) Status() ledgerswitch.Status         { return ledgerswitch.Status{} }

func mustDate(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		t.Fatal(err)
	}
	return d.UTC()
}

func parseDate(s string) time.Time {
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return d.UTC()
}

// journalEntries builds contribution credits to member-rsa:{rsaID} with
// historical PostedAt dates (the real money path stamps time.Now(); the
// feature math only reads PostedAt + postings).
func journalEntries(tenant, rsaID string, events [][2]any) []ledger.Entry {
	out := make([]ledger.Entry, 0, len(events))
	for i, ev := range events {
		d := ev[0].(string)
		amt := ev[1].(int64)
		out = append(out, ledger.Entry{
			ID:        fmt.Sprintf("le-t-%d", i+1),
			TenantID:  tenant,
			Memo:      "contribution " + d[:7],
			Reference: fmt.Sprintf("contrib:t|emp|%s|%s|%d", d[:7], rsaID, amt),
			PostedAt:  parseDate(d),
			Postings: []ledger.Posting{
				{AccountID: "cash:clearing", Debit: money.Kobo(amt)},
				{AccountID: rsaAccount(rsaID), Credit: money.Kobo(amt)},
			},
		})
	}
	return out
}

// --- golden cross-language vectors (ml/pension_score.py, seeds
// 101/202/303/404/505, AS_OF 2026-02-28) --------------------------------

type goldenVector struct {
	archetype string
	events    [][2]any // {date, amount_kobo}
	features  Features
	score     int
	band      string
}

func goldenVectors() []goldenVector {
	return []goldenVector{
		{
			archetype: "steady_formal",
			events: [][2]any{
				{"2023-03-27", int64(9922523)}, {"2023-04-26", int64(9700917)}, {"2023-05-27", int64(9779594)},
				{"2023-06-26", int64(9711604)}, {"2023-07-28", int64(9620376)}, {"2023-08-26", int64(9469511)},
				{"2023-09-28", int64(9522414)}, {"2023-10-27", int64(9877484)}, {"2023-11-27", int64(9540228)},
				{"2023-12-28", int64(9567761)}, {"2024-01-25", int64(9674768)}, {"2024-02-27", int64(9679348)},
				{"2024-03-27", int64(10029571)}, {"2024-04-27", int64(10306999)}, {"2024-05-28", int64(10141569)},
				{"2024-06-25", int64(10040207)}, {"2024-07-28", int64(10147639)}, {"2024-08-28", int64(9903895)},
				{"2024-09-25", int64(10032603)}, {"2024-10-25", int64(10111485)}, {"2024-11-27", int64(10127033)},
				{"2024-12-26", int64(9905687)}, {"2025-01-28", int64(10503464)}, {"2025-02-25", int64(10010645)},
				{"2025-03-28", int64(10861201)}, {"2025-04-27", int64(10810688)}, {"2025-05-28", int64(10946401)},
				{"2025-06-27", int64(10478033)}, {"2025-07-26", int64(10928330)}, {"2025-08-25", int64(10814673)},
				{"2025-09-25", int64(10983139)}, {"2025-10-27", int64(10391852)}, {"2025-11-28", int64(10714024)},
				{"2025-12-25", int64(10909295)}, {"2026-01-28", int64(10804887)}, {"2026-02-26", int64(10879566)},
			},
			features: Features{MonthsActive: 36, StreakMax: 36, GapCount: 0, RecencyDays: 2, AmountCVBp: 478, SlopeBp: 40, CoverageBp: 10000},
			score:    845,
			band:     "EXCELLENT",
		},
		{
			archetype: "irregular_informal",
			events: [][2]any{
				{"2024-05-07", int64(615419)}, {"2024-08-02", int64(1146427)}, {"2024-10-16", int64(697947)},
				{"2025-02-11", int64(1043619)}, {"2025-03-15", int64(1092787)}, {"2025-07-15", int64(733399)},
				{"2025-08-09", int64(1232446)}, {"2025-11-02", int64(409416)}, {"2025-12-06", int64(224370)},
				{"2026-01-04", int64(622933)}, {"2026-02-23", int64(662725)},
			},
			features: Features{MonthsActive: 11, StreakMax: 4, GapCount: 11, RecencyDays: 5, AmountCVBp: 3960, SlopeBp: 72, CoverageBp: 5000},
			score:    515,
			band:     "FAIR",
		},
		{
			archetype: "dormant",
			events: [][2]any{
				{"2023-07-25", int64(2077367)}, {"2023-08-28", int64(2045738)},
				{"2023-09-26", int64(2228061)}, {"2023-10-27", int64(2147013)},
			},
			features: Features{MonthsActive: 4, StreakMax: 4, GapCount: 28, RecencyDays: 855, AmountCVBp: 329, SlopeBp: -204, CoverageBp: 1250},
			score:    300,
			band:     "POOR",
		},
		{
			archetype: "growing",
			events: [][2]any{
				{"2024-09-16", int64(1966995)}, {"2024-10-18", int64(2153129)}, {"2024-11-19", int64(2210656)},
				{"2024-12-12", int64(2343464)}, {"2025-01-11", int64(2514452)}, {"2025-02-20", int64(2625206)},
				{"2025-03-17", int64(2856076)}, {"2025-04-10", int64(2958023)}, {"2025-05-19", int64(3146776)},
				{"2025-06-20", int64(3445521)}, {"2025-07-12", int64(3536381)}, {"2025-08-12", int64(3859932)},
				{"2025-09-14", int64(3992549)}, {"2025-10-14", int64(4275449)}, {"2025-11-18", int64(4492807)},
				{"2025-12-11", int64(4810541)}, {"2026-01-11", int64(4989732)}, {"2026-02-17", int64(5369405)},
			},
			features: Features{MonthsActive: 18, StreakMax: 18, GapCount: 0, RecencyDays: 11, AmountCVBp: 3005, SlopeBp: 574, CoverageBp: 10000},
			score:    825,
			band:     "EXCELLENT",
		},
		{
			archetype: "churner",
			events: [][2]any{
				{"2023-03-14", int64(753723)}, {"2023-04-27", int64(3936864)}, {"2023-10-13", int64(3062766)},
				{"2023-11-18", int64(2989534)}, {"2023-12-24", int64(3223663)}, {"2024-06-24", int64(916084)},
				{"2024-07-18", int64(1898346)}, {"2024-08-08", int64(2415220)}, {"2025-03-01", int64(1009756)},
				{"2025-04-09", int64(1741826)}, {"2025-05-07", int64(1102781)}, {"2026-01-25", int64(1011815)},
				{"2026-02-25", int64(2309907)},
			},
			features: Features{MonthsActive: 13, StreakMax: 3, GapCount: 23, RecencyDays: 3, AmountCVBp: 4963, SlopeBp: -109, CoverageBp: 3611},
			score:    415,
			band:     "POOR",
		},
	}
}

func TestGoldenVectorsMatchPython(t *testing.T) {
	for _, v := range goldenVectors() {
		t.Run(v.archetype, func(t *testing.T) {
			events := make([]ContributionEvent, 0, len(v.events))
			for _, ev := range v.events {
				events = append(events, ContributionEvent{
					Date: mustDate(t, ev[0].(string)), Amount: ev[1].(int64)})
			}
			feats, ok := extractFeatures(events, testAsOf)
			if !ok {
				t.Fatal("expected scorable")
			}
			if feats != v.features {
				t.Fatalf("features = %+v, want %+v (Python parity)", feats, v.features)
			}
			score, lines := ScoreFeatures(feats)
			if score != v.score {
				t.Fatalf("score = %d, want %d (Python parity)", score, v.score)
			}
			if Band(score) != v.band {
				t.Fatalf("band = %s, want %s", Band(score), v.band)
			}
			if len(lines) != 8 {
				t.Fatalf("explanation lines = %d, want 8 (7 factors + base)", len(lines))
			}
		})
	}
}

// --- engine: consent lifecycle ----------------------------------------------

func newTestEngine(t *testing.T, tenant, rsaID string, events [][2]any) *Engine {
	t.Helper()
	return New(stubBackend{entries: journalEntries(tenant, rsaID, events)})
}

func TestConsentLifecycle(t *testing.T) {
	eng := newTestEngine(t, "t1", "rsa-1", goldenVectors()[0].events)
	ctx := context.Background()
	now := testAsOf

	c, err := eng.Grant(ctx, "t1", "rsa-1", "partnerA", ScopeScorePlusHistory, 90, now)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != ConsentGranted || !c.Active(now) {
		t.Fatalf("consent = %+v", c)
	}
	if got := c.ExpiresAt.Sub(c.GrantedAt); got != 90*24*time.Hour {
		t.Fatalf("ttl = %v, want 90d", got)
	}

	// TTL validation: 0 and 366 days rejected (NDPA ceiling 365).
	if _, err := eng.Grant(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, 0, now); !errors.Is(err, ErrBadTTL) {
		t.Fatalf("ttl 0 = %v, want ErrBadTTL", err)
	}
	if _, err := eng.Grant(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, 366, now); !errors.Is(err, ErrBadTTL) {
		t.Fatalf("ttl 366 = %v, want ErrBadTTL", err)
	}
	if _, err := eng.Grant(ctx, "t1", "rsa-1", "partnerA", Scope("everything"), 30, now); !errors.Is(err, ErrBadScope) {
		t.Fatalf("bad scope = %v, want ErrBadScope", err)
	}
	if _, err := eng.Grant(ctx, "t1", "", "partnerA", ScopeScoreOnly, 30, now); !errors.Is(err, ErrBadInput) {
		t.Fatalf("empty rsa = %v, want ErrBadInput", err)
	}

	// List own consents.
	list := eng.Consents("t1", "rsa-1")
	if len(list) != 1 || list[0].ID != c.ID {
		t.Fatalf("list = %+v", list)
	}

	// Revoke -> inactive; idempotent second revoke; expired == absent.
	rc, err := eng.Revoke(ctx, "t1", c.ID, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if rc.Status != ConsentRevoked || rc.RevokedAt == nil || rc.Active(now) {
		t.Fatalf("revoked = %+v", rc)
	}
	again, err := eng.Revoke(ctx, "t1", c.ID, now.Add(2*time.Hour))
	if err != nil || again.ID != c.ID || again.RevokedAt.After(*rc.RevokedAt) {
		t.Fatalf("idempotent revoke = %+v, %v", again, err)
	}
	if _, err := eng.Revoke(ctx, "t1", "cc-nope", now); !errors.Is(err, ErrConsentNotFound) {
		t.Fatalf("unknown revoke = %v, want ErrConsentNotFound", err)
	}
	if _, err := eng.Pull(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, now); !errors.Is(err, ErrConsentRequired) {
		t.Fatalf("pull after revoke = %v, want ErrConsentRequired", err)
	}
}

func TestConsentExpiryIsAbsent(t *testing.T) {
	eng := newTestEngine(t, "t1", "rsa-1", goldenVectors()[0].events)
	ctx := context.Background()
	now := testAsOf
	if _, err := eng.Grant(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, 1, now); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Pull(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, now.Add(time.Hour)); err != nil {
		t.Fatalf("pull within ttl: %v", err)
	}
	if _, err := eng.Pull(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, now.Add(48*time.Hour)); !errors.Is(err, ErrConsentRequired) {
		t.Fatalf("pull after expiry = %v, want ErrConsentRequired (expired == absent)", err)
	}
}

func TestPullScopeEnforcement(t *testing.T) {
	eng := newTestEngine(t, "t1", "rsa-1", goldenVectors()[0].events)
	ctx := context.Background()
	now := testAsOf
	if _, err := eng.Grant(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, 30, now); err != nil {
		t.Fatal(err)
	}
	// score_only consent serves score pulls...
	res, err := eng.Pull(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Snapshot.Score != 845 || res.History != nil {
		t.Fatalf("score_only pull = score %d history %v", res.Snapshot.Score, res.History)
	}
	// ...but never history (fail closed, scope ceiling).
	if _, err := eng.Pull(ctx, "t1", "rsa-1", "partnerA", ScopeScorePlusHistory, now); !errors.Is(err, ErrConsentScopeExceeded) {
		t.Fatalf("history under score_only = %v, want ErrConsentScopeExceeded", err)
	}
	// score_plus_history consent covers both scopes and serves history.
	if _, err := eng.Grant(ctx, "t1", "rsa-1", "partnerB", ScopeScorePlusHistory, 30, now); err != nil {
		t.Fatal(err)
	}
	res, err = eng.Pull(ctx, "t1", "rsa-1", "partnerB", ScopeScorePlusHistory, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.History) != 36 { // full horizon, one line per month
		t.Fatalf("history lines = %d, want 36", len(res.History))
	}
	// A partner with no consent at all is rejected even for score_only.
	if _, err := eng.Pull(ctx, "t1", "rsa-1", "partnerC", ScopeScoreOnly, now); !errors.Is(err, ErrConsentRequired) {
		t.Fatalf("unconsented partner = %v, want ErrConsentRequired", err)
	}
	// Pull audit lines were recorded for the two authorised pulls.
	pulls := eng.Pulls("t1")
	if len(pulls) != 2 {
		t.Fatalf("pulls = %d, want 2 (denied pulls are audit-chain only)", len(pulls))
	}
}

func TestScoreSnapshotFreshness(t *testing.T) {
	events := goldenVectors()[1].events // irregular_informal
	be := &stubBackend{entries: journalEntries("t1", "rsa-1", events)}
	eng := New(be)
	ctx := context.Background()
	now := testAsOf

	s1, err := eng.Score(ctx, "t1", "rsa-1", now)
	if err != nil {
		t.Fatal(err)
	}
	if s1.Score != 515 || s1.Band != "FAIR" || s1.InputsHash == "" {
		t.Fatalf("snapshot = %+v", s1)
	}
	// Within 24h, unchanged inputs -> the SAME snapshot (partners see a
	// consistent value inside the freshness window).
	s2, err := eng.Score(ctx, "t1", "rsa-1", now.Add(23*time.Hour))
	if err != nil || s2.ID != s1.ID {
		t.Fatalf("fresh recompute = %v / id %q want %q", err, s2.ID, s1.ID)
	}
	// After the freshness window -> recompute (new snapshot row).
	s3, err := eng.Score(ctx, "t1", "rsa-1", now.Add(25*time.Hour))
	if err != nil || s3.ID == s1.ID {
		t.Fatalf("stale reuse: id %q, err %v", s3.ID, err)
	}
	// Same-day recompute keeps the score (recency_days still 5: the
	// window advanced 25h but the calendar date moved by one day).
	if s3.Score == 0 {
		t.Fatal("empty recompute")
	}
	// New contribution -> inputs hash changes -> immediate recompute.
	be.entries = append(be.entries, journalEntries("t1", "rsa-1", [][2]any{{"2026-03-02", int64(900000)}})...)
	s4, err := eng.Score(ctx, "t1", "rsa-1", now.Add(26*time.Hour))
	if err != nil || s4.ID == s3.ID || s4.InputsHash == s3.InputsHash {
		t.Fatalf("input change not picked up: %+v vs %+v", s4, s3)
	}
}

func TestScoreDeterminismAndNoHistory(t *testing.T) {
	events := goldenVectors()[3].events // growing
	a := New(stubBackend{entries: journalEntries("t1", "rsa-1", events)})
	b := New(stubBackend{entries: journalEntries("t1", "rsa-1", events)})
	ctx := context.Background()
	sa, err := a.Score(ctx, "t1", "rsa-1", testAsOf)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := b.Score(ctx, "t1", "rsa-1", testAsOf)
	if err != nil {
		t.Fatal(err)
	}
	if sa.Score != sb.Score || sa.Features != sb.Features || sa.InputsHash != sb.InputsHash {
		t.Fatalf("nondeterministic: %+v vs %+v", sa, sb)
	}
	if sa.Score != 825 {
		t.Fatalf("score = %d, want 825", sa.Score)
	}
	// No contributions -> unscorable (404 NO_HISTORY upstream).
	empty := New(stubBackend{})
	if _, err := empty.Score(ctx, "t1", "rsa-ghost", testAsOf); !errors.Is(err, ErrNoHistory) {
		t.Fatalf("no history = %v, want ErrNoHistory", err)
	}
	// Nil backend fails closed the same way.
	nilBE := New(nil)
	if _, err := nilBE.Score(ctx, "t1", "rsa-1", testAsOf); !errors.Is(err, ErrNoHistory) {
		t.Fatalf("nil backend = %v, want ErrNoHistory", err)
	}
}

func TestAuditHookFires(t *testing.T) {
	eng := newTestEngine(t, "t1", "rsa-1", goldenVectors()[0].events)
	var actions []string
	eng.SetAuditHook(func(ev AuditEvent) { actions = append(actions, ev.Action) })
	ctx := context.Background()
	now := testAsOf
	c, _ := eng.Grant(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, 30, now)
	eng.Pull(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, now)
	eng.Pull(ctx, "t1", "rsa-1", "partnerX", ScopeScoreOnly, now) // denied
	eng.Revoke(ctx, "t1", c.ID, now)
	want := []string{"creditscore.consent_granted", "creditscore.score_pulled",
		"creditscore.pull_denied", "creditscore.consent_revoked"}
	if len(actions) != len(want) {
		t.Fatalf("audit actions = %v, want %v", actions, want)
	}
	for i := range want {
		if actions[i] != want[i] {
			t.Fatalf("audit[%d] = %q, want %q (all %v)", i, actions[i], want[i], actions)
		}
	}
}

func TestRestoreRoundTrip(t *testing.T) {
	repo := newFakeRepo()
	eng := newTestEngine(t, "t1", "rsa-1", goldenVectors()[0].events)
	eng.AttachRepo(repo)
	ctx := context.Background()
	c, err := eng.Grant(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, 30, testAsOf)
	if err != nil {
		t.Fatal(err)
	}
	// Fresh engine over the same repo: consent survives "restart".
	eng2 := newTestEngine(t, "t1", "rsa-1", goldenVectors()[0].events)
	eng2.AttachRepo(repo)
	if err := eng2.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	if !eng2.Restored("t1") {
		t.Fatal("not restored")
	}
	got, ok := eng2.ConsentByID("t1", c.ID)
	if !ok || got.Partner != "partnerA" || got.Scope != ScopeScoreOnly {
		t.Fatalf("restored consent = %+v, %v", got, ok)
	}
	// Restore is idempotent.
	if err := eng2.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	// Nil-repo engine: Restore is a no-op.
	bare := New(nil)
	if err := bare.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
}

// fakeRepo is an in-memory Repo for restore tests (the Postgres
// implementation lives in internal/store/creditscore_repo.go and is
// covered by its own live-DB tests).
type fakeRepo struct {
	consents  map[string]Consent
	snapshots []Snapshot
	pulls     []Pull
	err       error
}

func newFakeRepo() *fakeRepo { return &fakeRepo{consents: map[string]Consent{}} }

func (r *fakeRepo) SaveConsent(_ context.Context, c Consent) error {
	if r.err != nil {
		return r.err
	}
	r.consents[c.TenantID+"|"+c.ID] = c
	return nil
}
func (r *fakeRepo) LoadConsents(_ context.Context, tenantID string) ([]Consent, error) {
	var out []Consent
	for _, c := range r.consents {
		if c.TenantID == tenantID {
			out = append(out, c)
		}
	}
	return out, nil
}
func (r *fakeRepo) SaveSnapshot(_ context.Context, s Snapshot) error {
	if r.err != nil {
		return r.err
	}
	r.snapshots = append(r.snapshots, s)
	return nil
}
func (r *fakeRepo) LatestSnapshot(_ context.Context, tenantID, rsaID string) (Snapshot, bool, error) {
	for i := len(r.snapshots) - 1; i >= 0; i-- {
		if r.snapshots[i].TenantID == tenantID && r.snapshots[i].RSAID == rsaID {
			return r.snapshots[i], true, nil
		}
	}
	return Snapshot{}, false, nil
}
func (r *fakeRepo) RecordPull(_ context.Context, p Pull) error {
	if r.err != nil {
		return r.err
	}
	r.pulls = append(r.pulls, p)
	return nil
}
func (r *fakeRepo) LoadPulls(_ context.Context, tenantID string) ([]Pull, error) {
	var out []Pull
	for _, p := range r.pulls {
		if p.TenantID == tenantID {
			out = append(out, p)
		}
	}
	return out, nil
}

func TestPersistenceFailurePolicies(t *testing.T) {
	ctx := context.Background()
	// Consent persistence failure fails CLOSED: the grant is rolled back.
	repo := newFakeRepo()
	repo.err = errors.New("pg down")
	eng := newTestEngine(t, "t1", "rsa-1", goldenVectors()[0].events)
	eng.AttachRepo(repo)
	if _, err := eng.Grant(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, 30, testAsOf); err == nil {
		t.Fatal("grant with failing repo must fail closed")
	}
	if got := eng.Consents("t1", "rsa-1"); len(got) != 0 {
		t.Fatalf("failed grant left in-memory consent: %+v", got)
	}
	// Snapshot persistence failure is absorbed via OnError, score served.
	var absorbed error
	old := OnError
	OnError = func(err error) { absorbed = err }
	defer func() { OnError = old }()
	eng2 := newTestEngine(t, "t1", "rsa-1", goldenVectors()[0].events)
	eng2.AttachRepo(repo)
	snap, err := eng2.Score(ctx, "t1", "rsa-1", testAsOf)
	if err != nil || snap.Score != 845 {
		t.Fatalf("absorbed snapshot failure: %v / %+v", err, snap)
	}
	if absorbed == nil {
		t.Fatal("OnError not notified of snapshot persistence failure")
	}
	// Pull-audit persistence failure fails the pull (no unaudited
	// disclosure).
	repo2 := newFakeRepo()
	eng3 := newTestEngine(t, "t1", "rsa-1", goldenVectors()[0].events)
	eng3.AttachRepo(repo2)
	if _, err := eng3.Grant(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, 30, testAsOf); err != nil {
		t.Fatal(err)
	}
	repo2.err = errors.New("pg down")
	if _, err := eng3.Pull(ctx, "t1", "rsa-1", "partnerA", ScopeScoreOnly, testAsOf); err == nil {
		t.Fatal("pull with failing audit sink must fail closed")
	}
}

func TestPartnerAuth(t *testing.T) {
	// Unset/empty/garbage env -> not configured (HTTP: 503 fail-closed).
	if _, ok := PartnerAuthFromEnv(""); ok {
		t.Fatal("empty env must be unconfigured")
	}
	if _, ok := PartnerAuthFromEnv("garbage,,"); ok {
		t.Fatal("no well-formed entries must be unconfigured")
	}
	auth, ok := PartnerAuthFromEnv("partnerA:keyA, partnerB:keyB,broken")
	if !ok {
		t.Fatal("expected configured")
	}
	if !auth.Authenticate("partnerA", "keyA") || !auth.Authenticate("partnerB", "keyB") {
		t.Fatal("valid keys rejected")
	}
	if auth.Authenticate("partnerA", "keyB") || auth.Authenticate("partnerA", "keyA2") ||
		auth.Authenticate("partnerC", "keyA") || auth.Authenticate("", "keyA") {
		t.Fatal("invalid key/partner accepted")
	}
	var nilAuth *PartnerAuth
	if nilAuth.Authenticate("partnerA", "keyA") {
		t.Fatal("nil PartnerAuth must fail closed")
	}
	if got := auth.Partners(); len(got) != 2 || got[0] != "partnerA" {
		t.Fatalf("Partners() = %v", got)
	}
}
