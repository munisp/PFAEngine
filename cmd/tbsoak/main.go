// Command tbsoak is the AC-05 soak-test harness (docs/TIGERBEETLE.md,
// deploy/tb-gate-evidence.json capability "soak-test-72h"). It drives a
// sustained MIXED write load (account opens + linked multi-transfer
// journal entries) through internal/tbledger against a REAL TigerBeetle
// cluster while dual-writing the same entries into the in-memory
// internal/ledger projection (the jobs-endpoint parity pattern), runs
// tbgate.LedgerParity/ledgerparity.Compare PLUS cluster-native read-back
// checks (Engine.Balance over LookupAccounts, Engine.Journal over
// GetAccountTransfers) on a periodic tick DURING the soak, and fails
// loudly (non-zero exit) on any write error or parity divergence.
//
// The 72-hour production soak is run by ops with TB_SOAK_MINUTES=4320;
// in constrained sandboxes a shortened run (e.g. 20 minutes) is executed
// and recorded HONESTLY in the gate evidence — the capability stays
// failed until the full 72h soak passes.
//
// Usage (single-node dev cluster):
//
//	tigerbeetle format --cluster=0 --replica=0 --replica-count=1 ./tb-data
//	tigerbeetle start --addresses=3001 ./tb-data
//	TB_ADDRESSES=3001 go run ./cmd/tbsoak
//
// Env:
//
//	TB_ADDRESSES            (required) cluster addresses, see internal/tbledger.
//	TB_CLUSTER_ID           default 0.
//	TB_SOAK_MINUTES         default 20 — wall-clock soak duration.
//	TB_SOAK_WORKERS         default 12 — concurrent write workers.
//	TB_SOAK_ACCOUNTS        default 512 — pre-opened accounts (mixed types).
//	TB_SOAK_PARITY_SECONDS  default 30 — parity-tick interval during the soak.
//	TB_SOAK_MAX_ENTRIES     default 400000 — safety cap on journal size.
//	TB_SOAK_RATE            default 0 (unthrottled) — target entries/sec
//	                        across all workers (paces the load so long
//	                        soaks stay inside the journal memory budget).
//	TB_SOAK_REPORT          default "" — optional path for the JSON report.
//	TB_SOAK_TENANT          default "soak-<unix>" — unique per run, so the
//	                        harness is safe against a long-lived cluster.
//
// Mid-soak fault drill: killing a replica stalls writes in the client
// (observed Wave 26: tigerbeetle-go blocks in flight, never errors and
// never double-applies); the harness logs stalls >5s and keeps counting —
// a restart that state-syncs back resumes writes with zero errors.
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerparity"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/tbledger"
)

// stats is the atomic soak counter set (workers bump, reporter reads).
type stats struct {
	entries     atomic.Int64 // journal entries committed (TB + shadow)
	transfers   atomic.Int64 // TB transfers submitted (linked-chain events)
	accounts    atomic.Int64 // accounts opened (pre + trickle)
	errors      atomic.Int64 // ANY write error (gate: must stay 0)
	parityRuns  atomic.Int64
	parityFails atomic.Int64 // gate: must stay 0
	stalls      atomic.Int64 // writes that took >5s (replica-outage window)
}

// report is the machine-readable soak transcript (also logged per line).
type report struct {
	Tenant           string    `json:"tenant"`
	Started          time.Time `json:"started"`
	Finished         time.Time `json:"finished"`
	DurationSeconds  float64   `json:"duration_seconds"`
	Workers          int       `json:"workers"`
	AccountsOpened   int64     `json:"accounts_opened"`
	EntriesPosted    int64     `json:"entries_posted"`
	Transfers        int64     `json:"transfers_submitted"`
	WriteErrors      int64     `json:"write_errors"`
	Stalls           int64     `json:"stalls_over_5s"`
	ParityRuns       int64     `json:"parity_runs"`
	ParityFailures   int64     `json:"parity_failures"`
	FinalParity      string    `json:"final_parity_status"`
	ClusterCheck     string    `json:"cluster_native_check"`
	EntriesPerSecond float64   `json:"entries_per_second"`
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// randInt is a crypto-seeded uniform int in [0, n) (math/rand global is
// fine too; crypto avoids any seed-clump across workers).
func randInt(n int) int {
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(v.Int64())
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	client, ok, err := tbledger.NewFromEnv()
	if err != nil || !ok {
		log.Fatalf("tbsoak: TigerBeetle not configured (TB_ADDRESSES required): ok=%v err=%v", ok, err)
	}
	defer client.Close()

	minutes := envInt("TB_SOAK_MINUTES", 20)
	workers := envInt("TB_SOAK_WORKERS", 12)
	nAccounts := envInt("TB_SOAK_ACCOUNTS", 512)
	parityEvery := time.Duration(envInt("TB_SOAK_PARITY_SECONDS", 30)) * time.Second
	maxEntries := int64(envInt("TB_SOAK_MAX_ENTRIES", 400000))
	rate := envInt("TB_SOAK_RATE", 0)
	tenant := os.Getenv("TB_SOAK_TENANT")
	if tenant == "" {
		tenant = fmt.Sprintf("soak-%d", time.Now().Unix())
	}
	deadline := time.Now().Add(time.Duration(minutes) * time.Minute)

	tb := tbledger.New(client)
	shadow := ledger.New()
	ctx := context.Background()

	// Account plan: 1/4 ASSET cash-*, ~3/4 LIABILITY rsa-*, 16 INCOME
	// fee-*, 4 EXPENSE ops-* — every pair shares TB ledger NGN.
	type planRow struct {
		id  string
		typ ledger.AccountType
	}
	var plan []planRow
	for i := 0; i < nAccounts/4; i++ {
		plan = append(plan, planRow{fmt.Sprintf("cash-%04d", i), ledger.Asset})
	}
	for i := 0; i < nAccounts-nAccounts/4-20; i++ {
		plan = append(plan, planRow{fmt.Sprintf("rsa-%04d", i), ledger.Liability})
	}
	for i := 0; i < 16; i++ {
		plan = append(plan, planRow{fmt.Sprintf("fee-%04d", i), ledger.Income})
	}
	for i := 0; i < 4; i++ {
		plan = append(plan, planRow{fmt.Sprintf("ops-%04d", i), ledger.Expense})
	}
	cashN := nAccounts / 4
	rsaN := nAccounts - nAccounts/4 - 20

	var st stats
	log.Printf("tbsoak: tenant=%s duration=%dm workers=%d accounts=%d parity-every=%s max-entries=%d",
		tenant, minutes, workers, len(plan), parityEvery, maxEntries)

	// Pre-open every account on BOTH engines (open load counts).
	for _, p := range plan {
		a := ledger.Account{ID: p.id, TenantID: tenant, Name: p.id, Type: p.typ, Currency: "NGN"}
		if err := tb.OpenAccount(ctx, a); err != nil {
			log.Fatalf("tbsoak: TB open %s: %v", p.id, err)
		}
		if err := shadow.OpenAccount(a); err != nil {
			log.Fatalf("tbsoak: shadow open %s: %v", p.id, err)
		}
		st.accounts.Add(1)
	}
	log.Printf("tbsoak: pre-opened %d accounts", st.accounts.Load())

	// writeMu serializes the dual write so the TB engine journal and the
	// shadow journal record entries in the SAME order — the parity
	// comparator is order-sensitive per account.
	var writeMu sync.Mutex
	var dynSeq atomic.Int64

	// postOne commits one mixed entry through TB, then the shadow, and
	// returns the number of transfers in the linked chain (debit/credit
	// pairs matched pairwise by the engine).
	postOne := func(worker int, seq int64) (int, error) {
		var postings []ledger.Posting
		amt := money.Kobo(100 + randInt(500000))
		cash := fmt.Sprintf("cash-%04d", randInt(cashN))
		rsa := fmt.Sprintf("rsa-%04d", randInt(rsaN))
		switch randInt(10) {
		case 0, 1: // withdrawal: Dr rsa / Cr cash
			postings = []ledger.Posting{
				{AccountID: rsa, Debit: amt},
				{AccountID: cash, Credit: amt},
			}
		case 2, 3: // contribution + fee split (2 linked transfers)
			fee := money.Kobo(1 + randInt(1000))
			if fee >= amt {
				fee = amt / 10
			}
			postings = []ledger.Posting{
				{AccountID: cash, Debit: amt},
				{AccountID: rsa, Credit: amt - fee},
				{AccountID: fmt.Sprintf("fee-%04d", randInt(16)), Credit: fee},
			}
		case 4: // two debits one credit (2 linked transfers)
			a2 := money.Kobo(100 + randInt(200000))
			cash2 := fmt.Sprintf("cash-%04d", randInt(cashN))
			postings = []ledger.Posting{
				{AccountID: cash, Debit: amt},
				{AccountID: cash2, Debit: a2},
				{AccountID: rsa, Credit: amt + a2},
			}
		default: // plain contribution: Dr cash / Cr rsa
			postings = []ledger.Posting{
				{AccountID: cash, Debit: amt},
				{AccountID: rsa, Credit: amt},
			}
		}
		ref := fmt.Sprintf("soak-%d-%d", worker, seq)
		start := time.Now()
		ent, err := tb.Post(ctx, tenant, "soak entry", ref, postings)
		if d := time.Since(start); d > 5*time.Second {
			st.stalls.Add(1)
			log.Printf("tbsoak: STALL write %s took %s (replica outage window?)", ref, d)
		}
		if err != nil {
			return 0, fmt.Errorf("tb post %s: %w", ref, err)
		}
		if _, err := shadow.Post(tenant, "soak entry", ref, ent.Postings); err != nil {
			return 0, fmt.Errorf("shadow post %s: %w", ref, err)
		}
		// Pair count: debits matched to credits pairwise (buildTransfers).
		debits, credits := 0, 0
		for _, p := range postings {
			if p.Debit > 0 {
				debits++
			} else if p.Credit > 0 {
				credits++
			}
		}
		return max(debits, credits), nil
	}

	// parityCheck runs the jobs-endpoint parity pattern (ledgerparity.
	// Compare over both journals — tbgate.LedgerParity per account) PLUS
	// cluster-native read-back: Balance via LookupAccounts for a sample
	// and a full Journal history cross-check for a rotating account.
	parityCheck := func(final bool) error {
		rep, err := ledgerparity.Compare(ctx, tenant,
			ledgerparity.EngineSource(shadow), tb)
		st.parityRuns.Add(1)
		if err != nil {
			st.parityFails.Add(1)
			return fmt.Errorf("parity: %w (report: %+v)", err, rep)
		}
		// Cluster-native sample: 8 deterministic + rotating accounts.
		sample := []string{"cash-0000", "rsa-0000", "fee-0000"}
		sample = append(sample,
			fmt.Sprintf("cash-%04d", randInt(cashN)),
			fmt.Sprintf("rsa-%04d", randInt(rsaN)))
		if final {
			// Full sweep at the end: every account's cluster balance
			// must equal the shadow projection exactly.
			sample = sample[:0]
			for _, a := range tb.Accounts() {
				sample = append(sample, a.ID)
			}
			sort.Strings(sample)
		}
		for _, id := range sample {
			tbBal, err := tb.Balance(ctx, id)
			if err != nil {
				st.parityFails.Add(1)
				return fmt.Errorf("cluster balance %s: %w", id, err)
			}
			if sh := shadow.Balance(id); sh != tbBal {
				st.parityFails.Add(1)
				return fmt.Errorf("balance divergence %s: shadow=%d cluster=%d", id, sh, tbBal)
			}
		}
		// Rotating full-history cross-check against the live cluster
		// (GetAccountTransfers), one account per tick.
		histID := fmt.Sprintf("rsa-%04d", int(st.parityRuns.Load())%rsaN)
		lines, err := tb.Journal(ctx, tenant, histID)
		if err != nil {
			st.parityFails.Add(1)
			return fmt.Errorf("cluster journal %s: %w", histID, err)
		}
		// Count the TRANSFERS touching the account that the shadow
		// journal implies: the engine pairs debits to credits pairwise
		// (buildTransfers), so one posting line can map to several
		// transfer legs (multi-pair entries). Simulate the pairing to
		// count like-for-like against the cluster history.
		shadowLines := 0
		for _, e := range shadow.Entries() {
			shadowLines += transferLegsFor(e.Postings, histID)
		}
		if len(lines) != shadowLines {
			st.parityFails.Add(1)
			return fmt.Errorf("journal length divergence %s: shadow=%d cluster=%d", histID, shadowLines, len(lines))
		}
		log.Printf("tbsoak: parity tick #%d: status=%s accounts_compared=%d matched=%d balance_sample=%d journal[%s]=%d entries=%d",
			st.parityRuns.Load(), rep.Status, rep.AccountsCompared, rep.Matched, len(sample), histID, len(lines), st.entries.Load())
		return nil
	}

	// Parity ticker.
	stopParity := make(chan struct{})
	var parityWG sync.WaitGroup
	parityWG.Add(1)
	go func() {
		defer parityWG.Done()
		t := time.NewTicker(parityEvery)
		defer t.Stop()
		for {
			select {
			case <-stopParity:
				return
			case <-t.C:
				writeMu.Lock() // consistent journal snapshot
				err := parityCheck(false)
				writeMu.Unlock()
				if err != nil {
					log.Printf("tbsoak: PARITY FAILURE: %v", err)
				}
			}
		}
	}()

	// Writers.
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			var seq int64
			// Optional pacing: with R target entries/s across W workers,
			// each worker sleeps W/R seconds per write on average.
			var pace time.Duration
			if rate > 0 {
				pace = time.Duration(float64(workers) / float64(rate) * float64(time.Second))
			}
			for time.Now().Before(deadline) && st.entries.Load() < maxEntries {
				seq++
				writeMu.Lock()
				pairs, err := postOne(worker, seq)
				if err == nil {
					st.entries.Add(1)
					st.transfers.Add(int64(pairs))
				}
				writeMu.Unlock()
				if pace > 0 {
					time.Sleep(pace)
				}
				if err != nil {
					st.errors.Add(1)
					log.Printf("tbsoak: WRITE ERROR: %v", err)
				}
				// Account trickle: mixed load includes fresh account
				// opens mid-soak (~1 per 2000 entries per worker).
				if seq%2000 == 1999 {
					id := fmt.Sprintf("dyn-%08d", dynSeq.Add(1))
					a := ledger.Account{ID: id, TenantID: tenant, Name: id, Type: ledger.Liability, Currency: "NGN"}
					writeMu.Lock()
					if err := tb.OpenAccount(ctx, a); err != nil {
						st.errors.Add(1)
						log.Printf("tbsoak: WRITE ERROR open %s: %v", id, err)
					} else if err := shadow.OpenAccount(a); err != nil {
						st.errors.Add(1)
						log.Printf("tbsoak: WRITE ERROR shadow open %s: %v", id, err)
					} else {
						st.accounts.Add(1)
					}
					writeMu.Unlock()
				}
			}
		}(w)
	}
	wg.Wait()
	close(stopParity)
	parityWG.Wait()

	// Final full parity + full cluster-native balance sweep.
	writeMu.Lock()
	finalErr := parityCheck(true)
	writeMu.Unlock()
	finished := time.Now()
	rep := report{
		Tenant: tenant, Started: deadline.Add(-time.Duration(minutes) * time.Minute),
		Finished: finished, DurationSeconds: finished.Sub(deadline.Add(-time.Duration(minutes) * time.Minute)).Seconds(),
		Workers: workers, AccountsOpened: st.accounts.Load(),
		EntriesPosted: st.entries.Load(), Transfers: st.transfers.Load(),
		WriteErrors: st.errors.Load(), Stalls: st.stalls.Load(),
		ParityRuns: st.parityRuns.Load(), ParityFailures: st.parityFails.Load(),
		FinalParity: "match", ClusterCheck: "match",
	}
	if finalErr != nil {
		rep.FinalParity = "diverged"
		rep.ClusterCheck = "diverged"
	}
	rep.EntriesPerSecond = float64(rep.EntriesPosted) / rep.DurationSeconds
	out, _ := json.MarshalIndent(rep, "", "  ")
	log.Printf("tbsoak: FINAL REPORT\n%s", out)
	if p := os.Getenv("TB_SOAK_REPORT"); p != "" {
		if err := os.WriteFile(p, out, 0o644); err != nil {
			log.Printf("tbsoak: report write %s: %v", p, err)
		}
	}
	if rep.WriteErrors > 0 || rep.ParityFailures > 0 || finalErr != nil {
		log.Fatalf("tbsoak: FAILED — write_errors=%d parity_failures=%d final=%v",
			rep.WriteErrors, rep.ParityFailures, finalErr)
	}
	log.Printf("tbsoak: PASS — %d entries, %d transfers, %d accounts, 0 errors, parity match over %s",
		rep.EntriesPosted, rep.Transfers, rep.AccountsOpened,
		time.Duration(rep.DurationSeconds*float64(time.Second)).Round(time.Second))
}

// transferLegsFor replays tbledger's debit→credit pairwise matching over
// one journal entry and counts the transfer legs that touch accountID —
// the unit the cluster-native GetAccountTransfers history reports (one
// row per transfer touching the account, not one per posting line).
func transferLegsFor(postings []ledger.Posting, accountID string) int {
	var debits, credits []ledger.Posting
	for _, p := range postings {
		switch {
		case p.Debit > 0:
			debits = append(debits, p)
		case p.Credit > 0:
			credits = append(credits, p)
		}
	}
	legs := 0
	di, ci := 0, 0
	if len(debits) == 0 || len(credits) == 0 {
		return 0
	}
	drem, crem := int64(debits[di].Debit), int64(credits[ci].Credit)
	for di < len(debits) && ci < len(credits) {
		amt := min(drem, crem)
		if debits[di].AccountID == accountID || credits[ci].AccountID == accountID {
			legs++
		}
		drem -= amt
		crem -= amt
		if drem == 0 {
			di++
			if di < len(debits) {
				drem = int64(debits[di].Debit)
			}
		}
		if crem == 0 {
			ci++
			if ci < len(credits) {
				crem = int64(credits[ci].Credit)
			}
		}
	}
	return legs
}
